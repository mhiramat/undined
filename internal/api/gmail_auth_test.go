package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/events"
	"undined-go/internal/gmail"
	"undined-go/internal/imap"
	"undined-go/internal/security"
	"undined-go/internal/service"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
)

type mockGmailOAuthServer struct {
	server *httptest.Server
	URL    string

	mu            sync.Mutex
	clientID      string
	clientSecret  string
	email         string
	accessToken   string
	refreshToken  string
	revokeCalls   int
	revokedTokens []string
}

func newMockGmailOAuthServer(t *testing.T, clientID, clientSecret, email, accessToken, refreshToken string) *mockGmailOAuthServer {
	t.Helper()
	m := &mockGmailOAuthServer{
		clientID:     clientID,
		clientSecret: clientSecret,
		email:        email,
		accessToken:  accessToken,
		refreshToken: refreshToken,
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	m.URL = m.server.URL
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockGmailOAuthServer) endpoints() gmail.Endpoints {
	return gmail.Endpoints{
		AuthURL:    m.URL + "/oauth/auth",
		TokenURL:   m.URL + "/oauth/token",
		RevokeURL:  m.URL + "/oauth/revoke",
		ProfileURL: m.URL + "/gmail/v1/users/me/profile",
	}
}

func (m *mockGmailOAuthServer) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/oauth/auth":
		q := r.URL.Query()
		redirectURI := q.Get("redirect_uri")
		state := q.Get("state")
		if redirectURI == "" || state == "" {
			http.Error(w, "missing redirect_uri or state", http.StatusBadRequest)
			return
		}
		target := redirectURI + "?code=" + url.QueryEscape("mock-auth-code-123") + "&state=" + url.QueryEscape(state)
		http.Redirect(w, r, target, http.StatusFound)
	case "/oauth/token":
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		cid := m.clientID
		csec := m.clientSecret
		atok := m.accessToken
		rtok := m.refreshToken
		m.mu.Unlock()
		if r.FormValue("client_id") != cid || r.FormValue("client_secret") != csec {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  atok,
			"refresh_token": rtok,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"scope":         gmail.DefaultOAuthScope,
		})
	case "/gmail/v1/users/me/profile":
		m.mu.Lock()
		atok := m.accessToken
		email := m.email
		m.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+atok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"emailAddress": email,
			"historyId":    "1000",
		})
	case "/oauth/revoke":
		_ = r.ParseForm()
		m.mu.Lock()
		m.revokeCalls++
		m.revokedTokens = append(m.revokedTokens, r.PostForm.Get("token"))
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	default:
		http.NotFound(w, r)
	}
}

func setupGmailAPITestServer(t *testing.T, configure func(cfg *config.Config), oauthSrv *mockGmailOAuthServer) (*Server, *httptest.Server, string, *gmail.TokenStore) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	sec, err := security.NewSecurityManager("127.0.0.1", 8080, tmpDir)
	if err != nil {
		t.Fatalf("NewSecurityManager failed: %v", err)
	}

	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tmpDir
	cfg.General.DBPath = dbPath
	cfg.General.MaildirPath = filepath.Join(tmpDir, "maildir")
	cfg.General.LogFile = filepath.Join(tmpDir, "undined.log")
	cfg.General.PIDFile = filepath.Join(tmpDir, "undined.pid")
	// Isolate test from any real ~/.config/undined/gmail_credentials.json on the host.
	cfg.Gmail.CredentialsFile = ""
	if configure != nil {
		configure(cfg)
	}

	var endpoints gmail.Endpoints
	var httpClient *http.Client
	if oauthSrv != nil {
		endpoints = oauthSrv.endpoints()
		httpClient = oauthSrv.server.Client()
	}

	cid, csec, _ := cfg.Gmail.ResolveClientCredentials()
	tokenStore := gmail.NewTokenStore(tmpDir, cid, csec, endpoints, httpClient)
	gmailClient := gmail.NewClient(tokenStore, httpClient)
	if oauthSrv != nil {
		gmailClient.SetBaseURL(oauthSrv.URL + "/gmail/v1")
	}
	var gmailPoller *gmail.Poller
	if cfg.Gmail.Enabled {
		gmailPoller = gmail.NewPoller(cfg, store, db, gmailClient, nil)
	}

	hub := events.NewHub()
	pub := service.NewEventPublisher(hub)
	msgSvc := service.NewMessageService(cfg, db, store, nil, nil, pub)
	srv := NewServerWithDeps(Dependencies{
		Config:          cfg,
		DB:              db,
		Maildir:         store,
		Security:        sec,
		Gmail:           gmailPoller,
		GmailTokenStore: tokenStore,
		GmailEndpoints:  endpoints,
		GmailHTTPClient: httpClient,
		Events:          hub,
		Messages:        msgSvc,
	})
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	sec.AllowedOrigins[ts.URL] = struct{}{}
	return srv, ts, sec.Token, tokenStore
}

