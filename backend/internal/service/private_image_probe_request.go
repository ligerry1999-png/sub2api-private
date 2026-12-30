package service

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	_ "image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	_ "golang.org/x/image/webp"
)

type privateImageProbeKey struct{}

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
		img.Pix[i] = 192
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
	return validProbeImage(out.Body.Bytes(), source)
}

func validProbeImage(body, source []byte) bool {
	if !json.Valid(body) || gjson.GetBytes(body, "error").Exists() || len(gjson.GetBytes(body, "data").Array()) != 1 {
		return false
	}
	raw, err := decodeOpenAIImageResultBase64(gjson.GetBytes(body, "data.0.b64_json").String())
	if err != nil || bytes.Equal(raw, source) || len(raw) > openAIImageMaxDownloadBytes {
		return false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width != 1024 || cfg.Height != 1024 {
		return false
	}
	_, _, err = image.Decode(bytes.NewReader(raw))
	return err == nil
}
