package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yreidev/upstream-ops/backend/storage"
)

const validTestSendKey = "scx-10000-AbCdEfGhIjKlMnOpQrStUv12"

func TestServerChanMaxSend(t *testing.T) {
	t.Run("config derivation, trim and custom tags", func(t *testing.T) {
		rawCfg := `{"sendkey":"  ` + validTestSendKey + `  ","tags":[" 生产 ","紧急","生产"]}`
		if err := ValidateConfig(storage.NotifyServerChanMax, rawCfg); err != nil {
			t.Fatalf("ValidateConfig: %v", err)
		}
		sc, err := newServerChanMax(rawCfg)
		if err != nil {
			t.Fatalf("newServerChanMax: %v", err)
		}
		if sc.Type() != storage.NotifyServerChanMax {
			t.Fatalf("Type() = %q, want %q", sc.Type(), storage.NotifyServerChanMax)
		}
		if sc.sendKey != validTestSendKey || sc.base != "https://10000.max.ft07.com" {
			t.Fatalf("sendKey=%q base=%q", sc.sendKey, sc.base)
		}
		if len(sc.tags) != 2 || sc.tags[0] != "生产" || sc.tags[1] != "紧急" {
			t.Fatalf("tags = %#v, want [生产 紧急]", sc.tags)
		}
		scCustom, err := newServerChanMax(`{"sendkey":"` + validTestSendKey + `","endpoint":"https://10000.max.ft07.com/"}`)
		if err != nil {
			t.Fatalf("newServerChanMax custom endpoint: %v", err)
		}
		if scCustom.base != "https://10000.max.ft07.com" {
			t.Fatalf("custom base = %q, want trailing slash trimmed", scCustom.base)
		}
	})

	t.Run("headers payload short tags and empty desp omitted", func(t *testing.T) {
		var gotAuth, gotContentType, gotPath, gotMethod string
		var gotPayload struct {
			Title string   `json:"title"`
			Short string   `json:"short"`
			Desp  string   `json:"desp"`
			Tags  []string `json:"tags"`
		}
		var rawMap map[string]any
		respBody := `{"pushid":"push-1"}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotContentType = r.Header.Get("Content-Type")
			gotPayload = struct {
				Title string   `json:"title"`
				Short string   `json:"short"`
				Desp  string   `json:"desp"`
				Tags  []string `json:"tags"`
			}{}
			rawMap = nil
			var buf json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&buf)
			_ = json.Unmarshal(buf, &gotPayload)
			_ = json.Unmarshal(buf, &rawMap)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(respBody))
		}))
		defer srv.Close()

		sc, err := newServerChanMax(`{"sendkey":"` + validTestSendKey + `","endpoint":"` + srv.URL + `/","tags":["核心","主力渠道"]}`)
		if err != nil {
			t.Fatalf("newServerChanMax: %v", err)
		}

		body := "# 渠道分组变动\n\n- **claude_code_max**：倍率：`1x` 上涨 `1.5x`"
		err = sc.Send(context.Background(), Message{
			Event:       storage.EventRateChanged,
			ChannelName: "主力渠道",
			Subject:     "  告警\r\n测试\t通知  ",
			Short:       "claude_code_max 1x -> 1.5x",
			Body:        body,
			Tags:        []string{"主力渠道", "高优"},
		})
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		if gotMethod != http.MethodPost || gotPath != "/v1/send" {
			t.Fatalf("method=%s path=%s", gotMethod, gotPath)
		}
		if gotAuth != "Bearer "+validTestSendKey {
			t.Fatalf("Authorization = %q", gotAuth)
		}
		if !strings.HasPrefix(gotContentType, "application/json") {
			t.Fatalf("Content-Type = %q", gotContentType)
		}
		if gotPayload.Title != "告警 测试 通知" || gotPayload.Desp != body || gotPayload.Short != "claude_code_max 1x -> 1.5x" {
			t.Fatalf("payload = %#v", gotPayload)
		}
		wantTags := []string{"倍率变化", "主力渠道", "高优", "核心"}
		if strings.Join(gotPayload.Tags, ",") != strings.Join(wantTags, ",") {
			t.Fatalf("tags = %#v, want %#v", gotPayload.Tags, wantTags)
		}

		// 空标题兜底为 "通知"，空白正文不传 desp / short，兼容数字型 message_id。
		respBody = `{"message_id":10086}`
		if err := sc.Send(context.Background(), Message{Subject: " \r\n\t ", Body: "   \n  "}); err != nil {
			t.Fatalf("Send empty body: %v", err)
		}
		if gotPayload.Title != "通知" {
			t.Fatalf("fallback title = %v, want 通知", gotPayload.Title)
		}
		if _, exists := rawMap["desp"]; exists {
			t.Fatalf("empty body must omit desp, got %#v", rawMap)
		}
		if _, exists := rawMap["short"]; exists {
			t.Fatalf("empty body must omit short, got %#v", rawMap)
		}
	})

	t.Run("truncates title, short, tags and preserves footer at 32KB utf8 boundary", func(t *testing.T) {
		var gotPayload serverChanMaxPayload
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPayload = serverChanMaxPayload{}
			_ = json.NewDecoder(r.Body).Decode(&gotPayload)
			_, _ = w.Write([]byte(`{"pushid":"1"}`))
		}))
		defer srv.Close()

		sc, err := newServerChanMax(`{"sendkey":"` + validTestSendKey + `","endpoint":"` + srv.URL + `"}`)
		if err != nil {
			t.Fatalf("newServerChanMax: %v", err)
		}

		longTitle := strings.Repeat("标", 120)
		longShort := strings.Repeat("摘", 230)
		// 前置 2 字节 ASCII 使 3 字节中文字符跨越预留截断点，验证 utf8.RuneStart 回退且完整保留底部按钮与链接。
		longBody := "ab" + strings.Repeat("长", 12000)
		btn := BuildChannelSyncActionButton("https://ops.example.com", "secret-key", 9, "主力站", time.Unix(1700000000, 0))
		if btn == nil {
			t.Fatal("expected non-nil ActionButton")
		}
		manyTags := []string{
			strings.Repeat("签", 40),
			"t2", "t3", "t4", "t5", "t6", "t7", "t8", "t9", "t10", "t11",
		}
		err = sc.Send(context.Background(), Message{
			Event:        storage.EventBalanceLow,
			Subject:      longTitle,
			Short:        longShort,
			Body:         longBody,
			Tags:         manyTags,
			Links:        []MessageLink{{Label: "打开监控面板", URL: "https://ops.example.com"}, {Label: "内网忽略", URL: "http://127.0.0.1:8080"}},
			ActionButton: btn,
		})
		if err != nil {
			t.Fatalf("Send truncated: %v", err)
		}
		if utf8.RuneCountInString(gotPayload.Title) != 100 || gotPayload.Title != strings.Repeat("标", 99)+"…" {
			t.Fatalf("gotTitle runes=%d val=%q", utf8.RuneCountInString(gotPayload.Title), gotPayload.Title)
		}
		if utf8.RuneCountInString(gotPayload.Short) != 200 || gotPayload.Short != strings.Repeat("摘", 199)+"…" {
			t.Fatalf("gotShort runes=%d", utf8.RuneCountInString(gotPayload.Short))
		}
		if len(gotPayload.Tags) != serverChanMaxTagsCount {
			t.Fatalf("len(tags) = %d, want %d", len(gotPayload.Tags), serverChanMaxTagsCount)
		}
		if utf8.RuneCountInString(gotPayload.Tags[1]) != serverChanMaxTagRunes {
			t.Fatalf("tag[1] runes = %d, want %d", utf8.RuneCountInString(gotPayload.Tags[1]), serverChanMaxTagRunes)
		}
		if len(gotPayload.Desp) > serverChanMaxDespBytes || !utf8.ValidString(gotPayload.Desp) {
			t.Fatalf("gotDesp bytes=%d valid=%v", len(gotPayload.Desp), utf8.ValidString(gotPayload.Desp))
		}
		if !strings.Contains(gotPayload.Desp, "[打开监控面板](https://ops.example.com)") {
			t.Fatalf("expected public HTTPS link preserved in desp tail")
		}
		if strings.Contains(gotPayload.Desp, "127.0.0.1") {
			t.Fatalf("non-public link must be dropped from desp")
		}
		wantButtonLine := "\n\n[" + btn.Label + "](" + btn.Href + ")"
		if !strings.HasSuffix(gotPayload.Desp, wantButtonLine) {
			t.Fatalf("ActionMotion button must occupy standalone trailing paragraph, tail=%q", gotPayload.Desp[len(gotPayload.Desp)-120:])
		}
	})
}

func TestActionMotionAndHTMLSanitize(t *testing.T) {
	t.Run("public HTTPS validation", func(t *testing.T) {
		valid := []string{
			"https://ops.example.com",
			"https://ops.example.com:8443/sub",
			"https://8.8.8.8",
		}
		for _, u := range valid {
			if _, ok := IsPublicHTTPSURL(u); !ok {
				t.Fatalf("IsPublicHTTPSURL(%q) = false, want true", u)
			}
		}
		invalid := []string{
			"",
			"http://ops.example.com",
			"https://localhost:8418",
			"https://foo.localhost",
			"https://nas.local",
			"https://127.0.0.1",
			"https://10.0.0.5",
			"https://192.168.1.10",
			"https://172.16.0.1",
			"https://169.254.1.1",
			"https://[::1]",
			"https://user:pass@ops.example.com",
		}
		for _, u := range invalid {
			if _, ok := IsPublicHTTPSURL(u); ok {
				t.Fatalf("IsPublicHTTPSURL(%q) = true, want false", u)
			}
		}
	})

	t.Run("callback HMAC sign and verify with 72h TTL", func(t *testing.T) {
		now := time.Unix(1700000000, 0)
		btn := BuildChannelSyncActionButton("https://ops.example.com/", "my-secret", 42, strings.Repeat("超长渠道名称", 8), now)
		if btn == nil {
			t.Fatal("BuildChannelSyncActionButton returned nil")
		}
		if !strings.HasPrefix(btn.Href, "sccall://ops.example.com/api/callbacks/channel-sync?") {
			t.Fatalf("unexpected href: %q", btn.Href)
		}
		u, err := url.Parse(btn.Href)
		if err != nil {
			t.Fatalf("parse href: %v", err)
		}
		q := u.Query()
		if q.Get("sc.button") != "1" || q.Get("sc.icon") != "zap" || q.Get("sc.style") != "primary" {
			t.Fatalf("unexpected sc.* params: %v", q)
		}
		if utf8.RuneCountInString(q.Get("sc.title")) > actionMotionMaxTitleRunes {
			t.Fatalf("sc.title runes = %d > %d: %q", utf8.RuneCountInString(q.Get("sc.title")), actionMotionMaxTitleRunes, q.Get("sc.title"))
		}
		expUnix := now.Add(ChannelSyncCallbackTTL).Unix()
		if err := VerifyChannelSync("my-secret", 42, expUnix, q.Get("sig"), now.Add(71*time.Hour)); err != nil {
			t.Fatalf("VerifyChannelSync within 72h: %v", err)
		}
		if err := VerifyChannelSync("my-secret", 42, expUnix, q.Get("sig"), now.Add(73*time.Hour)); !errors.Is(err, ErrCallbackExpired) {
			t.Fatalf("VerifyChannelSync expired err = %v, want ErrCallbackExpired", err)
		}
		if err := VerifyChannelSync("wrong-secret", 42, expUnix, q.Get("sig"), now); !errors.Is(err, ErrCallbackInvalid) {
			t.Fatalf("VerifyChannelSync wrong secret err = %v, want ErrCallbackInvalid", err)
		}
		if err := VerifyChannelSync("my-secret", 43, expUnix, q.Get("sig"), now); !errors.Is(err, ErrCallbackInvalid) {
			t.Fatalf("VerifyChannelSync wrong channel err = %v, want ErrCallbackInvalid", err)
		}
	})

	t.Run("announcement HTML to GFM Markdown and image scheme rules", func(t *testing.T) {
		raw := strings.Join([]string{
			`<script>alert(1)</script><h2>系统维护通知</h2>`,
			`<p>今晚 <strong>23:00</strong> 起升级，详见 <a href="https://status.example.com/p?a=1&amp;b=2">状态页</a>。<br/>请提前准备 <code>API Key</code>。</p>`,
			`<ul><li>节点 A</li><li>节点 B</li></ul>`,
			`<img src="https://cdn.example.com/ok.png"><img src="http://cdn.example.com/plain.png"><img src="data:image/png;base64,AAAA">`,
			`![安全图](https://cdn.example.com/a.png) ![明文图](http://cdn.example.com/b.png) ![内联图](data:image/gif;base64,BBBB)`,
			"```html\n<div>代码块内原样保留</div>\n```",
		}, "\n")

		got := SanitizeMarkdownForSCMax(raw)
		for _, bad := range []string{"<script>", "<h2>", "<p>", "<strong>", "<a ", "<img", "data:image"} {
			if strings.Contains(got, bad) {
				t.Fatalf("sanitized markdown still contains %q:\n%s", bad, got)
			}
		}
		for _, want := range []string{
			"## 系统维护通知",
			"**23:00**",
			"[状态页](https://status.example.com/p?a=1&b=2)",
			"`API Key`",
			"- 节点 A",
			"![](https://cdn.example.com/ok.png)",
			"[图片](http://cdn.example.com/plain.png)",
			"![安全图](https://cdn.example.com/a.png)",
			"[图片: 明文图](http://cdn.example.com/b.png)",
			"[图片: 内联图]",
			"```html\n<div>代码块内原样保留</div>\n```",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("sanitized markdown missing %q:\n%s", want, got)
			}
		}
	})
}