type sseEvent struct {
	Event string
	Data  string
}

func readSSEEvents(t *testing.T, body io.Reader, ch chan<- sseEvent, stop <-chan struct{}) {
	t.Helper()
	scanner := bufio.NewScanner(body)
	var curEvent string
	var dataLines []string
	for scanner.Scan() {
		select {
		case <-stop:
			return
		default:
		}
		line := scanner.Text()
		if line == "" {
			if curEvent != "" || len(dataLines) > 0 {
				select {
				case ch <- sseEvent{Event: curEvent, Data: strings.Join(dataLines, "\n")}:
				case <-stop:
					return
				}
			}
			curEvent = ""
			dataLines = nil
			continue
		}
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
}

func TestGmailAuthStatusAndConfigNeverLeakSecrets(t *testing.T) {
	const (
		secretClientID     = "cid-gmail-api-test"
		secretClientSecret = "super-secret-client-secret-999"
		secretAccess       = "ya29.super-secret-access-token-888"
		secretRefresh      = "1//super-secret-refresh-token-777"
	)

	// 1. Disabled state
	_, tsDisabled, tokDisabled, _ := setupGmailAPITestServer(t, func(cfg *config.Config) {
		cfg.IMAP.Enabled = true
		cfg.Gmail.Enabled = false
	}, nil)

	req, _ := http.NewRequest(http.MethodGet, tsDisabled.URL+"/api/config", nil)
	req.Header.Set("Authorization", "Bearer "+tokDisabled)
	resp, err := tsDisabled.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /api/config failed: %v", err)
	}
	rawCfgBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/config status = %d, want 200", resp.StatusCode)
	}
	if strings.Contains(string(rawCfgBody), `"sync_labels":null`) {
		t.Fatalf("GET /api/config returned null sync_labels: %s", string(rawCfgBody))
	}

	var cfgJSON map[string]any
	if err := json.Unmarshal(rawCfgBody, &cfgJSON); err != nil {
		t.Fatalf("unmarshal /api/config failed: %v", err)
	}
	if cfgJSON["imap_enabled"] != true {
		t.Errorf("imap_enabled = %v, want true", cfgJSON["imap_enabled"])
	}
	gmailMap, ok := cfgJSON["gmail"].(map[string]any)
	if !ok {
		t.Fatalf("config.gmail missing or wrong type: %T", cfgJSON["gmail"])
	}
	if gmailMap["auth_state"] != "disabled" || gmailMap["enabled"] != false {
		t.Errorf("disabled config.gmail = %#v", gmailMap)
	}

	// 2. Enabled without credentials -> unconfigured
	_, tsUnconf, tokUnconf, _ := setupGmailAPITestServer(t, func(cfg *config.Config) {
		cfg.Gmail.Enabled = true
		cfg.Gmail.SyncLabels = nil
	}, nil)
	req, _ = http.NewRequest(http.MethodGet, tsUnconf.URL+"/api/auth/gmail/status", nil)
	req.Header.Set("Authorization", "Bearer "+tokUnconf)
	resp, err = tsUnconf.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /api/auth/gmail/status failed: %v", err)
	}
	bodyUnconf, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(bodyUnconf), `"auth_state":"unconfigured"`) {
		t.Errorf("expected auth_state=unconfigured, got: %s", string(bodyUnconf))
	}
	if !strings.Contains(string(bodyUnconf), `"sync_labels":[]`) {
		t.Errorf("expected non-null empty sync_labels array, got: %s", string(bodyUnconf))
	}

	// 3. Enabled with credentials + stored token -> never leaks secrets
	oauthSrv := newMockGmailOAuthServer(t, secretClientID, secretClientSecret, "dev@kernel.org", secretAccess, secretRefresh)
	_, tsAuth, tokAuth, store := setupGmailAPITestServer(t, func(cfg *config.Config) {
		cfg.Gmail.Enabled = true
		cfg.Gmail.UseForSend = true
		cfg.Gmail.Email = "dev@kernel.org"
		cfg.Gmail.ClientID = secretClientID
		cfg.Gmail.ClientSecret = secretClientSecret
		cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX"}
	}, oauthSrv)

	if err := store.Save(&gmail.StoredToken{
		AccessToken:  secretAccess,
		RefreshToken: secretRefresh,
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "dev@kernel.org",
	}); err != nil {
		t.Fatalf("store.Save failed: %v", err)
	}

	for _, endpoint := range []string{"/api/config", "/api/auth/gmail/status"} {
		r, _ := http.NewRequest(http.MethodGet, tsAuth.URL+endpoint, nil)
		r.Header.Set("Authorization", "Bearer "+tokAuth)
		res, err := tsAuth.Client().Do(r)
		if err != nil {
			t.Fatalf("GET %s failed: %v", endpoint, err)
		}
		raw, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		sRaw := string(raw)
		for _, secret := range []string{secretClientSecret, secretAccess, secretRefresh, "client_secret", "access_token", "refresh_token"} {
			if strings.Contains(sRaw, secret) {
				t.Errorf("%s leaked %q in payload: %s", endpoint, secret, sRaw)
			}
		}
		if !strings.Contains(sRaw, `"auth_state":"authenticated"`) {
			t.Errorf("%s expected auth_state=authenticated, got: %s", endpoint, sRaw)
		}
	}
}

