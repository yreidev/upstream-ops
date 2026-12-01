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
	serverChanSendKeyRe    = regexp.MustCompile(`^scx-([A-Za-z0-9]+)-(\S+)$`)
	serverChanTitleSpaceRe = regexp.MustCompile(`[\p{Cc}\s]+`)
)

const (
	serverChanMaxTitleRunes     = 100
	serverChanMaxDespBytes      = 32768
	serverChanTruncatedNote     = "\n…（内容过长，已截断）"
	serverChanDefaultRetryAfter = 10 * time.Second
)

type serverChanMaxConfig struct {
	SendKey  string `json:"sendkey"`
	Endpoint string `json:"endpoint,omitempty"`
}

type serverChanMax struct {
	sendKey string
	base    string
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
		return nil, errors.New("serverchan_max sendkey must match scx-<uid>-<key>")
	}
	uid := matches[1]
	base := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if base == "" {
		base = "https://" + uid + ".max.ft07.com"
	}
	return &serverChanMax{
		sendKey: sendKey,
		base:    base,
		http:    resty.New().SetTimeout(sendTimeout),
	}, nil
}

func (s *serverChanMax) Type() storage.NotificationChannelType {
	return storage.NotifyServerChanMax
}

type serverChanMaxPayload struct {
	Title string `json:"title"`
	Desp  string `json:"desp,omitempty"`
}

type serverChanMaxResponse struct {
	PushID     json.RawMessage `json:"pushid"`
	MessageID  json.RawMessage `json:"message_id"`
	Code       string          `json:"code"`
	Error      string          `json:"error"`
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
		Desp:  normalizeServerChanDesp(msg.Body),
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
	var r serverChanMaxResponse
	jsonOK := len(rawBody) > 0 && json.Unmarshal(rawBody, &r) == nil

	if status >= http.StatusOK && status < http.StatusMultipleChoices {
		if jsonOK && extractServerChanPushID(r) != "" {
			return nil
		}
		errMsg := formatServerChanError(status, "missing pushid", rawBody, r)
		if isPermanentServerChanCode(r.Code) {
			return &SendError{Err: errMsg, Permanent: true}
		}
		return errMsg
	}

	errMsg := formatServerChanError(status, resp.Status(), rawBody, r)
	switch {
	case status == http.StatusTooManyRequests:
		if !strings.EqualFold(strings.TrimSpace(r.Code), "rate_limited") &&
			(len(rawBody) == 0 || strings.EqualFold(strings.TrimSpace(r.Error), "too_many_requests")) {
			return &SendError{Err: errMsg, Permanent: true}
		}
		return &SendError{
			Err:        errMsg,
			RetryAfter: parseServerChanRetryAfter(r.RetryAfter, resp.Header().Get("Retry-After")),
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
	title := strings.TrimSpace(serverChanTitleSpaceRe.ReplaceAllString(subject, " "))
	if title == "" {
		return "通知"
	}
	runes := []rune(title)
	if len(runes) > serverChanMaxTitleRunes {
		return string(runes[:serverChanMaxTitleRunes-1]) + "…"
	}
	return title
}

func normalizeServerChanDesp(body string) string {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	if len(body) <= serverChanMaxDespBytes {
		return body
	}
	limit := serverChanMaxDespBytes - len(serverChanTruncatedNote)
	cut := limit
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return body[:cut] + serverChanTruncatedNote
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

func formatServerChanError(status int, fallback string, rawBody []byte, r serverChanMaxResponse) error {
	if status == http.StatusTooManyRequests && len(rawBody) == 0 {
		return fmt.Errorf("serverchan_max 429: firewall_silent")
	}
	code := strings.TrimSpace(r.Code)
	errField := strings.TrimSpace(r.Error)
	msg := strings.TrimSpace(r.Message)

	var detail string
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
	return fmt.Errorf("serverchan_max %d: %s", status, redact.Secrets(detail))
}
