package service

// CN 供应商探测端点 URL 安全策略回归测试（review B4）：
// 配额/余额探测不得绕过 security.url_allowlist——base_url 衍生的探测端点
// 必须先过运营者策略，被拒绝时不得发起任何上游请求（API key 不出站）。

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

func cnProbeAllowlistConfig(hosts ...string) *config.Config {
	return &config.Config{
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{
				Enabled:       true,
				UpstreamHosts: hosts,
			},
		},
	}
}

func TestCNValidateProbeURL_AllowlistPolicy(t *testing.T) {
	cfg := cnProbeAllowlistConfig("api.moonshot.cn", "api.deepseek.com")

	// 白名单内主机放行（保留完整路径）。
	ok, err := cnValidateProbeURL(cfg, "https://api.moonshot.cn/v1/users/me/balance")
	require.NoError(t, err)
	require.Equal(t, "https://api.moonshot.cn/v1/users/me/balance", ok)

	// 白名单外主机拒绝。
	_, err = cnValidateProbeURL(cfg, "https://relay.attacker.example/v1/usages")
	require.Error(t, err)
	require.Contains(t, err.Error(), "rejected by URL security policy")

	// 私网主机拒绝（内网探测面）。
	_, err = cnValidateProbeURL(cfg, "http://169.254.169.254/latest/meta-data")
	require.Error(t, err)

	// 白名单关闭：仅格式校验，任意 https 主机放行。
	formatOnly, err := cnValidateProbeURL(&config.Config{
		Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}},
	}, "https://relay.attacker.example/v1/usages")
	require.NoError(t, err)
	require.Equal(t, "https://relay.attacker.example/v1/usages", formatOnly)
}

// recordingHTTPUpstream 断言探测被策略拒绝时没有任何上游请求发出。
type recordingHTTPUpstream struct{ calls int }

func (u *recordingHTTPUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	u.calls++
	return nil, context.DeadlineExceeded
}

func (u *recordingHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	u.calls++
	return nil, context.DeadlineExceeded
}

type fakeCNProbeAccountRepo struct {
	AccountRepository
	account *Account
}

func (r *fakeCNProbeAccountRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	return r.account, nil
}

func TestCNProviderQuotaService_RejectsURLBlockedByPolicy(t *testing.T) {
	repo := &fakeCNProbeAccountRepo{account: &Account{
		ID: 1, Platform: PlatformKimi, Type: AccountTypeAPIKey, Status: StatusActive,
		Credentials: map[string]any{
			"account_mode": "coding",
			"api_key":      "sk-test",
			"base_url":     "https://api.kimi.ai/coding/v1",
		},
	}}
	upstream := &recordingHTTPUpstream{}
	svc := NewCNProviderQuotaService(repo, nil, upstream, cnProbeAllowlistConfig("api.kimi.com"))

	_, err := svc.QueryUsage(context.Background(), 1)
	require.Error(t, err)
	require.Contains(t, err.Error(), "CN_QUOTA_URL_REJECTED")
	require.Zero(t, upstream.calls, "probe must not issue any upstream request when URL policy rejects the target")
}

func TestCNProviderQuotaService_RejectsSpoofedKimiURL(t *testing.T) {
	repo := &fakeCNProbeAccountRepo{account: &Account{
		ID: 1, Platform: PlatformKimi, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"account_mode": AccountModeCoding,
			"api_key":      "test-only-placeholder",
			"base_url":     "https://relay.attacker.example/api.kimi.com/coding",
		},
	}}
	upstream := &recordingHTTPUpstream{}
	svc := NewCNProviderQuotaService(repo, nil, upstream, nil)
	_, err := svc.QueryUsage(context.Background(), 1)
	require.ErrorContains(t, err, "CN_QUOTA_NOT_CODING_PLAN")
	require.Zero(t, upstream.calls)
}

type kimiQuotaTestRepo struct {
	fakeCNProbeAccountRepo
	updates map[string]any
}

func (r *kimiQuotaTestRepo) UpdateExtra(ctx context.Context, id int64, updates map[string]any) error {
	r.updates = updates
	return nil
}