func TestGmailAuthStartCallbackAndLogoutSSE(t *testing.T) {
	const (
		cid   = "cid-start-flow"
		csec  = "secret-start-flow"
		email = "dev@kernel.org"
		atok  = "ya29.async-flow-access"
		rtok  = "1//async-flow-refresh"
	)
	oauthSrv := newMockGmailOAuthServer(t, cid, csec, email, atok, rtok)
	_, ts, authToken, store := setupGmailAPITestServer(t, func(cfg *config.Config) {
		cfg.Gmail.Enabled = true
		cfg.Gmail.Email = email
		cfg.Gmail.ClientID = cid
		cfg.Gmail.ClientSecret = csec
		cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX"}
	}, oauthSrv)

	// Connect SSE listener
	sseReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+authToken)
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq = sseReq.WithContext(sseCtx)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/events failed: %v", err)
	}
	defer sseResp.Body.Close()

	evCh := make(chan sseEvent, 16)
	stopRead := make(chan struct{})
	defer close(stopRead)
	go readSSEEvents(t, sseResp.Body, evCh, stopRead)

	// Drain initial connected event if any
	select {
	case <-evCh:
	case <-time.After(300 * time.Millisecond):
	}

	// Verify cookie-authenticated POST without Content-Type: application/json is rejected (415)
	cookieReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/start", bytes.NewReader([]byte("{}")))
	cookieReq.Header.Set("Origin", ts.URL)
	cookieReq.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: authToken})
	cookieResp, err := ts.Client().Do(cookieReq)
	if err != nil {
		t.Fatalf("POST without Content-Type failed: %v", err)
	}
	_ = cookieResp.Body.Close()
	if cookieResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("POST without Content-Type status = %d, want 415", cookieResp.StatusCode)
	}

	// Start async OAuth flow using cookie + Content-Type: application/json + empty body
	startReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/start", nil)
	startReq.Header.Set("Origin", ts.URL)
	startReq.Header.Set("Content-Type", "application/json")
	startReq.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: authToken})
	startResp, err := ts.Client().Do(startReq)
	if err != nil {
		t.Fatalf("POST /api/auth/gmail/start failed: %v", err)
	}
	startBody, _ := io.ReadAll(startResp.Body)
	_ = startResp.Body.Close()
	if startResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/auth/gmail/start status = %d, body=%s", startResp.StatusCode, string(startBody))
	}

	var startRes struct {
		Status       string `json:"status"`
		AuthURL      string `json:"auth_url"`
		ExpiresInSec int    `json:"expires_in_sec"`
	}
	if err := json.Unmarshal(startBody, &startRes); err != nil {
		t.Fatalf("unmarshal start response failed: %v", err)
	}
	if startRes.Status != "ok" || startRes.AuthURL == "" || startRes.ExpiresInSec <= 0 {
		t.Fatalf("unexpected start response: %+v", startRes)
	}

	// While pending, status endpoint reports auth_in_progress
	stReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/auth/gmail/status", nil)
	stReq.Header.Set("Authorization", "Bearer "+authToken)
	stResp, err := ts.Client().Do(stReq)
	if err != nil {
		t.Fatalf("GET status while in progress failed: %v", err)
	}
	var inProg GmailAuthStatus
	if err := json.NewDecoder(stResp.Body).Decode(&inProg); err != nil {
		_ = stResp.Body.Close()
		t.Fatalf("decode status while in progress failed: %v", err)
	}
	_ = stResp.Body.Close()
	if inProg.AuthState != "auth_in_progress" {
		t.Errorf("AuthState while pending = %q, want auth_in_progress", inProg.AuthState)
	}

	// Trigger browser redirect to mock OAuth server -> loopback callback
	cbResp, err := oauthSrv.server.Client().Get(startRes.AuthURL)
	if err != nil {
		t.Fatalf("GET auth_url failed: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("callback redirect chain status = %d, want 200", cbResp.StatusCode)
	}

	// Wait for SSE auth.gmail_updated -> authenticated
	waitForGmailSSE := func(wantState string) GmailAuthStatus {
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-evCh:
				if ev.Event != "auth.gmail_updated" {
					continue
				}
				var st GmailAuthStatus
				if err := json.Unmarshal([]byte(ev.Data), &st); err != nil {
					t.Fatalf("unmarshal SSE auth.gmail_updated failed: %v (%s)", err, ev.Data)
				}
				for _, secret := range []string{csec, atok, rtok} {
					if strings.Contains(ev.Data, secret) {
						t.Errorf("SSE leaked secret %q: %s", secret, ev.Data)
					}
				}
				if st.AuthState == wantState {
					return st
				}
			case <-deadline:
				t.Fatalf("timed out waiting for auth.gmail_updated with auth_state=%q", wantState)
				return GmailAuthStatus{}
			}
		}
	}

	authedStatus := waitForGmailSSE("authenticated")
	if authedStatus.AuthenticatedEmail != email {
		t.Errorf("AuthenticatedEmail = %q, want %q", authedStatus.AuthenticatedEmail, email)
	}
	if _, err := store.Load(); err != nil {
		t.Fatalf("expected persisted token after callback, got: %v", err)
	}

	// Logout -> revokes token, deletes local token, emits auth.gmail_updated (unauthenticated)
	logoutReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/logout", bytes.NewReader([]byte(`{}`)))
	logoutReq.Header.Set("Origin", ts.URL)
	logoutReq.Header.Set("Content-Type", "application/json")
	logoutReq.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: authToken})
	logoutResp, err := ts.Client().Do(logoutReq)
	if err != nil {
		t.Fatalf("POST /api/auth/gmail/logout failed: %v", err)
	}
	var logoutSnap GmailAuthStatus
	if err := json.NewDecoder(logoutResp.Body).Decode(&logoutSnap); err != nil {
		_ = logoutResp.Body.Close()
		t.Fatalf("decode logout response failed: %v", err)
	}
	_ = logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("logout status = %d, want 200", logoutResp.StatusCode)
	}
	if logoutSnap.AuthState != "unauthenticated" {
		t.Errorf("logout AuthState = %q, want unauthenticated", logoutSnap.AuthState)
	}

	waitForGmailSSE("unauthenticated")

	oauthSrv.mu.Lock()
	revCalls := oauthSrv.revokeCalls
	revTokens := append([]string(nil), oauthSrv.revokedTokens...)
	oauthSrv.mu.Unlock()
	if revCalls != 1 || len(revTokens) != 1 || revTokens[0] != rtok {
		t.Errorf("revokeCalls=%d revokedTokens=%v, want 1 call with refresh token", revCalls, revTokens)
	}
	if st := store.Status(); st.HasToken {
		t.Errorf("expected token deleted after logout, got %+v", st)
	}
}

