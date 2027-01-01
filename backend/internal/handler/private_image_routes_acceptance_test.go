//go:build unit

package handler

import (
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
)

func TestFactoryAcceptanceGateway(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name        string
		status      int
		body, extra string
		want        []int64
	}{
		{"confirmed refusal", 503, `{"error":{"message":"no available compatible accounts"}}`, "", []int64{156, 154, 177}},
		{"lost response", 524, "A timeout occurred", "", []int64{156}},
		{"ambiguous rate limit", 429, `{"error":{"message":"request failed"}}`, "", []int64{156}},
		{"accepted", 202, `{"task_id":"imgtask_001"}`, "", []int64{156}},
		{"charged", 502, `{"error":{"message":"upstream unavailable"},"billing":{"status":"settled"}}`, "", []int64{156}},
		{"content policy", 502, `{"error":{"code":"content_policy_violation"}}`, "", []int64{156}},
		{"GIF frame count", 429, `{"error":{"message":"too many requests"}}`, `,"frame_count":3`, nil},
		{"no GIF route", 429, `{"error":{"message":"too many requests"}}`, `,"output_format":"gif"`, nil},
		{"multi image no reserve", 429, `{"error":{"message":"too many requests"}}`, `,"n":2`, []int64{156, 154, 177}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &openAIImagesFailoverHTTPUpstream{respond: func(id int64) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}}
			h, key := managedTestRelay(t, up)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/images/generations", strings.NewReader(`{"model":"gpt-image-2.5-flare","prompt":"test","size":"1024x1024"`+tc.extra+`}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set(string(middleware2.ContextKeyAPIKey), key)
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 7})
			h.Images(c)
			require.Equal(t, tc.want, up.calls(), w.Body.String())
			view, err := h.gatewayService.ManageImageRoutes(t.Context(), key, managedModel, nil)
			require.NoError(t, err)
			if tc.status >= 400 && len(tc.want) > 0 {
				require.NotEmpty(t, view.Recent)
				raw, _ := json.Marshal(view.Recent)
				require.Contains(t, string(raw), fmt.Sprintf(`"status":%d`, tc.status))
				require.NotContains(t, string(raw), tc.body)
			}
			if tc.name == "confirmed refusal" {
				require.Equal(t, 503, w.Code)
				require.Equal(t, orderedImageRejectedBody, w.Body.String())
				require.Zero(t, view.UsedCalls)
			} else {
				require.Zero(t, view.UsedCalls)
			}
		})
	}
}

func TestFactoryAcceptanceControlScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := strings.Repeat("a", 40)
	t.Setenv("PRIVATE_IMAGE_ROUTE_TOKEN", token)
	up := &openAIImagesFailoverHTTPUpstream{}
	h, key := managedTestRelay(t, up)
	for _, tc := range []struct {
		name      string
		user, api int64
		tokens    int
		code      int
	}{
		{"wrong owner", 8, 52, 1, 403}, {"other key", 7, 53, 1, 404}, {"ambiguous credentials", 7, 52, 2, 404}, {"valid", 7, 52, 1, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := gin.New()
			router.GET("/control", ImageRouteControlAuth, func(c *gin.Context) {
				require.Empty(t, c.GetHeader("X-Image-Route-Token"))
				k := *key
				k.ID = tc.api
				c.Set(string(middleware2.ContextKeyAPIKey), &k)
				c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: tc.user})
			}, h.ImageRouteControl)
			req := httptest.NewRequest("GET", "/control?model="+managedModel, nil)
			for range tc.tokens {
				req.Header.Add("X-Image-Route-Token", token)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.code, rec.Code)
			require.NotContains(t, rec.Body.String(), "dummy-secret")
			require.Empty(t, up.calls())
		})
	}
}

func TestFactoryAcceptanceEnrollEditOnlySupplier(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2XkAAAAASUVORK5CYII="
	up := &openAIImagesFailoverHTTPUpstream{jsonBody: `{"data":[{"b64_json":"` + pixel + `"}]}`}
	h, key := managedTestRelay(t, up)
	raw := strings.Replace(managedImageRoutes, `"suppliers":[`, `"suppliers":[{"id":222,"label":"Extra","host":"image-222.example","unitMicros":5000,"operations":["edit"]},`, 1)
	t.Setenv("PRIVATE_IMAGE_ROUTING", raw)
	view, err := h.gatewayService.ManageImageRoutes(t.Context(), key, managedModel, nil)
	require.NoError(t, err)
	var order []service.ImageRouteChoice
	for _, r := range view.Rows {
		if r.ID == 222 {
			require.Equal(t, "off", r.Mode)
			order = append([]service.ImageRouteChoice{{ID: 222, Mode: "normal"}}, order...)
		} else {
			order = append(order, r.ImageRouteChoice)
		}
	}
	require.Len(t, order, 5)
	_, err = h.gatewayService.ManageImageRoutes(t.Context(), key, managedModel, &service.ImageRouteUpdate{Version: view.Version, ImageRouteSettings: service.ImageRouteSettings{Order: order}})
	require.NoError(t, err)
	require.Empty(t, up.calls())
	post := func(k *service.APIKey, extra string) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/images/generations", strings.NewReader(`{"model":"gpt-image-2.5-flare","prompt":"test","size":"1024x1024"`+extra+`}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(string(middleware2.ContextKeyAPIKey), k)
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 7})
		h.Images(c)
		require.Equal(t, 200, w.Code, w.Body.String())
	}
	edit := `,"images":[{"image_url":"data:image/png;base64,` + pixel + `"}]`
	post(key, edit)
	post(key, "")
	other := *key
	other.ID++
	post(&other, edit)
	require.Equal(t, []int64{222, 156, 156}, up.calls())
	require.Equal(t, []int64{156, 154, 177}, key.Group.ModelRouting[managedModel])
}
