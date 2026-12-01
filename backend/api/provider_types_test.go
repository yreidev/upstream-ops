package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/yreidev/upstream-ops/backend/crypto"
	"github.com/yreidev/upstream-ops/backend/storage"
)

func TestNotifyChannelRejectsRemovedTypes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := openTestDB(t)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("test-secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	r := gin.New()
	registerNotifications(r.Group("/api"), &Deps{Notifies: notifies, Cipher: cipher})

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/notifications/channels", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	for _, removed := range []string{"telegram", "wecom", "email", "feishu", "serverchan3"} {
		if rec := post(`{"name":"` + removed + `","type":"` + removed + `","config":"{\"sendkey\":\"scx-10000-example\"}","enabled":true}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s create status = %d, want 400, body = %s", removed, rec.Code, rec.Body.String())
		}
	}
	for _, badCfg := range []string{`"{}"`, `"{\"sendkey\":\"invalid-key\"}"`, `"{\"sendkey\":\"sctp10000texample\"}"`} {
		if rec := post(`{"name":"bad","type":"serverchan_max","config":` + badCfg + `,"enabled":true}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad config %s create status = %d, want 400, body = %s", badCfg, rec.Code, rec.Body.String())
		}
	}
	if rec := post(`{"name":"scmax","type":"serverchan_max","config":"{\"sendkey\":\"scx-10000-example\"}","enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("serverchan_max status = %d, body = %s", rec.Code, rec.Body.String())
	}

	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/notifications/channels/1", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	for _, removed := range []string{"telegram", "wecom", "email", "feishu", "serverchan3"} {
		if rec := put(`{"name":"scmax","type":"` + removed + `","enabled":true}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("update to %s status = %d, want 400, body = %s", removed, rec.Code, rec.Body.String())
		}
	}
	if rec := put(`{"name":"scmax","type":"serverchan_max","config":"{\"sendkey\":\"bad\"}","enabled":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("update with bad sendkey status = %d, want 400, body = %s", rec.Code, rec.Body.String())
	}
	if rec := put(`{"name":"scmax","type":"serverchan_max","enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("update keeping existing sendkey status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	ch, err := notifies.FindChannel(1)
	if err != nil {
		t.Fatalf("find channel: %v", err)
	}
	if ch.Type != storage.NotifyServerChanMax {
		t.Fatalf("type = %q, want serverchan_max", ch.Type)
	}
}

func TestCaptchaConfigRejectsRemovedProviders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	db := openTestDB(t)
	captchas := storage.NewCaptchas(db)
	cipher, err := crypto.NewCipher("test-secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	r := gin.New()
	registerCaptchas(r.Group("/api"), &Deps{Captchas: captchas, Cipher: cipher})

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/captcha-configs", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	if rec := post(`{"name":"cs","type":"capsolver","api_key":"k","enabled":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("capsolver status = %d, want 400, body = %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"name":"yes","type":"yescaptcha","api_key":"k","enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("yescaptcha status = %d, body = %s", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodPut, "/api/captcha-configs/1", strings.NewReader(`{"name":"yes","type":"2captcha","enabled":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update to 2captcha status = %d, want 400, body = %s", rec.Code, rec.Body.String())
	}
	cfg, err := captchas.FindByID(1)
	if err != nil {
		t.Fatalf("find captcha: %v", err)
	}
	if cfg.Type != storage.CaptchaYesCaptcha {
		t.Fatalf("type = %q, want yescaptcha", cfg.Type)
	}
}