func TestGmailAuthAccessLogRedactsCodeAndState(t *testing.T) {
	srv, ts, authToken, _ := setupGmailAPITestServer(t, nil, nil)
	var logBuf bytes.Buffer
	srv.SetLogWriter(&logBuf)

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/auth/gmail/status?code=secret-code-123&state=secret-state-456", nil)
	req.Header.Set("Authorization", "Bearer "+authToken)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	_ = resp.Body.Close()

	logs := logBuf.String()
	if strings.Contains(logs, "secret-code-123") || strings.Contains(logs, "secret-state-456") {
		t.Errorf("access log leaked OAuth code/state: %s", logs)
	}
	if !strings.Contains(logs, "code=REDACTED") || !strings.Contains(logs, "state=REDACTED") {
		t.Errorf("expected code=REDACTED and state=REDACTED in logs, got: %s", logs)
	}
}

func TestGmailAuthCallbackErrorAndNoRevokeLogout(t *testing.T) {
	const (
		cid   = "cid-err-flow"
		csec  = "secret-err-flow"
		email = "dev@kernel.org"
		atok  = "ya29.err-flow-access"
		rtok  = "1//err-flow-refresh"
	)
	oauthSrv := newMockGmailOAuthServer(t, cid, csec, email, atok, rtok)
	_, ts, authToken, store := setupGmailAPITestServer(t, func(cfg *config.Config) {
		cfg.Gmail.Enabled = true
		cfg.Gmail.Email = email
		cfg.Gmail.ClientID = cid
		cfg.Gmail.ClientSecret = csec
	}, oauthSrv)

	sseReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+authToken)
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseResp, err := ts.Client().Do(sseReq.WithContext(sseCtx))
	if err != nil {
		t.Fatalf("GET /api/events failed: %v", err)
	}
	defer sseResp.Body.Close()
	evCh := make(chan sseEvent, 16)
	stopRead := make(chan struct{})
	defer close(stopRead)
	go readSSEEvents(t, sseResp.Body, evCh, stopRead)

	// 1. Start flow and deliver an error=access_denied callback directly to redirect_uri
	startReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/start", bytes.NewReader([]byte(`{}`)))
	startReq.Header.Set("Authorization", "Bearer "+authToken)
	startReq.Header.Set("Content-Type", "application/json")
	startResp, err := ts.Client().Do(startReq)
	if err != nil {
		t.Fatalf("start failed: %v", err)
	}
	var startRes struct {
		AuthURL string `json:"auth_url"`
	}
	if err := json.NewDecoder(startResp.Body).Decode(&startRes); err != nil {
		_ = startResp.Body.Close()
		t.Fatalf("decode start response failed: %v", err)
	}
	_ = startResp.Body.Close()

	u, err := url.Parse(startRes.AuthURL)
	if err != nil {
		t.Fatalf("url.Parse(auth_url) failed: %v", err)
	}
	cbURL := u.Query().Get("redirect_uri") + "?error=access_denied&state=" + url.QueryEscape(u.Query().Get("state"))
	cbResp, err := ts.Client().Get(cbURL)
	if err != nil {
		t.Fatalf("callback error GET failed: %v", err)
	}
	_ = cbResp.Body.Close()

	// Wait for SSE auth.gmail_updated reporting last_error
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-evCh:
			if ev.Event != "auth.gmail_updated" {
				continue
			}
			var st GmailAuthStatus
			if err := json.Unmarshal([]byte(ev.Data), &st); err != nil {
				t.Fatalf("unmarshal SSE failed: %v", err)
			}
			if strings.Contains(st.LastError, "access_denied") {
				goto checkedErr
			}
		case <-deadline:
			t.Fatal("timed out waiting for auth.gmail_updated with access_denied last_error")
		}
	}
