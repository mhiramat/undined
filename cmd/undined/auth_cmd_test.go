package main

import (
	"bytes"
	"encoding/json"
	"errors"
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
	"undined-go/internal/gmail"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func writeAuthTestConfig(t *testing.T, dir, dataDir, clientID, clientSecret, email string) string {
	t.Helper()
	confPath := filepath.Join(dir, "config.toml")
	content := fmt.Sprintf(`[general]
data_dir = %q

[gmail]
enabled = true
email = %q
client_id = %q
client_secret = %q
`, dataDir, email, clientID, clientSecret)
	if err := os.WriteFile(confPath, []byte(content), 0600); err != nil {
		t.Fatalf("os.WriteFile(%q) error = %v", confPath, err)
	}
	return confPath
}

func assertNoSecretLeak(t *testing.T, outputName, output string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(output, secret) {
			t.Errorf("%s leaked secret %q in output:\n%s", outputName, secret, output)
		}
	}
}

func extractAuthURLFromOutput(text string) string {
	for _, field := range strings.Fields(text) {
		if strings.HasPrefix(field, "http://") || strings.HasPrefix(field, "https://") {
			u, err := url.Parse(field)
			if err == nil && u.Query().Get("state") != "" && u.Query().Get("redirect_uri") != "" {
				return field
			}
		}
	}
	return ""
}

func TestAuthGmailLoginLoopback(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	dataDir := filepath.Join(tmpHome, ".local", "share", "undined")
	const (
		clientID     = "test-client-id.apps.googleusercontent.com"
		clientSecret = "super-secret-client-value"
		accessToken  = "ya29.secret-access-token-loopback"
		refreshToken = "1//secret-refresh-token-loopback"
		userEmail    = "dev@example.com"
	)

	confPath := writeAuthTestConfig(t, tmpHome, dataDir, clientID, clientSecret, userEmail)

	var oauthSrv *httptest.Server
	oauthSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm() error = %v", err)
			}
			if got := r.FormValue("grant_type"); got != "authorization_code" {
				t.Errorf("grant_type = %q, want authorization_code", got)
			}
			if got := r.FormValue("code"); got != "auth-code-loopback" {
				t.Errorf("code = %q, want auth-code-loopback", got)
			}
			if got := r.FormValue("client_id"); got != clientID {
				t.Errorf("client_id = %q, want %q", got, clientID)
			}
			if got := r.FormValue("client_secret"); got != clientSecret {
				t.Errorf("client_secret = %q, want %q", got, clientSecret)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"access_token":  accessToken,
				"refresh_token": refreshToken,
				"token_type":    "Bearer",
				"expires_in":    3600,
				"scope":         gmail.DefaultOAuthScope,
			}); err != nil {
				t.Errorf("Encode(/token) error = %v", err)
			}
		case "/profile":
			if got := r.Header.Get("Authorization"); got != "Bearer "+accessToken {
				t.Errorf("Authorization = %q, want Bearer %s", got, accessToken)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"emailAddress": userEmail,
			}); err != nil {
				t.Errorf("Encode(/profile) error = %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthSrv.Close()

	var stdout syncBuffer
	var stderr syncBuffer
	callbackErrCh := make(chan error, 1)

	deps := authCommandDeps{
		stdout:     &stdout,
		stderr:     &stderr,
		httpClient: oauthSrv.Client(),
		endpoints: gmail.Endpoints{
			AuthURL:    oauthSrv.URL + "/auth",
			TokenURL:   oauthSrv.URL + "/token",
			RevokeURL:  oauthSrv.URL + "/revoke",
			ProfileURL: oauthSrv.URL + "/profile",
		},
		openBrowser: func(authURL string) error {
			u, err := url.Parse(authURL)
			if err != nil {
				return err
			}
			q := u.Query()
			redirectURI := q.Get("redirect_uri")
			state := q.Get("state")
			go func() {
				cbURL := fmt.Sprintf("%s?code=%s&state=%s", redirectURI, url.QueryEscape("auth-code-loopback"), url.QueryEscape(state))
				resp, reqErr := http.Get(cbURL)
				if reqErr != nil {
					callbackErrCh <- reqErr
					return
				}
				// Best-effort close of loopback callback response body after status check.
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					callbackErrCh <- fmt.Errorf("callback status = %d, want 200", resp.StatusCode)
					return
				}
				callbackErrCh <- nil
			}()
			return nil
		},
	}

	code := runAuthCommandWithDeps([]string{"gmail", "login", "-C", confPath, "--timeout", "10s"}, deps)
	if code != 0 {
		t.Fatalf("runAuthCommandWithDeps(login) = %d, want 0; stderr=%s", code, stderr.String())
	}
	if cbErr := <-callbackErrCh; cbErr != nil {
		t.Fatalf("loopback callback failed: %v", cbErr)
	}

	tokenPath := filepath.Join(dataDir, constants.GmailOAuthTokenFileName)
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("os.Stat(%q) error = %v", tokenPath, err)
	}
	if gotPerm := info.Mode().Perm(); gotPerm != 0600 {
		t.Errorf("token file mode = %04o, want 0600", gotPerm)
	}

	store := gmail.NewTokenStore(dataDir, clientID, clientSecret, deps.endpoints, deps.httpClient)
	tok, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load() error = %v", err)
	}
	if tok.AccessToken != accessToken {
		t.Errorf("tok.AccessToken = %q, want %q", tok.AccessToken, accessToken)
	}
	if tok.RefreshToken != refreshToken {
		t.Errorf("tok.RefreshToken = %q, want %q", tok.RefreshToken, refreshToken)
	}
	if tok.Email != userEmail {
		t.Errorf("tok.Email = %q, want %q", tok.Email, userEmail)
	}

	out := stdout.String()
	errOut := stderr.String()
	wantDisplayPath := config.DisplayPath(tokenPath)
	if !strings.Contains(out, userEmail) {
		t.Errorf("stdout missing email %q:\n%s", userEmail, out)
	}
	if !strings.Contains(out, wantDisplayPath) {
		t.Errorf("stdout missing display path %q:\n%s", wantDisplayPath, out)
	}
	assertNoSecretLeak(t, "stdout", out, accessToken, refreshToken, clientSecret)
	assertNoSecretLeak(t, "stderr", errOut, accessToken, refreshToken, clientSecret)
}

