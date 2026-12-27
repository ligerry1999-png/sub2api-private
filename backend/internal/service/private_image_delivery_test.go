package service

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const orderedTestPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2XkAAAAASUVORK5CYII="
const orderedTestURL = `{"data":[{"url":"https://example.invalid/secret"}]}`

func TestOrderedImageSharedBudget(t *testing.T) {
	for _, tc := range []struct {
		name, body, stage   string
		bodyDelay, getDelay time.Duration
		count, gets         int
	}{
		{"just in time", orderedTestURL, "", 89, 30, 0, 1},
		{"url stalls", orderedTestURL, "download", 90, 31, 1, 1},
		{"late body with URL", orderedTestURL, "body", 125, 2, 1, 1},
		{"late batch", `{"data":[{"b64_json":"` + orderedTestPNG + `"},{"result":"` + orderedTestPNG + `"},{"result":"not an image"}]}`, "body", 121, 0, 2, 0},
		{"failed late body", `{"error":{"code":"content_policy_violation"}}`, "body", 121, 0, 0, 0},
		{"missing late body", `{"data":[]}`, "body", 121, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				core, logs := observer.New(zap.WarnLevel)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				png, err := base64.StdEncoding.DecodeString(orderedTestPNG)
				require.NoError(t, err)
				gets := 0
				wait := orderedImageWait{headers: time.Now(), cancel: cancel, maxBytes: 1 << 20, log: zap.New(core),
					fetch: func(url string) ([]byte, error) { gets++; time.Sleep(tc.getDelay * time.Second); return png, ctx.Err() },
				}
				r, w := io.Pipe()
				go func() {
					_, _ = io.WriteString(w, tc.body[:1])
					time.Sleep(tc.bodyDelay * time.Second)
					_, _ = io.WriteString(w, tc.body[1:])
					_ = w.Close()
				}()
				opts := &openAIImagesResultDeliveryOptions{Mode: openAIImagesResultDeliveryFileURL}
				p, err := wait.receive(r, opts)
				if tc.stage == "" {
					require.NoError(t, err)
					require.Equal(t, 119*time.Second, time.Since(wait.headers))
					data, err := opts.FetchURL("https://example.invalid/secret")
					require.NoError(t, err)
					require.Equal(t, png, data)
					require.Equal(t, tc.body, string(p.body))
					require.Empty(t, logs.All())
				} else {
					var fail *UpstreamFailoverError
					require.ErrorAs(t, err, &fail)
					require.Equal(t, http.StatusGatewayTimeout, fail.StatusCode)
					require.False(t, fail.RetryableOnSameAccount)
					require.Equal(t, 120*time.Second, time.Since(wait.headers))
					require.Empty(t, p.body)
					require.Nil(t, opts.FetchURL)
					require.Equal(t, tc.stage, logs.All()[0].ContextMap()["stage"])
					<-ctx.Done()
					synctest.Wait()
					require.Len(t, logs.All(), 2)
					late := logs.All()[1]
					require.Equal(t, "openai.images.late_result", late.Message)
					require.EqualValues(t, tc.count, late.ContextMap()["image_count"])
					require.NotContains(t, late.ContextMap(), "url")
				}
				require.Equal(t, tc.gets, gets)
			})
		})
	}
}

func TestOrderedImageNeverCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wait := orderedImageWait{headers: time.Now(), cancel: cancel, maxBytes: 1 << 20, log: zap.New(core),
			fetch: func(string) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() },
		}
		_, err := wait.receive(io.NopCloser(strings.NewReader(orderedTestURL)), &openAIImagesResultDeliveryOptions{})
		require.Error(t, err)
		require.Equal(t, 120*time.Second, time.Since(wait.headers))
		<-ctx.Done()
		synctest.Wait()
		require.Equal(t, 20*time.Minute, time.Since(wait.headers))
		require.Equal(t, "unconfirmed", logs.All()[1].ContextMap()["late_state"])
	})
}
