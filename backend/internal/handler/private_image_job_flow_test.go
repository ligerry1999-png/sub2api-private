//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const imageJobUpstreamTask = "imgtask_c03718dce06e4b4bbf33867f23243b95"
const imageJobPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNgYGAAAAAEAAH2FzhVAAAAAElFTkSuQmCC"

type jobOriginFixture struct {
	service.HTTPUpstream
	mu       sync.Mutex
	t        *testing.T
	messages []string
	first    int64
	scenario string
	store    *openAIImageJobStore
	vendor   *gin.Engine
}

func (f *jobOriginFixture) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, fmt.Sprintf("%d %s %s", id-f.first, req.Method, req.URL.Path))
	assert.Empty(f.t, req.Header.Get(imageOriginHeader))
	assert.Empty(f.t, req.Header.Get("X-Sub2API-Image-Job-ID"))
	job, ok := f.store.get("imgjob_flow")
	if !assert.True(f.t, ok) || !assert.NotNil(f.t, job.Origin) {
		return nil, io.ErrClosedPipe
	}
	assert.Equal(f.t, id, job.Origin.AccountID)
	if req.URL.Host == "cdn.example.com" {
		assert.Empty(f.t, req.Header.Get("Authorization"))
		assert.Equal(f.t, "GET", req.Method)
		if f.scenario == "cdn-unavailable" || req.URL.Path == "/broken.png" || (f.scenario == "late-cdn" && len(f.messages) == 3) {
			return &http.Response{StatusCode: 404, Header: http.Header{}, Body: http.NoBody}, nil
		}
		b, _ := base64.StdEncoding.DecodeString(imageJobPNG)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(b))}, nil
	}
	assert.Equal(f.t, "Bearer fake-only", req.Header.Get("Authorization"))
	assert.Equal(f.t, fmt.Sprintf("station-%d.example", id-f.first), req.URL.Host)
	if f.vendor != nil && id == f.first {
		if req.Method == http.MethodGet {
			assert.Equal(f.t, "/v1/images/tasks/"+job.Origin.TaskID, req.URL.Path)
			assert.NotEmpty(f.t, job.Origin.TaskID)
		}
		rec := httptest.NewRecorder()
		f.vendor.ServeHTTP(rec, req)
		return rec.Result(), nil
	}
	status := 200
	body := `{"data":[{"b64_json":"` + imageJobPNG + `"}]}`
	header := http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"submit-id"}}
	if f.scenario == "declined-all" {
		status, body = 503, `{"error":{"message":"No available compatible accounts"}}`
	} else if id == f.first {
		fields := `"object":"image.generation.task","id":"` + imageJobUpstreamTask + `"`
		if req.Method == http.MethodPost {
			assert.Empty(f.t, job.Origin.TaskID)
			switch f.scenario {
			case "overload":
				status, body = 400, `{"error":{"code":"api_error","message":"当前系统过载，如果高密集排队，请稍后重试"}}`
			case "timeout":
				status, body = 524, "timeout"
			case "dial":
				return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
			default:
				status, body = 202, `{`+fields+`,"status":"processing"}`
			}
		} else {
			assert.Equal(f.t, imageJobUpstreamTask, job.Origin.TaskID)
			header.Set("X-Request-Id", "poll-id")
			switch f.scenario {
			case "rate":
				body = `{` + fields + `,"status":"failed","http_status":429,"error":{"type":"rate_limit_error"}}`
			case "missing":
				status, body = 404, "not found"
			case "first-good":
				body = `{` + fields + `,"status":"completed","http_status":200,"result":{"data":[{"url":"https://cdn.example.com/result.png"},{"url":"https://cdn.example.com/broken.png"},{"url":"https://cdn.example.com/unused.png"}]}}`
			case "alternatives":
				body = `{` + fields + `,"status":"completed","http_status":200,"result":{"data":[{"url":"https://cdn.example.com/broken.png"},{"url":"https://cdn.example.com/result.png"},{"url":"https://cdn.example.com/unused.png"}]}}`
			case "storage":
				body = `{` + fields + `,"status":"failed","http_status":502,"error":{"message":"failed to store generated image"}}`
			default:
				body = `{` + fields + `,"status":"completed","http_status":200,"result":{"data":[{"url":"https://cdn.example.com/result.png?private=only"}]}}`
			}
		}
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// Exercise both sides of the Sub2API task protocol. Replace only the final
// vendor's image generation and storage, using the real submission and GET.
func localTaskSupplier() *gin.Engine {
	store := &asyncImageMemoryStore{tasks: make(map[string]*service.ImageTaskRecord)}
	h := &AsyncImageHandler{tasks: service.NewImageTaskServiceWithUploader(store, nil, time.Hour, time.Minute)}
	h.execute = func(_ string, c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"data": []gin.H{{"url": "https://cdn.example.com/result.png"}}})
	}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		group := &service.Group{ID: 33, Platform: service.PlatformOpenAI, AllowImageGeneration: true}
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 25, UserID: 17, GroupID: &group.ID, Group: group})
		c.Next()
	})
	router.POST("/v1/images/generations/async", h.Submit)
	router.GET("/v1/images/tasks/:task_id", h.Get)
	return router
}