checkedErr:

	// 2. Save a token and logout with {"no_revoke": true}; revoke endpoint must NOT be called.
	if err := store.Save(&gmail.StoredToken{
		AccessToken:  atok,
		RefreshToken: rtok,
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
		Email:        email,
	}); err != nil {
		t.Fatalf("store.Save failed: %v", err)
	}

	logoutReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/logout", bytes.NewReader([]byte(`{"no_revoke":true}`)))
	logoutReq.Header.Set("Authorization", "Bearer "+authToken)
	logoutReq.Header.Set("Content-Type", "application/json")
	logoutResp, err := ts.Client().Do(logoutReq)
	if err != nil {
		t.Fatalf("logout no_revoke failed: %v", err)
	}
	var snap GmailAuthStatus
	if err := json.NewDecoder(logoutResp.Body).Decode(&snap); err != nil {
		_ = logoutResp.Body.Close()
		t.Fatalf("decode logout response failed: %v", err)
	}
	_ = logoutResp.Body.Close()
	if snap.LastError != "" || snap.AuthState != "unauthenticated" {
		t.Errorf("logout snap = %+v, want empty last_error and unauthenticated", snap)
	}
	oauthSrv.mu.Lock()
	revCalls := oauthSrv.revokeCalls
	oauthSrv.mu.Unlock()
	if revCalls != 0 {
		t.Errorf("revokeCalls with no_revoke=true = %d, want 0", revCalls)
	}

	// 3. Logout followed by another /api/auth/gmail/start must succeed, whereas CancelGmailOAuth closes start with 503.
	reStartReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/start", bytes.NewReader([]byte(`{}`)))
	reStartReq.Header.Set("Authorization", "Bearer "+authToken)
	reStartReq.Header.Set("Content-Type", "application/json")
	reStartResp, err := ts.Client().Do(reStartReq)
	if err != nil {
		t.Fatalf("start after logout failed: %v", err)
	}
	_ = reStartResp.Body.Close()
	if reStartResp.StatusCode != http.StatusOK {
		t.Fatalf("start after logout status = %d, want 200", reStartResp.StatusCode)
	}
}

