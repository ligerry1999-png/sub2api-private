package service

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	_ "image/jpeg"
	"image/png"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	_ "golang.org/x/image/webp"
)

type privateImageProbeKey struct{}

const imageProbeGray = 192

// Construct a fresh request without a user, job ID, incoming headers,
// conversation or original assets. The edit input is a synthetic gray square.
func imageProbeBody(model string, edit bool) (string, string, []byte, error) {
	const prompt = "Draw one solid blue circle centered on a white background."
	if !edit {
		b, err := json.Marshal(map[string]any{"model": model, "size": "1024x1024", "n": 1, "prompt": prompt, "response_format": "b64_json"})
		return openAIImagesGenerationsEndpoint, "application/json", b, err
	}
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for key, value := range map[string]string{"model": model, "size": "1024x1024", "n": "1", "prompt": prompt, "response_format": "b64_json"} {
		if err := w.WriteField(key, value); err != nil {
			return "", "", nil, err
		}
	}
	part, err := w.CreateFormFile("image", "probe.png")
	if err != nil {
		return "", "", nil, err
	}
	img := image.NewGray(image.Rect(0, 0, 1024, 1024))
	for i := range img.Pix {
		img.Pix[i] = imageProbeGray
	}
	if err = png.Encode(part, img); err != nil {
		return "", "", nil, err
	}
	if err = w.Close(); err != nil {
		return "", "", nil, err
	}
	return openAIImagesEditsEndpoint, w.FormDataContentType(), b.Bytes(), nil
}

// Use the normal API-key path (including async receipts and image downloads)
// exactly once. A successful status, a URL or a billing count is not proof.
func (s *OpenAIGatewayService) sendImageProbe(ctx context.Context, g *Group, a *Account, model string, edit bool) bool {
	path, content, body, err := imageProbeBody(model, edit)
	if err != nil {
		return false
	}
	out := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(out)
	ctx = context.WithValue(ctx, privateImageProbeKey{}, true)
	ctx = WithOrderedImages(WithOpenAIImagesEndpoint(WithOpenAIImageGenerationIntent(ctx)), g, model)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	if err != nil || !HasOrderedImages(ctx) {
		return false
	}
	r.Header.Set("Content-Type", content)
	c.Request = r
	parsed, err := s.ParseOpenAIImagesRequest(c, body)
	if err != nil || parsed.Model != model || parsed.N != 1 || parsed.Stream || parsed.IsEdits() != edit || parsed.HasImageInputs() != edit {
		return false
	}
	result, err := s.ForwardImages(ctx, c, a, body, parsed, model)
	if err != nil || result == nil || result.ImageCount != 1 || result.UpstreamModel != model || out.Code != 200 || ctx.Err() != nil {
		return false
	}
	var source []byte
	if edit {
		if len(parsed.Uploads) != 1 {
			return false
		}
		source = parsed.Uploads[0].Data
	}
	// Unlike user jobs, probes have no public delivery directory. If the
	// account did not already attempt URL backfill, read the returned image
	// once through the normal protected downloader. Never repeat the POST.
	var fetch func(string) ([]byte, error)
	if !ImagesURLToB64JSONEnabled(a) {
		fetch = func(u string) ([]byte, error) {
			raw, err := s.fetchImageURLAttempts(ctx, a, u, 1)
			slog.Info("image_probe_url_download", "account_id", a.ID, "downloaded", err == nil)
			return raw, err
		}
	}
	return validProbeImage(out.Body.Bytes(), source, fetch) && ctx.Err() == nil
}

func validProbeImage(body, source []byte, fetch func(string) ([]byte, error)) bool {
	if !json.Valid(body) {
		return false
	}
	obj := gjson.ParseBytes(body)
	data := obj.Get("data")
	if !obj.IsObject() || hasDuplicateJSONObjectKeys(obj) || obj.Get("error").Exists() || !data.IsArray() || len(data.Array()) != 1 {
		return false
	}
	item := data.Get("0")
	if !item.IsObject() || hasDuplicateJSONObjectKeys(item) || item.Get("error").Exists() {
		return false
	}
	var raw []byte
	var err error
	if encoded := item.Get("b64_json"); encoded.Exists() {
		raw, err = decodeOpenAIImageResultBase64(encoded.String())
	} else if u := item.Get("url"); fetch != nil && u.Type == gjson.String {
		link, parseErr := url.Parse(u.Str)
		if parseErr != nil || link.Scheme != "https" || link.User != nil || link.Hostname() == "" {
			return false
		}
		raw, err = fetch(u.Str)
	} else {
		return false
	}
	if err != nil || bytes.Equal(raw, source) || len(raw) > openAIImageMaxDownloadBytes {
		return false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	// Some 1K routes normalize total pixels and deliver 1254x1254. Check
	// actual dimensions before allocating a decoder. Never accept a thumbnail.
	if err != nil || cfg.Width != cfg.Height || cfg.Width < 1024 || cfg.Width > 1536 {
		slog.Warn("image_probe_invalid_dimensions", "width", cfg.Width, "height", cfg.Height)
		return false
	}
	result, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil || len(source) == 0 {
		return err == nil
	}
	// The only edit probe is a solid gray square. Transcoding, changing
	// compression or resizing that square is not proof of image generation.
	const gray = imageProbeGray * 0x101
	for y := range cfg.Height {
		for x := range cfg.Width {
			r, g, b, a := result.At(x, y).RGBA()
			if a != 0xffff || r != gray || g != gray || b != gray {
				return true
			}
		}
	}
	return false
}