func TestServerChanMaxErrors(t *testing.T) {
	t.Run("invalid sendkey and tags config", func(t *testing.T) {
		badConfigs := []string{
			``,
			`not-json`,
			`{}`,
			`{"sendkey":""}`,
			`{"sendkey":"sctp10000texample"}`,
			`{"sendkey":"scx--AbCdEfGhIjKlMnOpQrStUv12"}`,
			`{"sendkey":"scx-10000-"}`,
			`{"sendkey":"scx-00000-AbCdEfGhIjKlMnOpQrStUv12"}`,
			`{"sendkey":"SCX-10000-AbCdEfGhIjKlMnOpQrStUv12"}`,
			`{"sendkey":"scx-bad_uid-AbCdEfGhIjKlMnOpQrStUv12"}`,
			`{"sendkey":"scx-10000-short123"}`,
			`{"sendkey":"scx-10000-AbCdEfGhIjKlMnOp_rStUv12"}`,
			`{"sendkey":"scx-10000-has space"}`,
			`{"sendkey":"` + validTestSendKey + `","tags":["1","2","3","4","5","6","7","8","9","10","11"]}`,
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
		sc, err := newServerChanMax(`{"sendkey":"` + validTestSendKey + `","endpoint":"` + srv.URL + `"}`)
		if err != nil {
			t.Fatalf("newServerChanMax: %v", err)
		}
		return sc
	}

	t.Run("429 rate_limited parses retry_after and records X-Request-ID", func(t *testing.T) {
		sc := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Request-ID", "req-abc-123")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"rate_limited","message":"too many requests","retry_after":7}`))
		})
		err := sc.Send(context.Background(), Message{Subject: "s", Body: "b"})
		var sendErr *SendError
		if !errors.As(err, &sendErr) || sendErr.Permanent || sendErr.RetryAfter != 7*time.Second {
			t.Fatalf("err = %#v", err)
		}
		if !strings.Contains(err.Error(), "retry_after=7s") || !strings.Contains(err.Error(), "request_id=req-abc-123") {
			t.Fatalf("err %q missing retry_after or request_id", err.Error())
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
			w.Header().Set("X-Request-ID", "req-fw-1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"too_many_requests","scope":"key","message":"daily limit exceeded"}`))
		})
		err := scJSON.Send(context.Background(), Message{Subject: "s", Body: "b"})
		var sendErr *SendError
		if !errors.As(err, &sendErr) || !sendErr.Permanent {
			t.Fatalf("too_many_requests err = %#v, want Permanent", err)
		}
		if !strings.Contains(err.Error(), "request_id=req-fw-1") {
			t.Fatalf("err %q missing request_id", err.Error())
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
				w.Header().Set("X-Request-ID", "req-perm-9")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			err := sc.Send(context.Background(), Message{Subject: "s", Body: "b"})
			var sendErr *SendError
			if !errors.As(err, &sendErr) || !sendErr.Permanent || !strings.Contains(err.Error(), "request_id=req-perm-9") {
				t.Fatalf("status %d err = %#v, want Permanent with request_id", tc.status, err)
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
		sc, err := newServerChanMax(`{"sendkey":"` + validTestSendKey + `","endpoint":"http://127.0.0.1:1/secret-endpoint"}`)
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
		for _, secret := range []string{validTestSendKey, "AbCdEfGhIjKlMnOpQrStUv12", "secret-endpoint", "/v1/send"} {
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
