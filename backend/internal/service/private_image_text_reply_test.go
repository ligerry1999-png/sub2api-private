//go:build unit

package service

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const referenceText = `已收到角色参考图。请补充：**上半格文字：**？ **下半格文字：**？ 收到后即可按要求生成 1080×1440，3:4。`
const capabilityText = `我目前无法在此对话中直接生成或编辑图片，但可以帮你完善这张漫画的分镜设计和生图提示词。`

func textReplyEnvelope(message string) string {
	return `{"error":{"code":"upstream_text_reply","type":"invalid_request_error","message":"` + message + `"}}`
}

func TestPrivateImageTextOnlyOriginalEvidence(t *testing.T) {
	original := textReplyEnvelope(referenceText)
	reply := func() *http.Response {
		return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json; charset=utf-8"}}}
	}
	for _, msg := range []string{referenceText, capabilityText, `已收到角色参考图！\n请提供下一页文案。`} {
		require.True(t, textOnlyImageReply(reply(), []byte(textReplyEnvelope(msg))), msg)
	}
	for _, suffix := range []string{"违反内容政策", "审 **核** 未通过", "需要审查", "存在冲突", "不安全", "敏感", "拒绝", "有害", "操作失败",
		"content_policy_violation", "已受理", "已经生成", "已扣费", "账单", "有任务编号", "已提交", "接受并排队", "积分", "图见附件",
		"https://example.test/image", "data:image/png;base64,xx", "123456789000", "imgtask_12345", "图在这里[1]", "图\u200b像", "超时"} {
		t.Run("conflict/"+suffix, func(t *testing.T) {
			for _, msg := range []string{referenceText, capabilityText} {
				require.False(t, textOnlyImageReply(reply(), []byte(textReplyEnvelope(msg+suffix))))
			}
		})
	}
	for name, body := range map[string]string{
		"wrong code":               strings.Replace(original, "upstream_text_reply", "upstream_error", 1),
		"wrong type":               strings.Replace(original, "invalid_request_error", "content_policy_violation", 1),
		"misleading text":          textReplyEnvelope("文字回复，已收到角色参考图。请补充文字。"),
		"empty":                    textReplyEnvelope(""),
		"no affirmative structure": textReplyEnvelope("我目前无法在此对话中直接生成或编辑图片。"),
		"missing request":          textReplyEnvelope("已收到角色参考图。"),
		"too long":                 textReplyEnvelope(capabilityText + strings.Repeat("图", 512)),
		"malformed":                original[:len(original)-1],
		"trailing":                 original + "{}",
		"array":                    "[" + original + "]",
		"bad utf":                  textReplyEnvelope(capabilityText + "\xff"),
		"duplicate root":           strings.Replace(original, `"error":`, `"error":{},"error":`, 1),
		"duplicate code":           strings.Replace(original, `"code":`, `"code":"policy","code":`, 1),
		"duplicate escaped":        strings.Replace(original, `"code":`, `"c\u006fde":"policy","code":`, 1),
		"duplicate message":        strings.Replace(original, `"message":`, `"message":"违规","message":`, 1),
		"wrong kind":               strings.Replace(original, `"`+referenceText+`"`, `["`+referenceText+`"]`, 1),
		"result":                   strings.Replace(original, `"error":`, `"result":{},"error":`, 1),
		"job":                      strings.Replace(original, `"type":`, `"job_id":"a","type":`, 1),
		"billing":                  strings.Replace(original, `"type":`, `"billing":{"charged":true},"type":`, 1),
		"nullable extra":           strings.Replace(original, `"type":`, `"param":null,"type":`, 1),
	} {
		t.Run(name, func(t *testing.T) { require.False(t, textOnlyImageReply(reply(), []byte(body))) })
	}
	for _, status := range []int{200, 202, 401, 403, 409, 429, 502, 524} {
		r := reply()
		r.StatusCode = status
		require.False(t, textOnlyImageReply(r, []byte(original)))
	}
	for _, name := range []string{"X-Task-ID", "Location", "X-Billing-ID", "X-Amount-Paid", "X-Request-ID", "X-Client-Request-ID",
		"X-OneAPI-Request-ID", "X-Order-ID", "X-Request-Cost", "X-Paid", "X-Image-URL", "Content-Location", "Link", "X-Policy", "X-Error", "Retry-After", "Content-Type"} {
		t.Run("header/"+name, func(t *testing.T) {
			r := reply()
			r.Header.Add(name, "00000000-2222-3333-4444-555555555555")
			require.False(t, textOnlyImageReply(r, []byte(original)))
		})
	}
	r := reply()
	r.Trailer = http.Header{"X-Order-Id": {"1"}}
	require.False(t, textOnlyImageReply(r, []byte(original)))
}

func TestPrivateImageTextOnlyJournal(t *testing.T) {
	for _, name := range []string{"scoped", "legacy", "unscoped", "policy", "journal error"} {
		t.Run(name, func(t *testing.T) {
			var saved *ImageOriginReceipt
			ctx, err := WithImageOriginJournal(originContext(t), nil, func(v *ImageOriginReceipt) error {
				if name == "journal error" && v != nil && v.TextOnly {
					return errors.New("storage unavailable")
				}
				saved = v
				return nil
			})
			require.NoError(t, err)
			if name != "unscoped" {
				ctx = WithImageHealthScope(ctx, "task", "page")
			}
			if name != "legacy" {
				ctx = WithTextOnlyImageOrigin(ctx)
			}
			msg := capabilityText
			if name == "policy" {
				msg += "违反内容政策"
			}
			up := &originScenario{t: t, postStatus: 400, responses: []string{textReplyEnvelope(msg)}}
			_, err, unknown := testOrigin(t, up, func(a *Account) { a.Extra = nil }, ctx, "/v1/images/generations")
			require.Error(t, err)
			require.Len(t, up.paths, 1)
			require.NotNil(t, saved)
			require.Equal(t, name == "scoped", saved.TextOnly)
			require.False(t, saved.CanResume())
			_, errResume := WithImageOriginJournal(originContext(t), saved, nil)
			require.Error(t, errResume)
			if name == "policy" {
				var refusal *OpenAIImagesUpstreamError
				require.ErrorAs(t, err, &refusal)
				require.Equal(t, "content_policy_violation", refusal.Code)
			}
			if name == "journal error" {
				require.Equal(t, "true", unknown)
			}
		})
	}
}
