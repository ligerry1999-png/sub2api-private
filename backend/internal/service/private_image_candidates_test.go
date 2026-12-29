package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

func candidatePNG(t *testing.T, w, h int) []byte {
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h))))
	return b.Bytes()
}

func TestSingleImageCandidates(t *testing.T) {
	for _, ordered := range []bool{true, false} {
		for _, first := range []string{"good", "404", "truncated", "wrong-size"} {
			t.Run(first, func(t *testing.T) {
				good := candidatePNG(t, 3, 4)
				wrong := candidatePNG(t, 4, 3)
				var calls []string
				fetch := func(url string) ([]byte, error) {
					calls = append(calls, url)
					switch url {
					case "https://cdn.invalid/a":
						switch first {
						case "404":
							return nil, errors.New("404")
						case "truncated":
							return good[:34], nil
						case "wrong-size":
							return wrong, nil
						}
					case "https://cdn.invalid/b":
						return nil, errors.New("404")
					}
					return good, nil
				}
				opts := &openAIImagesResultDeliveryOptions{Mode: "file_url", BaseURL: "https://relay.invalid", DataDir: t.TempDir(), Requested: 1, Size: "3x4", FetchURL: fetch}
				body := []byte(`{"usage":{"input_tokens":5},"data":[{"url":"https://cdn.invalid/a","revised_prompt":"a"},{"url":"https://cdn.invalid/b"},{},{"url":"https://cdn.invalid/c","revised_prompt":"c"}]}`)
				if ordered {
					w := orderedImageWait{headers: time.Now(), cancel: func() {}, maxBytes: 1 << 20, log: zap.NewNop(), fetch: fetch}
					p, err := w.receive(io.NopCloser(bytes.NewReader(body)), opts)
					require.NoError(t, err)
					require.NoError(t, p.deliveryErr)
					body = p.body
				}
				out, err := applyOpenAIImagesFileURLDelivery(body, opts)
				require.NoError(t, err)
				require.Equal(t, 1, extractOpenAIImageCountFromJSONBytes(out))
				require.Len(t, extractOpenAIImageLogResultsFromJSONBytes(out), 1)
				require.EqualValues(t, 5, gjson.GetBytes(out, "usage.input_tokens").Int())
				require.NotContains(t, string(out), "cdn.invalid")
				if first == "good" {
					require.Len(t, calls, 1)
				} else {
					require.Len(t, calls, 3)
					require.Equal(t, "c", gjson.GetBytes(out, "data.0.revised_prompt").String())
				}
			})
		}
	}
}

func TestImageReceiptAutomaticReadOnlyRetry(t *testing.T) {
	for _, test := range []string{"recover", "replaced", "cancel", "unavailable", "multiple"} {
		t.Run(test, func(t *testing.T) {
			root := t.TempDir()
			good := candidatePNG(t, 3, 4)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts := &openAIImagesResultDeliveryOptions{Mode: "file_url", BaseURL: "https://relay.invalid", JobID: "imgjob_auto", AccountID: 4, PreserveSource: true, DataDir: root, Requested: 1, Context: ctx}
			if test == "multiple" {
				opts.Requested = 2
			}
			body := []byte(`{"data":[{"url":"https://cdn.invalid/a?signature=secret&name=b"}]}`)
			calls := 0
			opts.FetchURL = func(url string) ([]byte, error) {
				calls++
				if test == "cancel" {
					cancel()
				}
				if test == "replaced" {
					require.NoError(t, saveImageDeliverySource(root, imageDeliverySource{JobID: opts.JobID, AccountID: 5, CreatedAt: time.Now(), Response: body}))
				}
				if calls == 1 || test == "unavailable" {
					return nil, errors.New("404")
				}
				return good, nil
			}
			out, err := applyOpenAIImagesFileURLDelivery(body, opts)
			if test == "recover" {
				require.NoError(t, err)
				require.Equal(t, 2, calls)
				require.NotContains(t, string(out), "secret")
				path := strings.TrimPrefix(gjson.GetBytes(out, "data.0.url").String(), "https://relay.invalid/image-files/")
				b, e := os.ReadFile(filepath.Join(root, path))
				require.NoError(t, e)
				require.Equal(t, good, b)
			} else {
				require.Error(t, err)
				if test == "unavailable" {
					require.Equal(t, 3, calls)
				} else {
					require.LessOrEqual(t, calls, 1)
				}
			}
		})
	}
}