// Use real local HTTP between worker and gateway. Only the supplier is simulated.
func TestImageOriginDurableQueueThroughGateway(t *testing.T) {
	runOriginThroughGateway(t, false)
}

func TestFactoryManagedQueueThroughGateway(t *testing.T) {
	runOriginThroughGateway(t, true)
}

func runOriginThroughGateway(t *testing.T, managed bool) {
	t.Helper()
	const post = "0 POST /v1/images/generations/async"
	const poll = "0 GET /v1/images/tasks/" + imageJobUpstreamTask
	const fallback = "1 POST /v1/images/generations"
	for i, tc := range []struct {
		name      string
		expected  []string
		delivered bool
	}{
		{"completed", []string{post, poll, "0 GET /result.png"}, true},
		{"first-good", []string{post, poll, "0 GET /result.png"}, true},
		{"cdn-unavailable", []string{post, poll, "0 GET /result.png", "0 GET /result.png", "0 GET /result.png"}, false},
		{"late-cdn", []string{post, poll, "0 GET /result.png", "0 GET /result.png"}, true},
		{"alternatives", []string{post, poll, "0 GET /broken.png", "0 GET /result.png"}, true},
		{"protocol", []string{post, poll, "0 GET /result.png"}, true},
		{"timeout", []string{post}, false},
		{"overload", []string{post, fallback}, true},
		{"declined-all", []string{post, fallback}, false},
		{"rate", []string{post, poll, fallback}, true},
		{"dial", []string{post, fallback}, true},
		{"storage", []string{post, poll}, false},
		{"missing", []string{post, poll}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := int64(33000 + 2*i)
			ids := []int64{first, first + 1}
			group := &service.Group{ID: 3131, Platform: service.PlatformOpenAI, Status: service.StatusActive, AllowImageGeneration: true,
				ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": ids}}
			key := &service.APIKey{ID: 22, UserID: 11, GroupID: &group.ID, Group: group, User: &service.User{ID: 11}}
			if managed {
				// Keep the backup outside shared routing. Only the private
				// emergency plan can reach it, after a confirmed refusal.
				group.ModelRouting["gpt-image-2"] = ids[:1]
				t.Setenv("PRIVATE_IMAGE_ROUTING", fmt.Sprintf(`{"bindings":[{"key":22,"group":3131,"models":["gpt-image-2"]}],
				"suppliers":[{"id":%d,"label":"First","host":"station-0.example","operations":["generation"]},
				{"id":%d,"label":"Reserve","host":"station-1.example","operations":["generation"],"maxMicros":200000,"reserveOnly":true}],
				"dailyCalls":1,"dailyMicros":200000}`, first, first+1))
			}
			upstream := &jobOriginFixture{first: first, t: t, scenario: tc.name}
			if tc.name == "protocol" {
				upstream.vendor = localTaskSupplier()
			}
			accounts := make([]service.Account, 2)
			for j, id := range ids {
				accounts[j] = service.Account{ID: id, Name: "private", GroupIDs: []int64{group.ID}, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Priority: j, Credentials: map[string]any{"api_key": "fake-only", "base_url": fmt.Sprintf("https://station-%d.example/v1", j)}}
			}
			accounts[0].Extra = map[string]any{"private_image_task_mode": "sub2api"}
			slots := &helperConcurrencyCacheStub{userSeq: []bool{true}, accountSeq: []bool{true, true}}
			h, usage := imageChainTestHandler(t, accounts, 3, upstream, service.NewConcurrencyService(slots))
			store, queue, d, done := newOpenAIImageJobDispatcherTest(t, 1)
			defer done()
			h.imageJobStore = store
			h.cfg.Pricing.DataDir = d.h.cfg.Pricing.DataDir
			upstream.store = store
			engine := gin.New()
			engine.POST("/v1/images/generations", func(c *gin.Context) {
				c.Set(string(middleware2.ContextKeyAPIKey), key)
				c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 11, Concurrency: 1})
				h.Images(c)
			})
			server := httptest.NewServer(engine)
			defer server.Close()
			h.cfg.Server.Port = server.Listener.Addr().(*net.TCPAddr).Port
			job := enqueueFakeOpenAIImageJob(t, store, queue, "imgjob_flow")
			d.execute = func(ctx context.Context, j *openAIImageJob, r *openAIImageJobRequest) openAIImageJobResult {
				timeout := 5 * time.Second
				if tc.name == "cdn-unavailable" {
					timeout = 15 * time.Second
				}
				return h.forwardImageJob(ctx, j.ID, r.Endpoint, r.Body, http.Header{"Content-Type": {r.ContentType}}, timeout)
			}
			require.NoError(t, d.RunOnce(t.Context()))
			requireOpenAIImageJobQueueEmpty(t, queue)
			after, ok := store.get(job.ID)
			require.True(t, ok)
			require.Equal(t, 1, after.Attempts)
			upstream.mu.Lock()
			got := append([]string(nil), upstream.messages...)
			upstream.mu.Unlock()
			if tc.name == "protocol" && len(got) >= 2 {
				require.Regexp(t, "^0 GET /v1/images/tasks/imgtask_[a-f0-9]{32}$", got[1])
				got[1] = poll // the real service generates a different ID each time
			}
			require.Equal(t, tc.expected, got)
			if managed {
				view, err := h.gatewayService.ManageImageRoutes(t.Context(), key, "gpt-image-2", nil)
				require.NoError(t, err)
				require.Equal(t, strings.Count(strings.Join(got, " "), fallback), view.UsedCalls)
				require.EqualValues(t, view.UsedCalls*200000, view.UsedMicros)
			}
			slots.mu.Lock()
			users, userReleased, acquired, released := slots.userAcquireCalls, slots.userReleaseCalls, slots.accountAcquireCalls, slots.accountReleaseCalls
			slots.mu.Unlock()
			require.Equal(t, 1, users)
			require.Equal(t, users, userReleased)
			require.Equal(t, strings.Count(strings.Join(tc.expected, " "), " POST "), acquired)
			require.Equal(t, acquired, released)
			if tc.name == "timeout" {
				require.NotNil(t, after.Origin)
				require.False(t, after.Origin.NoReceiptTimeout)
				require.True(t, after.Origin.ReviewOnly)
			}
			if tc.name == "declined-all" {
				require.Equal(t, openAIImageJobStatusFailed, after.Status)
				require.Equal(t, 503, after.HTTPStatus)
				require.Equal(t, "service_unavailable", after.ErrorType)
				require.Equal(t, "upstream_unavailable", gjson.Get(after.Error, "error.code").String())
				require.NotNil(t, after.Retryable)
				require.False(t, *after.Retryable)
				require.Nil(t, after.Origin)
				require.Empty(t, usage)
				return
			}
			if !tc.delivered {
				require.Equal(t, openAIImageJobStatusFailed, after.Status)
				require.Equal(t, openAIImageJobErrorDelivery, after.ErrorType)
				require.NotNil(t, after.Retryable)
				require.False(t, *after.Retryable)
				require.Empty(t, usage)
				return
			}
			require.Equal(t, openAIImageJobStatusSuccess, after.Status)
			require.Nil(t, after.Origin)
			require.Len(t, usage, 1)
			row := <-usage
			require.Equal(t, 1, row.ImageCount)
			require.NotEqual(t, "poll-id", row.RequestID)
			file, _, _, err := store.openResult(job.ID)
			require.NoError(t, err)
			defer file.Close()
			raw, err := io.ReadAll(file)
			require.NoError(t, err)
			require.Len(t, gjson.GetBytes(raw, "data").Array(), 1)
			require.NotEmpty(t, gjson.GetBytes(raw, "data.0.url").String())
			require.NotContains(t, string(raw), "cdn.example.com")
			require.NotContains(t, string(raw), imageJobUpstreamTask)
		})
	}
}

