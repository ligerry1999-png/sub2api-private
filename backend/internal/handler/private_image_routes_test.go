//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const managedImageRoutes = `{"bindings":[{"key":52,"group":22,"models":["gpt-image-2.5-flare"]}],
 "suppliers":[{"id":156,"label":"示例甲","host":"image-156.example","unitMicros":6000,"operations":["generation","edit"]},
 {"id":154,"label":"示例乙","host":"image-154.example","unitMicros":18000,"operations":["generation","edit"]},
 {"id":177,"label":"示例丙","host":"image-177.example","unitMicros":9000,"operations":["generation","edit"]},
 {"id":173,"label":"备用站","host":"image-173.example","unitMicros":120000,"maxMicros":200000,"operations":["generation","edit"],"tiers":["1K","2K"],"reserveOnly":true}],
 "dailyCalls":10,"dailyMicros":2000000,"busyWaitMs":2}`
const managedModel = "gpt-image-2.5-flare"

func (r openAIImagesFailoverAccountRepo) GetByIDs(_ context.Context, ids []int64) ([]*service.Account, error) {
	var out []*service.Account
	for _, id := range ids {
		if a, err := r.GetByID(context.Background(), id); err == nil {
			out = append(out, a)
		}
	}
	return out, nil
}

func managedTestRelay(t *testing.T, up *openAIImagesFailoverHTTPUpstream) (*OpenAIGatewayHandler, *service.APIKey) {
	t.Helper()
	t.Setenv("PRIVATE_IMAGE_ROUTING", managedImageRoutes)
	var accounts []service.Account
	for i, id := range []int64{222, 156, 154, 177, 173} {
		accounts = append(accounts, service.Account{ID: id, GroupIDs: []int64{22}, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Priority: i, Credentials: map[string]any{"api_key": "dummy-secret", "base_url": fmt.Sprintf("https://image-%d.example/v1", id), "model_mapping": map[string]any{managedModel: managedModel}}})
	}
	h, _ := imageChainTestHandler(t, accounts, 10, up, nil)
	g := &service.Group{ID: 22, AllowImageGeneration: true, Status: service.StatusActive, Platform: service.PlatformOpenAI, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{managedModel: {156, 154, 177}}}
	return h, &service.APIKey{ID: 52, Status: service.StatusActive, GroupID: &g.ID, Group: g, UserID: 7, User: &service.User{ID: 7, Concurrency: 30}}
}

func TestFactoryControlAuthUpdateAndDispatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := strings.Repeat("z", 40)
	t.Setenv("PRIVATE_IMAGE_ROUTE_TOKEN", token)
	success := `{"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2XkAAAAASUVORK5CYII="}]}`
	up := &openAIImagesFailoverHTTPUpstream{respond: func(id int64) (*http.Response, error) {
		status, body := 429, `{"error":{"message":"rate limit exceeded"}}`
		if id == 173 {
			status, body = 200, success
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
	h, key := managedTestRelay(t, up)
	router := gin.New()
	auth := func(c *gin.Context) {
		if c.GetHeader("Authorization") == "Bearer fake" {
			c.Set(string(middleware2.ContextKeyAPIKey), key)
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 7})
		}
	}
	router.GET("/v1/sub2api/image-routing", ImageRouteControlAuth, auth, h.ImageRouteControl)
	router.PUT("/v1/sub2api/image-routing", ImageRouteControlAuth, auth, h.ImageRouteControl)
	router.POST("/v1/images/generations", auth, h.Images)
	call := func(method, k, tok, body string) *httptest.ResponseRecorder {
		path := "/v1/sub2api/image-routing?model=" + managedModel
		if method == "POST" {
			path = "/v1/images/generations"
		}
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", k)
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("X-Image-Route-Token", tok)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	for _, pair := range [][2]string{{"", token}, {"Bearer fake", ""}, {"Bearer fake", strings.Repeat("x", 40)}} {
		rec := call("GET", pair[0], pair[1], "")
		require.GreaterOrEqual(t, rec.Code, 400)
		require.NotContains(t, rec.Body.String(), "示例乙")
	}
	get := func() string {
		r := call("GET", "Bearer fake", token, "")
		require.Equal(t, 200, r.Code)
		require.Contains(t, r.Header().Get("Cache-Control"), "no-store")
		return r.Body.String()
	}
	raw := get()
	require.NotContains(t, raw, "dummy-secret")
	require.NotContains(t, raw, ".example")
	require.NotContains(t, raw, token)
	require.Equal(t, int64(30), gjson.Get(raw, "userLimit").Int())
	require.Empty(t, up.calls())
	payload, _ := json.Marshal(map[string]any{"version": gjson.Get(raw, "version").String(), "adaptive": false, "order": []service.ImageRouteChoice{{ID: 177, Mode: "normal"}, {ID: 156, Mode: "normal"}, {ID: 154, Mode: "normal"}, {ID: 173, Mode: "reserve"}}})
	for _, body := range []string{string(payload) + " {}", strings.Replace(string(payload), "{", `{"host":"bad",`, 1), strings.Replace(string(payload), "{", `{"adaptive":true,`, 1), strings.Repeat("x", 20000)} {
		require.Equal(t, 400, call("PUT", "Bearer fake", token, body).Code)
	}
	require.Equal(t, 200, call("PUT", "Bearer fake", token, string(payload)).Code)
	require.Equal(t, 409, call("PUT", "Bearer fake", token, string(payload)).Code)
	require.Empty(t, up.calls())
	rec := call("POST", "Bearer fake", "", `{"model":"gpt-image-2.5-flare","prompt":"my private prompt","size":"1024x1024","n":1}`)
	require.ElementsMatch(t, []int64{177, 156, 154}, up.calls(), rec.Body.String())
	require.Equal(t, 503, rec.Code)
	require.JSONEq(t, orderedImageRejectedBody, rec.Body.String())
	raw = get()
	require.NotContains(t, raw, "my private prompt")
	require.Zero(t, gjson.Get(raw, "usedCalls").Int())
	require.Zero(t, gjson.Get(raw, "rows.3.success").Int())
	require.Contains(t, raw, "declined")
	require.NotContains(t, raw, "isolated")
	require.Contains(t, raw, "rate_limit")
	require.NotContains(t, raw, "dummy-secret")
}