func TestAuthGmailLoginNoBrowserManualStdin(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	dataDir := filepath.Join(tmpHome, "data")
	const (
		clientID     = "manual-client-id"
		clientSecret = "manual-client-secret-value"
		accessToken  = "ya29.manual-access-secret"
		refreshToken = "1//manual-refresh-secret"
		userEmail    = "dev@example.com"
	)

	confPath := writeAuthTestConfig(t, tmpHome, dataDir, clientID, clientSecret, userEmail)

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm() error = %v", err)
			}
			if got := r.FormValue("code"); got != "manual-code-456" {
				t.Errorf("code = %q, want manual-code-456", got)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"access_token":  accessToken,
				"refresh_token": refreshToken,
				"token_type":    "Bearer",
				"expires_in":    3600,
				"scope":         gmail.DefaultOAuthScope,
			}); err != nil {
				t.Errorf("Encode(/token) error = %v", err)
			}
		case "/profile":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"emailAddress": userEmail,
			}); err != nil {
				t.Errorf("Encode(/profile) error = %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthSrv.Close()

	stdinR, stdinW := io.Pipe()
	defer func() {
		// Best-effort pipe cleanup on test exit; stdinW may already be closed below.
		_ = stdinR.Close()
		_ = stdinW.Close()
	}()

	var stdout syncBuffer
	var stderr syncBuffer
	browserCalled := false

	deps := authCommandDeps{
		stdout:     &stdout,
		stderr:     &stderr,
		stdin:      stdinR,
		httpClient: oauthSrv.Client(),
		endpoints: gmail.Endpoints{
			AuthURL:    oauthSrv.URL + "/auth",
			TokenURL:   oauthSrv.URL + "/token",
			RevokeURL:  oauthSrv.URL + "/revoke",
			ProfileURL: oauthSrv.URL + "/profile",
		},
		openBrowser: func(string) error {
			browserCalled = true
			return errors.New("should not launch browser in --no-browser mode")
		},
	}

	pasteErrCh := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			authURL := extractAuthURLFromOutput(stdout.String())
			if authURL != "" {
				u, err := url.Parse(authURL)
				if err != nil {
					pasteErrCh <- err
					return
				}
				q := u.Query()
				pasted := fmt.Sprintf("%s?code=%s&state=%s\n", q.Get("redirect_uri"), url.QueryEscape("manual-code-456"), url.QueryEscape(q.Get("state")))
				if _, err := io.WriteString(stdinW, pasted); err != nil {
					pasteErrCh <- err
					return
				}
				if err := stdinW.Close(); err != nil {
					pasteErrCh <- err
					return
				}
				pasteErrCh <- nil
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		pasteErrCh <- errors.New("timed out waiting for authorization URL on stdout")
	}()

	code := runAuthCommandWithDeps([]string{"gmail", "login", "-C", confPath, "--no-browser", "--timeout", "10s"}, deps)
	if code != 0 {
		t.Fatalf("runAuthCommandWithDeps(login --no-browser) = %d, want 0; stderr=%s", code, stderr.String())
	}
	if pasteErr := <-pasteErrCh; pasteErr != nil {
		t.Fatalf("manual URL paste helper failed: %v", pasteErr)
	}
	if browserCalled {
		t.Errorf("openBrowser was called in --no-browser mode, want false")
	}

	tokenPath := filepath.Join(dataDir, constants.GmailOAuthTokenFileName)
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("os.Stat(%q) error = %v", tokenPath, err)
	}
	if gotPerm := info.Mode().Perm(); gotPerm != 0600 {
		t.Errorf("token file mode = %04o, want 0600", gotPerm)
	}

	out := stdout.String()
	errOut := stderr.String()
	if !strings.Contains(out, userEmail) {
		t.Errorf("stdout missing email %q:\n%s", userEmail, out)
	}
	if !strings.Contains(out, config.DisplayPath(tokenPath)) {
		t.Errorf("stdout missing display path %q:\n%s", config.DisplayPath(tokenPath), out)
	}
	assertNoSecretLeak(t, "stdout", out, accessToken, refreshToken, clientSecret)
	assertNoSecretLeak(t, "stderr", errOut, accessToken, refreshToken, clientSecret)
}