// Exercise real submission, receipt persistence, local loopback routing, repair,
// a lost repair response and authenticated result reads using fake suppliers.
func TestImageRepairThroughGateway(t *testing.T) {
	checkRepairsThroughGateway(t, false)
}

func TestFactoryManagedRepairThroughGateway(t *testing.T) {
	checkRepairsThroughGateway(t, true)
	t.Run("text only generation", func(t *testing.T) {
		runImageRepairThroughGateway(t, true, 400, "generation", `{"error":{"code":"upstream_text_reply","type":"invalid_request_error","message":"我目前无法在此对话中直接生成或编辑图片，但可以帮你完善这张漫画的分镜设计和生图提示词。第一格，清晨，第二格，午后。"}}`, http.Header{"Content-Type": {"application/json"}})
	})
	t.Run("text only edit", func(t *testing.T) {
		runImageRepairThroughGateway(t, true, 400, "edit", `{"error":{"type":"invalid_request_error","message":"已收到角色参考图。我会保留角色的标志性特征。目前剧本的两句文案还是空白。请补充： **上半格文字：**？ **下半格文字：**？ 收到后即可按要求生成 3:4 漫画。","code":"upstream_text_reply"}}`, http.Header{"Content-Type": {"application/json; charset=utf-8"}})
	})
	t.Run("unclassified input keeps review evidence through queue", func(t *testing.T) {
		runImageRepairThroughGateway(t, true, 400, "generation", `{"error":{"type":"invalid_request_error","message":"bad request"}}`, http.Header{"Content-Type": {"application/json"}})
	})
	t.Run("previous generation job with inline references", func(t *testing.T) {
		runStructured524(t, true, "inline")
	})
}

