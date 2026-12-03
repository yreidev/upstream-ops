package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/yreidev/upstream-ops/backend/crypto"
	"github.com/yreidev/upstream-ops/backend/storage"
)

const testValidSendKey = "scx-10000-AbCdEfGhIjKlMnOpQrStUv12"

func TestNotifyChannelRejectsRemovedTypesAndInvalidConfig(t *testing.T) {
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
		if rec := post(`{"name":"` + removed + `","type":"` + removed + `","config":"{\"sendkey\":\"` + testValidSendKey + `\"}","enabled":true}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s create status = %d, want 400, body = %s", removed, rec.Code, rec.Body.String())
		}
	}
	for _, badCfg := range []string{
		`"{}"`,
		`"{\"sendkey\":\"invalid-key\"}"`,
		`"{\"sendkey\":\"sctp10000texample\"}"`,
		`"{\"sendkey\":\"scx-10000-short\"}"`,
		`"{\"sendkey\":\"SCX-10000-AbCdEfGhIjKlMnOpQrStUv12\"}"`,
		`"{\"sendkey\":\"scx-00000-AbCdEfGhIjKlMnOpQrStUv12\"}"`,
	} {
		if rec := post(`{"name":"bad","type":"serverchan_max","config":` + badCfg + `,"enabled":true}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad config %s create status = %d, want 400, body = %s", badCfg, rec.Code, rec.Body.String())
		}
	}
	if rec := post(`{"name":"too-many-tags","type":"serverchan_max","config":"{\"sendkey\":\"` + testValidSendKey + `\"}","tags":["1","2","3","4","5","6","7","8","9","10","11"],"enabled":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("too many tags status = %d, want 400, body = %s", rec.Code, rec.Body.String())
	}

	createRec := post(`{"name":"scmax","type":"serverchan_max","config":"{\"sendkey\":\"` + testValidSendKey + `\"}","tags":[" 生产 ","紧急","生产"],"enabled":true}`)
	if createRec.Code != http.StatusOK {
		t.Fatalf("serverchan_max status = %d, body = %s", createRec.Code, createRec.Body.String())
	}
	if strings.Contains(createRec.Body.String(), testValidSendKey) {
		t.Fatalf("response leaked sendkey: %s", createRec.Body.String())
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

	// 编辑时不传 config（留空不改 SendKey）也能单独修改和清空自定义 tags
	updRec := put(`{"name":"scmax","type":"serverchan_max","tags":["核心"],"enabled":true}`)
	if updRec.Code != http.StatusOK {
		t.Fatalf("update tags keeping sendkey status = %d, want 200, body = %s", updRec.Code, updRec.Body.String())
	}

	getRec := httptest.NewRecorder()
	r.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/notifications/channels", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body = %s", getRec.Code, getRec.Body.String())
	}
	var listResp struct {
		Data []struct {
			Name string   `json:"name"`
			Tags []string `json:"tags"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Data) != 1 || strings.Join(listResp.Data[0].Tags, ",") != "核心" {
		t.Fatalf("list data = %#v, want tags=[核心]", listResp.Data)
	}

	// 清空 tags
	clearRec := put(`{"name":"scmax","type":"serverchan_max","tags":[],"enabled":true}`)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear tags status = %d, body = %s", clearRec.Code, clearRec.Body.String())
	}
	ch, err := notifies.FindChannel(1)
	if err != nil {
		t.Fatalf("find channel: %v", err)
	}
	decrypted, err := cipher.Decrypt(ch.ConfigCipher)
	if err != nil {
		t.Fatalf("decrypt config: %v", err)
	}
	if !strings.Contains(decrypted, testValidSendKey) {
		t.Fatalf("sendkey lost after tags update: %s", decrypted)
	}
	if strings.Contains(decrypted, "核心") {
		t.Fatalf("tags were not cleared: %s", decrypted)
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