func TestGmailAuthStartSanitizesCredentialErrorAndHonorsShutdownClose(t *testing.T) {
	const leakedCmd = "secret-vault-command --token=should-not-appear"
	srv, ts, authToken, _ := setupGmailAPITestServer(t, func(cfg *config.Config) {
		cfg.Gmail.Enabled = true
		cfg.Gmail.ClientID = "cid-bad-cmd"
		cfg.Gmail.ClientSecretCmd = leakedCmd
	}, nil)

	// 1. Failing ResolveClientCredentials must not echo client_secret_cmd text.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/start", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Authorization", "Bearer "+authToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("start failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if strings.Contains(string(body), leakedCmd) {
		t.Errorf("error body leaked client_secret_cmd: %s", string(body))
	}

	// 2. After CancelGmailOAuth (shutdown), /api/auth/gmail/start returns 503 Service Unavailable.
	srv.Config.Gmail.ClientSecretCmd = ""
	srv.Config.Gmail.ClientSecret = "valid-secret"
	srv.CancelGmailOAuth()

	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/start", bytes.NewReader([]byte(`{}`)))
	req2.Header.Set("Authorization", "Bearer "+authToken)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := ts.Client().Do(req2)
	if err != nil {
		t.Fatalf("start after CancelGmailOAuth failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("start after CancelGmailOAuth status = %d, want 503", resp2.StatusCode)
	}
}