func TestAuthGmailStatusAndVerifyRefresh(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	dataDir := filepath.Join(tmpHome, "data")
	const (
		clientID        = "status-client-id"
		clientSecret    = "status-client-secret"
		expiredAccess   = "ya29.expired-access-secret"
		refreshedAccess = "ya29.refreshed-access-secret"
		refreshToken    = "1//status-refresh-secret"
		rotatedRefresh  = "1//status-rotated-refresh-secret"
		userEmail       = "dev@example.com"
	)

	confPath := writeAuthTestConfig(t, tmpHome, dataDir, clientID, clientSecret, userEmail)

	var refreshCalls int
	var rejectRefresh bool
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		refreshCalls++
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		if got := r.FormValue("grant_type"); got != "refresh_token" {
			t.Errorf("grant_type = %q, want refresh_token", got)
		}
		if got := r.FormValue("refresh_token"); got != refreshToken {
			t.Errorf("refresh_token = %q, want %q", got, refreshToken)
		}
		if rejectRefresh {
			w.WriteHeader(http.StatusBadRequest)
			if err := json.NewEncoder(w).Encode(map[string]any{
				"error":             "invalid_grant",
				"error_description": "Token has been revoked",
			}); err != nil {
				t.Errorf("Encode(/token error) error = %v", err)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"access_token":  refreshedAccess,
			"refresh_token": rotatedRefresh,
			"token_type":    "Bearer",
			"expires_in":    3600,
			"scope":         gmail.DefaultOAuthScope,
		}); err != nil {
			t.Errorf("Encode(/token) error = %v", err)
		}
	}))
	defer tokenSrv.Close()

	deps := authCommandDeps{
		httpClient: tokenSrv.Client(),
		endpoints: gmail.Endpoints{
			AuthURL:   tokenSrv.URL + "/auth",
			TokenURL:  tokenSrv.URL + "/token",
			RevokeURL: tokenSrv.URL + "/revoke",
		},
	}

	// 1. Missing token reports unauthenticated cleanly.
	var stdout, stderr bytes.Buffer
	deps.stdout = &stdout
	deps.stderr = &stderr
	code := runAuthCommandWithDeps([]string{"gmail", "status", "-C", confPath}, deps)
	if code != 0 {
		t.Fatalf("status(no token) = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Has token:     false") {
		t.Errorf("status(no token) stdout = %q, want Has token: false", stdout.String())
	}

	// 2. Persist expired access token with valid refresh token.
	store := gmail.NewTokenStore(dataDir, clientID, clientSecret, deps.endpoints, deps.httpClient)
	if err := store.Save(&gmail.StoredToken{
		AccessToken:  expiredAccess,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(-10 * time.Minute),
		Scope:        gmail.DefaultOAuthScope,
		Email:        userEmail,
	}); err != nil {
		t.Fatalf("store.Save() error = %v", err)
	}

	// 3. Status without --verify does not hit refresh endpoint and hides secrets.
	stdout.Reset()
	stderr.Reset()
	code = runAuthCommandWithDeps([]string{"gmail", "status", "-C", confPath}, deps)
	if code != 0 {
		t.Fatalf("status = %d, want 0; stderr=%s", code, stderr.String())
	}
	if refreshCalls != 0 {
		t.Errorf("refreshCalls without --verify = %d, want 0", refreshCalls)
	}
	wantDisplayPath := config.DisplayPath(store.Path())
	for _, wantSub := range []string{wantDisplayPath, "Has token:     true", "Authenticated: true", "Needs reauth:  false", userEmail, gmail.DefaultOAuthScope} {
		if !strings.Contains(stdout.String(), wantSub) {
			t.Errorf("status stdout missing %q:\n%s", wantSub, stdout.String())
		}
	}
	assertNoSecretLeak(t, "stdout", stdout.String(), expiredAccess, refreshToken, clientSecret)

	// 4. Status --verify refreshes expired token and never prints raw tokens.
	stdout.Reset()
	stderr.Reset()
	code = runAuthCommandWithDeps([]string{"gmail", "status", "-C", confPath, "--verify"}, deps)
	if code != 0 {
		t.Fatalf("status --verify = %d, want 0; stderr=%s", code, stderr.String())
	}
	if refreshCalls != 1 {
		t.Errorf("refreshCalls with --verify = %d, want 1", refreshCalls)
	}
	if !strings.Contains(stdout.String(), "Verified:      true") {
		t.Errorf("status --verify stdout missing Verified: true:\n%s", stdout.String())
	}
	assertNoSecretLeak(t, "stdout", stdout.String(), expiredAccess, refreshedAccess, refreshToken, rotatedRefresh, clientSecret)
	assertNoSecretLeak(t, "stderr", stderr.String(), expiredAccess, refreshedAccess, refreshToken, rotatedRefresh, clientSecret)

	reloaded, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load() after verify error = %v", err)
	}
	if reloaded.AccessToken != refreshedAccess {
		t.Errorf("reloaded.AccessToken = %q, want %q", reloaded.AccessToken, refreshedAccess)
	}

	// 5. Status --verify returns non-zero when refresh fails.
	if err := store.Save(&gmail.StoredToken{
		AccessToken:  expiredAccess,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(-10 * time.Minute),
		Scope:        gmail.DefaultOAuthScope,
		Email:        userEmail,
	}); err != nil {
		t.Fatalf("store.Save(expired) error = %v", err)
	}
	rejectRefresh = true
	stdout.Reset()
	stderr.Reset()
	code = runAuthCommandWithDeps([]string{"gmail", "status", "-C", confPath, "--verify"}, deps)
	if code == 0 {
		t.Fatalf("status --verify with revoked grant = 0, want non-zero")
	}
	if !strings.Contains(stderr.String(), "verification failed") {
		t.Errorf("stderr = %q, want verification failed message", stderr.String())
	}
	assertNoSecretLeak(t, "stdout", stdout.String(), expiredAccess, refreshToken, clientSecret)
	assertNoSecretLeak(t, "stderr", stderr.String(), expiredAccess, refreshToken, clientSecret)
}

