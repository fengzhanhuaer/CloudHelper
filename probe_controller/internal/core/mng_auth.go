package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	mngAuthStoreField       = "mng_auth"
	mngSessionCookieName    = "mng_session"
	mngSessionTTL           = 30 * 24 * time.Hour
	mngSessionRefreshWindow = 24 * time.Hour
	mngMaxPersistedSessions = 32
	mngLoginFailThreshold   = 5
	mngLoginFreezeDuration  = 5 * time.Minute
	mngMinPasswordLength    = 8
	mngMaxPasswordLength    = 128
	mngMaxUsernameLength    = 64
)

type mngPersistedSession struct {
	TokenHash string `json:"token_hash"`
	Username  string `json:"username"`
	ExpiresAt string `json:"expires_at"`
}

type mngAuthState struct {
	Registered   bool                  `json:"registered"`
	Username     string                `json:"username,omitempty"`
	PasswordHash string                `json:"password_hash,omitempty"`
	CreatedAt    string                `json:"created_at,omitempty"`
	UpdatedAt    string                `json:"updated_at,omitempty"`
	Sessions     []mngPersistedSession `json:"sessions,omitempty"`
}

type mngSessionState struct {
	Username  string
	ExpiresAt time.Time
}

type mngAuthManager struct {
	mu sync.RWMutex

	state mngAuthState

	sessions        map[string]mngSessionState
	loginFailed     map[string]int
	loginFrozenTill map[string]time.Time
}

type mngHTTPError struct {
	Status  int
	Message string
}

func (e *mngHTTPError) Error() string {
	if e == nil {
		return ""
	}
	return strings.TrimSpace(e.Message)
}

var (
	mngAuthInitMu   sync.Mutex
	mngAuthInstance *mngAuthManager
)

func initMngAuth() {
	if _, err := ensureMngAuthManager(); err != nil {
		log.Fatalf("failed to initialize mng auth: %v", err)
	}
}

func ensureMngAuthManager() (*mngAuthManager, error) {
	mngAuthInitMu.Lock()
	defer mngAuthInitMu.Unlock()

	if mngAuthInstance != nil {
		return mngAuthInstance, nil
	}

	state, err := loadMngAuthStateFromStore()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	sessions := make(map[string]mngSessionState, len(state.Sessions))
	for _, item := range state.Sessions {
		tokenHash := strings.TrimSpace(item.TokenHash)
		username := normalizeUsername(item.Username)
		if tokenHash == "" || username == "" {
			continue
		}
		expiresAt, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(item.ExpiresAt))
		if parseErr != nil || !expiresAt.After(now) {
			continue
		}
		sessions[tokenHash] = mngSessionState{
			Username:  username,
			ExpiresAt: expiresAt,
		}
	}

	mngAuthInstance = &mngAuthManager{
		state:           state,
		sessions:        sessions,
		loginFailed:     make(map[string]int),
		loginFrozenTill: make(map[string]time.Time),
	}
	return mngAuthInstance, nil
}