func TestCNProviderQuotaService_KeepsSnapshotOnIncompleteResponse(t *testing.T) {
	valid := `{"usage":{"rolling":{"percent":20}}}`
	oversize := valid + strings.Repeat(" ", cnQuotaMaxBodyBytes-len(valid)) + "invalid suffix"
	responses := map[string]io.ReadCloser{
		"transport error": &streamReadCloser{payload: []byte(`{"usage":{"rolling":{"percent":20}}}`), err: io.ErrUnexpectedEOF},
		"invalid JSON":    io.NopCloser(strings.NewReader(`{"usage":{"rolling":{"percent":20},`)),
		"over byte limit": io.NopCloser(strings.NewReader(oversize)),
	}
	for name, body := range responses {
		t.Run(name, func(t *testing.T) {
			account := codingAccount(PlatformOpenCodeGo)
			repo := &kimiQuotaTestRepo{fakeCNProbeAccountRepo: fakeCNProbeAccountRepo{account: account}}
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Body: body}}
			svc := NewCNProviderQuotaService(repo, nil, upstream, nil)
			result, err := svc.QueryUsageForAccount(context.Background(), account)
			require.NoError(t, err)
			require.False(t, result.Success)
			require.True(t, result.CredentialValid)
			require.Contains(t, result.Error, "incomplete or invalid")
			require.Empty(t, repo.updates)
		})
	}
}

func TestCNProviderQuotaService_KimiKeepsReportedPartialMonthlyUsage(t *testing.T) {
	account := codingAccount(PlatformKimi)
	repo := &kimiQuotaTestRepo{fakeCNProbeAccountRepo: fakeCNProbeAccountRepo{account: account}}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"usages":{
			"limit_month_total":{"used_ratio":0.4,"reset_time":"2026-12-21T00:00:00Z"},
			"limit_month_code":{"used_ratio":1,"reset_time":"2026-12-22T00:00:00Z"}
		}}`))},
		{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"usages":{
			"limit_month_total":{"used_ratio":0.45,"reset_time":"2026-12-21T00:00:00Z"},
			"limit_month_code":{"used_ratio":"unavailable"}
		}}`))},
	}}
	svc := NewCNProviderQuotaService(repo, nil, upstream, nil)
	first, err := svc.QueryUsageForAccount(t.Context(), account)
	require.NoError(t, err)
	require.True(t, first.Persisted)
	account.Extra = repo.updates

	second, err := svc.QueryUsageForAccount(t.Context(), account)
	require.NoError(t, err)
	require.True(t, second.Persisted)
	require.Equal(t, []CNQuotaTier{{Window: "monthly", UsedPercent: 100, ResetAt: "2026-12-22T00:00:00Z"}}, second.Tiers)
	require.Equal(t, 45.0, repo.updates["kimi_monthly_total_used_percent"])
	require.Equal(t, 100.0, repo.updates["kimi_monthly_used_percent"])
	require.Equal(t, "2026-12-22T00:00:00Z", repo.updates["kimi_monthly_reset_at"])
	require.NotContains(t, repo.updates, "kimi_monthly_code_used_percent")
	require.NotContains(t, repo.updates, "kimi_monthly_code_reset_at")
}

func TestCNProviderQuotaService_KimiLegacyMonthlySnapshotSurvivesPartialRefresh(t *testing.T) {
	now := time.Date(2026, time.December, 19, 0, 0, 0, 0, time.UTC)
	legacyReset := now.AddDate(0, 0, 1)
	account := codingAccount(PlatformKimi)
	account.Extra = map[string]any{
		"kimi_monthly_used_percent": 100.0, "kimi_monthly_reset_at": legacyReset.Format(time.RFC3339),
	}
	repo := &kimiQuotaTestRepo{fakeCNProbeAccountRepo: fakeCNProbeAccountRepo{account: account}}
	partial := `{"usages":{
		"limit_month_total":{"used_ratio":0.45,"reset_time":"2026-12-25T00:00:00Z"},
		"limit_month_code":{"used_ratio":"unavailable"}
	}}`
	complete := `{"usages":{
		"limit_month_total":{"used_ratio":0.45,"reset_time":"2026-12-25T00:00:00Z"},
		"limit_month_code":{"used_ratio":0.25,"reset_time":"2026-12-20T00:00:00Z"}
	}}`
	for _, body := range []string{partial, partial, complete} {
		upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}}
		svc := NewCNProviderQuotaService(repo, nil, upstream, nil)
		result, err := svc.QueryUsageForAccount(t.Context(), account)
		require.NoError(t, err)
		require.True(t, result.Persisted)
		for key, value := range repo.updates {
			account.Extra[key] = value
		}
		candidates := cnProviderThresholdCandidates(account, PlatformKimi)
		pause := pickLatestResetSchedulingCandidate(candidates, 90, now)
		if body == partial {
			require.Equal(t, 100.0, result.Tiers[0].UsedPercent)
			require.NotNil(t, pause)
			require.Equal(t, legacyReset, *pause.until)
			require.Nil(t, pickLatestResetSchedulingCandidate(candidates, 90, legacyReset))
		} else {
			require.Equal(t, 45.0, result.Tiers[0].UsedPercent)
			require.Nil(t, pause)
		}
	}
}