func checkRepairsThroughGateway(t *testing.T, managed bool) {
	t.Helper()
	t.Run("transport edit", func(t *testing.T) {
		runImageRepairThroughGateway(t, managed, 434, "edit", "connection reset by peer", http.Header{"X-Request-Id": {"11111111-1111-1111-1111-111111111111"}})
	})
	t.Run("legacy", func(t *testing.T) {
		runImageRepairThroughGateway(t, managed, 524, "generation", "timeout", http.Header{"Content-Type": {"application/json"}})
	})
	t.Run("edge label only", func(t *testing.T) {
		runImageRepairThroughGateway(t, managed, 524, "generation", "error code: 524\n", http.Header{"Content-Type": {"text/plain"}, "Cf-Ray": {"1234567890abcdef-SJC"}})
	})
	t.Run("bound timeout", func(t *testing.T) { runStructured524(t, managed, "generation") })
}

func runStructured524(t *testing.T, managed bool, operation string) {
	t.Helper()
	body := fmt.Sprintf(`{
		"type":"https://developers.cloudflare.com/support/troubleshooting/http-status-codes/cloudflare-5xx-errors/error-524/",
		"title":"Error 524: A timeout occurred","status":524,
		"detail":"The origin web server reached the Proxy Read Timeout while waiting for the application to respond.",
		"instance":"1234567890abcdef","error_code":524,"error_name":"origin_response_timeout","error_category":"origin",
		"ray_id":"1234567890abcdef","timestamp":"%s","zone":"fixture-0.example",
		"cloudflare_error":true,"retryable":true,"retry_after":120,"owner_action_required":true,
		"what_you_should_do":"**Wait and retry.** Allow 120 seconds before checking the origin.",
		"footer":"This error was generated by Cloudflare. Ask the website owner."}`, time.Now().UTC().Format(time.RFC3339))
	runImageRepairThroughGateway(t, managed, 524, operation, body, http.Header{
		"Content-Type": {"application/json"}, "Cf-Ray": {"1234567890abcdef-SJC"}, "Retry-After": {"120"},
	})
}