func TestAuthGmailLogoutRevokeAndNoRevoke(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	dataDir := filepath.Join(tmpHome, "data")
	const (
		accessToken  = "ya29.logout-access-secret"
		refreshToken = "1//logout-refresh-secret"
	)
	confPath := writeAuthTestConfig(t, tmpHome, dataDir, "logout-client-id", "logout-client-secret", "dev@example.com")

	var revokeCalls int
	var lastRevokedToken string
	revokeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/revoke" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.RawQuery != "" {
			t.Errorf("revoke query = %q, want empty (token must be in POST body)", r.URL.RawQuery)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		revokeCalls++
		lastRevokedToken = r.PostForm.Get("token")
		w.WriteHeader(http.StatusOK)
	}))
	defer revokeSrv.Close()

	var stdout, stderr bytes.Buffer
	deps := authCommandDeps{
		stdout:     &stdout,
		stderr:     &stderr,
		httpClient: revokeSrv.Client(),
		endpoints: gmail.Endpoints{
			RevokeURL: revokeSrv.URL + "/revoke",
		},
	}

	store := gmail.NewTokenStore(dataDir, "", "", deps.endpoints, deps.httpClient)
	if err := store.Save(&gmail.StoredToken{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("store.Save() error = %v", err)
	}

	// 1. Default logout revokes token via POST body and deletes local file.
	code := runAuthCommandWithDeps([]string{"gmail", "logout", "-C", confPath}, deps)
	if code != 0 {
		t.Fatalf("logout = %d, want 0; stderr=%s", code, stderr.String())
	}
	if revokeCalls != 1 {
		t.Errorf("revokeCalls = %d, want 1", revokeCalls)
	}
	if lastRevokedToken != refreshToken {
		t.Errorf("revoked token = %q, want %q", lastRevokedToken, refreshToken)
	}
	if _, err := os.Stat(store.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("token file still exists after logout (err=%v)", err)
	}
	if !strings.Contains(stdout.String(), config.DisplayPath(store.Path())) {
		t.Errorf("logout stdout missing display path:\n%s", stdout.String())
	}
	assertNoSecretLeak(t, "stdout", stdout.String(), accessToken, refreshToken)
	assertNoSecretLeak(t, "stderr", stderr.String(), accessToken, refreshToken)

	// 2. Logout when no token exists succeeds cleanly.
	stdout.Reset()
	stderr.Reset()
	code = runAuthCommandWithDeps([]string{"gmail", "logout", "-C", confPath}, deps)
	if code != 0 {
		t.Fatalf("logout(missing) = %d, want 0; stderr=%s", code, stderr.String())
	}

	// 3. Logout with --no-revoke skips remote revocation and deletes local file.
	if err := store.Save(&gmail.StoredToken{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("store.Save(2) error = %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runAuthCommandWithDeps([]string{"gmail", "logout", "-C", confPath, "--no-revoke"}, deps)
	if code != 0 {
		t.Fatalf("logout --no-revoke = %d, want 0; stderr=%s", code, stderr.String())
	}
	if revokeCalls != 1 {
		t.Errorf("revokeCalls after --no-revoke = %d, want 1", revokeCalls)
	}
	if _, err := os.Stat(store.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("token file still exists after --no-revoke (err=%v)", err)
	}
}

func TestAuthCommandHelpAndValidation(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{
			name:     "no_args_shows_auth_help",
			args:     nil,
			wantCode: 0,
			wantOut:  "Usage: undined auth",
		},
		{
			name:     "help_subcommand_shows_auth_help",
			args:     []string{"help"},
			wantCode: 0,
			wantOut:  "Usage: undined auth",
		},
		{
			name:     "gmail_without_subcommand_shows_gmail_help",
			args:     []string{"gmail"},
			wantCode: 0,
			wantOut:  "Usage: undined auth gmail",
		},
		{
			name:     "unknown_provider_fails",
			args:     []string{"imap"},
			wantCode: 1,
			wantErr:  `unknown auth provider "imap"`,
		},
		{
			name:     "unknown_gmail_subcommand_fails",
			args:     []string{"gmail", "refresh"},
			wantCode: 1,
			wantErr:  `unknown gmail auth subcommand "refresh"`,
		},
		{
			name:     "invalid_port_fails",
			args:     []string{"gmail", "login", "--port", "70000"},
			wantCode: 1,
			wantErr:  "invalid loopback port",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runAuthCommandWithDeps(tc.args, authCommandDeps{
				stdout: &stdout,
				stderr: &stderr,
			})
			if code != tc.wantCode {
				t.Errorf("exit code = %d, want %d; stdout=%q stderr=%q", code, tc.wantCode, stdout.String(), stderr.String())
			}
			if tc.wantOut != "" && !strings.Contains(stdout.String(), tc.wantOut) {
				t.Errorf("stdout = %q, want substring %q", stdout.String(), tc.wantOut)
			}
			if tc.wantErr != "" && !strings.Contains(stderr.String(), tc.wantErr) {
				t.Errorf("stderr = %q, want substring %q", stderr.String(), tc.wantErr)
			}
		})
	}
}

func TestResolveLoopbackEndpointsFromEnv(t *testing.T) {
	t.Run("accepts_valid_loopback_urls", func(t *testing.T) {
		t.Setenv("UNDINED_GMAIL_AUTH_URL", "http://127.0.0.1:18080/oauth/auth")
		t.Setenv("UNDINED_GMAIL_TOKEN_URL", "http://localhost:18080/oauth/token")
		t.Setenv("UNDINED_GMAIL_REVOKE_URL", "https://[::1]:18443/oauth/revoke")
		t.Setenv("UNDINED_GMAIL_PROFILE_URL", "")

		ep, err := (authCommandDeps{}).resolvedEndpoints()
		if err != nil {
			t.Fatalf("resolvedEndpoints() unexpected error = %v", err)
		}
		if ep.AuthURL != "http://127.0.0.1:18080/oauth/auth" ||
			ep.TokenURL != "http://localhost:18080/oauth/token" ||
			ep.RevokeURL != "https://[::1]:18443/oauth/revoke" ||
			ep.ProfileURL != "" {
			t.Errorf("unexpected endpoints: %+v", ep)
		}
	})

	rejectCases := []struct {
		name   string
		envKey string
		val    string
	}{
		{name: "non_loopback_host", envKey: "UNDINED_GMAIL_TOKEN_URL", val: "https://attacker.example/oauth/token"},
		{name: "credentialed_url", envKey: "UNDINED_GMAIL_TOKEN_URL", val: "http://user:pass@127.0.0.1:8080/oauth/token"},
		{name: "non_http_scheme", envKey: "UNDINED_GMAIL_AUTH_URL", val: "ftp://127.0.0.1:8080/oauth/auth"},
		{name: "opaque_url", envKey: "UNDINED_GMAIL_PROFILE_URL", val: "http:127.0.0.1/profile"},
		{name: "malformed_url", envKey: "UNDINED_GMAIL_REVOKE_URL", val: "://bad-url"},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("UNDINED_GMAIL_AUTH_URL", "")
			t.Setenv("UNDINED_GMAIL_TOKEN_URL", "")
			t.Setenv("UNDINED_GMAIL_REVOKE_URL", "")
			t.Setenv("UNDINED_GMAIL_PROFILE_URL", "")
			t.Setenv(tc.envKey, tc.val)

			if _, err := (authCommandDeps{}).resolvedEndpoints(); err == nil {
				t.Fatalf("resolvedEndpoints() with %s=%q = nil error, want rejection", tc.envKey, tc.val)
			}
		})
	}
}

