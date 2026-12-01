package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yreidev/upstream-ops/backend/storage"
)

func TestServerChanMaxSend(t *testing.T) {
	t.Run("config derivation and trim", func(t *testing.T) {
		if err := ValidateConfig(storage.NotifyServerChanMax, `{"sendkey":"  scx-10000-example  "}`); err != nil {
			t.Fatalf("ValidateConfig: %v", err)
		}
		sc, err := newServerChanMax(`{"sendkey":"  scx-10000-example  "}`)
		if err != nil {
			t.Fatalf("newServerChanMax: %v", err)
		}
		if sc.Type() != storage.NotifyServerChanMax {
			t.Fatalf("Type() = %q, want %q", sc.Type(), storage.NotifyServerChanMax)
		}
		if sc.sendKey != "scx-10000-example" || sc.base != "https://10000.max.ft07.com" {
			t.Fatalf("sendKey=%q base=%q", sc.sendKey, sc.base)
		}
		scCustom, err := newServerChanMax(`{"sendkey":"scx-10000-example","endpoint":"https://10000.max.ft07.com/"}`)
		if err != nil {
			t.Fatalf("newServerChanMax custom endpoint: %v", err)
		}
		if scCustom.base != "https://10000.max.ft07.com" {
			t.Fatalf("custom base = %q, want trailing slash trimmed", scCustom.base)
		}
	})

	t.Run("headers payload and empty desp omitted", func(t *testing.T) {
		var gotAuth, gotContentType, gotPath, gotMethod string
		var gotPayload map[string]any
		respBody := `{"pushid":"push-1"}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotContentType = r.Header.Get("Content-Type")
			gotPayload = nil
			_ = json.NewDecoder(r.Body).Decode(&gotPayload)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(respBody))
		}))
		defer srv.Close()

		sc, err := newServerChanMax(`{"sendkey":"scx-10000-example","endpoint":"` + srv.URL + `/"}`)
		if err != nil {
			t.Fatalf("newServerChanMax: %v", err)
		}

		body := "# 渠道分组变动\n\n- **claude_code_max**：倍率：`1x` 上涨 `1.5x`"
		if err := sc.Send(context.Background(), Message{Subject: "  告警\r\n测试\t通知  ", Body: body}); err != nil {
			t.Fatalf("Send: %v", err)
		}
		if gotMethod != http.MethodPost || gotPath != "/v1/send" {
			t.Fatalf("method=%s path=%s", gotMethod, gotPath)
		}
		if gotAuth != "Bearer scx-10000-example" {
			t.Fatalf("Authorization = %q", gotAuth)
		}
		if !strings.HasPrefix(gotContentType, "application/json") {
			t.Fatalf("Content-Type = %q", gotContentType)
		}
		if gotPayload["title"] != "告警 测试 通知" || gotPayload["desp"] != body {
			t.Fatalf("payload = %#v", gotPayload)
		}

		// 空标题兜底为 "通知"，空白正文不传 desp，兼容数字型 message_id。
		respBody = `{"message_id":10086}`
		if err := sc.Send(context.Background(), Message{Subject: " \r\n\t ", Body: "   \n  "}); err != nil {
			t.Fatalf("Send empty body: %v", err)
		}
		if gotPayload["title"] != "通知" {
			t.Fatalf("fallback title = %v, want 通知", gotPayload["title"])
		}
		if _, exists := gotPayload["desp"]; exists {
			t.Fatalf("empty body must omit desp, got %#v", gotPayload)
		}
	})

	t.Run("truncates title at 100 runes and desp at 32KB utf8 boundary", func(t *testing.T) {
		var gotTitle, gotDesp string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload struct {
				Title string `json:"title"`
				Desp  string `json:"desp"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			gotTitle = payload.Title
			gotDesp = payload.Desp
			_, _ = w.Write([]byte(`{"pushid":"1"}`))
		}))
		defer srv.Close()

		sc, err := newServerChanMax(`{"sendkey":"scx-10000-example","endpoint":"` + srv.URL + `"}`)
		if err != nil {
			t.Fatalf("newServerChanMax: %v", err)
		}

		longTitle := strings.Repeat("标", 120)
		// 前置 2 字节 ASCII 使 3 字节中文字符跨越预留截断点，验证 utf8.RuneStart 回退逻辑。
		longBody := "ab" + strings.Repeat("长", 12000)
		if err := sc.Send(context.Background(), Message{Subject: longTitle, Body: longBody}); err != nil {
			t.Fatalf("Send truncated: %v", err)
		}
		if utf8.RuneCountInString(gotTitle) != 100 || gotTitle != strings.Repeat("标", 99)+"…" {
			t.Fatalf("gotTitle runes=%d val=%q", utf8.RuneCountInString(gotTitle), gotTitle)
		}
		if len(gotDesp) > serverChanMaxDespBytes {
			t.Fatalf("gotDesp bytes=%d > %d", len(gotDesp), serverChanMaxDespBytes)
		}
		if !utf8.ValidString(gotDesp) || !strings.HasSuffix(gotDesp, serverChanTruncatedNote) {
			t.Fatalf("gotDesp valid=%v tail=%q", utf8.ValidString(gotDesp), gotDesp[len(gotDesp)-40:])
		}
	})
}

