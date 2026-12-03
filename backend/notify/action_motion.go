package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ChannelSyncCallbackPath ActionMotion sccall:// 触发单渠道后台重同步的固定路由路径。
const ChannelSyncCallbackPath = "/api/callbacks/channel-sync"

// ChannelSyncCallbackTTL 与 Server酱 Max 云端 72 小时中转窗口保持一致。
const ChannelSyncCallbackTTL = 72 * time.Hour

const (
	actionMotionMaxQueryBytes = 2048
	actionMotionMaxTitleRunes = 30
)

var (
	ErrCallbackInvalid = errors.New("签名无效")
	ErrCallbackExpired = errors.New("操作链接已过期")
)

// SignChannelSync 用 APP_SECRET 对 (channelID, expUnix) 生成 HMAC-SHA256 签名。
func SignChannelSync(secret string, channelID uint, expUnix int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(mac, "scmax-channel-sync:v1:%d:%d", channelID, expUnix)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyChannelSync 校验单渠道同步回调参数与 HMAC 签名。
func VerifyChannelSync(secret string, channelID uint, expUnix int64, sig string, now time.Time) error {
	if secret == "" || channelID == 0 || expUnix <= 0 || sig == "" {
		return ErrCallbackInvalid
	}
	rawSig, err := hex.DecodeString(strings.TrimSpace(sig))
	if err != nil {
		return ErrCallbackInvalid
	}
	wantHex := SignChannelSync(secret, channelID, expUnix)
	wantBytes, _ := hex.DecodeString(wantHex)
	if !hmac.Equal(rawSig, wantBytes) {
		return ErrCallbackInvalid
	}
	if now.Unix() > expUnix {
		return ErrCallbackExpired
	}
	return nil
}

// IsPublicHTTPSURL 按 Server酱 Max ActionMotion 客户端安全边界校验公网 HTTPS 地址：
// 仅允许 https://，拒绝 localhost、.local 以及回环/私网/链路本地 IPv4 & IPv6 地址。
func IsPublicHTTPSURL(raw string) (*url.URL, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return nil, false
	}
	if u.User != nil {
		return nil, false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return nil, false
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return nil, false
		}
	}
	return u, true
}

// BuildChannelSyncActionButton 生成符合 Server酱 Max ActionMotion 规范的 sccall:// 重同步按钮：
//   - 仅当 baseURL 为公网 HTTPS 且 secret 非空、channelID > 0 时生成；
//   - 使用双端交集白名单图标 zap；
//   - sc.title 严格限制 <= 30 字符，查询串 <= 2 KB。
func BuildChannelSyncActionButton(baseURL, secret string, channelID uint, channelName string, now time.Time) *ActionButton {
	if secret == "" || channelID == 0 {
		return nil
	}
	u, ok := IsPublicHTTPSURL(baseURL)
	if !ok {
		return nil
	}
	exp := now.Add(ChannelSyncCallbackTTL).Unix()
	sig := SignChannelSync(secret, channelID, exp)

	confirmTitle := "确认立即重新同步该渠道？"
	if name := strings.TrimSpace(channelName); name != "" {
		candidate := fmt.Sprintf("确认立即重新同步「%s」？", name)
		if runes := []rune(candidate); len(runes) <= actionMotionMaxTitleRunes {
			confirmTitle = candidate
		} else {
			nameRunes := []rune(name)
			if len(nameRunes) > 22 {
				nameRunes = nameRunes[:22]
			}
			confirmTitle = "确认同步「" + string(nameRunes) + "…」？"
		}
	}

	q := url.Values{}
	q.Set("cid", strconv.FormatUint(uint64(channelID), 10))
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", sig)
	q.Set("sc.button", "1")
	q.Set("sc.style", "primary")
	q.Set("sc.icon", "zap")
	q.Set("sc.title", confirmTitle)

	encodedQuery := q.Encode()
	if len(encodedQuery) > actionMotionMaxQueryBytes {
		return nil
	}
	basePath := strings.TrimRight(u.EscapedPath(), "/")
	href := fmt.Sprintf("sccall://%s%s%s?%s", u.Host, basePath, ChannelSyncCallbackPath, encodedQuery)
	return &ActionButton{
		Label: "立即重新同步渠道",
		Href:  href,
	}
}

var (
	htmlScriptStyleRe = regexp.MustCompile(`(?is)<(script|style)\b[^>]*>.*?</(script|style)>`)
	htmlBrRe          = regexp.MustCompile(`(?i)<br\s*/?>`)
	htmlBlockCloseRe  = regexp.MustCompile(`(?i)</(p|div|section|article|tr|blockquote)>`)
	htmlLiOpenRe      = regexp.MustCompile(`(?i)<li\b[^>]*>\s*`)
	htmlLiCloseRe     = regexp.MustCompile(`(?i)</li>`)
	htmlHrRe          = regexp.MustCompile(`(?i)<hr\s*/?>`)
	htmlHeadingRe     = regexp.MustCompile(`(?is)<h([1-6])\b[^>]*>(.*?)</h[1-6]>`)
	htmlBoldRe        = regexp.MustCompile(`(?is)<(b|strong)\b[^>]*>(.*?)</(b|strong)>`)
	htmlItalicRe      = regexp.MustCompile(`(?is)<(i|em)\b[^>]*>(.*?)</(i|em)>`)
	htmlCodeRe        = regexp.MustCompile(`(?is)<code\b[^>]*>(.*?)</code>`)
	htmlLinkRe        = regexp.MustCompile(`(?is)<a\b[^>]*\bhref\s*=\s*["']([^"']+)["'][^>]*>(.*?)</a>`)
	htmlImgRe         = regexp.MustCompile(`(?is)<img\b[^>]*\bsrc\s*=\s*["']([^"']+)["'][^>]*>`)
	htmlAnyTagRe      = regexp.MustCompile(`(?s)</?[a-zA-Z][^>]*>`)
	mdImageRe         = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	multiBlankLinesRe = regexp.MustCompile(`\n{3,}`)
)

