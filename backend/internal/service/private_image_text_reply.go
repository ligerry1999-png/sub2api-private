package service

import (
	"context"
	"encoding/json"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

type textOnlyImageOriginKey struct{}

// WithTextOnlyImageOrigin is installed by the internal queue for new scoped
// one-image jobs only. Neither the public request nor a retry can opt in.
func WithTextOnlyImageOrigin(ctx context.Context) context.Context {
	if _, scoped := ctx.Value(imageHealthKey{}).(imageHealthScope); !scoped {
		return ctx
	}
	return context.WithValue(ctx, textOnlyImageOriginKey{}, true)
}

var (
	// Accept only the two observed, bounded Chinese replies. Exclude links,
	// markup other than simple emphasis, hidden characters and opaque IDs.
	textReplyChars      = regexp.MustCompile(`^[\p{Han}0-9 \t\r\n　*，。！？：；、（）“”‘’《》【】…—.,!?:;()×%～\-]+$`)
	textReplyMissing    = regexp.MustCompile(`^已收到角色参考图[。，！：,.!:].{0,220}请(?:补充|提供).{0,80}(?:文字|文案)`)
	textReplyCapability = regexp.MustCompile(`^我目前无法在此对话中直接生成或编辑图片[，,]但可以帮你完善(?:这张漫画的)?(?:分镜设计|生图提示词|提示词)`)
	// Search across whitespace and punctuation so formatting cannot mask a
	// contrary signal. Do not infer an exception to moderation from this code.
	textReplySeparator = regexp.MustCompile(`[^\p{Han}0-9]+`)
	textReplyConflict  = regexp.MustCompile(
		`政策|策略|审核|审查|審核|敏感|安全|合规|风控|拒绝|拒絕|冲突|违规|违反|限制|禁止|不当|风险|版权|侵权|驳回|` +
			`色情|裸露|未成年|暴力|血腥|违法|有害|危险|过滤|拦截|屏蔽|规定|规范|不允许|不支持|抱歉|无法|不能|不可以|不适宜|不符合|不接受|` +
			`失败|错误|异常|超时|计费|扣|收费|付费|支付|费用|价格|退款|余额|用量|账单|额度|积分|消耗|结算|订单|` +
			`单号|编号|回执|受理|接单|提交|排队|处理[中完]|生成中|正在生成|已(?:经)?(?:完成|出图|生成|创建|返回|接收|保存|发送|接受)|` +
			`成功|下载|链接|地址|附件|结果|文件|成品|见图|交付|原图已|成图已|已返回|已收到款`)
	textReplyHeaderConflict = regexp.MustCompile(
		`(?i)(?:^|[-_])(?:image|result|output|url|link|location|billing|bill|billed|charge|charged|paid|payment|amount|cost|price|receipt|` +
			`usage|order|task|job|operation|transaction|accepted|submission|status|policy|safety|moderation|refusal|error|retry)(?:$|[-_])`)
	textReplyLongID = regexp.MustCompile(`[0-9]{10}`)
)

// Match the original POST response only. A stored diagnostic, a gateway error
// or a partially read body can never independently establish eligibility.
func textOnlyImageReply(resp *http.Response, raw []byte) bool {
	h := resp.Header
	if resp.StatusCode != http.StatusBadRequest || len(resp.Trailer) != 0 || len(raw) > 4096 ||
		!utf8.Valid(raw) || !json.Valid(raw) || len(h.Values("Content-Type")) != 1 || !imageNoReceiptEvidence(h, raw) {
		return false
	}
	typ, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil || typ != "application/json" || len(params) > 0 && (len(params) != 1 || !strings.EqualFold(params["charset"], "utf-8")) {
		return false
	}
	for name := range h {
		if name != "Content-Security-Policy" && name != "Referrer-Policy" && textReplyHeaderConflict.MatchString(name) {
			return false
		}
	}
	if trace := h.Get("X-Request-ID"); trace != "" && !originRequestID.MatchString(trace) {
		return false
	}
	root := gjson.ParseBytes(raw)
	e := root.Get("error")
	if !root.IsObject() || len(root.Map()) != 1 || hasDuplicateJSONObjectKeys(root) ||
		!e.IsObject() || hasDuplicateJSONObjectKeys(e) {
		return false
	}
	fields := e.Map()
	msg := fields["message"]
	if len(fields) != 3 || fields["code"].Str != "upstream_text_reply" ||
		fields["type"].Str != "invalid_request_error" || msg.Type != gjson.String ||
		utf8.RuneCountInString(msg.Str) > 512 || !textReplyChars.MatchString(msg.Str) || textReplyLongID.MatchString(msg.Str) {
		return false
	}
	plain := strings.Join(strings.Fields(strings.ReplaceAll(msg.Str, "*", "")), "")
	if !textReplyMissing.MatchString(plain) && !textReplyCapability.MatchString(plain) {
		return false
	}
	tail := strings.TrimPrefix(plain, "我目前无法在此对话中直接生成或编辑图片")
	return !textReplyConflict.MatchString(textReplySeparator.ReplaceAllString(tail, ""))
}
