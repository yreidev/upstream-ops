package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-resty/resty/v2"
	"github.com/yreidev/upstream-ops/backend/redact"
	"github.com/yreidev/upstream-ops/backend/storage"
)

func init() {
	Register(storage.NotifyServerChanMax, func(raw string) (Notifier, error) {
		return newServerChanMax(raw)
	})
}

var (
	// 官方文档规范：scx-<纯数字uid>-<24位base62>，scx- 前缀严格区分大小写；放宽密钥段至 16~64 位兼容后续演进。
	serverChanSendKeyRe    = regexp.MustCompile(`^scx-(\d+)-([A-Za-z0-9]{16,64})$`)
	serverChanSpaceRe      = regexp.MustCompile(`[\p{Cc}\s]+`)
	serverChanStripMdRe    = regexp.MustCompile("[*_`~#>]+")
	serverChanMdLinkTextRe = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
)

const (
	serverChanMaxTitleRunes     = 100
	serverChanMaxShortRunes     = 200
	serverChanMaxTagRunes       = 32
	serverChanMaxTagsCount      = 10
	serverChanMaxDespBytes      = 32768
	serverChanTruncatedNote     = "\n…（内容过长，已截断）"
	serverChanDefaultRetryAfter = 10 * time.Second
)

type serverChanMaxConfig struct {
	SendKey  string   `json:"sendkey"`
	Endpoint string   `json:"endpoint,omitempty"`
	Tags     []string `json:"tags,omitempty"`
}

type serverChanMax struct {
	sendKey string
	base    string
	tags    []string
	http    *resty.Client
}

func newServerChanMax(raw string) (*serverChanMax, error) {
	var cfg serverChanMaxConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("decode serverchan_max config: %w", err)
	}
	sendKey := strings.TrimSpace(cfg.SendKey)
	if sendKey == "" {
		return nil, errors.New("serverchan_max sendkey is required")
	}
	matches := serverChanSendKeyRe.FindStringSubmatch(sendKey)
	if len(matches) != 3 {
		return nil, errors.New("serverchan_max sendkey must match scx-< numeric uid >-< base62 key >")
	}
	uid := strings.TrimLeft(matches[1], "0")
	if uid == "" {
		return nil, errors.New("serverchan_max sendkey uid must be a positive integer")
	}
	tags, err := NormalizeCustomTags(cfg.Tags)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if base == "" {
		base = "https://" + matches[1] + ".max.ft07.com"
	}
	return &serverChanMax{
		sendKey: sendKey,
		base:    base,
		tags:    tags,
		http:    resty.New().SetTimeout(sendTimeout),
	}, nil
}

func (s *serverChanMax) Type() storage.NotificationChannelType {
	return storage.NotifyServerChanMax
}

