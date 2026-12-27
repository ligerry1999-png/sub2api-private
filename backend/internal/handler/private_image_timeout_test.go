//go:build unit

package handler

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOrderedImageLateSuccessBillsWinnerOnly(t *testing.T) {
	const image = `{"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2XkAAAAASUVORK5CYII="}]}`
	ids := []int64{801, 802, 803}
	upstream := &openAIImagesFailoverHTTPUpstream{respond: func(id int64) (*http.Response, error) {
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(image))}
		if id == 801 {
			time.Sleep(30 * time.Second)
			r, w := io.Pipe()
			resp.Body = r
			go func() {
				time.Sleep(145 * time.Second)
				_, _ = io.WriteString(w, image)
				_ = w.Close()
			}()
		}
		return resp, nil
	}}
	run := newImageChain(t, map[string][]int64{"gpt-image-1": ids}, ids, 10, upstream)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		rec, usage := run()
		require.Equal(t, 150*time.Second, time.Since(start))
		require.Equal(t, http.StatusOK, rec.Code)
		delivered := rec.Body.String()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		require.Equal(t, ids[:2], upstream.calls())
		require.Equal(t, delivered, rec.Body.String())
		require.Len(t, usage, 1)
		require.EqualValues(t, 802, (<-usage).AccountID)
	})
}

func TestOrderedImageTimeoutExhaustedStopsQueue(t *testing.T) {
	ids := []int64{811, 812}
	upstream := &openAIImagesFailoverHTTPUpstream{respond: func(id int64) (*http.Response, error) {
		r, w := io.Pipe()
		go func() {
			time.Sleep(122 * time.Second)
			_ = w.Close()
		}()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: r}, nil
	}}
	run := newImageChain(t, map[string][]int64{"gpt-image-1": ids}, ids, 10, upstream)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		rec, usage := run()
		require.Equal(t, 240*time.Second, time.Since(start))
		require.Equal(t, ids, upstream.calls())
		require.GreaterOrEqual(t, rec.Code, 500)
		require.Equal(t, "true", rec.Header().Get(service.OpenAIImagesOutcomeUnknownHeader))
		require.Equal(t, "true", rec.Header().Get(service.OpenAIImagesDeliveryFailureHeader))
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.Empty(t, usage)
	})
}