func TestServerChanMaxErrors(t *testing.T) {
	t.Run("invalid sendkey config", func(t *testing.T) {
		badConfigs := []string{
			``,
			`not-json`,
			`{}`,
			`{"sendkey":""}`,
			`{"sendkey":"sctp10000texample"}`,
			`{"sendkey":"scx--example"}`,
			`{"sendkey":"scx-10000-"}`,
			`{"sendkey":"scx-bad_uid-example"}`,
			`{"sendkey":"scx-10000-has space"}`,
		}
		for _, raw := range badConfigs {
			if err := ValidateConfig(storage.NotifyServerChanMax, raw); err == nil {
				t.Fatalf("ValidateConfig(%q) = nil, want error", raw)
			}
		}
	})

	newTestClient := func(t *testing.T, handler http.HandlerFunc) *serverChanMax {
		t.Helper()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		sc, err := newServerChanMax(`{"sendkey":"scx-10000-example","endpoint":"` + srv.URL + `"}`)
		if err != nil {
			t.Fatalf("newServerChanMax: %v", err)
		}
		return sc
	}

	t.Run("429 rate_limited parses retry_after", func(t *testing.T) {
		sc := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"rate_limited","message":"too many requests","retry_after":7}`))
		})
		err := sc.Send(context.Background(), Message{Subject: "s", Body: "b"})
		var sendErr *SendError
		if !errors.As(err, &sendErr) || sendErr.Permanent || sendErr.RetryAfter != 7*time.Second {
			t.Fatalf("err = %#v", err)
		}

		scHeader := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"rate_limited","message":"slow down"}`))
		})
		err = scHeader.Send(context.Background(), Message{Subject: "s", Body: "b"})
		sendErr = nil
		if !errors.As(err, &sendErr) || sendErr.Permanent || sendErr.RetryAfter != 12*time.Second {
			t.Fatalf("header retry_after err = %#v", err)
		}

		scFallback := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"rate_limited"}`))
		})
		err = scFallback.Send(context.Background(), Message{Subject: "s", Body: "b"})
		sendErr = nil
		if !errors.As(err, &sendErr) || sendErr.Permanent || sendErr.RetryAfter != 10*time.Second {
			t.Fatalf("fallback retry_after err = %#v", err)
		}
	})

	t.Run("429 firewall permanent", func(t *testing.T) {
		scJSON := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"too_many_requests","message":"daily limit exceeded"}`))
		})
		err := scJSON.Send(context.Background(), Message{Subject: "s", Body: "b"})
		var sendErr *SendError
		if !errors.As(err, &sendErr) || !sendErr.Permanent {
			t.Fatalf("too_many_requests err = %#v, want Permanent", err)
		}

		scSilent := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		})
		err = scSilent.Send(context.Background(), Message{Subject: "s", Body: "b"})
		sendErr = nil
		if !errors.As(err, &sendErr) || !sendErr.Permanent {
			t.Fatalf("firewall_silent err = %#v, want Permanent", err)
		}
	})

	t.Run("400 401 403 permanent", func(t *testing.T) {
		cases := []struct {
			status int
			body   string
		}{
			{http.StatusBadRequest, `{"code":"invalid_body","message":"desp too large"}`},
			{http.StatusUnauthorized, `{"code":"invalid_key","message":"invalid sendkey"}`},
			{http.StatusForbidden, `{"code":"host_mismatch","message":"wrong host"}`},
		}
		for _, tc := range cases {
			sc := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			err := sc.Send(context.Background(), Message{Subject: "s", Body: "b"})
			var sendErr *SendError
			if !errors.As(err, &sendErr) || !sendErr.Permanent {
				t.Fatalf("status %d err = %#v, want Permanent", tc.status, err)
			}
		}
	})

	t.Run("500 retryable", func(t *testing.T) {
		sc := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"internal_error"}`))
		})
		err := sc.Send(context.Background(), Message{Subject: "s", Body: "b"})
		if err == nil {
			t.Fatal("500 expected error, got nil")
		}
		var sendErr *SendError
		if errors.As(err, &sendErr) {
			t.Fatalf("500 should return plain retryable error, got SendError = %#v", sendErr)
		}
	})

	t.Run("transport error hides endpoint and sendkey", func(t *testing.T) {
		sc, err := newServerChanMax(`{"sendkey":"scx-10000-example","endpoint":"http://127.0.0.1:1/secret-endpoint"}`)
		if err != nil {
			t.Fatalf("newServerChanMax: %v", err)
		}
		sendErr := sc.Send(context.Background(), Message{Subject: "s", Body: "b"})
		if sendErr == nil {
			t.Fatal("expected transport error, got nil")
		}
		msg := sendErr.Error()
		if !strings.HasPrefix(msg, "serverchan_max request: ") {
			t.Fatalf("err = %q, want prefix serverchan_max request:", msg)
		}
		for _, secret := range []string{"scx-10000-example", "example", "secret-endpoint", "/v1/send"} {
			if strings.Contains(msg, secret) {
				t.Fatalf("err %q leaked %q", msg, secret)
			}
		}
	})
}

type scriptedNotifier struct {
	errs  []error
	calls int
}

func (s *scriptedNotifier) Send(context.Context, Message) error {
	err := s.errs[s.calls]
	s.calls++
	return err
}

func (s *scriptedNotifier) Type() storage.NotificationChannelType { return recorderType }

func TestSendWithRetryHonorsSendError(t *testing.T) {
	d := &Dispatcher{policy: Policy{SendMaxAttempts: 3}}

	permanent := &scriptedNotifier{errs: []error{&SendError{Err: errors.New("bad token"), Permanent: true}, nil}}
	if err := d.sendWithRetry(context.Background(), "x", permanent, Message{}); err == nil || permanent.calls != 1 {
		t.Fatalf("permanent: err=%v calls=%d", err, permanent.calls)
	}

	tooLong := &scriptedNotifier{errs: []error{&SendError{Err: errors.New("slow down"), RetryAfter: 2 * maxRetryAfter}, nil}}
	if err := d.sendWithRetry(context.Background(), "x", tooLong, Message{}); err == nil || tooLong.calls != 1 {
		t.Fatalf("retry_after over cap: err=%v calls=%d", err, tooLong.calls)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	waits := &scriptedNotifier{errs: []error{&SendError{Err: errors.New("slow down"), RetryAfter: 30 * time.Second}, nil}}
	start := time.Now()
	if err := d.sendWithRetry(ctx, "x", waits, Message{}); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("retry_after must wait (and respect ctx): err=%v", err)
	}
}
