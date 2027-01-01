package core

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestMngSessionCookiePersistsAcrossRestartAndRefreshes(t *testing.T) {
	oldStore := Store
	tmpPath := filepath.Join(t.TempDir(), "store.json")
	Store = &DataStore{
		path: tmpPath,
		Data: make(map[string]interface{}),
	}
	ResetMngAuthManagerForTest()
	defer func() {
		ResetMngAuthManagerForTest()
		Store = oldStore
	}()

	mgr, err := ensureMngAuthManager()
	if err != nil {
		t.Fatalf("ensureMngAuthManager: %v", err)
	}
	if err := mgr.register("admin", "secretpass123", "secretpass123"); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Login via handler and inspect issued cookie.
	body, _ := json.Marshal(mngLoginRequest{Username: "admin", Password: "secretpass123"})
	loginReq := httptest.NewRequest(http.MethodPost, "/mng/api/login", bytes.NewReader(body))
	loginRR := httptest.NewRecorder()
	mngLoginHandler(loginRR, loginReq)
	if loginRR.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", loginRR.Code, loginRR.Body.String())
	}
	cookies := loginRR.Result().Cookies()
	var sessionCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == mngSessionCookieName {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil || sessionCookie.Value == "" {
		t.Fatalf("expected %s cookie to be set", mngSessionCookieName)
	}
	if sessionCookie.SameSite != http.SameSiteLaxMode || !sessionCookie.HttpOnly {
		t.Fatalf("unexpected cookie attributes: SameSite=%v HttpOnly=%v", sessionCookie.SameSite, sessionCookie.HttpOnly)
	}
	if sessionCookie.MaxAge < int((mngSessionTTL-time.Minute).Seconds()) {
		t.Fatalf("expected ~30d MaxAge, got %d", sessionCookie.MaxAge)
	}

	// Simulate controller restart: reset in-memory auth manager and verify cookie still authenticates.
	ResetMngAuthManagerForTest()
	checkReq := httptest.NewRequest(http.MethodGet, "/mng/api/session", nil)
	checkReq.AddCookie(sessionCookie)
	checkRR := httptest.NewRecorder()
	mngSessionHandler(checkRR, checkReq)
	if checkRR.Code != http.StatusOK {
		t.Fatalf("session check after restart status=%d", checkRR.Code)
	}
	var payload struct {
		Authenticated bool   `json:"authenticated"`
		Username      string `json:"username"`
	}
	if err := json.Unmarshal(checkRR.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode session check: %v", err)
	}
	if !payload.Authenticated || payload.Username != "admin" {
		t.Fatalf("expected persisted session after restart, got %+v", payload)
	}

	// Age session past refresh threshold and verify middleware auto-refreshes cookie.
	mgr, _ = ensureMngAuthManager()
	key := hashMngSessionToken(sessionCookie.Value)
	mgr.mu.Lock()
	aged := mgr.sessions[key]
	aged.ExpiresAt = time.Now().Add(mngSessionTTL - mngSessionRefreshWindow - time.Minute)
	mgr.sessions[key] = aged
	mgr.mu.Unlock()

	mwReq := httptest.NewRequest(http.MethodGet, "/mng/api/panel/summary", nil)
	mwReq.AddCookie(sessionCookie)
	mwRR := httptest.NewRecorder()
	mngAuthRequiredMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})(mwRR, mwReq)
	if mwRR.Code != http.StatusOK {
		t.Fatalf("middleware status=%d", mwRR.Code)
	}
	var refreshedCookie *http.Cookie
	for _, c := range mwRR.Result().Cookies() {
		if c.Name == mngSessionCookieName {
			refreshedCookie = c
			break
		}
	}
	if refreshedCookie == nil || refreshedCookie.MaxAge < int((mngSessionTTL-time.Minute).Seconds()) {
		t.Fatalf("expected sliding cookie refresh, got %+v", refreshedCookie)
	}

	// Logout clears persisted session even across restart.
	logoutReq := httptest.NewRequest(http.MethodPost, "/mng/api/logout", nil)
	logoutReq.AddCookie(sessionCookie)
	logoutRR := httptest.NewRecorder()
	mngLogoutHandler(logoutRR, logoutReq)
	if logoutRR.Code != http.StatusOK {
		t.Fatalf("logout status=%d", logoutRR.Code)
	}

	ResetMngAuthManagerForTest()
	afterLogoutReq := httptest.NewRequest(http.MethodGet, "/mng/api/session", nil)
	afterLogoutReq.AddCookie(sessionCookie)
	afterLogoutRR := httptest.NewRecorder()
	mngSessionHandler(afterLogoutRR, afterLogoutReq)
	payload = struct {
		Authenticated bool   `json:"authenticated"`
		Username      string `json:"username"`
	}{}
	_ = json.Unmarshal(afterLogoutRR.Body.Bytes(), &payload)
	if payload.Authenticated {
		t.Fatalf("expected logged out session to stay revoked after restart")
	}
}
