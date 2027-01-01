//go:build unit

package service

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestImageProbeResizedEchoFails(t *testing.T) {
	encode := func(size int, level png.CompressionLevel) []byte {
		img := image.NewGray(image.Rect(0, 0, size, size))
		for i := range img.Pix {
			img.Pix[i] = imageProbeGray
		}
		var b bytes.Buffer
		e := png.Encoder{CompressionLevel: level}
		require.NoError(t, e.Encode(&b, img))
		return b.Bytes()
	}
	src := encode(1024, png.DefaultCompression)
	for _, size := range []int{1024, 1254} {
		reencoded := encode(size, png.NoCompression)
		require.NotEqual(t, src, reencoded)
		payload := []byte(`{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(reencoded) + `"}]}`)
		require.False(t, validProbeImage(payload, src, nil))
	}
}

func TestImageProbeResizedSquare(t *testing.T) {
	// A verified 1K edit returned 1254x1254. Neither an HTTP 200 nor metadata
	// dimensions should override the decoded pixels.
	for _, tc := range []struct {
		name string
		w, h int
		want bool
	}{
		{"exact", 1024, 1024, true}, {"upstream-1k", 1254, 1254, true},
		{"preview", 512, 512, false}, {"portrait", 1086, 1448, false},
		{"oversize", 2048, 2048, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			img := image.NewGray(image.Rect(0, 0, tc.w, tc.h))
			for i := range img.Pix {
				img.Pix[i] = uint8(i % 241)
			}
			require.NoError(t, png.Encode(&b, img))
			payload := []byte(`{"data":[{"width":1024,"height":1024,"b64_json":"` + base64.StdEncoding.EncodeToString(b.Bytes()) + `"}]}`)
			require.Equal(t, tc.want, validProbeImage(payload, nil, nil))
			require.False(t, validProbeImage(payload, b.Bytes(), nil))
			require.Equal(t, tc.want, validProbeImage([]byte(`{"data":[{"url":"https://cdn.example.com/a.png"}]}`), nil, func(string) ([]byte, error) { return b.Bytes(), nil }))
		})
	}
}