func TestAuthGmailMCPFlagUsesSeparateTokenAndReadOnlyScope(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	customMCPToken := filepath.Join(tmpDir, "mcp-tokens", "agent_token.json")
	confPath := filepath.Join(tmpDir, "config.toml")

	const (
		mcpClientID     = "mcp-agent-client-id"
		mcpClientSecret = "mcp-agent-client-secret"
		mcpAccess       = "mcp-access-token-secret"
		mcpRefresh      = "mcp-refresh-token-secret"
	)

	var seenScope string
	var revokeCalls int
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.Form.Get("client_id") != mcpClientID || r.Form.Get("client_secret") != mcpClientSecret {
				http.Error(w, "invalid client credentials", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			// Mock HTTP test server response; encoding a static map cannot fail.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  mcpAccess,
				"refresh_token": mcpRefresh,
				"token_type":    "Bearer",
				"expires_in":    3600,
				"scope":         gmail.MCPReadOnlyOAuthScope,
			})
		case "/profile":
			w.Header().Set("Content-Type", "application/json")
			// Mock HTTP test server response; encoding a static map cannot fail.
			_ = json.NewEncoder(w).Encode(map[string]any{"emailAddress": "dev@example.com"})
		case "/revoke":
			revokeCalls++
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthSrv.Close()

	cfgContent := fmt.Sprintf(`[general]
data_dir = %q
maildir_path = %q
db_path = %q

[gmail]
enabled = true
email = "dev@example.com"
client_id = "human-client-id"
client_secret = "human-client-secret"
mcp_token_file = %q
mcp_client_id = %q
mcp_client_secret = %q
`, dataDir, filepath.Join(dataDir, "maildir"), filepath.Join(dataDir, "undined.db"), customMCPToken, mcpClientID, mcpClientSecret)
	if err := os.WriteFile(confPath, []byte(cfgContent), 0600); err != nil {
		t.Fatalf("WriteFile(config.toml) failed: %v", err)
	}

	endpoints := gmail.Endpoints{
		AuthURL:    oauthSrv.URL + "/auth",
		TokenURL:   oauthSrv.URL + "/token",
		RevokeURL:  oauthSrv.URL + "/revoke",
		ProfileURL: oauthSrv.URL + "/profile",
	}

	var stdout, stderr bytes.Buffer
	deps := authCommandDeps{
		stdout:     &stdout,
		stderr:     &stderr,
		endpoints:  endpoints,
		httpClient: oauthSrv.Client(),
		openBrowser: func(authURL string) error {
			parsed, err := url.Parse(authURL)
			if err != nil {
				return err
			}
			seenScope = parsed.Query().Get("scope")
			redirectURI := parsed.Query().Get("redirect_uri")
			state := parsed.Query().Get("state")
			go func() {
				cbURL := fmt.Sprintf("%s?code=mcp-auth-code&state=%s", redirectURI, url.QueryEscape(state))
				resp, getErr := oauthSrv.Client().Get(cbURL)
				if getErr == nil {
					// Callback response body is unused; best-effort close in test helper.
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
	}

	// 1. Login with --mcp writes to customMCPToken with gmail.readonly scope and leaves human token untouched.
	code := runAuthCommandWithDeps([]string{"gmail", "login", "--mcp", "-C", confPath}, deps)
	if code != 0 {
		t.Fatalf("login --mcp = %d, want 0; stderr=%s", code, stderr.String())
	}
	if seenScope != gmail.MCPReadOnlyOAuthScope {
		t.Errorf("OAuth scope = %q, want %q", seenScope, gmail.MCPReadOnlyOAuthScope)
	}
	if _, err := os.Stat(customMCPToken); err != nil {
		t.Fatalf("expected MCP token file at %s, stat error = %v", customMCPToken, err)
	}
	humanTokenPath := filepath.Join(dataDir, constants.GmailOAuthTokenFileName)
	if _, err := os.Stat(humanTokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("human token file %s should not be created by --mcp login (err=%v)", humanTokenPath, err)
	}

	// 2. Status with --mcp reports authenticated and gmail.readonly scope.
	stdout.Reset()
	stderr.Reset()
	code = runAuthCommandWithDeps([]string{"gmail", "status", "--mcp", "--verify", "-C", confPath}, deps)
	if code != 0 {
		t.Fatalf("status --mcp --verify = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), gmail.MCPReadOnlyOAuthScope) || !strings.Contains(stdout.String(), "Verified:      true") {
		t.Errorf("status --mcp stdout unexpected:\n%s", stdout.String())
	}

	// 3. Logout with --mcp revokes and deletes customMCPToken.
	stdout.Reset()
	stderr.Reset()
	code = runAuthCommandWithDeps([]string{"gmail", "logout", "--mcp", "-C", confPath}, deps)
	if code != 0 {
		t.Fatalf("logout --mcp = %d, want 0; stderr=%s", code, stderr.String())
	}
	if revokeCalls != 1 {
		t.Errorf("revokeCalls = %d, want 1", revokeCalls)
	}
	if _, err := os.Stat(customMCPToken); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("customMCPToken still exists after logout --mcp (err=%v)", err)
	}
}