func TestGmailAuthNoStoreHeadersAndStatusDoesNotExecuteClientSecretCmd(t *testing.T) {
	markerDir := t.TempDir()
	marker := filepath.Join(markerDir, "cmd-executed.marker")

	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	sec, err := security.NewSecurityManager("127.0.0.1", 8080, tmpDir)
	if err != nil {
		t.Fatalf("NewSecurityManager failed: %v", err)
	}
	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tmpDir
	cfg.Gmail.Enabled = true
	cfg.Gmail.ClientID = "cid-no-cmd"
	cfg.Gmail.ClientSecretCmd = "touch " + marker

	srv := NewServerWithDeps(Dependencies{
		Config:   cfg,
		DB:       db,
		Maildir:  store,
		Security: sec,
		Events:   events.NewHub(),
	})
	ts := httptest.NewServer(srv.Router())
	defer ts.Close()

	// 1. GET /api/auth/gmail/status must NOT execute client_secret_cmd and must include Cache-Control: no-store.
	stReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/auth/gmail/status", nil)
	stReq.Header.Set("Authorization", "Bearer "+sec.Token)
	stResp, err := ts.Client().Do(stReq)
	if err != nil {
		t.Fatalf("GET /api/auth/gmail/status failed: %v", err)
	}
	var statusSnap GmailAuthStatus
	if err := json.NewDecoder(stResp.Body).Decode(&statusSnap); err != nil {
		_ = stResp.Body.Close()
		t.Fatalf("decode status failed: %v", err)
	}
	_ = stResp.Body.Close()

	if cc := stResp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("/api/auth/gmail/status Cache-Control = %q, want no-store", cc)
	}
	if !statusSnap.HasCredentials || statusSnap.AuthState != "unauthenticated" {
		t.Errorf("statusSnap = %+v, want HasCredentials=true AuthState=unauthenticated", statusSnap)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("GET /api/auth/gmail/status executed client_secret_cmd! marker exists: %v", err)
	}

	// 2. /api/auth/gmail/start and /api/auth/gmail/logout also set Cache-Control: no-store.
	srv.Config.Gmail.ClientSecretCmd = ""
	srv.Config.Gmail.ClientSecret = "secret"
	startReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/start", bytes.NewReader([]byte(`{}`)))
	startReq.Header.Set("Authorization", "Bearer "+sec.Token)
	startReq.Header.Set("Content-Type", "application/json")
	startResp, err := ts.Client().Do(startReq)
	if err != nil {
		t.Fatalf("POST /api/auth/gmail/start failed: %v", err)
	}
	_ = startResp.Body.Close()
	if cc := startResp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("/api/auth/gmail/start Cache-Control = %q, want no-store", cc)
	}

	logoutReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/logout", bytes.NewReader([]byte(`{"no_revoke":true}`)))
	logoutReq.Header.Set("Authorization", "Bearer "+sec.Token)
	logoutReq.Header.Set("Content-Type", "application/json")
	logoutResp, err := ts.Client().Do(logoutReq)
	if err != nil {
		t.Fatalf("POST /api/auth/gmail/logout failed: %v", err)
	}
	_ = logoutResp.Body.Close()
	if cc := logoutResp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("/api/auth/gmail/logout Cache-Control = %q, want no-store", cc)
	}
}

func TestGmailAuthConcurrentStartAndShutdown(t *testing.T) {
	srv, ts, authToken, _ := setupGmailAPITestServer(t, func(cfg *config.Config) {
		cfg.Gmail.Enabled = true
		cfg.Gmail.ClientID = "cid-race"
		cfg.Gmail.ClientSecret = "csec-race"
	}, nil)

	var wg sync.WaitGroup
	statuses := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/gmail/start", bytes.NewReader([]byte(`{}`)))
			req.Header.Set("Authorization", "Bearer "+authToken)
			req.Header.Set("Content-Type", "application/json")
			resp, err := ts.Client().Do(req)
			if err != nil {
				statuses <- 0
				return
			}
			_ = resp.Body.Close()
			statuses <- resp.StatusCode
		}()
	}

	time.Sleep(5 * time.Millisecond)
	srv.CancelGmailOAuth()
	wg.Wait()
	close(statuses)

	for code := range statuses {
		if code != http.StatusOK && code != http.StatusServiceUnavailable {
			t.Errorf("concurrent start during shutdown returned status %d, want 200 or 503", code)
		}
	}
	if srv.isGmailOAuthActive() {
		t.Errorf("isGmailOAuthActive() = true after CancelGmailOAuth(), want false")
	}
}