// SanitizeMarkdownForSCMax 把上游公告可能夹带的原始 HTML 转换为纯 GFM Markdown，
// 并按 Server酱 Max 双端规范处理非 https:// 图片（Web 与 App 均禁用原始 HTML，图片仅放行 https://）。
// 围栏代码块（``` 或 ~~~）内部原样保留。
func SanitizeMarkdownForSCMax(input string) string {
	if strings.TrimSpace(input) == "" {
		return ""
	}
	input = strings.ReplaceAll(input, "\r\n", "\n")
	lines := strings.Split(input, "\n")

	var out strings.Builder
	var chunk strings.Builder
	inFence := false
	fenceMarker := ""

	flushChunk := func() {
		if chunk.Len() == 0 {
			return
		}
		out.WriteString(sanitizeHTMLChunk(chunk.String()))
		chunk.Reset()
	}

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence && (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) {
			flushChunk()
			inFence = true
			fenceMarker = trimmed[:3]
			out.WriteString(line)
			if i < len(lines)-1 {
				out.WriteByte('\n')
			}
			continue
		}
		if inFence {
			out.WriteString(line)
			if i < len(lines)-1 {
				out.WriteByte('\n')
			}
			if strings.HasPrefix(trimmed, fenceMarker) {
				inFence = false
				fenceMarker = ""
			}
			continue
		}
		chunk.WriteString(line)
		if i < len(lines)-1 {
			chunk.WriteByte('\n')
		}
	}
	flushChunk()

	cleaned := multiBlankLinesRe.ReplaceAllString(out.String(), "\n\n")
	return strings.TrimSpace(cleaned)
}

func sanitizeHTMLChunk(s string) string {
	s = htmlScriptStyleRe.ReplaceAllString(s, "")
	s = htmlBrRe.ReplaceAllString(s, "\n")
	s = htmlHrRe.ReplaceAllString(s, "\n---\n")
	s = htmlHeadingRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := htmlHeadingRe.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		level, _ := strconv.Atoi(sub[1])
		inner := strings.TrimSpace(stripTagsAndUnescape(sub[2]))
		if inner == "" {
			return ""
		}
		return "\n" + strings.Repeat("#", level) + " " + inner + "\n"
	})
	s = htmlLinkRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := htmlLinkRe.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		href := strings.TrimSpace(html.UnescapeString(sub[1]))
		label := strings.TrimSpace(stripTagsAndUnescape(sub[2]))
		if label == "" {
			label = href
		}
		lower := strings.ToLower(href)
		if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "mailto:") {
			return fmt.Sprintf("[%s](%s)", strings.ReplaceAll(label, "]", `\]`), href)
		}
		return label
	})
	s = htmlImgRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := htmlImgRe.FindStringSubmatch(m)
		if len(sub) != 2 {
			return ""
		}
		src := strings.TrimSpace(html.UnescapeString(sub[1]))
		if strings.HasPrefix(strings.ToLower(src), "https://") {
			return fmt.Sprintf("![](%s)", src)
		}
		if strings.HasPrefix(strings.ToLower(src), "http://") {
			return fmt.Sprintf("[图片](%s)", src)
		}
		return "[图片]"
	})
	s = htmlBoldRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := htmlBoldRe.FindStringSubmatch(m)
		if len(sub) != 4 {
			return m
		}
		inner := strings.TrimSpace(stripTagsAndUnescape(sub[2]))
		if inner == "" {
			return ""
		}
		return "**" + inner + "**"
	})
	s = htmlItalicRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := htmlItalicRe.FindStringSubmatch(m)
		if len(sub) != 4 {
			return m
		}
		inner := strings.TrimSpace(stripTagsAndUnescape(sub[2]))
		if inner == "" {
			return ""
		}
		return "*" + inner + "*"
	})
	s = htmlCodeRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := htmlCodeRe.FindStringSubmatch(m)
		if len(sub) != 2 {
			return m
		}
		inner := strings.TrimSpace(stripTagsAndUnescape(sub[1]))
		if inner == "" {
			return ""
		}
		return "`" + inner + "`"
	})
	s = htmlLiOpenRe.ReplaceAllString(s, "\n- ")
	s = htmlLiCloseRe.ReplaceAllString(s, "\n")
	s = htmlBlockCloseRe.ReplaceAllString(s, "\n\n")
	s = htmlAnyTagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)

	// Markdown 图片协议白名单：SCMax 仅允许 https:// 图片，http:// 转为可点链接，其余降级文字。
	s = mdImageRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := mdImageRe.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		alt := strings.TrimSpace(sub[1])
		src := strings.TrimSpace(sub[2])
		lower := strings.ToLower(src)
		if strings.HasPrefix(lower, "https://") {
			return m
		}
		label := "图片"
		if alt != "" {
			label = "图片: " + alt
		}
		if strings.HasPrefix(lower, "http://") {
			return fmt.Sprintf("[%s](%s)", label, src)
		}
		return "[" + label + "]"
	})
	return s
}

func stripTagsAndUnescape(s string) string {
	return html.UnescapeString(htmlAnyTagRe.ReplaceAllString(s, ""))
}