var repairTestAccounts atomic.Int64

func runImageRepairThroughGateway(t *testing.T, managed bool, statusCode int, operation string, timeoutBody string, timeoutHeader http.Header) {
	edit := operation == "edit"
	// The circuit breaker is process-wide. Each scenario must start with a cold pool.
	backup := int64(80000) + repairTestAccounts.Add(2)
	primary := backup - 1
	if managed {
		t.Setenv("PRIVATE_IMAGE_ROUTING", fmt.Sprintf(`{"bindings":[{"key":22,"group":11,"models":["gpt-image-2"]}],
		"suppliers":[{"id":%d,"label":"First","host":"fixture-0.example","operations":["generation","edit"]},
		{"id":%d,"label":"Backup","host":"fixture-1.example","operations":["generation","edit"]}]}`, primary, backup))
	}
	t.Setenv("PRIVATE_IMAGE_REPAIR", fmt.Sprintf(`{"key_id":22,"group_id":11,"account_id":%d,"model":"gpt-image-2","max_cny_micros":450000,"allow_transport_failure":%t}`, backup, edit))
	upstream := &openAIImagesFailoverHTTPUpstream{respond: func(id int64) (*http.Response, error) {
		code, body := 200, `{"data":[{"b64_json":"`+imageJobPNG+`"}]}`
		h := http.Header{"Content-Type": {"application/json"}}
		if id == primary {
			code, body, h = statusCode, timeoutBody, timeoutHeader
		}
		return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
	accounts := make([]service.Account, 2)
	for i, id := range []int64{primary, backup} {
		accounts[i] = service.Account{ID: id, GroupIDs: []int64{11}, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"api_key": "fixture", "base_url": fmt.Sprintf("https://fixture-%d.example/v1", i)}}
	}
	slots := &helperConcurrencyCacheStub{userSeq: []bool{true, true, true}, accountSeq: []bool{true, true, true}}
	h, usage := imageChainTestHandler(t, accounts, 3, upstream, service.NewConcurrencyService(slots))
	store, queue, d, done := newOpenAIImageJobDispatcherTest(t, 1)
	defer done()
	h.imageJobStore = store
	h.imageJobDispatcher = d
	h.cfg.Pricing.DataDir = d.h.cfg.Pricing.DataDir
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		gid := int64(11)
		ids := []int64{primary, backup}
		if c.Query("warm") == "1" {
			ids = ids[1:]
		}
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 22, UserID: 11, GroupID: &gid, User: &service.User{ID: 11}, Group: &service.Group{ID: gid, Platform: service.PlatformOpenAI, Status: service.StatusActive, AllowImageGeneration: true, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": ids}}})
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 11, Concurrency: 1})
		c.Next()
	})
	const base = "/v1/image-jobs/"
	engine.POST("/v1/images/generations", h.Images)
	engine.POST("/v1/images/edits", h.Images)
	engine.POST(base+"images/edits", h.CreateImageEditJob)
	engine.POST(base+"images/generations", h.CreateImageGenerationJob)
	engine.POST(base+":job_id/repair", h.RepairImageJob)
	engine.GET(base+":job_id", h.GetImageJob)
	engine.GET(base+":job_id/result", h.GetImageJobResult)
	server := httptest.NewServer(engine)
	defer server.Close()
	h.cfg.Server.Port = server.Listener.Addr().(*net.TCPAddr).Port
	d.execute = func(ctx context.Context, j *openAIImageJob, r *openAIImageJobRequest) openAIImageJobResult {
		return h.forwardImageJob(ctx, j.ID, r.Endpoint, r.Body, http.Header{"Content-Type": {r.ContentType}}, 5*time.Second)
	}
	route, mime := "images/generations", "application/json"
	call := func(method, path, body string, want int) gjson.Result {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if path == base+route || strings.HasSuffix(path, "?warm=1") {
			req.Header.Set("Content-Type", mime)
		}
		req.Header.Set("X-Image-Page-Scope", strings.Repeat("f", 32))
		req.Header.Set("X-Image-Task-Scope", strings.Repeat("a", 32))
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code, rec.Body.String())
		return gjson.ParseBytes(rec.Body.Bytes())
	}
	input := string(durableImageJobTestRequest().Body)

	if edit {
		route = "images/edits"
		req := nativeImageRequest(t, "/v1/images/edits", false)
		raw, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		mime = req.Header.Get("Content-Type")
		png, err := base64.StdEncoding.DecodeString(imageJobPNG)
		require.NoError(t, err)
		input = strings.NewReplacer("gpt-image-1", "gpt-image-2", "fixture-image", string(png)).Replace(string(raw))
	}
	if operation == "inline" {
		input = strings.TrimSuffix(input, "}") + `,"images":[{"image_url":"data:image/png;base64,` + imageJobPNG + `"}]}`
	}
	call("POST", "/v1/"+route+"?warm=1", input, 200)
	id := call("POST", base+route, input, 202).Get("job_id").String()
	original, ok := store.get(id)
	require.True(t, ok)
	require.NotEmpty(t, original.TaskScope)
	require.NoError(t, d.RunOnce(t.Context()))
	if operation == "inline" {
		stored, ok := store.get(id)
		require.True(t, ok)
		require.Equal(t, "edit", stored.RouteOperation)
		// Previous versions stored only endpoint and size. Reparse the frozen request.
		require.NoError(t, store.update(id, func(j *openAIImageJob) { j.RouteOperation = "" }))
	}
	status := call("GET", base+id, "", 200)
	require.Equal(t, "failed", status.Get("status").String())
	textOnly := statusCode == 400 && gjson.Get(timeoutBody, "error.code").String() == "upstream_text_reply"
	if textOnly {
		require.Equal(t, "text_only", status.Get("repair_disposition").String(), status.Raw)
		require.Equal(t, "invalid_request", status.Get("error_type").String())
		require.Equal(t, int64(400), status.Get("http_status").Int())
		require.Equal(t, gjson.False, status.Get("retryable").Type)
		require.Equal(t, gjson.String, status.Get("error").Type)
		require.Equal(t, `{"error":{"code":"upstream_text_reply","message":"Upstream returned text without an image","type":"invalid_request_error"}}`, status.Get("error").String())
		require.False(t, status.Get("has_delivery_evidence").Exists())
		require.NotContains(t, status.Raw, "角色参考图")
		require.NotContains(t, status.Raw, "分镜设计")
	} else if statusCode == 400 || (statusCode == 524 && timeoutHeader.Get("Retry-After") == "") {
		if statusCode == 400 {
			require.Equal(t, "unclassified_input", status.Get("repair_review_reason").String(), status.Raw)
		}
		require.Equal(t, "manual_review", status.Get("repair_disposition").String(), status.Raw)
		require.False(t, status.Get("repair_max_cny_micros").Exists())
		require.False(t, status.Get("repair_direct_allowed").Exists())
		require.NoError(t, store.update(id, func(j *openAIImageJob) { past := time.Now().Add(-4 * time.Minute); j.FinishedAt = &past }))
		call("POST", base+id+"/repair", `{"max_cny_micros":450000}`, 409)
		requireOpenAIImageJobQueueEmpty(t, queue)
		return
	}
	require.Equal(t, int64(450000), status.Get("repair_max_cny_micros").Int(), status.Raw)
	require.Equal(t, strings.Repeat("f", 32), status.Get("repair_page_scope").String())
	const cost = `{"max_cny_micros":450000}`
	call("POST", base+id+"/repair", cost, 409)
	require.NoError(t, store.update(id, func(j *openAIImageJob) { past := time.Now().Add(-4 * time.Minute); j.FinishedAt = &past }))
	if managed {
		// The status quote can become stale while the factory is waiting.
		raw := os.Getenv("PRIVATE_IMAGE_ROUTING")
		wrongOp := "edit"
		if edit || operation == "inline" {
			wrongOp = "generation"
		}
		original := `"host":"fixture-1.example","operations":["generation","edit"]`
		for _, mismatch := range []string{
			`"host":"fixture-1.example","operations":["` + wrongOp + `"]`,
			original + `,"tiers":["4K"]`,
			strings.Replace(original, "fixture-1.example", "changed.example", 1),
		} {
			t.Setenv("PRIVATE_IMAGE_ROUTING", strings.Replace(raw, original, mismatch, 1))
			offer := call("GET", base+id, "", 200)
			require.True(t, offer.Get("repair_direct_allowed").Bool(), offer.Raw)
			if textOnly {
				require.Equal(t, "text_only", offer.Get("repair_disposition").String())
				require.Equal(t, strings.Repeat("f", 32), offer.Get("repair_page_scope").String())
			}
			require.False(t, offer.Get("repair_max_cny_micros").Exists())
			call("POST", base+id+"/repair", cost, 409)
			_, err := store.readRequest(id)
			require.NoError(t, err)
			requireOpenAIImageJobQueueEmpty(t, queue)
		}
		t.Setenv("PRIVATE_IMAGE_ROUTING", raw)
	}
	call("POST", base+id+"/repair", cost, 202)
	child := call("GET", base+id, "", 200).Get("repair_job_id").String()
	require.NotEmpty(t, child)
	if edit {
		if !textOnly {
			require.Equal(t, "transport_failure", status.Get("repair_disposition").String())
		}
		saved, err := store.readRequest(child)
		require.NoError(t, err)
		require.Equal(t, "/v1/images/edits", saved.Endpoint)
		require.Equal(t, mime, saved.ContentType)
		require.Equal(t, []byte(input), saved.Body)
	}
	require.Equal(t, child, call("POST", base+id+"/repair", cost, 202).Get("job_id").String())
	require.NoError(t, d.RunOnce(t.Context()))
	requireOpenAIImageJobQueueEmpty(t, queue)
	result := call("GET", base+child, "", 200)
	require.Equal(t, openAIImageJobStatusSuccess, result.Get("status").String(), result.Raw)
	require.Equal(t, id, result.Get("repair_of").String())
	call("GET", base+child+"/result", "", 200)
	call("POST", base+child+"/repair", cost, 409)
	upstream.mu.Lock()
	require.Equal(t, []int64{backup, primary, backup}, upstream.accountIDs)
	upstream.mu.Unlock()
	require.Len(t, usage, 2)
	slots.mu.Lock()
	defer slots.mu.Unlock()
	require.Equal(t, slots.accountAcquireCalls, slots.accountReleaseCalls)
	require.Equal(t, slots.userAcquireCalls, slots.userReleaseCalls)
}

func TestPrivateImageAuditUnavailableOnlyBeforeDispatch(t *testing.T) {
	first := &securityaudit.Decision{Kind: securityaudit.DecisionUnavailable}
	allow := &securityaudit.Decision{Kind: securityaudit.DecisionAllow, AllowNextStage: true}
	deny := &securityaudit.Decision{Kind: securityaudit.DecisionBlock}
	for _, second := range []*securityaudit.Decision{allow, deny, first, nil} {
		calls := 0
		actual := recheckImageAudit(t.Context(), first, func() *securityaudit.Decision { calls++; return second }, 0)
		require.Equal(t, 1, calls)
		if second == nil {
			require.Same(t, first, actual)
		} else {
			require.Same(t, second, actual)
		}
	}
	never := func() *securityaudit.Decision { t.Fatal("unexpected recheck"); return allow }
	for _, stop := range []*securityaudit.Decision{deny, allow, {Kind: securityaudit.DecisionInvalid},
		{Kind: securityaudit.DecisionUnavailable, Legacy: &securityaudit.LegacyDecision{Blocked: true}}} {
		require.Same(t, stop, recheckImageAudit(t.Context(), stop, never, 0))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Same(t, first, recheckImageAudit(ctx, first, never, time.Hour))
}