// NormalizeCustomTags 规整并校验用户配置的自定义标签（单签 <= 32 字，最多 10 个）。
func NormalizeCustomTags(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, item := range in {
		tag := normalizeSingleTag(item)
		if tag == "" {
			continue
		}
		if _, exists := seen[tag]; exists {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	if len(out) > serverChanMaxTagsCount {
		return nil, fmt.Errorf("最多配置 %d 个标签", serverChanMaxTagsCount)
	}
	return out, nil
}

func normalizeSingleTag(s string) string {
	s = strings.TrimSpace(serverChanSpaceRe.ReplaceAllString(s, " "))
	if s == "" {
		return ""
	}
	if runes := []rune(s); len(runes) > serverChanMaxTagRunes {
		s = string(runes[:serverChanMaxTagRunes])
	}
	return s
}

// ExtractServerChanMaxTags 从已解密的渠道配置 JSON 中取出非敏感的自定义 tags 供前端回显。
func ExtractServerChanMaxTags(rawConfig string) []string {
	var cfg serverChanMaxConfig
	if err := json.Unmarshal([]byte(rawConfig), &cfg); err != nil {
		return nil
	}
	tags, err := NormalizeCustomTags(cfg.Tags)
	if err != nil {
		return nil
	}
	return tags
}

// MergeServerChanMaxTags 把规整后的自定义 tags 合并写回渠道配置 JSON（保留原 sendkey / endpoint）。
func MergeServerChanMaxTags(rawConfig string, tags []string) (string, error) {
	normalized, err := NormalizeCustomTags(tags)
	if err != nil {
		return "", err
	}
	var cfg serverChanMaxConfig
	if err := json.Unmarshal([]byte(rawConfig), &cfg); err != nil {
		return "", fmt.Errorf("decode notification config: %w", err)
	}
	cfg.Tags = normalized
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

type serverChanMaxPayload struct {
	Title string   `json:"title"`
	Short string   `json:"short,omitempty"`
	Desp  string   `json:"desp,omitempty"`
	Tags  []string `json:"tags,omitempty"`
}

type serverChanMaxResponse struct {
	PushID     json.RawMessage `json:"pushid"`
	MessageID  json.RawMessage `json:"message_id"`
	Code       string          `json:"code"`
	Error      string          `json:"error"`
	Scope      string          `json:"scope"`
	Message    string          `json:"message"`
	RetryAfter json.RawMessage `json:"retry_after"`
	Data       *struct {
		PushID    json.RawMessage `json:"pushid"`
		MessageID json.RawMessage `json:"message_id"`
	} `json:"data,omitempty"`
}

func (s *serverChanMax) Send(ctx context.Context, msg Message) error {
	payload := serverChanMaxPayload{
		Title: normalizeServerChanTitle(msg.Subject),
		Short: normalizeServerChanShort(msg),
		Desp:  buildServerChanDesp(msg),
		Tags:  buildServerChanTags(msg, s.tags),
	}
	resp, err := s.http.R().
		SetContext(ctx).
		SetHeader("Authorization", "Bearer "+s.sendKey).
		SetHeader("Content-Type", "application/json").
		SetBody(payload).
		Post(s.base + "/v1/send")
	if err != nil {
		return requestError("serverchan_max", err)
	}

	status := resp.StatusCode()
	rawBody := bytes.TrimSpace(resp.Body())
	reqID := strings.TrimSpace(resp.Header().Get("X-Request-ID"))
	var r serverChanMaxResponse
	jsonOK := len(rawBody) > 0 && json.Unmarshal(rawBody, &r) == nil

	if status >= http.StatusOK && status < http.StatusMultipleChoices {
		if jsonOK && extractServerChanPushID(r) != "" {
			return nil
		}
		errMsg := formatServerChanError(status, "missing pushid", rawBody, r, reqID, "")
		if isPermanentServerChanCode(r.Code) {
			return &SendError{Err: errMsg, Permanent: true}
		}
		return errMsg
	}

	retryHeader := strings.TrimSpace(resp.Header().Get("Retry-After"))
	errMsg := formatServerChanError(status, resp.Status(), rawBody, r, reqID, retryHeader)
	switch {
	case status == http.StatusTooManyRequests:
		if !strings.EqualFold(strings.TrimSpace(r.Code), "rate_limited") &&
			(len(rawBody) == 0 || strings.EqualFold(strings.TrimSpace(r.Error), "too_many_requests")) {
			return &SendError{Err: errMsg, Permanent: true}
		}
		return &SendError{
			Err:        errMsg,
			RetryAfter: parseServerChanRetryAfter(r.RetryAfter, retryHeader),
		}
	case status >= http.StatusInternalServerError:
		return errMsg
	case status == http.StatusBadRequest,
		status == http.StatusUnauthorized,
		status == http.StatusForbidden,
		status == http.StatusNotFound,
		status == http.StatusRequestEntityTooLarge,
		isPermanentServerChanCode(r.Code):
		return &SendError{Err: errMsg, Permanent: true}
	default:
		return errMsg
	}
}

func normalizeServerChanTitle(subject string) string {
	title := strings.TrimSpace(serverChanSpaceRe.ReplaceAllString(subject, " "))
	if title == "" {
		return "通知"
	}
	return truncateStringRunes(title, serverChanMaxTitleRunes)
}

func normalizeServerChanShort(msg Message) string {
	raw := strings.TrimSpace(serverChanSpaceRe.ReplaceAllString(msg.Short, " "))
	if raw == "" {
		body := msg.Body
		if msg.Event == storage.EventAnnouncement {
			body = SanitizeMarkdownForSCMax(body)
		}
		for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
			cleaned := serverChanMdLinkTextRe.ReplaceAllString(line, "$1")
			cleaned = serverChanStripMdRe.ReplaceAllString(cleaned, " ")
			cleaned = strings.TrimSpace(serverChanSpaceRe.ReplaceAllString(cleaned, " "))
			if cleaned != "" {
				raw = cleaned
				break
			}
		}
	}
	if raw == "" {
		return ""
	}
	return truncateStringRunes(raw, serverChanMaxShortRunes)
}

func buildServerChanTags(msg Message, channelTags []string) []string {
	candidates := make([]string, 0, 2+len(msg.Tags)+len(channelTags))
	if evTag := eventTagLabel(msg.Event); evTag != "" {
		candidates = append(candidates, evTag)
	}
	if strings.TrimSpace(msg.ChannelName) != "" {
		candidates = append(candidates, msg.ChannelName)
	}
	candidates = append(candidates, msg.Tags...)
	candidates = append(candidates, channelTags...)

	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, item := range candidates {
		tag := normalizeSingleTag(item)
		if tag == "" {
			continue
		}
		if _, exists := seen[tag]; exists {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
		if len(out) >= serverChanMaxTagsCount {
			break
		}
	}
	return out
}

func eventTagLabel(ev storage.NotificationEvent) string {
	switch ev {
	case storage.EventBalanceLow:
		return "余额不足"
	case storage.EventRateChanged:
		return "倍率变化"
	case storage.EventRateStructureChanged, storage.EventRateAdded, storage.EventRateRemoved:
		return "分组变动"
	case storage.EventAnnouncement:
		return "上游公告"
	case storage.EventLoginFailed:
		return "登录失败"
	case storage.EventCaptchaFailed:
		return "验证码失败"
	case storage.EventMonitorFailed:
		return "采集失败"
	case storage.EventRecovered:
		return "故障恢复"
	default:
		return ""
	}
}

func buildServerChanDesp(msg Message) string {
	body := msg.Body
	if msg.Event == storage.EventAnnouncement {
		body = SanitizeMarkdownForSCMax(body)
	}
	body = strings.TrimSpace(body)

	footer := buildServerChanFooter(msg)
	if body == "" && footer == "" {
		return ""
	}
	if footer == "" {
		return truncateUTF8Bytes(body, serverChanMaxDespBytes)
	}
	if body == "" {
		return truncateUTF8Bytes(strings.TrimSpace(footer), serverChanMaxDespBytes)
	}
	if len(body)+len(footer) <= serverChanMaxDespBytes {
		return body + footer
	}
	// 优先保留尾部快捷链接与 ActionMotion 按钮，避免 32KB 截断把按钮链接截成半截。
	if len(footer) >= serverChanMaxDespBytes/2 {
		return truncateUTF8Bytes(body+footer, serverChanMaxDespBytes)
	}
	trimmedBody := truncateUTF8Bytes(body, serverChanMaxDespBytes-len(footer))
	return trimmedBody + footer
}

func buildServerChanFooter(msg Message) string {
	var b strings.Builder
	if len(msg.Links) > 0 {
		parts := make([]string, 0, len(msg.Links))
		for _, link := range msg.Links {
			label := strings.TrimSpace(strings.ReplaceAll(link.Label, "]", `\]`))
			if label == "" || strings.TrimSpace(link.URL) == "" {
				continue
			}
			if _, ok := IsPublicHTTPSURL(link.URL); !ok {
				continue
			}
			parts = append(parts, fmt.Sprintf("[%s](%s)", label, strings.TrimSpace(link.URL)))
		}
		if len(parts) > 0 {
			b.WriteString("\n\n")
			b.WriteString(strings.Join(parts, " · "))
		}
	}
	if msg.ActionButton != nil && strings.TrimSpace(msg.ActionButton.Label) != "" && strings.TrimSpace(msg.ActionButton.Href) != "" {
		// ActionMotion 硬规则：带 sc.button=1 的链接必须独占一个 Markdown 段落（前后空行）。
		label := strings.NewReplacer("[", "", "]", "", "\r", " ", "\n", " ").Replace(strings.TrimSpace(msg.ActionButton.Label))
		b.WriteString("\n\n[")
		b.WriteString(label)
		b.WriteString("](")
		b.WriteString(strings.TrimSpace(msg.ActionButton.Href))
		b.WriteString(")")
	}
	return b.String()
}

func truncateStringRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 1 {
		return string(runes[:max])
	}
	return string(runes[:max-1]) + "…"
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(serverChanTruncatedNote) {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	limit := maxBytes - len(serverChanTruncatedNote)
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + serverChanTruncatedNote
}

func extractServerChanPushID(r serverChanMaxResponse) string {
	if id := jsonScalarString(r.PushID); id != "" {
		return id
	}
	if id := jsonScalarString(r.MessageID); id != "" {
		return id
	}
	if r.Data != nil {
		if id := jsonScalarString(r.Data.PushID); id != "" {
			return id
		}
		if id := jsonScalarString(r.Data.MessageID); id != "" {
			return id
		}
	}
	return ""
}

func jsonScalarString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&num); err == nil {
		return strings.TrimSpace(num.String())
	}
	return ""
}

func parseServerChanRetryAfter(rawJSON json.RawMessage, headerVal string) time.Duration {
	if d := parsePositiveSeconds(jsonScalarString(rawJSON)); d > 0 {
		return d
	}
	if d := parsePositiveSeconds(headerVal); d > 0 {
		return d
	}
	return serverChanDefaultRetryAfter
}

func parsePositiveSeconds(s string) time.Duration {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		return time.Duration(math.Ceil(f)) * time.Second
	}
	return 0
}

func isPermanentServerChanCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "invalid_key",
		"key_disabled",
		"banned",
		"ip_blocked",
		"host_mismatch",
		"invalid_title",
		"invalid_body",
		"too_large":
		return true
	default:
		return false
	}
}

func formatServerChanError(status int, fallback string, rawBody []byte, r serverChanMaxResponse, reqID string, retryHeader string) error {
	var detail string
	if status == http.StatusTooManyRequests && len(rawBody) == 0 {
		detail = "firewall_silent"
	} else {
		code := strings.TrimSpace(r.Code)
		errField := strings.TrimSpace(r.Error)
		scope := strings.TrimSpace(r.Scope)
		msg := strings.TrimSpace(r.Message)

		if errField == "too_many_requests" && scope != "" {
			errField = errField + "(" + scope + ")"
		}
		switch {
		case code != "" && msg != "":
			detail = code + ": " + msg
		case errField != "" && msg != "":
			detail = errField + ": " + msg
		case msg != "":
			detail = msg
		case code != "":
			detail = code
		case errField != "":
			detail = errField
		default:
			detail = strings.TrimSpace(fallback)
			if detail == "" {
				detail = fmt.Sprintf("HTTP %d", status)
			}
		}
	}

	var extras []string
	if status == http.StatusTooManyRequests {
		if d := parseServerChanRetryAfter(r.RetryAfter, retryHeader); d > 0 && (len(r.RetryAfter) > 0 || retryHeader != "") {
			extras = append(extras, fmt.Sprintf("retry_after=%ds", int(d/time.Second)))
		}
	}
	if reqID != "" {
		extras = append(extras, "request_id="+reqID)
	}
	if len(extras) > 0 {
		detail += " (" + strings.Join(extras, ", ") + ")"
	}
	return fmt.Errorf("serverchan_max %d: %s", status, redact.Secrets(detail))
}
