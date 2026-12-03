package api

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/yreidev/upstream-ops/backend/auth"
	"github.com/yreidev/upstream-ops/backend/config"
	"github.com/yreidev/upstream-ops/backend/jobs"
	"github.com/yreidev/upstream-ops/backend/notify"
	"github.com/yreidev/upstream-ops/backend/runtimeconfig"
	"github.com/yreidev/upstream-ops/backend/scheduler"
	"github.com/yreidev/upstream-ops/backend/storage"
)

func TestChannelSyncCallbackAuthWhitelistAndExecution(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const appSecret = "callback-test-secret-32bytes-minimum!!"
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	jobRepo := storage.NewBackgroundJobs(db)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	runner := jobs.NewRunner(jobRepo, log)
	t.Cleanup(func() { runner.Shutdown(5 * time.Second) })

	gate := make(chan struct{})
	defer close(gate)

	authSvc, err := auth.New("admin", "strong-pass", appSecret, 24*time.Hour)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	rt := runtimeconfig.New(
		filepath.Join(t.TempDir(), "config.yaml"),
		appSecret,
		log,
		nil,
		nil,
		authSvc,
		nil,
		config.AppConfig{Title: "Ops"},
		config.UpstreamConfig{},
		func(scfg config.SchedulerConfig) *scheduler.Scheduler {
			return scheduler.New(scfg, nil, nil, nil, nil, nil, nil, nil, log)
		},
	)

	ch := &storage.Channel{
		Name:    "主力中转站",
		Type:    storage.ChannelTypeNewAPI,
		SiteURL: "https://api.example.com",
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}

	r := gin.New()
	Register(r, &Deps{
		DB:             db,
		Runtime:        rt,
		Channels:       channels,
		Sessions:       storage.NewAuthSessions(db),
		Captchas:       storage.NewCaptchas(db),
		Notifies:       storage.NewNotifications(db),
		Announcements:  storage.NewUpstreamAnnouncements(db),
		Rates:          storage.NewRates(db),
		MonLogs:        storage.NewMonitorLogs(db),
		Monitor:        &stubMonitor{gate: gate},
		Jobs:           runner,
		JobRepo:        jobRepo,
		CallbackSecret: appSecret,
		Log:            log,
	})

	// 开启后台鉴权时，未带 Bearer token 访问普通管理接口必须被 401 拦截。
	unauthRec := httptest.NewRecorder()
	r.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/api/channels", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/channels status = %d, want 401", unauthRec.Code)
	}

	call := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, notify.ChannelSyncCallbackPath+"?"+query, nil)
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. 参数缺失 -> 400 纯文本（说明已绕过后台 Bearer 登录中间件）
	badRec := call("cid=0")
	if badRec.Code != http.StatusBadRequest || !strings.HasPrefix(badRec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("bad param status=%d ct=%q body=%q", badRec.Code, badRec.Header().Get("Content-Type"), badRec.Body.String())
	}

	// 2. 签名错误 -> 403
	validExp := time.Now().Add(time.Hour).Unix()
	badSigRec := call(fmt.Sprintf("cid=%d&exp=%d&sig=deadbeef", ch.ID, validExp))
	if badSigRec.Code != http.StatusForbidden || !strings.Contains(badSigRec.Body.String(), "签名无效") {
		t.Fatalf("bad sig status=%d body=%q", badSigRec.Code, badSigRec.Body.String())
	}

	// 3. 超过 72h 过期 -> 403
	expiredExp := time.Now().Add(-time.Minute).Unix()
	expiredSig := notify.SignChannelSync(appSecret, ch.ID, expiredExp)
	expRec := call(fmt.Sprintf("cid=%d&exp=%d&sig=%s", ch.ID, expiredExp, expiredSig))
	if expRec.Code != http.StatusForbidden || !strings.Contains(expRec.Body.String(), "72 小时") {
		t.Fatalf("expired status=%d body=%q", expRec.Code, expRec.Body.String())
	}

	// 4. 渠道不存在 -> 404
	missingSig := notify.SignChannelSync(appSecret, 9999, validExp)
	missingRec := call(fmt.Sprintf("cid=9999&exp=%d&sig=%s", validExp, missingSig))
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("missing channel status=%d body=%q", missingRec.Code, missingRec.Body.String())
	}

	// 5. 合法签名 -> 200 启动同步，纯文本 <= 100 字符；任务进行中重复点击自动去重。
	sig := notify.SignChannelSync(appSecret, ch.ID, validExp)
	okRec := call(fmt.Sprintf("cid=%d&exp=%d&sig=%s", ch.ID, validExp, sig))
	if okRec.Code != http.StatusOK || !strings.Contains(okRec.Body.String(), "已启动「主力中转站」后台同步任务") {
		t.Fatalf("first sync status=%d body=%q", okRec.Code, okRec.Body.String())
	}
	if utf8.RuneCountInString(okRec.Body.String()) > 100 {
		t.Fatalf("toast text runes=%d > 100: %q", utf8.RuneCountInString(okRec.Body.String()), okRec.Body.String())
	}

	dupRec := call(fmt.Sprintf("cid=%d&exp=%d&sig=%s", ch.ID, validExp, sig))
	if dupRec.Code != http.StatusOK || !strings.Contains(dupRec.Body.String(), "已在同步中") {
		t.Fatalf("duplicate sync status=%d body=%q", dupRec.Code, dupRec.Body.String())
	}
}