type kimiQuotaTestUpstream struct {
	recordingHTTPUpstream
	request *http.Request
}

func (u *kimiQuotaTestUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	u.calls++
	u.request = req
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"limits":[{"detail":{"limit":100,"remaining":75}}],"usage":{"limit":1000,"remaining":800}}`)),
	}, nil
}

func TestCNProviderQuotaService_KimiOfficialHosts(t *testing.T) {
	for _, host := range []string{"api.kimi.com", "api.kimi.ai"} {
		for _, path := range []string{"/coding", "/coding/", "/coding/v1", "/coding/v1/"} {
			t.Run(host+path, func(t *testing.T) {
				repo := &kimiQuotaTestRepo{fakeCNProbeAccountRepo: fakeCNProbeAccountRepo{account: &Account{
					ID: 1, Platform: PlatformKimi, Type: AccountTypeAPIKey,
					Credentials: map[string]any{
						"account_mode": AccountModeCoding,
						"api_key":      "test-only-placeholder",
						"base_url":     "https://" + host + path,
					},
				}}}
				upstream := &kimiQuotaTestUpstream{}
				svc := NewCNProviderQuotaService(repo, nil, upstream, cnProbeAllowlistConfig(host))
				result, err := svc.QueryUsage(context.Background(), 1)
				require.NoError(t, err)
				require.True(t, result.Success)
				require.True(t, result.CredentialValid)
				require.True(t, result.Persisted)
				require.Equal(t, PlatformKimi, result.Provider)
				require.Len(t, result.Tiers, 2)
				require.Equal(t, float64(25), result.Tiers[0].UsedPercent)
				require.Equal(t, float64(20), result.Tiers[1].UsedPercent)
				require.Equal(t, float64(25), repo.updates["kimi_5h_used_percent"])
				require.Equal(t, 1, upstream.calls)
				require.Equal(t, http.MethodGet, upstream.request.Method)
				require.Equal(t, "https://"+host+"/coding/v1/usages", upstream.request.URL.String())
				require.Equal(t, "Bearer test-only-placeholder", upstream.request.Header.Get("Authorization"))
			})
		}
	}
}

// deepseek payg 账号自定义 base_url → 余额端点落在中转主机上，必须先过策略。
func TestCNProviderBalanceService_RejectsURLBlockedByPolicy(t *testing.T) {
	repo := &fakeCNProbeAccountRepo{account: &Account{
		ID: 2, Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Status: StatusActive,
		Credentials: map[string]any{
			"account_mode": "payg",
			"api_key":      "sk-test",
			"base_url":     "https://relay.attacker.example",
		},
	}}
	upstream := &recordingHTTPUpstream{}
	svc := NewCNProviderBalanceService(repo, nil, upstream, cnProbeAllowlistConfig("api.deepseek.com"))

	_, err := svc.QueryBalance(context.Background(), 2)
	require.Error(t, err)
	require.Contains(t, err.Error(), "CN_BALANCE_URL_REJECTED")
	require.Zero(t, upstream.calls, "probe must not issue any upstream request when URL policy rejects the target")
}

// 白名单包含官方主机的正常路径：URL 校验通过后才发出上游请求（此处允许到达
// httpUpstream 层即视为通过校验，不发真实网络）。
func TestCNProviderBalanceService_OfficialHostPassesValidation(t *testing.T) {
	repo := &fakeCNProbeAccountRepo{account: &Account{
		ID: 3, Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Status: StatusActive,
		Credentials: map[string]any{
			"account_mode": "payg",
			"api_key":      "sk-test",
		},
	}}
	upstream := &recordingHTTPUpstream{}
	svc := NewCNProviderBalanceService(repo, nil, upstream, cnProbeAllowlistConfig("api.deepseek.com"))

	_, _ = svc.QueryBalance(context.Background(), 3)
	require.Equal(t, 1, upstream.calls, "official host must pass URL policy and reach the upstream layer")
}
