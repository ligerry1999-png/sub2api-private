//go:build unit

package service

import (
	"bytes"
	"image"
	"image/png"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// The private probe has no user job and no file_url endpoint. An upstream may
// nevertheless return only a short-lived URL even when b64_json was requested.
func TestPrivateImageProbeURLOnly(t *testing.T) {
	const one = `{"data":[{"url":"https://cdn.example.com/probe.png"}]}`
	var valid, wrong, echo bytes.Buffer
	require.NoError(t, png.Encode(&valid, image.NewGray(image.Rect(0, 0, 1024, 1024))))
	require.NoError(t, png.Encode(&wrong, image.NewGray(image.Rect(0, 0, 512, 512))))
	gray := image.NewGray(image.Rect(0, 0, 1024, 1024))
	for i := range gray.Pix {
		gray.Pix[i] = 192
	}
	require.NoError(t, png.Encode(&echo, gray))
	for _, tc := range []struct {
		name            string
		body            string
		code            int
		image           []byte
		edit, get, open bool
	}{
		{"generation", one, 200, valid.Bytes(), false, true, true},
		{"edit", one, 200, valid.Bytes(), true, true, true},
		{"echo", one, 200, echo.Bytes(), true, true, false},
		{"wrong dimensions", one, 200, wrong.Bytes(), false, true, false},
		{"truncated image", one, 200, valid.Bytes()[:64], false, true, false},
		{"gone", one, 404, nil, false, true, false},
		{"blocked host", `{"data":[{"url":"https://127.0.0.1/test.png"}]}`, 200, valid.Bytes(), false, false, false},
		{"link local", `{"data":[{"url":"https://169.254.169.254/test.png"}]}`, 200, valid.Bytes(), false, false, false},
		{"non HTTPS", `{"data":[{"url":"http://cdn.example.com/test.png"}]}`, 200, valid.Bytes(), false, false, false},
		{"embedded credentials", `{"data":[{"url":"https://user@cdn.example.com/probe.png"}]}`, 200, valid.Bytes(), false, false, false},
		{"item error", `{"data":[{"url":"https://cdn.example.com/probe.png","error":"not generated"}]}`, 200, valid.Bytes(), false, false, false},
		{"data URI", `{"data":[{"url":"data:image/png;base64,YWJj"}]}`, 200, valid.Bytes(), false, false, false},
		{"duplicate data", `{"data":[{"url":"https://cdn.example.com/probe.png"}],"data":[]}`, 200, valid.Bytes(), false, false, false},
		{"bad inline", `{"data":[{"b64_json":"broken","url":"https://cdn.example.com/test.png"}]}`, 200, valid.Bytes(), false, false, false},
		{"multiple", `{"data":[{"url":"https://cdn.example.com/a.png"},{"url":"https://cdn.example.com/b.png"}]}`, 200, valid.Bytes(), false, false, false},
		{"duplicate URL", `{"data":[{"url":"https://cdn.example.com/a.png","url":"https://cdn.example.com/b.png"}]}`, 200, valid.Bytes(), false, false, false},
		{"error", `{"error":{"message":"bad gateway"},"data":[{"url":"https://cdn.example.com/probe.png"}]}`, 200, valid.Bytes(), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &httpUpstreamRecorder{responses: []*http.Response{
				b64BackfillImageResponse(http.StatusOK, "application/json", []byte(tc.body)),
				b64BackfillImageResponse(tc.code, "image/png", tc.image),
			}}
			s := newOpenAIImagesTestService(up)
			a := newOpenAIImagesAPIKeyAccount()
			a.Credentials["base_url"] = "https://relay.example/v1"
			a.Extra = nil
			g := &Group{ID: 11, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": {31, 32}}}
			got := s.sendImageProbe(t.Context(), g, a, "gpt-image-2", tc.edit)
			require.Equal(t, tc.open, got)
			require.NotEmpty(t, up.requests)
			require.Equal(t, http.MethodPost, up.requests[0].Method)
			require.Empty(t, up.requests[0].Header.Get("X-Sub2API-Image-Job-ID"))
			if !tc.get {
				require.Len(t, up.requests, 1)
				return
			}
			require.Len(t, up.requests, 2)
			get := up.requests[1]
			require.Equal(t, http.MethodGet, get.Method)
			require.Equal(t, "https://cdn.example.com/probe.png", get.URL.String())
			require.True(t, HTTPUpstreamPublicHostsOnly(get.Context()))
			require.Empty(t, get.Header.Get("Authorization"))
			require.Empty(t, get.Header.Get("Cookie"))
		})
	}
}

func TestPrivateImageProbeDoesNotRepeatAccountBackfill(t *testing.T) {
	up := &httpUpstreamRecorder{responses: []*http.Response{
		b64BackfillImageResponse(200, "application/json", []byte(`{"data":[{"url":"https://cdn.example.com/probe.png"}]}`)),
		b64BackfillImageResponse(403, "application/json", nil),
	}}
	s := newOpenAIImagesTestService(up)
	a := newOpenAIImagesAPIKeyAccount()
	a.Credentials["base_url"] = "https://relay.example/v1"
	a.Extra = map[string]any{AccountExtraImagesURLToB64JSON: true}
	g := &Group{ID: 11, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": {31, 32}}}
	require.False(t, s.sendImageProbe(t.Context(), g, a, "gpt-image-2", false))
	require.Len(t, up.requests, 2)
	require.Equal(t, http.MethodPost, up.requests[0].Method)
	require.Equal(t, http.MethodGet, up.requests[1].Method)
}