func hashMngSessionToken(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

func (m *mngAuthManager) persistSessionsLocked(now time.Time) {
	if Store == nil || !m.state.Registered {
		return
	}
	type candidate struct {
		tokenHash string
		state     mngSessionState
	}
	list := make([]candidate, 0, len(m.sessions))
	for key, sess := range m.sessions {
		if !sess.ExpiresAt.After(now) {
			continue
		}
		list = append(list, candidate{tokenHash: key, state: sess})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].state.ExpiresAt.After(list[j].state.ExpiresAt)
	})
	if len(list) > mngMaxPersistedSessions {
		for _, dropped := range list[mngMaxPersistedSessions:] {
			delete(m.sessions, dropped.tokenHash)
		}
		list = list[:mngMaxPersistedSessions]
	}
	persisted := make([]mngPersistedSession, 0, len(list))
	for _, item := range list {
		persisted = append(persisted, mngPersistedSession{
			TokenHash: item.tokenHash,
			Username:  item.state.Username,
			ExpiresAt: item.state.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	m.state.Sessions = persisted
	if err := persistMngAuthSessions(m.state); err != nil {
		log.Printf("warning: failed to persist mng sessions: %v", err)
	}
}

func loadMngAuthStateFromStore() (mngAuthState, error) {
	state := mngAuthState{}
	if Store == nil {
		return state, nil
	}

	Store.mu.RLock()
	raw, exists := Store.Data[mngAuthStoreField]
	Store.mu.RUnlock()
	if !exists || raw == nil {
		return state, nil
	}

	blob, err := json.Marshal(raw)
	if err != nil {
		return mngAuthState{}, err
	}
	if err := json.Unmarshal(blob, &state); err != nil {
		return mngAuthState{}, err
	}

	state.Username = normalizeUsername(state.Username)
	state.PasswordHash = strings.TrimSpace(state.PasswordHash)
	state.CreatedAt = strings.TrimSpace(state.CreatedAt)
	state.UpdatedAt = strings.TrimSpace(state.UpdatedAt)

	if !state.Registered {
		return mngAuthState{}, nil
	}
	if state.Username == "" || state.PasswordHash == "" {
		return mngAuthState{}, errors.New("invalid mng_auth data in main store")
	}

	return state, nil
}

func persistMngAuthState(state mngAuthState) error {
	if Store == nil {
		return errors.New("store is not initialized")
	}

	Store.mu.Lock()
	Store.Data[mngAuthStoreField] = state
	Store.mu.Unlock()

	return Store.Save()
}

func persistMngAuthSessions(state mngAuthState) error {
	if Store == nil {
		return errors.New("store is not initialized")
	}

	Store.mu.Lock()
	Store.Data[mngAuthStoreField] = state
	Store.mu.Unlock()

	return Store.SaveWithoutAutoBackup()
}

func (m *mngAuthManager) registered() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state.Registered
}

func (m *mngAuthManager) register(username, password, confirmPassword string) error {
	username = normalizeUsername(username)
	if username == "" {
		return &mngHTTPError{Status: http.StatusBadRequest, Message: "username is required"}
	}
	if len([]rune(username)) > mngMaxUsernameLength {
		return &mngHTTPError{Status: http.StatusBadRequest, Message: "username is too long"}
	}
	if strings.TrimSpace(password) == "" {
		return &mngHTTPError{Status: http.StatusBadRequest, Message: "password is required"}
	}
	if len(password) < mngMinPasswordLength {
		return &mngHTTPError{Status: http.StatusBadRequest, Message: "password is too short"}
	}
	if len(password) > mngMaxPasswordLength {
		return &mngHTTPError{Status: http.StatusBadRequest, Message: "password is too long"}
	}
	if password != confirmPassword {
		return &mngHTTPError{Status: http.StatusBadRequest, Message: "password confirmation does not match"}
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}

	nowRFC3339 := time.Now().UTC().Format(time.RFC3339)
	newState := mngAuthState{
		Registered:   true,
		Username:     username,
		PasswordHash: string(hash),
		CreatedAt:    nowRFC3339,
		UpdatedAt:    nowRFC3339,
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Registered {
		return &mngHTTPError{Status: http.StatusForbidden, Message: "registration is closed"}
	}
	if err := persistMngAuthState(newState); err != nil {
		return err
	}
	m.state = newState
	m.sessions = make(map[string]mngSessionState)
	m.loginFailed = make(map[string]int)
	m.loginFrozenTill = make(map[string]time.Time)
	return nil
}

func (m *mngAuthManager) login(ip, username, password string) (string, mngSessionState, error) {
	username = normalizeUsername(username)
	if username == "" || strings.TrimSpace(password) == "" {
		return "", mngSessionState{}, &mngHTTPError{Status: http.StatusBadRequest, Message: "username and password are required"}
	}

	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanupExpiredLocked(now)

	if !m.state.Registered {
		return "", mngSessionState{}, &mngHTTPError{Status: http.StatusForbidden, Message: "account is not registered"}
	}

	if freezeUntil, blocked := m.loginFrozenTill[ip]; blocked && now.Before(freezeUntil) {
		return "", mngSessionState{}, &mngHTTPError{Status: http.StatusTooManyRequests, Message: "too many failed attempts, try again later"}
	}

	if username != m.state.Username || bcrypt.CompareHashAndPassword([]byte(m.state.PasswordHash), []byte(password)) != nil {
		failed := m.loginFailed[ip] + 1
		if failed >= mngLoginFailThreshold {
			m.loginFailed[ip] = 0
			m.loginFrozenTill[ip] = now.Add(mngLoginFreezeDuration)
			return "", mngSessionState{}, &mngHTTPError{Status: http.StatusTooManyRequests, Message: "too many failed attempts, try again later"}
		}
		m.loginFailed[ip] = failed
		return "", mngSessionState{}, &mngHTTPError{Status: http.StatusUnauthorized, Message: "invalid username or password"}
	}

	token, err := randomToken(32)
	if err != nil {
		return "", mngSessionState{}, err
	}
	state := mngSessionState{
		Username:  m.state.Username,
		ExpiresAt: now.Add(mngSessionTTL),
	}
	m.sessions[hashMngSessionToken(token)] = state
	delete(m.loginFailed, ip)
	delete(m.loginFrozenTill, ip)
	m.persistSessionsLocked(now)
	return token, state, nil
}

func (m *mngAuthManager) sessionByToken(token string) (mngSessionState, bool) {
	session, _, ok := m.resolveSession(token, false)
	return session, ok
}

func (m *mngAuthManager) resolveSession(token string, allowRefresh bool) (mngSessionState, bool, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return mngSessionState{}, false, false
	}

	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanupExpiredLocked(now)

	key := hashMngSessionToken(token)
	session, ok := m.sessions[key]
	if !ok {
		key = token
		session, ok = m.sessions[key]
	}
	if !ok {
		return mngSessionState{}, false, false
	}
	if now.After(session.ExpiresAt) {
		delete(m.sessions, key)
		m.persistSessionsLocked(now)
		return mngSessionState{}, false, false
	}
	refreshed := false
	if allowRefresh && session.ExpiresAt.Sub(now) <= mngSessionTTL-mngSessionRefreshWindow {
		session.ExpiresAt = now.Add(mngSessionTTL)
		m.sessions[key] = session
		m.persistSessionsLocked(now)
		refreshed = true
	}
	return session, refreshed, true
}

func (m *mngAuthManager) logoutToken(token string) {
	token = strings.TrimSpace(token)
	if token == "" {
		return
	}

	now := time.Now()
	m.mu.Lock()
	_, hadHash := m.sessions[hashMngSessionToken(token)]
	_, hadRaw := m.sessions[token]
	delete(m.sessions, hashMngSessionToken(token))
	delete(m.sessions, token)
	if hadHash || hadRaw {
		m.persistSessionsLocked(now)
	}
	m.mu.Unlock()
}

func (m *mngAuthManager) cleanupExpiredLocked(now time.Time) {
	for token, session := range m.sessions {
		if now.After(session.ExpiresAt) {
			delete(m.sessions, token)
		}
	}
	for ip, until := range m.loginFrozenTill {
		if now.After(until) {
			delete(m.loginFrozenTill, ip)
		}
	}
}

func extractMngSessionToken(r *http.Request) (string, error) {
	cookie, err := r.Cookie(mngSessionCookieName)
	if err != nil {
		return "", errors.New("missing mng session")
	}
	token := strings.TrimSpace(cookie.Value)
	if token == "" {
		return "", errors.New("missing mng session")
	}
	return token, nil
}

func currentMngSessionFromRequest(r *http.Request) (mngSessionState, string, error) {
	session, token, _, err := currentMngSessionWithRefresh(r, false)
	return session, token, err
}

func currentMngSessionWithRefresh(r *http.Request, allowRefresh bool) (mngSessionState, string, bool, error) {
	mgr, err := ensureMngAuthManager()
	if err != nil {
		return mngSessionState{}, "", false, err
	}

	token, err := extractMngSessionToken(r)
	if err != nil {
		return mngSessionState{}, "", false, err
	}

	session, refreshed, ok := mgr.resolveSession(token, allowRefresh)
	if !ok {
		return mngSessionState{}, "", false, errors.New("invalid or expired mng session")
	}
	return session, token, refreshed, nil
}

func setMngSessionCookie(w http.ResponseWriter, r *http.Request, token string, expiresAt time.Time) {
	maxAge := int(time.Until(expiresAt).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name:     mngSessionCookieName,
		Value:    token,
		Path:     "/mng",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
		MaxAge:   maxAge,
		Expires:  expiresAt,
	})
}

func clearMngSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     mngSessionCookieName,
		Value:    "",
		Path:     "/mng",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
	})
}

func writeMngError(w http.ResponseWriter, err error) {
	if httpErr, ok := err.(*mngHTTPError); ok {
		writeJSON(w, httpErr.Status, map[string]string{"error": httpErr.Message})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
}

func ResetMngAuthManagerForTest() {
	mngAuthInitMu.Lock()
	mngAuthInstance = nil
	mngAuthInitMu.Unlock()
	resetMngSetupTokenForTest()
}