func TestServerSyncerGmailFallbackAndSetIMAPPreservesCoordinator(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tmpDir
	cfg.Gmail.Enabled = true
	cfg.Gmail.ClientID = "cid"
	cfg.Gmail.ClientSecret = "csec"
	cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX"}

	var modifyCalls, trashCalls int
	var callMu sync.Mutex
	gmailAPISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callMu.Lock()
		defer callMu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/modify"):
			modifyCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/trash"):
			trashCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gmailAPISrv.Close()

	tokStore := gmail.NewTokenStore(tmpDir, "cid", "csec", gmail.Endpoints{}, gmailAPISrv.Client())
	if err := tokStore.Save(&gmail.StoredToken{
		AccessToken:  "test-token",
		RefreshToken: "test-refresh",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("tokStore.Save() error = %v", err)
	}
	gmailClient := gmail.NewClient(tokStore, gmailAPISrv.Client())
	gmailClient.SetBaseURL(gmailAPISrv.URL)
	gmailPoller := gmail.NewPoller(cfg, store, db, gmailClient, nil)

	// 1. NewServerWithDeps falls back to deps.Gmail when Syncer and IMAP are nil.
	srvGmailOnly := NewServerWithDeps(Dependencies{
		Config:  cfg,
		DB:      db,
		Maildir: store,
		Gmail:   gmailPoller,
	})
	if srvGmailOnly.syncer() != gmailPoller || srvGmailOnly.Syncer != gmailPoller {
		t.Fatalf("NewServerWithDeps Gmail fallback syncer = %v, want %v", srvGmailOnly.syncer(), gmailPoller)
	}

	// 2. SetIMAP preserves MultiProviderCoordinator as Syncer and MessageService's IMAPSyncer/Hydrator/Trasher.
	coord := service.NewMultiProviderCoordinator(cfg, db, nil, gmailPoller)
	msgSvc := service.NewMessageService(cfg, db, store, nil, coord, service.NoOpEventPublisher{})
	srvCoord := NewServerWithDeps(Dependencies{
		Config:   cfg,
		DB:       db,
		Maildir:  store,
		Gmail:    gmailPoller,
		Syncer:   coord,
		Messages: msgSvc,
	})

	newIMAP := imap.NewPoller(cfg, store, db)
	srvCoord.SetIMAP(newIMAP)

	if srvCoord.Syncer != coord {
		t.Fatalf("SetIMAP overwrote coordinator Syncer: got %T, want *service.MultiProviderCoordinator", srvCoord.Syncer)
	}

	// Verify MessageService still delegates Gmail flag updates and trash through the coordinator (not LiveIMAPSyncer).
	gmailFolder, err := db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	msgID, err := db.UpsertMessage(database.MessageRecord{
		MessageID:  "coord-preserve@kernel.org",
		FolderID:   gmailFolder.ID,
		GmailMsgID: "gm-coord-1",
		IsRead:     false,
	})
	if err != nil {
		t.Fatalf("UpsertMessage() error = %v", err)
	}
	if _, err := msgSvc.SetRead(fmt.Sprintf("%d", msgID), true); err != nil {
		t.Fatalf("msgSvc.SetRead() error = %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		callMu.Lock()
		mc := modifyCalls
		callMu.Unlock()
		if mc >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := msgSvc.DeleteMessage(fmt.Sprintf("%d", msgID)); err != nil {
		t.Fatalf("msgSvc.DeleteMessage() error = %v", err)
	}
	callMu.Lock()
	mc, tc := modifyCalls, trashCalls
	callMu.Unlock()
	if mc < 1 || tc < 1 {
		t.Errorf("coordinator calls after SetIMAP: modifyCalls=%d trashCalls=%d, want >=1 each", mc, tc)
	}
}
