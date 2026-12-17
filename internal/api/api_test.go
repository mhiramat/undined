package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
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
	"undined-go/internal/imap"
	"undined-go/internal/patchwork"
	"undined-go/internal/security"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
	"undined-go/internal/translate"
)

func setupTestAPIServer(t *testing.T) (*Server, *database.Database, string, string) {
	t.Helper()
	tmpDir, err := os.MkdirTemp("", "undined-api-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}

	dbPath := filepath.Join(tmpDir, "test.db")
	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("Failed to init database: %v", err)
	}

	mailPath := filepath.Join(tmpDir, "Mail")
	store := maildir.NewMaildirStore(mailPath)

	sec, err := security.NewSecurityManager("127.0.0.1", 8080, tmpDir)
	if err != nil {
		t.Fatalf("Failed to init security manager: %v", err)
	}

	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tmpDir
	cfg.General.MaildirPath = mailPath
	cfg.General.DBPath = dbPath
	cfg.General.LogFile = filepath.Join(tmpDir, "undined.log")
	cfg.General.PIDFile = filepath.Join(tmpDir, "undined.pid")

	frontendDir := filepath.Join(tmpDir, "frontend")
	_ = os.MkdirAll(filepath.Join(frontendDir, "src"), 0755)
	_ = os.WriteFile(filepath.Join(frontendDir, "index.html"), []byte("<html><body>Undine UI</body></html>"), 0644)

	imapPoller := imap.NewPoller(cfg, store, db)
	server := NewServer(cfg, db, store, sec, imapPoller, nil, nil, nil, nil, nil, frontendDir)
	return server, db, sec.Token, tmpDir
}

func TestSecurityMiddlewareAndAuth(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.SetSMTP(smtp.NewClient(server.Config, server.Maildir, db))
	server.Security.AddAllowedHosts([]string{"penguin.linux.test"})

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := ts.Client()

	// 1. Unauthenticated request to /api/folders should be 401
	req, _ := http.NewRequest("GET", ts.URL+"/api/folders", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Expected 401 Unauthorized, got %d", resp.StatusCode)
	}

	// 2. Authenticated request with Bearer token to /api/folders should be 200
	req, _ = http.NewRequest("GET", ts.URL+"/api/folders", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected 200 OK, got %d", resp.StatusCode)
	}

	// 3. DNS rebinding rejection: invalid Host header should be 403
	req, _ = http.NewRequest("GET", ts.URL+"/api/folders", nil)
	req.Host = "malicious.attacker.com"
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("Expected 403 Forbidden for bad Host, got %d", resp.StatusCode)
	}

	// 4. CSRF origin rejection on POST
	req, _ = http.NewRequest("POST", ts.URL+"/api/composer/preview-quote", strings.NewReader("{}"))
	req.Header.Set("Origin", "http://evil-site.com")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("Expected 403 Forbidden for bad Origin, got %d", resp.StatusCode)
	}

	// 5. CSRF Referer rejection when Origin header is omitted
	req, _ = http.NewRequest("POST", ts.URL+"/api/composer/preview-quote", strings.NewReader("{}"))
	req.Header.Set("Referer", "http://evil-site.com/attack.html")
	req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("Expected 403 Forbidden for bad Referer without Origin, got %d", resp.StatusCode)
	}

	// 6. Cookie-authenticated POST without Origin or Referer should be rejected (403)
	req, _ = http.NewRequest("POST", ts.URL+"/api/composer/preview-quote", strings.NewReader("{}"))
	req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("Expected 403 Forbidden for cookie-authenticated POST missing Origin and Referer, got %d", resp.StatusCode)
	}

	// 7. Cross-port localhost CSRF POST with SameSite cookie must be rejected (403)
	req, err = http.NewRequest(http.MethodPost, ts.URL+"/api/composer/preview-quote", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req.Header.Set("Origin", "http://127.0.0.1:3000")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("POST with cross-port localhost Origin: got status %d, want %d", resp.StatusCode, http.StatusForbidden)
	}

	// 8. Cookie-authenticated POST with non-JSON Content-Type (simple request CSRF) must be rejected (415)
	req, err = http.NewRequest(http.MethodPost, ts.URL+"/api/composer/preview-quote", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req.Header.Set("Origin", "http://127.0.0.1:8080")
	req.Header.Set("Content-Type", "text/plain")
	req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("POST with text/plain cookie auth: got status %d, want %d", resp.StatusCode, http.StatusUnsupportedMediaType)
	}

	// 9. Cookie-authenticated POST with exact Origin and application/json should pass security middleware
	req, err = http.NewRequest(http.MethodPost, ts.URL+"/api/addresses/collect", nil)
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req.Header.Set("Origin", "http://127.0.0.1:8080")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("POST with exact Origin and JSON Content-Type: got status %d, want %d", resp.StatusCode, http.StatusOK)
	}

	// 10. SSH port-forwarded request (Host=127.0.0.1:18080, matching Origin & Sec-Fetch-Site: same-origin) succeeds
	req, err = http.NewRequest(http.MethodPost, ts.URL+"/api/addresses/collect", nil)
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req.Host = "127.0.0.1:18080"
	req.Header.Set("Origin", "http://127.0.0.1:18080")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	_ = resp.Body.Close() // best-effort close of test HTTP response body
	if resp.StatusCode != http.StatusOK {
		t.Errorf("SSH forwarded POST with matching Host/Origin: got status %d, want %d", resp.StatusCode, http.StatusOK)
	}

	// 11. Cross-port CSRF against SSH port-forwarded Host (Origin=:3000 vs Host=:18080) is rejected (403)
	req, err = http.NewRequest(http.MethodPost, ts.URL+"/api/addresses/collect", nil)
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req.Host = "127.0.0.1:18080"
	req.Header.Set("Origin", "http://127.0.0.1:3000")
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	_ = resp.Body.Close() // best-effort close of test HTTP response body
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-port CSRF against forwarded Host: got status %d, want %d", resp.StatusCode, http.StatusForbidden)
	}

	// 12. ChromeOS VM host (penguin.linux.test) registered before serving is allowed across arbitrary forwarded ports
	req, err = http.NewRequest(http.MethodPost, ts.URL+"/api/addresses/collect", nil)
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req.Host = "penguin.linux.test:18080"
	req.Header.Set("Origin", "http://penguin.linux.test:18080")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	_ = resp.Body.Close() // best-effort close of test HTTP response body
	if resp.StatusCode != http.StatusOK {
		t.Errorf("ChromeOS VM forwarded POST: got status %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

func TestIndexAndLoginFlow(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.SetSMTP(smtp.NewClient(server.Config, server.Maildir, db))

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	// Disallow auto-redirect to inspect 302 responses
	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Unauthenticated GET / should render login HTML (status 401)
	resp, err := ts.Client().Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Expected 401 for unauth GET /, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "UndineD") {
		t.Errorf("Expected UndineD login HTML, got %s", string(body))
	}

	// 2. GET /?token=<valid_token> should redirect to / with session cookie
	resp, err = noRedirectClient.Get(ts.URL + "/?token=" + token)
	if err != nil {
		t.Fatalf("GET /?token=... failed: %v", err)
	}
	if resp.StatusCode != http.StatusFound {
		t.Errorf("Expected 302 Redirect for valid token URL, got %d", resp.StatusCode)
	}
	var sessionCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == constants.SessionCookieName {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil || sessionCookie.Value != token {
		t.Fatalf("Expected session cookie set to token, got %v", sessionCookie)
	}

	// 3. GET / with session cookie should serve frontend/index.html (200 OK)
	req, _ := http.NewRequest("GET", ts.URL+"/", nil)
	req.AddCookie(sessionCookie)
	resp, err = ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET / with cookie failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected 200 OK for cookie authenticated GET /, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "Undine UI") {
		t.Errorf("Expected frontend index HTML, got %s", string(body))
	}
}

func TestBootstrapAuthFlow(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Invalid Host must be rejected (403) BEFORE bootstrap consumption.
	nonceHostTest, err := server.Bootstrap.Issue(DefaultBootstrapTTL)
	if err != nil {
		t.Fatalf("Bootstrap.Issue failed: %v", err)
	}
	badHostReq, err := http.NewRequest(http.MethodGet, ts.URL+"/?bootstrap="+nonceHostTest, nil)
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	badHostReq.Host = "malicious.attacker.com"
	badHostResp, err := noRedirectClient.Do(badHostReq)
	if err != nil {
		t.Fatalf("bad host request failed: %v", err)
	}
	badHostResp.Body.Close()
	if badHostResp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad Host GET /?bootstrap=... status = %d, want %d", badHostResp.StatusCode, http.StatusForbidden)
	}

	// Token issued above must still be unconsumed and valid for legitimate Host.
	validResp, err := noRedirectClient.Get(ts.URL + "/?bootstrap=" + nonceHostTest)
	if err != nil {
		t.Fatalf("GET /?bootstrap=... failed: %v", err)
	}
	validResp.Body.Close()
	if validResp.StatusCode != http.StatusFound {
		t.Fatalf("GET /?bootstrap=... status = %d, want %d", validResp.StatusCode, http.StatusFound)
	}
	if loc := validResp.Header.Get("Location"); loc != "/" {
		t.Errorf("redirect Location = %q, want \"/\"", loc)
	}

	var sessionCookie *http.Cookie
	for _, c := range validResp.Cookies() {
		if c.Name == constants.SessionCookieName {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil {
		t.Fatalf("expected session cookie %q to be set", constants.SessionCookieName)
	}
	if sessionCookie.Value != token {
		t.Errorf("session cookie value mismatch")
	}
	if !sessionCookie.HttpOnly {
		t.Errorf("session cookie HttpOnly = false, want true")
	}
	if sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie SameSite = %v, want SameSiteStrictMode", sessionCookie.SameSite)
	}
	if sessionCookie.Path != "/" {
		t.Errorf("session cookie Path = %q, want \"/\"", sessionCookie.Path)
	}

	// 2. Subsequent authenticated API call with session cookie succeeds (200 OK).
	apiReq, err := http.NewRequest(http.MethodGet, ts.URL+"/api/folders", nil)
	if err != nil {
		t.Fatalf("http.NewRequest(/api/folders) failed: %v", err)
	}
	apiReq.AddCookie(sessionCookie)
	apiResp, err := ts.Client().Do(apiReq)
	if err != nil {
		t.Fatalf("GET /api/folders failed: %v", err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusOK {
		t.Errorf("GET /api/folders with bootstrap cookie status = %d, want %d", apiResp.StatusCode, http.StatusOK)
	}

	// 3. Replaying the exact same bootstrap token returns 401 Unauthorized and sets no cookie.
	replayResp, err := noRedirectClient.Get(ts.URL + "/?bootstrap=" + nonceHostTest)
	if err != nil {
		t.Fatalf("replay GET /?bootstrap=... failed: %v", err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("replay GET /?bootstrap=... status = %d, want %d", replayResp.StatusCode, http.StatusUnauthorized)
	}
	for _, c := range replayResp.Cookies() {
		if c.Name == constants.SessionCookieName {
			t.Errorf("replay response must not set session cookie")
		}
	}

	// 4. Empty or invalid bootstrap parameter returns 401 without falling back to cookie.
	for _, q := range []string{"/?bootstrap=", "/?bootstrap=invalid-nonce"} {
		badReq, err := http.NewRequest(http.MethodGet, ts.URL+q, nil)
		if err != nil {
			t.Fatalf("http.NewRequest(%q) failed: %v", q, err)
		}
		badReq.AddCookie(sessionCookie)
		badResp, err := noRedirectClient.Do(badReq)
		if err != nil {
			t.Fatalf("GET %s failed: %v", q, err)
		}
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s status = %d, want %d", q, badResp.StatusCode, http.StatusUnauthorized)
		}
	}

	// 5. Expired bootstrap token returns 401 Unauthorized.
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	server.Bootstrap.now = func() time.Time { return now }
	expNonce, err := server.Bootstrap.Issue(10 * time.Second)
	if err != nil {
		t.Fatalf("Issue expired test token failed: %v", err)
	}
	now = now.Add(11 * time.Second)
	expResp, err := noRedirectClient.Get(ts.URL + "/?bootstrap=" + expNonce)
	if err != nil {
		t.Fatalf("expired GET /?bootstrap=... failed: %v", err)
	}
	expResp.Body.Close()
	if expResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expired GET /?bootstrap=... status = %d, want %d", expResp.StatusCode, http.StatusUnauthorized)
	}

	// 6. Legacy ?token= and Bearer authorization remain unaffected.
	legacyResp, err := noRedirectClient.Get(ts.URL + "/?token=" + token)
	if err != nil {
		t.Fatalf("legacy GET /?token=... failed: %v", err)
	}
	legacyResp.Body.Close()
	if legacyResp.StatusCode != http.StatusFound {
		t.Errorf("legacy GET /?token=... status = %d, want %d", legacyResp.StatusCode, http.StatusFound)
	}

	bearerReq, err := http.NewRequest(http.MethodGet, ts.URL+"/api/folders", nil)
	if err != nil {
		t.Fatalf("http.NewRequest(/api/folders) failed: %v", err)
	}
	bearerReq.Header.Set("Authorization", "Bearer "+token)
	bearerResp, err := ts.Client().Do(bearerReq)
	if err != nil {
		t.Fatalf("Bearer GET /api/folders failed: %v", err)
	}
	bearerResp.Body.Close()
	if bearerResp.StatusCode != http.StatusOK {
		t.Errorf("Bearer GET /api/folders status = %d, want %d", bearerResp.StatusCode, http.StatusOK)
	}

	// 7. POST /api/auth/bootstrap requires Bearer auth (rejects cookie-only CSRF/browser requests).
	cookieIssueReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/bootstrap", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("http.NewRequest(cookie /api/auth/bootstrap) failed: %v", err)
	}
	cookieIssueReq.Header.Set("Origin", "http://127.0.0.1:8080")
	cookieIssueReq.Header.Set("Content-Type", "application/json")
	cookieIssueReq.AddCookie(sessionCookie)
	cookieIssueResp, err := noRedirectClient.Do(cookieIssueReq)
	if err != nil {
		t.Fatalf("cookie POST /api/auth/bootstrap failed: %v", err)
	}
	cookieIssueResp.Body.Close()
	if cookieIssueResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("cookie-only POST /api/auth/bootstrap status = %d, want %d", cookieIssueResp.StatusCode, http.StatusUnauthorized)
	}

	bearerIssueReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/bootstrap", nil)
	if err != nil {
		t.Fatalf("http.NewRequest(bearer /api/auth/bootstrap) failed: %v", err)
	}
	bearerIssueReq.Header.Set("Authorization", "Bearer "+token)
	bearerIssueResp, err := noRedirectClient.Do(bearerIssueReq)
	if err != nil {
		t.Fatalf("bearer POST /api/auth/bootstrap failed: %v", err)
	}
	defer bearerIssueResp.Body.Close()
	if bearerIssueResp.StatusCode != http.StatusOK {
		t.Fatalf("bearer POST /api/auth/bootstrap status = %d, want %d", bearerIssueResp.StatusCode, http.StatusOK)
	}
	if cc := bearerIssueResp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("POST /api/auth/bootstrap Cache-Control = %q, want no-store", cc)
	}
	var issuePayload struct {
		BootstrapToken string `json:"bootstrap_token"`
		TTLSeconds     int    `json:"ttl_seconds"`
	}
	if err := json.NewDecoder(bearerIssueResp.Body).Decode(&issuePayload); err != nil {
		t.Fatalf("decode /api/auth/bootstrap response failed: %v", err)
	}
	if len(issuePayload.BootstrapToken) != 64 {
		t.Errorf("bootstrap_token length = %d, want 64", len(issuePayload.BootstrapToken))
	}
	if issuePayload.TTLSeconds != int(DefaultBootstrapTTL/time.Second) {
		t.Errorf("ttl_seconds = %d, want %d", issuePayload.TTLSeconds, int(DefaultBootstrapTTL/time.Second))
	}

	exchangeResp, err := noRedirectClient.Get(ts.URL + "/?bootstrap=" + issuePayload.BootstrapToken)
	if err != nil {
		t.Fatalf("GET /?bootstrap= from API failed: %v", err)
	}
	exchangeResp.Body.Close()
	if exchangeResp.StatusCode != http.StatusFound {
		t.Errorf("GET /?bootstrap= from API status = %d, want %d", exchangeResp.StatusCode, http.StatusFound)
	}
}

func TestSecurityHeadersAndExternalFontsOption(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	// Use an index.html with <head> to verify external font link injection
	indexPath := filepath.Join(server.FrontendDir, "index.html")
	if err := os.WriteFile(indexPath, []byte("<!DOCTYPE html><html><head><title>Undine</title></head><body>UI</body></html>"), 0600); err != nil {
		t.Fatalf("os.WriteFile(index.html) failed: %v", err)
	}

	ts := httptest.NewServer(server.Router())
	defer ts.Close()
	client := ts.Client()

	checkCommonHeaders := func(t *testing.T, resp *http.Response, path string) {
		t.Helper()
		if got, want := resp.Header.Get("X-Content-Type-Options"), "nosniff"; got != want {
			t.Errorf("%s X-Content-Type-Options = %q, want %q", path, got, want)
		}
		if got, want := resp.Header.Get("X-Frame-Options"), "DENY"; got != want {
			t.Errorf("%s X-Frame-Options = %q, want %q", path, got, want)
		}
		if got, want := resp.Header.Get("Referrer-Policy"), "no-referrer"; got != want {
			t.Errorf("%s Referrer-Policy = %q, want %q", path, got, want)
		}
	}

	// 1. Default (allow_external_fonts = false): no external font hosts in CSP or HTML
	for _, path := range []string{"/", "/login"} {
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatalf("http.NewRequest(%s) failed: %v", path, err)
		}
		if path == "/" {
			req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("io.ReadAll(%s) failed: %v", path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s status = %d, want %d", path, resp.StatusCode, http.StatusOK)
		}

		checkCommonHeaders(t, resp, path)
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("%s CSP = %q, want script-src 'self' and frame-ancestors 'none'", path, csp)
		}
		if strings.Contains(csp, "fonts.googleapis.com") || strings.Contains(csp, "fonts.gstatic.com") {
			t.Errorf("%s CSP with allow_external_fonts=false unexpectedly allows external fonts: %q", path, csp)
		}
		if strings.Contains(string(body), "fonts.googleapis.com") {
			t.Errorf("%s HTML with allow_external_fonts=false unexpectedly includes Google Fonts link", path)
		}
	}

	// 2. API endpoint receives strict default-src 'none' CSP and common headers
	apiReq, err := http.NewRequest(http.MethodGet, ts.URL+"/api/config", nil)
	if err != nil {
		t.Fatalf("http.NewRequest(/api/config) failed: %v", err)
	}
	apiReq.Header.Set("Authorization", "Bearer "+token)
	apiResp, err := client.Do(apiReq)
	if err != nil {
		t.Fatalf("GET /api/config failed: %v", err)
	}
	apiBody, err := io.ReadAll(apiResp.Body)
	apiResp.Body.Close()
	if err != nil {
		t.Fatalf("io.ReadAll(/api/config) failed: %v", err)
	}
	checkCommonHeaders(t, apiResp, "/api/config")
	if got := apiResp.Header.Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'none'") {
		t.Errorf("/api/config CSP = %q, want default-src 'none'", got)
	}
	var cfgPayload map[string]any
	if err := json.Unmarshal(apiBody, &cfgPayload); err != nil {
		t.Fatalf("json.Unmarshal(/api/config) failed: %v", err)
	}
	if got, ok := cfgPayload["allow_external_fonts"].(bool); !ok || got {
		t.Errorf("/api/config allow_external_fonts = %v (present=%v), want false", got, ok)
	}

	// 3. Opt-in (allow_external_fonts = true): Google Fonts permitted in CSP and injected into HTML
	server.Config.General.AllowExternalFonts = true
	for _, path := range []string{"/", "/login"} {
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatalf("http.NewRequest(%s) failed: %v", path, err)
		}
		if path == "/" {
			req.AddCookie(&http.Cookie{Name: constants.SessionCookieName, Value: token})
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("io.ReadAll(%s) failed: %v", path, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s status = %d, want %d", path, resp.StatusCode, http.StatusOK)
		}

		checkCommonHeaders(t, resp, path)
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "https://fonts.googleapis.com") || !strings.Contains(csp, "https://fonts.gstatic.com") {
			t.Errorf("%s CSP with allow_external_fonts=true = %q, want Google Fonts origins", path, csp)
		}
		if !strings.Contains(string(body), "https://fonts.googleapis.com/css2?family=JetBrains+Mono") {
			t.Errorf("%s HTML with allow_external_fonts=true missing Google Fonts stylesheet link", path)
		}
	}
}

func TestFolderAndMessageEndpoints(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.SetSMTP(smtp.NewClient(server.Config, server.Maildir, db))

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := ts.Client()

	// Create test folder and message
	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("Failed to create folder: %v", err)
	}

	testEml := []byte("Message-ID: <patch-api-101@kernel.org>\n" +
		"From: Kernel Developer <dev@example.com>\n" +
		"To: linux-trace@vger.kernel.org\n" +
		"Subject: [PATCH] tracing: Fix probe\n" +
		"Date: Sat, 17 Oct 2026 12:00:00 +0000\n\n" +
		"--- a/kernel/trace.c\n+++ b/kernel/trace.c\n@@ -1,3 +1,3 @@\n-old\n+new\n")

	emlPath := filepath.Join(tmpDir, "msg.eml")
	_ = os.WriteFile(emlPath, testEml, 0644)
	msgID, err := mailstore.New(db, nil).IndexEmailFile(folder.ID, emlPath)
	if err != nil {
		t.Fatalf("Failed to index message: %v", err)
	}

	// 1. GET /api/messages?folder_id=...
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages?folder_id=%d", ts.URL, folder.ID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/messages failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
	}

	var msgs []*database.Message
	_ = json.NewDecoder(resp.Body).Decode(&msgs)
	if len(msgs) != 1 || msgs[0].Subject != "[PATCH] tracing: Fix probe" {
		t.Errorf("Unexpected messages list: %v", msgs)
	}

	// 2. GET /api/messages/{id}
	req, _ = http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d", ts.URL, msgID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/messages/{id} failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
	}

	var detail map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&detail)
	if detail["message"] == nil {
		t.Errorf("Missing message in detail response: %v", detail)
	}

	// 3. Comments CRUD
	commentPayload := `{"file_path": "kernel/trace.c", "line_no": 2, "side": "new", "text": "Check this lock"}`
	req, _ = http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/comments", ts.URL, msgID), strings.NewReader(commentPayload))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("POST comment failed: %v", err)
	}
	var postCommentRes struct {
		Success bool           `json:"success"`
		Comment map[string]any `json:"comment"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&postCommentRes)
	if !postCommentRes.Success || postCommentRes.Comment == nil || postCommentRes.Comment["text"] != "Check this lock" {
		t.Fatalf("Unexpected POST comment response: %v", postCommentRes)
	}

	req, _ = http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d/comments", ts.URL, msgID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET comments failed: %v", err)
	}
	var getCommentsRes struct {
		MessageID string           `json:"message_id"`
		Comments  []map[string]any `json:"comments"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&getCommentsRes)
	if len(getCommentsRes.Comments) != 1 || getCommentsRes.Comments[0]["text"] != "Check this lock" {
		t.Errorf("Unexpected comments response: %v", getCommentsRes)
	}

	// 4. Comment on DESCRIPTION
	descPayload := `{"file": "description", "line_no": 1, "side": "new", "text": "Commit title review"}`
	req, _ = http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/comments", ts.URL, msgID), strings.NewReader(descPayload))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("POST description comment failed: %v", err)
	}
	var descCommentRes struct {
		Success bool           `json:"success"`
		Comment map[string]any `json:"comment"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&descCommentRes)
	if !descCommentRes.Success || descCommentRes.Comment["file_path"] != "DESCRIPTION" {
		t.Errorf("expected canonical file_path DESCRIPTION, got %v", descCommentRes.Comment)
	}
}

func TestRule4PatchworkUpdateWithNullDelegateEndpoint(t *testing.T) {
	// Rule 4: Verify that PATCH /api/patchwork/patches/{id} with {"delegate": null}
	// forwards null to the Patchwork upstream API
	var receivedUpstreamBody map[string]any
	mockPatchwork := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(bodyBytes, &receivedUpstreamBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id": 88, "delegate": null, "state": "rfc"}`))
	}))
	defer mockPatchwork.Close()

	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	// Point server's Patchwork client to mock upstream
	server.Config.Patchwork.URL = mockPatchwork.URL
	server.Config.Patchwork.APIVersion = "1.4"
	server.Config.Patchwork.Token = "upstream-token"
	server.Patchwork = patchwork.NewClient(server.Config, db, server.Maildir)

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	// Send PATCH /api/patchwork/patches/88 with {"state": "rfc", "delegate": null}
	jsonPayload := `{"state": "rfc", "delegate": null}`
	req, _ := http.NewRequest("PATCH", ts.URL+"/api/patchwork/patches/88", bytes.NewReader([]byte(jsonPayload)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("PATCH request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("Expected 200 OK, got %d: %s", resp.StatusCode, string(body))
	}

	val, keyExists := receivedUpstreamBody["delegate"]
	if !keyExists {
		t.Errorf("Rule 4 violation: 'delegate' key was omitted instead of forwarded as null")
	}
	if val != nil {
		t.Errorf("Expected delegate to be null, got %v", val)
	}
}

func TestFolderSyncAndThreadedMessagesEndpoints(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.SetSMTP(smtp.NewClient(server.Config, server.Maildir, db))

	ts := httptest.NewServer(server.Router())
	defer ts.Close()
	client := ts.Client()

	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("Failed to create folder: %v", err)
	}

	// 1. Test GET /api/folders/{id}/sync-status
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/folders/%d/sync-status", ts.URL, folder.ID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("sync-status failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for sync-status, got %d", resp.StatusCode)
	}
	var syncSt map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&syncSt)
	if syncSt["status"] != "idle" {
		t.Errorf("expected status idle, got %v", syncSt["status"])
	}

	// 2. Test POST /api/folders/{id}/sync-cancel
	req, _ = http.NewRequest("POST", fmt.Sprintf("%s/api/folders/%d/sync-cancel", ts.URL, folder.ID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("sync-cancel failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for sync-cancel, got %d", resp.StatusCode)
	}
	var cancelRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&cancelRes)
	if cancelRes["status"] != "ok" {
		t.Errorf("expected status ok, got %v", cancelRes["status"])
	}

	// 3. Test POST /api/folders/{id}/sync-full (without IMAP username configured, should fail cleanly)
	req, _ = http.NewRequest("POST", fmt.Sprintf("%s/api/folders/%d/sync-full", ts.URL, folder.ID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("sync-full failed: %v", err)
	}
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("expected 500 when IMAP credentials missing, got %d", resp.StatusCode)
	}

	// 4. Test GET /api/messages with threading and tag resolution
	m1ID, _ := mailstore.New(db, nil).InsertHeaderSummary(folder.ID, 1, []byte("Message-ID: <root-msg@kernel.org>\r\nSubject: Test Subject\r\nDate: Mon, 12 Oct 2026 10:00:00 +0000\r\n\r\n"), true, "$cl_1")
	m2ID, _ := mailstore.New(db, nil).InsertHeaderSummary(folder.ID, 2, []byte("Message-ID: <reply-msg@kernel.org>\r\nIn-Reply-To: <root-msg@kernel.org>\r\nSubject: Re: Test Subject\r\nDate: Mon, 12 Oct 2026 11:00:00 +0000\r\n\r\n"), false, "")

	if m1ID == 0 || m2ID == 0 {
		t.Fatalf("failed inserting test headers")
	}

	req, _ = http.NewRequest("GET", fmt.Sprintf("%s/api/messages?folder_id=%d", ts.URL, folder.ID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/messages failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}

	var msgs []*database.Message
	_ = json.NewDecoder(resp.Body).Decode(&msgs)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}

	// Verify root message has children and tag info
	if msgs[0].MessageID != "root-msg@kernel.org" {
		t.Fatalf("expected root-msg first in thread, got %s", msgs[0].MessageID)
	}
	if !msgs[0].HasChildren || msgs[0].ThreadDepth != 0 {
		t.Fatalf("expected root to have children and depth 0: %+v", msgs[0])
	}
	if msgs[0].TagKey == nil || *msgs[0].TagKey != "$cl_1" || msgs[0].TagName == nil || *msgs[0].TagName != "Red" {
		t.Fatalf("expected tag $cl_1 (Red) on root message, got %+v", msgs[0])
	}

	// Verify reply message has depth 1 and prefix
	if msgs[1].MessageID != "reply-msg@kernel.org" {
		t.Fatalf("expected reply-msg second in thread, got %s", msgs[1].MessageID)
	}
	if msgs[1].ThreadDepth != 1 || msgs[1].ThreadPrefix != "└─ " {
		t.Fatalf("expected reply to have depth 1 and prefix '└─ ', got depth %d, prefix %q", msgs[1].ThreadDepth, msgs[1].ThreadPrefix)
	}
}

func TestAPIConsistencyAndReturnValues(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "undined-api-consistency-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)

	dbPath := filepath.Join(tempDir, "undined.db")
	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to create database: %v", err)
	}
	defer db.Close()

	maildirPath := filepath.Join(tempDir, "maildir")
	store := maildir.NewMaildirStore(maildirPath)

	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tempDir
	cfg.General.MaildirPath = maildirPath
	cfg.General.DBPath = dbPath
	cfg.General.KernelGitDir = tempDir
	cfg.General.LogFile = filepath.Join(tempDir, "undined.log")
	cfg.General.PIDFile = filepath.Join(tempDir, "undined.pid")
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@example.com"
	cfg.Patchwork.Enabled = true
	cfg.Patchwork.DelegateUsers = []string{"dev", "rostedt"}
	cfg.Patchwork.Token = "test-token"
	cfg.Tags = map[string]config.TagDefinition{
		"$cl_1": {Tag: "Red", Color: "#ff0000"},
	}

	sec, err := security.NewSecurityManager("127.0.0.1", 8080, tempDir)
	if err != nil {
		t.Fatalf("failed to init security manager: %v", err)
	}
	server := NewServer(cfg, db, store, sec, nil, nil, nil, nil, nil, nil, "")
	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	token := sec.Token
	client := &http.Client{}

	// 1. Test GET /api/config returns flat fields for frontend compatibility
	req, _ := http.NewRequest("GET", ts.URL+"/api/config", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/config failed: %v", err)
	}
	var configRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&configRes)
	if configRes["from_name"] != "Kernel Developer" || configRes["from_email"] != "dev@example.com" {
		t.Errorf("expected flat from_name/from_email in config, got %v", configRes)
	}
	if configRes["patchwork_can_update"] != true || configRes["patchwork_enabled"] != true {
		t.Errorf("expected patchwork_can_update=true and patchwork_enabled=true, got %v", configRes)
	}

	// 2. Test 404 for non-existent folders on sync status and cancel
	req, _ = http.NewRequest("GET", ts.URL+"/api/folders/99999/sync-status", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, _ = client.Do(req)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 for non-existent folder sync status, got %d", resp.StatusCode)
	}

	req, _ = http.NewRequest("POST", ts.URL+"/api/folders/99999/sync-cancel", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, _ = client.Do(req)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 for non-existent folder sync cancel, got %d", resp.StatusCode)
	}

	// 3. Setup a message in inbox
	f, _ := db.GetOrCreateFolder("INBOX", true)
	msgFile, _ := store.AddMessage("INBOX", []byte("Subject: Test Patch\r\nMessage-ID: <patch-1@kernel.org>\r\nFrom: Alice <alice@example.com>\r\nDate: Mon, 12 Oct 2026 10:00:00 +0000\r\n\r\n--- a/file.c\n+++ b/file.c\n@@ -1,1 +1,1 @@\n-old\n+new\n"), "")
	msgID, _ := mailstore.New(db, nil).IndexEmailFile(f.ID, msgFile)

	// Test POST /api/messages/{id}/read with {"is_read": true}
	req, _ = http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/read", ts.URL, msgID), strings.NewReader(`{"is_read": true}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, _ = client.Do(req)
	var readRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&readRes)
	if readRes["is_read"] != true || readRes["status"] != "ok" || readRes["message_db_id"] == nil {
		t.Errorf("unexpected read response: %v", readRes)
	}

	// Test POST /api/messages/{id}/replied with {"is_replied": true}
	req, _ = http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/replied", ts.URL, msgID), strings.NewReader(`{"is_replied": true}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, _ = client.Do(req)
	var repliedRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&repliedRes)
	if repliedRes["is_replied"] != true || repliedRes["status"] != "ok" || repliedRes["message_db_id"] == nil {
		t.Errorf("unexpected replied response: %v", repliedRes)
	}

	// Test POST /api/messages/{id}/tag with {"tag": "$cl_1"}
	req, _ = http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/tag", ts.URL, msgID), strings.NewReader(`{"tag": "$cl_1"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, _ = client.Do(req)
	var tagRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&tagRes)
	if tagRes["tag_key"] != "$cl_1" || tagRes["tag_name"] != "Red" || tagRes["tag_color"] != "#ff0000" {
		t.Errorf("unexpected tag response: %v", tagRes)
	}

	// Test POST /api/composer/preview-quote returns quote_text and body
	previewPayload := fmt.Sprintf(`{"message_id": "%d", "general_comment": "Looks good"}`, msgID)
	req, _ = http.NewRequest("POST", ts.URL+"/api/composer/preview-quote", strings.NewReader(previewPayload))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, _ = client.Do(req)
	var previewRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&previewRes)
	if previewRes["quote_text"] == nil || previewRes["body"] == nil || !strings.Contains(previewRes["quote_text"].(string), "Looks good") {
		t.Errorf("unexpected preview quote response: %v", previewRes)
	}

	// Test DELETE /api/messages/{id} returns deleted_id and status
	req, _ = http.NewRequest("DELETE", fmt.Sprintf("%s/api/messages/%d", ts.URL, msgID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, _ = client.Do(req)
	var delRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&delRes)
	if delRes["status"] != "ok" || delRes["deleted_id"] == nil {
		t.Errorf("unexpected delete response: %v", delRes)
	}
}

func TestAIReviewMessageDetailAndLinks(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.SetSMTP(smtp.NewClient(server.Config, server.Maildir, db))

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := &http.Client{}

	// 1. Create a patch message in b4-imports
	b4Folder, err := db.GetOrCreateFolder("b4-imports", true)
	if err != nil {
		t.Fatalf("failed creating b4 folder: %v", err)
	}

	origID, err := mailstore.New(db, nil).InsertHeaderSummary(
		b4Folder.ID,
		501,
		[]byte("Message-ID: <reviewed-patch@kernel.org>\r\nSubject: [PATCH] mm: fix slab memory leak\r\nFrom: Dev <dev@kernel.org>\r\nDate: Sat, 17 Oct 2026 10:00:00 +0000\r\n\r\n"),
		true,
		"",
	)
	if err != nil {
		t.Fatalf("failed creating orig patch: %v", err)
	}

	// 2. Create AI review message in AI-reviews folder linking to reviewed-patch@kernel.org
	aiFolder, err := db.GetOrCreateFolder("AI-reviews", false)
	if err != nil {
		t.Fatalf("failed creating AI-reviews folder: %v", err)
	}

	aiReviewID, err := mailstore.New(db, nil).InsertHeaderSummary(
		aiFolder.ID,
		0,
		[]byte("From: AI review\r\nSubject: AI review: [PATCH] mm: fix slab memory leak\r\nDate: Sat, 17 Oct 2026 10:05:00 +0000\r\nIn-Reply-To: <reviewed-patch@kernel.org>\r\nReferences: <reviewed-patch@kernel.org>\r\n\r\n"),
		false,
		"",
	)
	if err != nil {
		t.Fatalf("failed creating AI review message: %v", err)
	}

	// 3. Fetch message detail via GET /api/messages/{id}
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d", ts.URL, aiReviewID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/messages/{id} failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}

	var detail struct {
		Message struct {
			ID              int64          `json:"id"`
			Subject         string         `json:"subject"`
			IsAIReview      bool           `json:"is_ai_review"`
			IsPatch         bool           `json:"is_patch"`
			ReviewedMessage map[string]any `json:"reviewed_message"`
		} `json:"message"`
		ReviewedMessage map[string]any `json:"reviewed_message"`
		Patch           any            `json:"patch"`
		ParsedDiff      any            `json:"parsed_diff"`
		MissingParent   bool           `json:"missing_parent"`
		LoreURL         string         `json:"lore_url"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		t.Fatalf("failed to decode message detail: %v", err)
	}

	// Verify AI-review flags
	if !detail.Message.IsAIReview {
		t.Errorf("expected is_ai_review=true, got %v", detail.Message.IsAIReview)
	}
	if detail.Message.IsPatch {
		t.Errorf("expected is_patch=false for AI review message, got %v", detail.Message.IsPatch)
	}
	if detail.Patch != nil || detail.ParsedDiff != nil {
		t.Errorf("expected patch and parsed_diff to be nil for AI review message")
	}
	if detail.MissingParent {
		t.Errorf("expected missing_parent=false for AI review message")
	}

	// Verify top-level reviewed_message
	if detail.ReviewedMessage == nil {
		t.Fatalf("expected reviewed_message in detail response, got nil")
	}
	if fmt.Sprintf("%v", detail.ReviewedMessage["id"]) != fmt.Sprintf("%d", origID) {
		t.Errorf("expected reviewed_message.id=%d, got %v", origID, detail.ReviewedMessage["id"])
	}
	if detail.ReviewedMessage["folder_name"] != "b4-imports" {
		t.Errorf("expected reviewed_message.folder_name='b4-imports', got %v", detail.ReviewedMessage["folder_name"])
	}
	if detail.ReviewedMessage["message_id"] != "reviewed-patch@kernel.org" {
		t.Errorf("expected reviewed_message.message_id='reviewed-patch@kernel.org', got %v", detail.ReviewedMessage["message_id"])
	}

	// Verify nested message.reviewed_message
	if detail.Message.ReviewedMessage == nil {
		t.Fatalf("expected detail.message.reviewed_message to be populated, got nil")
	}
	if fmt.Sprintf("%v", detail.Message.ReviewedMessage["id"]) != fmt.Sprintf("%d", origID) {
		t.Errorf("expected detail.message.reviewed_message.id=%d, got %v", origID, detail.Message.ReviewedMessage["id"])
	}

	// 4. Fetch the patch message itself via GET /api/messages/{origID}
	// It should now link back to the AI review message via ai_review_message and has_ai_review
	reqOrig, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d", ts.URL, origID), nil)
	reqOrig.Header.Set("Authorization", "Bearer "+token)
	respOrig, err := client.Do(reqOrig)
	if err != nil {
		t.Fatalf("GET /api/messages/{origID} failed: %v", err)
	}
	defer respOrig.Body.Close()

	if respOrig.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for orig patch, got %d", respOrig.StatusCode)
	}

	var patchDetail struct {
		Message struct {
			ID              int64          `json:"id"`
			HasAIReview     bool           `json:"has_ai_review"`
			AIReviewMessage map[string]any `json:"ai_review_message"`
		} `json:"message"`
		HasAIReview     bool           `json:"has_ai_review"`
		AIReviewMessage map[string]any `json:"ai_review_message"`
	}

	if err := json.NewDecoder(respOrig.Body).Decode(&patchDetail); err != nil {
		t.Fatalf("failed to decode patch detail: %v", err)
	}

	if !patchDetail.HasAIReview {
		t.Errorf("expected patchDetail.HasAIReview=true, got false")
	}
	if patchDetail.AIReviewMessage == nil {
		t.Fatalf("expected patchDetail.AIReviewMessage to be non-nil, got nil")
	}
	if fmt.Sprintf("%v", patchDetail.AIReviewMessage["id"]) != fmt.Sprintf("%d", aiReviewID) {
		t.Errorf("expected patchDetail.AIReviewMessage.id=%d, got %v", aiReviewID, patchDetail.AIReviewMessage["id"])
	}
	if patchDetail.AIReviewMessage["folder_name"] != "AI-reviews" {
		t.Errorf("expected patchDetail.AIReviewMessage.folder_name='AI-reviews', got %v", patchDetail.AIReviewMessage["folder_name"])
	}
}

func TestRESTAPIAccessLogging(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	logFile := filepath.Join(tmpDir, "api_access.log")
	server.Config.General.LogFile = logFile

	logBuf := &bytes.Buffer{}
	server.SetLogWriter(logBuf)

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := ts.Client()

	// 1. Valid API call: GET /api/folders
	req1, err := http.NewRequest("GET", ts.URL+"/api/folders", nil)
	if err != nil {
		t.Fatalf("failed to create req1: %v", err)
	}
	req1.Header.Set("Authorization", "Bearer "+token)
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatalf("req1 failed: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp1.StatusCode)
	}

	// 2. Unauthorized API call: GET /api/messages
	req2, err := http.NewRequest("GET", ts.URL+"/api/messages", nil)
	if err != nil {
		t.Fatalf("failed to create req2: %v", err)
	}
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("req2 failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized, got %d", resp2.StatusCode)
	}

	// 3. Static asset call: GET /favicon.svg
	_ = os.WriteFile(filepath.Join(server.FrontendDir, "favicon.svg"), []byte("<svg></svg>"), 0644)
	req3, err := http.NewRequest("GET", ts.URL+"/favicon.svg", nil)
	if err != nil {
		t.Fatalf("failed to create req3: %v", err)
	}
	resp3, err := client.Do(req3)
	if err != nil {
		t.Fatalf("req3 failed: %v", err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp3.StatusCode)
	}

	// 3b. Static asset call: GET /icon.png (404 when absent, 200 image/png when present)
	reqIconMissing, err := http.NewRequest("GET", ts.URL+"/icon.png", nil)
	if err != nil {
		t.Fatalf("failed to create reqIconMissing: %v", err)
	}
	respIconMissing, err := client.Do(reqIconMissing)
	if err != nil {
		t.Fatalf("reqIconMissing failed: %v", err)
	}
	_ = respIconMissing.Body.Close()
	if respIconMissing.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 Not Found when icon.png is absent, got %d", respIconMissing.StatusCode)
	}

	if err := os.WriteFile(filepath.Join(server.FrontendDir, "icon.png"), []byte("\x89PNG\r\n\x1a\n"), 0644); err != nil {
		t.Fatalf("failed to write test icon.png: %v", err)
	}
	reqIcon, err := http.NewRequest("GET", ts.URL+"/icon.png", nil)
	if err != nil {
		t.Fatalf("failed to create reqIcon: %v", err)
	}
	respIcon, err := client.Do(reqIcon)
	if err != nil {
		t.Fatalf("reqIcon failed: %v", err)
	}
	_ = respIcon.Body.Close()
	if respIcon.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for /icon.png, got %d", respIcon.StatusCode)
	}
	if ct := respIcon.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/png") {
		t.Fatalf("expected Content-Type image/png for /icon.png, got %q", ct)
	}

	// 3c. Static asset call: GET /manifest.webmanifest (404 when absent, 200 application/manifest+json when present)
	reqManifestMissing, err := http.NewRequest("GET", ts.URL+"/manifest.webmanifest", nil)
	if err != nil {
		t.Fatalf("failed to create reqManifestMissing: %v", err)
	}
	respManifestMissing, err := client.Do(reqManifestMissing)
	if err != nil {
		t.Fatalf("reqManifestMissing failed: %v", err)
	}
	if err := respManifestMissing.Body.Close(); err != nil {
		t.Fatalf("close respManifestMissing body failed: %v", err)
	}
	if respManifestMissing.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /manifest.webmanifest (absent) status = %d, want %d", respManifestMissing.StatusCode, http.StatusNotFound)
	}

	if err := os.WriteFile(filepath.Join(server.FrontendDir, "manifest.webmanifest"), []byte(`{"name":"UndineD"}`), 0644); err != nil {
		t.Fatalf("failed to write test manifest.webmanifest: %v", err)
	}
	reqManifest, err := http.NewRequest("GET", ts.URL+"/manifest.webmanifest", nil)
	if err != nil {
		t.Fatalf("failed to create reqManifest: %v", err)
	}
	respManifest, err := client.Do(reqManifest)
	if err != nil {
		t.Fatalf("reqManifest failed: %v", err)
	}
	if err := respManifest.Body.Close(); err != nil {
		t.Fatalf("close respManifest body failed: %v", err)
	}
	if respManifest.StatusCode != http.StatusOK {
		t.Fatalf("GET /manifest.webmanifest status = %d, want %d", respManifest.StatusCode, http.StatusOK)
	}
	if ct := respManifest.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/manifest+json") {
		t.Fatalf("GET /manifest.webmanifest Content-Type = %q, want %q", ct, "application/manifest+json")
	}

	// 4. Access with ?token= or ?bootstrap= query parameter on /api/* must be rejected with 401 and redacted in logs
	req4, err := http.NewRequest(http.MethodGet, ts.URL+"/api/folders?token="+token, nil)
	if err != nil {
		t.Fatalf("failed to create req4: %v", err)
	}
	resp4, err := client.Do(req4)
	if err != nil {
		t.Fatalf("req4 failed: %v", err)
	}
	_ = resp4.Body.Close()
	if resp4.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /api/folders?token=... status = %d, want %d", resp4.StatusCode, http.StatusUnauthorized)
	}

	bootstrapSecret := "bootstrapsecret0123456789abcdef0123456789abcdef0123456789abcdef01"
	req5, err := http.NewRequest(http.MethodGet, ts.URL+"/api/folders?bootstrap="+bootstrapSecret, nil)
	if err != nil {
		t.Fatalf("failed to create req5: %v", err)
	}
	resp5, err := client.Do(req5)
	if err != nil {
		t.Fatalf("req5 failed: %v", err)
	}
	_ = resp5.Body.Close()
	if resp5.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /api/folders?bootstrap=... status = %d, want %d", resp5.StatusCode, http.StatusUnauthorized)
	}

	// Verify log writer output
	bufStr := logBuf.String()
	if !strings.Contains(bufStr, "[INFO] [undine.api] REST API access: GET /api/folders - 200 OK") {
		t.Errorf("expected 200 log in buffer, got:\n%s", bufStr)
	}
	if !strings.Contains(bufStr, "[WARN] [undine.api] REST API access: GET /api/messages - 401 Unauthorized") {
		t.Errorf("expected 401 log in buffer, got:\n%s", bufStr)
	}
	if strings.Contains(bufStr, "favicon.svg") {
		t.Errorf("did not expect static /favicon.svg to be logged in REST API access log, got:\n%s", bufStr)
	}
	if strings.Contains(bufStr, "icon.png") {
		t.Errorf("did not expect static /icon.png to be logged in REST API access log, got:\n%s", bufStr)
	}
	if strings.Contains(bufStr, "manifest.webmanifest") {
		t.Errorf("did not expect static /manifest.webmanifest to be logged in REST API access log, got:\n%s", bufStr)
	}
	if strings.Contains(bufStr, token) {
		t.Errorf("auth token must be redacted in logs, but found in buffer: %s", bufStr)
	}
	if strings.Contains(bufStr, bootstrapSecret) {
		t.Errorf("bootstrap token must be redacted in logs, but found in buffer: %s", bufStr)
	}
	if !strings.Contains(bufStr, "token=REDACTED") {
		t.Errorf("expected token=REDACTED in log buffer, got:\n%s", bufStr)
	}
	if !strings.Contains(bufStr, "bootstrap=REDACTED") {
		t.Errorf("expected bootstrap=REDACTED in log buffer, got:\n%s", bufStr)
	}

	// Verify log file output and permissions
	fi, err := os.Stat(logFile)
	if err != nil {
		t.Fatalf("failed to stat log file %s: %v", logFile, err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Errorf("expected log file permissions 0600, got %o", fi.Mode().Perm())
	}

	fileData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("failed to read log file %s: %v", logFile, err)
	}
	fileStr := string(fileData)
	if !strings.Contains(fileStr, "[INFO] [undine.api] REST API access: GET /api/folders - 200 OK") {
		t.Errorf("expected 200 log in log file, got:\n%s", fileStr)
	}
	if !strings.Contains(fileStr, "[WARN] [undine.api] REST API access: GET /api/messages - 401 Unauthorized") {
		t.Errorf("expected 401 log in log file, got:\n%s", fileStr)
	}
	if strings.Contains(fileStr, token) {
		t.Errorf("auth token must be redacted in log file, but found in file: %s", fileStr)
	}
	if strings.Contains(fileStr, bootstrapSecret) {
		t.Errorf("bootstrap token must be redacted in log file, but found in file: %s", fileStr)
	}
	if !strings.Contains(fileStr, "token=REDACTED") {
		t.Errorf("expected token=REDACTED in log file, got:\n%s", fileStr)
	}
	if !strings.Contains(fileStr, "bootstrap=REDACTED") {
		t.Errorf("expected bootstrap=REDACTED in log file, got:\n%s", fileStr)
	}
}

func TestRedactRequestURI(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"/?bootstrap=secret123", "/?bootstrap=REDACTED"},
		{"/?token=tok123&view=patch", "/?token=REDACTED&view=patch"},
		{"/api/folders?bootstrap=abc&token=def", "/api/folders?bootstrap=REDACTED&token=REDACTED"},
		{"/api/folders?bootstrap=secret%ZZ&token=abc%GG", "/api/folders?bootstrap=REDACTED&token=REDACTED"},
		{"/api/folders?foo=bar;bootstrap=secret", "/api/folders?foo=bar;bootstrap=REDACTED"},
		{"/api/auth/gmail/callback?code=secret&state=xyz", "/api/auth/gmail/callback?code=REDACTED&state=REDACTED"},
		{"/api/auth/gmail/callback?code=authcode%ZZ&state=st%GG&foo=1", "/api/auth/gmail/callback?code=REDACTED&state=REDACTED&foo=1"},
		{"/api/auth/gmail/callback?foo=1;code=secret;state=xyz", "/api/auth/gmail/callback?foo=1;code=REDACTED;state=REDACTED"},
		{"/api/auth/gmail/status?access_token=ya29.sec&refresh_token=1//ref&client_secret=csec", "/api/auth/gmail/status?access_token=REDACTED&client_secret=REDACTED&refresh_token=REDACTED"},
		{"/api/auth/gmail/status?access_token=a%ZZ;refresh_token=b%GG;client_secret=c", "/api/auth/gmail/status?access_token=REDACTED;refresh_token=REDACTED;client_secret=REDACTED"},
		{"/api/auth/gmail/callback?code_verifier=pkce123&id_token=jwt.abc.xyz&Code_Verifier=upper", "/api/auth/gmail/callback?Code_Verifier=REDACTED&code_verifier=REDACTED&id_token=REDACTED"},
		{"/api/auth/gmail/callback?TOKEN=upperTok&ID_TOKEN=upperID&Access_Token=mixedTok", "/api/auth/gmail/callback?Access_Token=REDACTED&ID_TOKEN=REDACTED&TOKEN=REDACTED"},
		{"/api/auth/gmail/callback?CODE_VERIFIER=pkce%ZZ;ID_TOKEN=tok%GG", "/api/auth/gmail/callback?CODE_VERIFIER=REDACTED;ID_TOKEN=REDACTED"},
		{"/api/messages?folder=INBOX", "/api/messages?folder=INBOX"},
	}

	for _, tc := range cases {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q) failed: %v", tc.raw, err)
		}
		if got := redactRequestURI(u); got != tc.want {
			t.Errorf("redactRequestURI(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func startAPIMockIMAPServer(t *testing.T) (net.Listener, int, func() []string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to start mock IMAP server: %v", err)
	}

	var commands []string
	var mu sync.Mutex
	getCommands := func() []string {
		mu.Lock()
		defer mu.Unlock()
		cp := make([]string, len(commands))
		copy(cp, commands)
		return cp
	}

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				fmt.Fprintf(c, "* OK [CAPABILITY IMAP4rev1] Mock IMAP Server Ready\r\n")
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					parts := strings.SplitN(line, " ", 3)
					if len(parts) < 2 {
						continue
					}
					tag := parts[0]
					cmd := strings.ToUpper(parts[1])

					mu.Lock()
					commands = append(commands, line)
					mu.Unlock()

					switch cmd {
					case "CAPABILITY":
						fmt.Fprintf(c, "* CAPABILITY IMAP4rev1\r\n%s OK CAPABILITY completed\r\n", tag)
					case "LOGIN":
						fmt.Fprintf(c, "%s OK [CAPABILITY IMAP4rev1] LOGIN completed\r\n", tag)
					case "SELECT":
						fmt.Fprintf(c, "* 10 EXISTS\r\n* 0 RECENT\r\n* FLAGS (\\Seen \\Answered $cl_1 $cl_2 $cl_3)\r\n* OK [PERMANENTFLAGS (\\Seen \\Answered $cl_1 $cl_2 $cl_3 \\*)] Flags permitted.\r\n* OK [UIDVALIDITY 12345678] UIDs valid\r\n%s OK [READ-WRITE] SELECT completed\r\n", tag)
					case "UID":
						arg := ""
						if len(parts) > 2 {
							arg = parts[2]
						}
						fmt.Fprintf(c, "* 1 FETCH (UID 777 FLAGS (%s))\r\n%s OK UID STORE completed\r\n", arg, tag)
					case "LOGOUT":
						fmt.Fprintf(c, "* BYE Mock IMAP logging out\r\n%s OK LOGOUT completed\r\n", tag)
						return
					default:
						fmt.Fprintf(c, "%s OK %s completed\r\n", tag, cmd)
					}
				}
			}(conn)
		}
	}()

	return l, l.Addr().(*net.TCPAddr).Port, getCommands
}

func TestAPIIMAPFlagAndTagSync(t *testing.T) {
	listener, port, getCommands := startAPIMockIMAPServer(t)
	defer listener.Close()

	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)

	// Configure server.IMAP with mock IMAP connection
	server.Config.IMAP.Host = "127.0.0.1"
	server.Config.IMAP.Port = port
	server.Config.IMAP.UseSSL = false
	server.Config.IMAP.Username = "dev@example.com"
	server.Config.IMAP.Password = "secret"
	server.SetIMAP(imap.NewPoller(server.Config, server.Maildir, db))

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := &http.Client{}

	// Insert test message in folder INBOX with imap_uid 777
	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("failed to create folder: %v", err)
	}

	headers := []byte("Message-ID: <patch-imap-777@kernel.org>\r\n" +
		"Date: Sat, 17 Oct 2026 12:00:00 +0000\r\n" +
		"From: Kernel Developer <dev@example.com>\r\n" +
		"Subject: [PATCH] test imap flag sync\r\n\r\n")

	msgID, err := mailstore.New(db, nil).InsertHeaderSummary(folder.ID, 777, headers, false, "")
	if err != nil {
		t.Fatalf("failed to insert header summary: %v", err)
	}

	// 1. Mark as read
	req, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/read", ts.URL, msgID), strings.NewReader(`{"is_read": true}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("read request failed: %v", err)
	}
	_ = resp.Body.Close()

	// 2. Set custom color tag $cl_3 (Green)
	req, _ = http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/tag", ts.URL, msgID), strings.NewReader(`{"tag": "$cl_3"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("tag request failed: %v", err)
	}
	_ = resp.Body.Close()

	// Wait for background goroutines to finish without racing on shared slice
	var seenFound, tagFound bool
	var snapshot []string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snapshot = getCommands()
		seenFound = false
		tagFound = false
		for _, cmd := range snapshot {
			if strings.Contains(cmd, "UID STORE 777 +FLAGS.SILENT (\\Seen)") {
				seenFound = true
			}
			if strings.Contains(cmd, "UID STORE 777 +FLAGS.SILENT ($cl_3)") {
				tagFound = true
			}
		}
		if seenFound && tagFound {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if !seenFound {
		t.Errorf("expected IMAP server to receive read flag (\\Seen), commands received: %v", snapshot)
	}
	if !tagFound {
		t.Errorf("expected IMAP server to receive custom tag ($cl_3), commands received: %v", snapshot)
	}
}

func TestKnownAddressesAPI(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.SetSMTP(smtp.NewClient(server.Config, server.Maildir, db))

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	// Seed known addresses
	_ = db.RecordKnownAddress("Kernel Developer", "dev@example.com")
	_ = db.RecordKnownAddress("Reviewer One", "reviewer1@kernel.org")
	_ = db.RecordKnownAddress("Reviewer One", "reviewer1@kernel.org") // freq 2
	_ = db.RecordKnownAddress("", "linux-trace-kernel@vger.kernel.org")

	client := &http.Client{Timeout: 5 * time.Second}

	// 1. Query addresses with filter
	req, _ := http.NewRequest("GET", ts.URL+"/api/addresses?query=reviewer", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/addresses failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}

	var results []struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		Address   string `json:"address"`
		Frequency int    `json:"frequency"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		t.Fatalf("failed to decode addresses: %v", err)
	}

	if len(results) != 1 || results[0].Address != "reviewer1@kernel.org" {
		t.Errorf("expected reviewer1@kernel.org, got %+v", results)
	}
	if results[0].Frequency != 2 {
		t.Errorf("expected frequency=2, got %d", results[0].Frequency)
	}

	// 2. Query all addresses (no query param)
	reqAll, _ := http.NewRequest("GET", ts.URL+"/api/addresses?limit=10", nil)
	reqAll.Header.Set("Authorization", "Bearer "+token)
	respAll, err := client.Do(reqAll)
	if err != nil {
		t.Fatalf("GET /api/addresses (all) failed: %v", err)
	}
	defer respAll.Body.Close()

	var allResults []struct {
		Address   string `json:"address"`
		Frequency int    `json:"frequency"`
	}
	_ = json.NewDecoder(respAll.Body).Decode(&allResults)
	if len(allResults) != 3 {
		t.Errorf("expected 3 addresses, got %d", len(allResults))
	}
	if allResults[0].Address != "reviewer1@kernel.org" {
		t.Errorf("expected highest frequency first, got %s", allResults[0].Address)
	}

	// 3. POST /api/addresses/collect
	reqCollect, _ := http.NewRequest("POST", ts.URL+"/api/addresses/collect", nil)
	reqCollect.Header.Set("Authorization", "Bearer "+token)
	respCollect, err := client.Do(reqCollect)
	if err != nil {
		t.Fatalf("POST /api/addresses/collect failed: %v", err)
	}
	defer respCollect.Body.Close()

	if respCollect.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for collect, got %d", respCollect.StatusCode)
	}

	var collectRes map[string]any
	_ = json.NewDecoder(respCollect.Body).Decode(&collectRes)
	if collectRes["success"] != true {
		t.Errorf("expected success=true, got %+v", collectRes)
	}
}

func TestGetMessageRawHeader(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := &http.Client{}

	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("Failed to create folder: %v", err)
	}

	testEml := []byte("Message-ID: <patch-header-test@kernel.org>\r\n" +
		"From: Kernel Developer <dev@example.com>\r\n" +
		"To: maintainer@kernel.org\r\n" +
		"Cc: list@kernel.org\r\n" +
		"Subject: [PATCH] tracing: Fix header viewer\r\n" +
		"Date: Sat, 17 Oct 2026 12:00:00 +0000\r\n\r\n" +
		"This is body text that should not appear in raw headers.\r\n")

	emlPath := filepath.Join(tmpDir, "msg_headers.eml")
	_ = os.WriteFile(emlPath, testEml, 0644)
	msgID, err := mailstore.New(db, nil).IndexEmailFile(folder.ID, emlPath)
	if err != nil {
		t.Fatalf("Failed to index message: %v", err)
	}

	// 1. GET /api/messages/{id}/raw-header (JSON default)
	reqJSON, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d/raw-header", ts.URL, msgID), nil)
	reqJSON.Header.Set("Authorization", "Bearer "+token)
	respJSON, err := client.Do(reqJSON)
	if err != nil {
		t.Fatalf("GET /api/messages/{id}/raw-header failed: %v", err)
	}
	defer respJSON.Body.Close()

	if respJSON.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", respJSON.StatusCode)
	}
	contentType := respJSON.Header.Get("Content-Type")
	if !strings.Contains(contentType, "application/json") {
		t.Errorf("expected application/json Content-Type, got %s", contentType)
	}

	var jsonRes struct {
		MessageID  string `json:"message_id"`
		RawHeaders string `json:"raw_headers"`
	}
	if err := json.NewDecoder(respJSON.Body).Decode(&jsonRes); err != nil {
		t.Fatalf("failed to decode JSON response: %v", err)
	}

	if jsonRes.MessageID != "<patch-header-test@kernel.org>" {
		t.Errorf("expected <patch-header-test@kernel.org>, got %s", jsonRes.MessageID)
	}
	if !strings.Contains(jsonRes.RawHeaders, "Subject: [PATCH] tracing: Fix header viewer") {
		t.Errorf("raw headers missing Subject line: %s", jsonRes.RawHeaders)
	}
	if !strings.Contains(jsonRes.RawHeaders, "From: Kernel Developer <dev@example.com>") {
		t.Errorf("raw headers missing From line: %s", jsonRes.RawHeaders)
	}
	if strings.Contains(jsonRes.RawHeaders, "This is body text") {
		t.Errorf("raw headers leaked body content: %s", jsonRes.RawHeaders)
	}

	// 2. Query by Message-ID (without angle brackets)
	reqMsgID, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/patch-header-test@kernel.org/raw-header", ts.URL), nil)
	reqMsgID.Header.Set("Authorization", "Bearer "+token)
	respMsgID, err := client.Do(reqMsgID)
	if err != nil {
		t.Fatalf("GET by msgid failed: %v", err)
	}
	defer respMsgID.Body.Close()
	if respMsgID.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for msgid lookup, got %d", respMsgID.StatusCode)
	}

	// 3. GET /api/messages/{id}/raw-header with Accept: text/plain
	reqPlain, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d/raw-header", ts.URL, msgID), nil)
	reqPlain.Header.Set("Authorization", "Bearer "+token)
	reqPlain.Header.Set("Accept", "text/plain")
	respPlain, err := client.Do(reqPlain)
	if err != nil {
		t.Fatalf("GET with Accept: text/plain failed: %v", err)
	}
	defer respPlain.Body.Close()

	if respPlain.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", respPlain.StatusCode)
	}
	plainContentType := respPlain.Header.Get("Content-Type")
	if !strings.Contains(plainContentType, "text/plain") {
		t.Errorf("expected text/plain Content-Type, got %s", plainContentType)
	}
	plainBytes, _ := io.ReadAll(respPlain.Body)
	if !strings.Contains(string(plainBytes), "Subject: [PATCH] tracing: Fix header viewer") {
		t.Errorf("plain text missing Subject line: %s", string(plainBytes))
	}

	// 4. Non-existent message returns 404
	req404, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/nonexistent-99999/raw-header", ts.URL), nil)
	req404.Header.Set("Authorization", "Bearer "+token)
	resp404, err := client.Do(req404)
	if err != nil {
		t.Fatalf("GET 404 failed: %v", err)
	}
	defer resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 Not Found, got %d", resp404.StatusCode)
	}
}

func TestPatchworkInfoEndpoint(t *testing.T) {
	mockPatchwork := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/1.4/patches/") {
			msgid := r.URL.Query().Get("msgid")
			if msgid == "patchwork-test@kernel.org" || msgid == "<patchwork-test@kernel.org>" {
				w.Write([]byte(`[{
					"id": 12345,
					"name": "[PATCH] tracing: Fix test",
					"msgid": "<patchwork-test@kernel.org>",
					"state": "under-review",
					"check": "success",
					"delegate": {"username": "dev"},
					"project": {"link_name": "linux-trace-kernel"}
				}]`))
				return
			}
		}
		w.Write([]byte(`[]`))
	}))
	defer mockPatchwork.Close()

	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.Config.Patchwork.URL = mockPatchwork.URL
	server.Config.Patchwork.APIVersion = "1.4"
	server.Config.Patchwork.Username = "dev"
	server.Config.Patchwork.Email = "dev@example.com"
	server.Config.Patchwork.Token = "token"
	server.Patchwork = patchwork.NewClient(server.Config, db, server.Maildir)

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := &http.Client{}

	// 1. Successful lookup
	req, _ := http.NewRequest("GET", ts.URL+"/api/patchwork/info?msgid=patchwork-test@kernel.org", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/patchwork/info failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}

	var res map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if res["found"] != true {
		t.Errorf("expected found=true, got %v", res["found"])
	}
	if res["enabled"] != true {
		t.Errorf("expected enabled=true, got %v", res["enabled"])
	}
	if res["is_delegated_to_me"] != true {
		t.Errorf("expected is_delegated_to_me=true, got %v", res["is_delegated_to_me"])
	}

	// 2. Not found lookup
	reqNF, _ := http.NewRequest("GET", ts.URL+"/api/patchwork/info?msgid=notfound@kernel.org", nil)
	reqNF.Header.Set("Authorization", "Bearer "+token)
	respNF, err := client.Do(reqNF)
	if err != nil {
		t.Fatalf("GET not found failed: %v", err)
	}
	defer respNF.Body.Close()

	if respNF.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for not found, got %d", respNF.StatusCode)
	}

	var resNF map[string]any
	_ = json.NewDecoder(respNF.Body).Decode(&resNF)
	if resNF["found"] != false {
		t.Errorf("expected found=false for not found patch, got %v", resNF["found"])
	}
}

func TestAttachmentsEndpoint(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.SetSMTP(smtp.NewClient(server.Config, server.Maildir, db))

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := ts.Client()

	// 1. Create a folder and save a message with attachments
	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("Failed to create folder: %v", err)
	}

	rawEmail := `From: "Kernel Developer" <dev@example.com>
To: linux-trace-kernel@vger.kernel.org
Subject: [PATCH] trace: sample with attachments
Date: Fri, 24 Oct 2026 12:00:00 +0000
Message-ID: <attach-test-1234@example.com>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="ATTACH_BOUND_XYZ"

--ATTACH_BOUND_XYZ
Content-Type: text/plain; charset=utf-8

Please inspect the attached patch and report.

--ATTACH_BOUND_XYZ
Content-Type: text/x-diff; name="0001-fix.patch"
Content-Disposition: attachment; filename="0001-fix.patch"
Content-Transfer-Encoding: base64

ZGlmZiAtLWdpdCBhL2tlcm5lbC90cmFjZS5jIGIvcmVwb3J0LmMKLS0tIGEvZmlsZQorKysg
Yi9maWxlCg==

--ATTACH_BOUND_XYZ
Content-Type: text/plain; name="log.txt"
Content-Disposition: attachment; filename="log.txt"
Content-Transfer-Encoding: quoted-printable

Test log content output=0A

--ATTACH_BOUND_XYZ--
`

	mailPath := filepath.Join(tmpDir, "Mail")
	store := maildir.NewMaildirStore(mailPath)
	filePath, err := store.AddMessage(folder.Name, []byte(rawEmail), "")
	if err != nil {
		t.Fatalf("Failed to save message: %v", err)
	}

	msgID, err := mailstore.New(db, nil).IndexEmailFile(folder.ID, filePath)
	if err != nil {
		t.Fatalf("Failed to index message: %v", err)
	}

	// 2. Fetch message detail and verify attachments metadata
	reqDetail, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d", ts.URL, msgID), nil)
	reqDetail.Header.Set("Authorization", "Bearer "+token)
	respDetail, err := client.Do(reqDetail)
	if err != nil {
		t.Fatalf("GET /api/messages/:id failed: %v", err)
	}
	defer respDetail.Body.Close()

	if respDetail.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", respDetail.StatusCode)
	}

	var detailRes map[string]any
	if err := json.NewDecoder(respDetail.Body).Decode(&detailRes); err != nil {
		t.Fatalf("failed to decode detail JSON: %v", err)
	}

	rawAtts, ok := detailRes["attachments"].([]any)
	if !ok || len(rawAtts) != 2 {
		t.Fatalf("expected 2 attachments in detail response, got: %v", detailRes["attachments"])
	}

	firstAtt := rawAtts[0].(map[string]any)
	if firstAtt["filename"] != "0001-fix.patch" {
		t.Errorf("expected filename 0001-fix.patch, got %v", firstAtt["filename"])
	}
	if firstAtt["content_type"] != "text/x-diff" {
		t.Errorf("expected content_type text/x-diff, got %v", firstAtt["content_type"])
	}

	// 3. Download attachment 0 (Base64 patch)
	reqDL0, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d/attachments/0", ts.URL, msgID), nil)
	reqDL0.Header.Set("Authorization", "Bearer "+token)
	respDL0, err := client.Do(reqDL0)
	if err != nil {
		t.Fatalf("GET attachment 0 failed: %v", err)
	}
	defer respDL0.Body.Close()

	if respDL0.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", respDL0.StatusCode)
	}

	dl0Bytes, _ := io.ReadAll(respDL0.Body)
	if !strings.Contains(string(dl0Bytes), "diff --git a/kernel/trace.c") {
		t.Errorf("expected decoded patch in downloaded body, got: %s", string(dl0Bytes))
	}
	if !strings.Contains(respDL0.Header.Get("Content-Disposition"), "0001-fix.patch") {
		t.Errorf("unexpected Content-Disposition: %s", respDL0.Header.Get("Content-Disposition"))
	}
	if respDL0.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing nosniff header")
	}

	// 4. Download attachment 1 with friendly filename path URL
	reqDL1, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d/attachments/1/log.txt", ts.URL, msgID), nil)
	reqDL1.Header.Set("Authorization", "Bearer "+token)
	respDL1, err := client.Do(reqDL1)
	if err != nil {
		t.Fatalf("GET attachment 1 failed: %v", err)
	}
	defer respDL1.Body.Close()

	if respDL1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", respDL1.StatusCode)
	}
	dl1Bytes, _ := io.ReadAll(respDL1.Body)
	if !strings.Contains(string(dl1Bytes), "Test log content output") {
		t.Errorf("expected decoded log content, got: %s", string(dl1Bytes))
	}

	// 5. Out of bounds index
	reqOOB, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d/attachments/99", ts.URL, msgID), nil)
	reqOOB.Header.Set("Authorization", "Bearer "+token)
	respOOB, err := client.Do(reqOOB)
	if err != nil {
		t.Fatalf("GET attachment 99 failed: %v", err)
	}
	defer respOOB.Body.Close()
	if respOOB.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 for out of bounds attachment, got %d", respOOB.StatusCode)
	}

	// 6. Invalid non-integer index
	reqBad, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d/attachments/invalid", ts.URL, msgID), nil)
	reqBad.Header.Set("Authorization", "Bearer "+token)
	respBad, err := client.Do(reqBad)
	if err != nil {
		t.Fatalf("GET invalid attachment index failed: %v", err)
	}
	defer respBad.Body.Close()
	if respBad.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for bad index, got %d", respBad.StatusCode)
	}
}

func startMockSMTPServer(t *testing.T) (net.Listener, int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to start mock SMTP server: %v", err)
	}

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				fmt.Fprintf(c, "220 mock.undined.local SMTP Service Ready\r\n")
				inData := false
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					if inData {
						if line == "." {
							inData = false
							fmt.Fprintf(c, "250 2.0.0 OK: message queued\r\n")
						}
						continue
					}
					upper := strings.ToUpper(line)
					if strings.HasPrefix(upper, "EHLO") || strings.HasPrefix(upper, "HELO") {
						fmt.Fprintf(c, "250-mock.undined.local\r\n250 HELP\r\n")
					} else if strings.HasPrefix(upper, "MAIL FROM:") {
						fmt.Fprintf(c, "250 2.1.0 OK\r\n")
					} else if strings.HasPrefix(upper, "RCPT TO:") {
						fmt.Fprintf(c, "250 2.1.5 OK\r\n")
					} else if upper == "DATA" {
						inData = true
						fmt.Fprintf(c, "354 Start mail input; end with <CRLF>.<CRLF>\r\n")
					} else if upper == "QUIT" {
						fmt.Fprintf(c, "221 2.0.0 Bye\r\n")
						return
					} else {
						fmt.Fprintf(c, "250 OK\r\n")
					}
				}
			}(conn)
		}
	}()

	port := l.Addr().(*net.TCPAddr).Port
	return l, port
}

func TestComposerDraftSaveAndCommentDeleteErrorPropagation(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	smtpListener, smtpPort := startMockSMTPServer(t)
	defer smtpListener.Close()

	server.Config.SMTP.Host = "127.0.0.1"
	server.Config.SMTP.Port = smtpPort
	server.Config.SMTP.UseSTARTTLS = false
	server.Config.SMTP.UseSSL = false
	server.SetSMTP(smtp.NewClient(server.Config, server.Maildir, db))

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := &http.Client{}

	// 1. Test POST /api/composer/save-draft success
	draftPayload := `{"to": "dev@example.com", "subject": "Test Draft", "body": "Draft body content"}`
	reqDraft, _ := http.NewRequest("POST", ts.URL+"/api/composer/save-draft", strings.NewReader(draftPayload))
	reqDraft.Header.Set("Authorization", "Bearer "+token)
	reqDraft.Header.Set("Content-Type", "application/json")
	respDraft, err := client.Do(reqDraft)
	if err != nil {
		t.Fatalf("save-draft failed: %v", err)
	}
	defer respDraft.Body.Close()

	if respDraft.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for save-draft, got %d", respDraft.StatusCode)
	}

	var draftRes map[string]any
	if err := json.NewDecoder(respDraft.Body).Decode(&draftRes); err != nil {
		t.Fatalf("failed decoding draft response: %v", err)
	}
	if draftRes["status"] != "ok" || draftRes["message_id"] == "" || draftRes["db_id"] == nil {
		t.Errorf("unexpected save-draft response: %v", draftRes)
	}

	// Verify draft exists in DB
	dbID := int64(draftRes["db_id"].(float64))
	draftMsg, err := db.GetMessageByID(dbID)
	if err != nil || draftMsg == nil {
		t.Fatalf("draft message not found in DB: %v", err)
	}
	if draftMsg.Subject != "Test Draft" {
		t.Errorf("unexpected draft subject: %s", draftMsg.Subject)
	}

	// 1b. Test POST /api/composer/save-draft overwriting previous draft with draft_id
	overwritePayload := fmt.Sprintf(`{"to": "dev@example.com", "subject": "Test Draft Revision 2", "body": "Revised body", "draft_id": %d}`, dbID)
	reqOverwrite, _ := http.NewRequest("POST", ts.URL+"/api/composer/save-draft", strings.NewReader(overwritePayload))
	reqOverwrite.Header.Set("Authorization", "Bearer "+token)
	reqOverwrite.Header.Set("Content-Type", "application/json")
	respOverwrite, err := client.Do(reqOverwrite)
	if err != nil {
		t.Fatalf("save-draft overwrite failed: %v", err)
	}
	defer respOverwrite.Body.Close()
	if respOverwrite.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for save-draft overwrite, got %d", respOverwrite.StatusCode)
	}

	var overwriteRes map[string]any
	if err := json.NewDecoder(respOverwrite.Body).Decode(&overwriteRes); err != nil {
		t.Fatalf("failed decoding overwrite response: %v", err)
	}
	newDbID := int64(overwriteRes["db_id"].(float64))

	// Old draft must have been deleted
	oldDraft, _ := db.GetMessageByID(dbID)
	if oldDraft != nil {
		t.Errorf("expected previous draft %d to be deleted on overwrite, but it still exists", dbID)
	}

	// New draft must exist with updated subject
	newDraft, err := db.GetMessageByID(newDbID)
	if err != nil || newDraft == nil {
		t.Fatalf("expected new draft %d to exist: %v", newDbID, err)
	}
	if newDraft.Subject != "Test Draft Revision 2" {
		t.Errorf("unexpected updated draft subject: %s", newDraft.Subject)
	}

	// 1c. Test POST /api/smtp/send with draft_id deletes the draft on successful send
	sendPayload := fmt.Sprintf(`{"to": "dev@example.com", "subject": "Final Send", "body": "Sent body", "draft_id": %d}`, newDbID)
	reqSend, _ := http.NewRequest("POST", ts.URL+"/api/smtp/send", strings.NewReader(sendPayload))
	reqSend.Header.Set("Authorization", "Bearer "+token)
	reqSend.Header.Set("Content-Type", "application/json")
	respSend, err := client.Do(reqSend)
	if err != nil {
		t.Fatalf("smtp send with draft_id failed: %v", err)
	}
	defer respSend.Body.Close()
	if respSend.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for smtp send, got %d", respSend.StatusCode)
	}

	// Draft must have been deleted after send
	sentDraft, _ := db.GetMessageByID(newDbID)
	if sentDraft != nil {
		t.Errorf("expected sent draft %d to be deleted after SMTP send, but it still exists", newDbID)
	}

	// 2. Test DELETE comment
	inbox, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("failed creating folder: %v", err)
	}
	msgID, err := mailstore.New(db, nil).InsertHeaderSummary(inbox.ID, 999, []byte("Message-ID: <cmt-test@kernel.org>\r\nSubject: Test\r\n\r\n"), true, "")
	if err != nil {
		t.Fatalf("failed creating test message: %v", err)
	}

	// Add comment
	savedCmt, err := db.SavePatchComment(&database.PatchComment{
		MessageID: "cmt-test@kernel.org",
		FilePath:  "file.c",
		LineNo:    10,
		State:     "draft",
		Text:      "test comment text",
	})
	if err != nil {
		t.Fatalf("failed adding comment: %v", err)
	}

	// Delete comment via API
	reqDelCmt, _ := http.NewRequest("DELETE", fmt.Sprintf("%s/api/messages/%d/comments/%d", ts.URL, msgID, savedCmt.ID), nil)
	reqDelCmt.Header.Set("Authorization", "Bearer "+token)
	respDelCmt, err := client.Do(reqDelCmt)
	if err != nil {
		t.Fatalf("delete comment failed: %v", err)
	}
	defer respDelCmt.Body.Close()

	if respDelCmt.StatusCode != http.StatusOK {
		t.Errorf("expected 200 for delete comment, got %d", respDelCmt.StatusCode)
	}

	// Verify comment deleted from DB
	cmts, err := db.GetMessageComments("cmt-test@kernel.org")
	if err != nil {
		t.Fatalf("GetMessageComments failed: %v", err)
	}
	if len(cmts) != 0 {
		t.Errorf("expected 0 comments after delete, got %d", len(cmts))
	}
}

func TestAPIEventsStream(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	client := &http.Client{Timeout: 5 * time.Second}

	// 1. Unauthorized request should fail with 401
	unauthReq, _ := http.NewRequest("GET", ts.URL+"/api/events", nil)
	unauthResp, err := client.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth request failed: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 for unauthenticated /api/events, got %d", unauthResp.StatusCode)
	}

	// 2. Authorized request should connect to SSE stream
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sseReq, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+token)

	sseClient := &http.Client{}
	sseResp, err := sseClient.Do(sseReq)
	if err != nil {
		t.Fatalf("failed to connect to /api/events: %v", err)
	}
	defer sseResp.Body.Close()

	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /api/events, got %d", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("expected Content-Type text/event-stream, got %s", ct)
	}

	reader := bufio.NewReader(sseResp.Body)

	// Read initial connected comment
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("failed reading connected line: %v", err)
	}
	if !strings.HasPrefix(line, ": connected") {
		t.Fatalf("expected ': connected', got %q", line)
	}
	_, _ = reader.ReadString('\n') // newline

	// 3. Post a comment via API and assert review.comment_added event is received
	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("failed to get INBOX: %v", err)
	}
	rawMsg := []byte("From: dev@example.com\nTo: dev@example.com\nSubject: SSE Test\nMessage-ID: <sse-test@kernel.org>\nDate: Thu, 29 Oct 2026 12:00:00 +0000\n\nBody")
	msgID, err := mailstore.New(db, nil).InsertHeaderSummary(folder.ID, 501, rawMsg[:100], false, "")
	if err != nil {
		t.Fatalf("failed inserting header summary: %v", err)
	}

	commentBody := `{"file": "main.c", "line_no": 42, "text": "SSE Comment", "author": "Kernel Developer"}`
	cmtReq, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/comments", ts.URL, msgID), strings.NewReader(commentBody))
	cmtReq.Header.Set("Authorization", "Bearer "+token)
	cmtReq.Header.Set("Content-Type", "application/json")
	cmtResp, err := client.Do(cmtReq)
	if err != nil {
		t.Fatalf("post comment failed: %v", err)
	}
	cmtResp.Body.Close()
	if cmtResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for comment post, got %d", cmtResp.StatusCode)
	}

	// Read event frame from SSE stream
	var eventType, dataStr string
	for {
		l, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("failed reading event frame: %v", err)
		}
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "event: ") {
			eventType = strings.TrimPrefix(l, "event: ")
		} else if strings.HasPrefix(l, "data: ") {
			dataStr = strings.TrimPrefix(l, "data: ")
			break
		}
	}

	if eventType != "review.comment_added" {
		t.Errorf("expected event 'review.comment_added', got %q", eventType)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(dataStr), &data); err != nil {
		t.Fatalf("failed parsing event JSON data: %v", err)
	}
	if data["message_id"] != "sse-test@kernel.org" && data["message_id"] != "<sse-test@kernel.org>" {
		t.Errorf("unexpected message_id in event payload: %v", data["message_id"])
	}
	if data["author"] != "Kernel Developer" {
		t.Errorf("unexpected author in event payload: %v", data["author"])
	}
}

func TestTranslateMessageAPI_SuccessAndServerOffline(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "undined.db")
	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to create database: %v", err)
	}
	defer db.Close()

	maildirPath := filepath.Join(tempDir, "maildir")
	store := maildir.NewMaildirStore(maildirPath)

	// Start a mock local-jp-translate server
	translateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/translate" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		text, _ := req["text"].(string)
		parts := strings.Split(text, "\n\n")
		for i, p := range parts {
			parts[i] = "JP(" + p + ")"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"translated_text": strings.Join(parts, "\n\n"),
			"model":           "plamo-3-translate",
			"duration_ms":     5,
		})
	}))

	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tempDir
	cfg.General.MaildirPath = maildirPath
	cfg.General.DBPath = dbPath
	cfg.General.LogFile = filepath.Join(tempDir, "undined.log")
	cfg.General.PIDFile = filepath.Join(tempDir, "undined.pid")
	cfg.Translate.URL = translateSrv.URL
	cfg.Translate.TargetLang = "ja"

	sec, err := security.NewSecurityManager("127.0.0.1", 8080, tempDir)
	if err != nil {
		t.Fatalf("failed to init security manager: %v", err)
	}
	server := NewServer(cfg, db, store, sec, nil, nil, nil, nil, nil, nil, "")
	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	f, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder failed: %v", err)
	}
	rawEmail := "Subject: [PATCH] tracing: fix ring buffer\r\n" +
		"Message-ID: <trans-1@kernel.org>\r\n" +
		"From: Kernel Developer <dev@example.com>\r\n" +
		"Date: Mon, 10 Nov 2026 10:00:00 +0000\r\n\r\n" +
		"This is a hard-wrapped paragraph that spans across\r\n" +
		"two lines in the original email.\r\n\r\n" +
		"> Quoted line one\r\n" +
		"> and line two.\r\n"
	msgFile, err := store.AddMessage("INBOX", []byte(rawEmail), "")
	if err != nil {
		t.Fatalf("AddMessage failed: %v", err)
	}
	msgID, err := mailstore.New(db, nil).IndexEmailFile(f.ID, msgFile)
	if err != nil {
		t.Fatalf("IndexEmailFile failed: %v", err)
	}

	client := &http.Client{}

	// 0. By default (Translate.Enabled = false), GET /api/config reports enabled=false and translate endpoints return 403 Forbidden
	cfgReq, err := http.NewRequest("GET", fmt.Sprintf("%s/api/config", ts.URL), nil)
	if err != nil {
		t.Fatalf("http.NewRequest(GET /api/config) failed: %v", err)
	}
	cfgReq.Header.Set("Authorization", "Bearer "+sec.Token)
	cfgResp, err := client.Do(cfgReq)
	if err != nil {
		t.Fatalf("GET /api/config failed: %v", err)
	}
	defer cfgResp.Body.Close()
	if cfgResp.StatusCode != http.StatusOK {
		t.Fatalf("cfgResp.StatusCode = %d, want %d", cfgResp.StatusCode, http.StatusOK)
	}
	var cfgPayload map[string]any
	if err := json.NewDecoder(cfgResp.Body).Decode(&cfgPayload); err != nil {
		t.Fatalf("Decode /api/config failed: %v", err)
	}
	transCfg, ok := cfgPayload["translate"].(map[string]any)
	if !ok {
		t.Fatalf("cfgPayload[translate] = %T, want map[string]any", cfgPayload["translate"])
	}
	if transCfg["enabled"] != false {
		t.Errorf("transCfg[enabled] = %v, want false by default", transCfg["enabled"])
	}
	if transCfg["has_start_cmd"] != false {
		t.Errorf("transCfg[has_start_cmd] = %v, want false by default", transCfg["has_start_cmd"])
	}
	if transCfg["startup_timeout_seconds"] != 60.0 {
		t.Errorf("transCfg[startup_timeout_seconds] = %v, want 60.0", transCfg["startup_timeout_seconds"])
	}
	if transCfg["idle_timeout_seconds"] != float64(0) {
		t.Errorf("transCfg[idle_timeout_seconds] = %v, want 0", transCfg["idle_timeout_seconds"])
	}

	disabledReq, err := http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/translate", ts.URL, msgID), strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	disabledReq.Header.Set("Authorization", "Bearer "+sec.Token)
	disabledReq.Header.Set("Content-Type", "application/json")
	disabledResp, err := client.Do(disabledReq)
	if err != nil {
		t.Fatalf("POST translate while disabled failed: %v", err)
	}
	disabledResp.Body.Close()
	if disabledResp.StatusCode != http.StatusForbidden {
		t.Fatalf("disabledResp.StatusCode = %d, want %d", disabledResp.StatusCode, http.StatusForbidden)
	}

	disabledTextReq, err := http.NewRequest("POST", fmt.Sprintf("%s/api/translate", ts.URL), strings.NewReader(`{"text":"hello"}`))
	if err != nil {
		t.Fatalf("http.NewRequest(POST /api/translate) failed: %v", err)
	}
	disabledTextReq.Header.Set("Authorization", "Bearer "+sec.Token)
	disabledTextReq.Header.Set("Content-Type", "application/json")
	disabledTextResp, err := client.Do(disabledTextReq)
	if err != nil {
		t.Fatalf("POST /api/translate while disabled failed: %v", err)
	}
	disabledTextResp.Body.Close()
	if disabledTextResp.StatusCode != http.StatusForbidden {
		t.Fatalf("disabledTextResp.StatusCode = %d, want %d", disabledTextResp.StatusCode, http.StatusForbidden)
	}

	// Explicitly enable translation in a new server instance
	enabledCfg := *cfg
	enabledCfg.Translate.Enabled = true
	enabledServer := NewServer(&enabledCfg, db, store, sec, nil, nil, nil, nil, nil, nil, "")
	enabledServer.Translate = translate.NewClient(&enabledCfg)
	enabledTS := httptest.NewServer(enabledServer.Router())
	defer enabledTS.Close()

	// 1. Successful translation when enabled and local-jp-translate is running
	req, err := http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/translate", enabledTS.URL, msgID), strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+sec.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST translate failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resp.StatusCode = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	var transRes map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&transRes); err != nil {
		t.Fatalf("Decode response failed: %v", err)
	}
	resp.Body.Close()

	wantBody := "JP(This is a hard-wrapped paragraph that spans across two lines in the original email.)\n\n> JP(Quoted line one and line two.)"
	if transRes["translated_body"] != wantBody {
		t.Errorf("translated_body = %q, want %q", transRes["translated_body"], wantBody)
	}
	if transRes["translated_subject"] != "[PATCH] JP(tracing: fix ring buffer)" {
		t.Errorf("translated_subject = %q, want %q", transRes["translated_subject"], "[PATCH] JP(tracing: fix ring buffer)")
	}

	// 2. Stop local-jp-translate server and verify 503 error response
	translateSrv.Close()

	req2, err := http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/translate", enabledTS.URL, msgID), strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req2.Header.Set("Authorization", "Bearer "+sec.Token)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("POST translate (offline) request failed: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("resp2.StatusCode = %d, want %d", resp2.StatusCode, http.StatusServiceUnavailable)
	}
	var errRes map[string]any
	if err := json.NewDecoder(resp2.Body).Decode(&errRes); err != nil {
		t.Fatalf("Decode error response failed: %v", err)
	}
	errMsg, _ := errRes["error"].(string)
	if !strings.Contains(errMsg, "Local translation server is not running") {
		t.Errorf("errRes[error] = %q, want substring %q", errMsg, "Local translation server is not running")
	}

	// 3. Verify explicit Translate client omission returns 500 translate_not_configured
	enabledServer.Translate = nil
	req3, err := http.NewRequest("POST", fmt.Sprintf("%s/api/translate", enabledTS.URL), strings.NewReader(`{"text":"hello"}`))
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req3.Header.Set("Authorization", "Bearer "+sec.Token)
	req3.Header.Set("Content-Type", "application/json")
	resp3, err := client.Do(req3)
	if err != nil {
		t.Fatalf("POST /api/translate (nil client) failed: %v", err)
	}
	defer func() {
		// Best-effort close of test HTTP response body.
		_ = resp3.Body.Close()
	}()
	if resp3.StatusCode != http.StatusInternalServerError {
		t.Fatalf("resp3.StatusCode = %d, want %d", resp3.StatusCode, http.StatusInternalServerError)
	}
	var notCfgRes map[string]any
	if err := json.NewDecoder(resp3.Body).Decode(&notCfgRes); err != nil {
		t.Fatalf("Decode not-configured response failed: %v", err)
	}
	if notCfgRes["code"] != "translate_not_configured" {
		t.Errorf("notCfgRes[code] = %v, want translate_not_configured", notCfgRes["code"])
	}
}

func TestSMTPSendMarksAllFolderCopiesReplied(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	smtpListener, smtpPort := startMockSMTPServer(t)
	defer smtpListener.Close()

	server.Config.SMTP.Host = "127.0.0.1"
	server.Config.SMTP.Port = smtpPort
	server.Config.SMTP.UseSTARTTLS = false
	server.Config.SMTP.UseSSL = false
	server.SetSMTP(smtp.NewClient(server.Config, server.Maildir, db))

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	inboxFolder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(INBOX) failed: %v", err)
	}
	b4Folder, err := db.GetOrCreateFolder("b4-imports", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(b4-imports) failed: %v", err)
	}
	draftsFolder, err := db.GetOrCreateFolder("Drafts", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(Drafts) failed: %v", err)
	}

	rawParent := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"To: Linux Trace Kernel <linux-trace-kernel@vger.kernel.org>\r\n" +
		"Subject: [PATCH] tracing: fix event trigger\r\n" +
		"Message-ID: <cross-folder-parent@kernel.org>\r\n" +
		"Date: Mon, 12 Oct 2026 10:00:00 +0000\r\n\r\n" +
		"Patch description.\r\n"

	inboxPath, err := server.Maildir.AddMessage("INBOX", []byte(rawParent), "S")
	if err != nil {
		t.Fatalf("AddMessage(INBOX) failed: %v", err)
	}
	inboxMsgID, err := mailstore.New(db, nil).IndexEmailFile(inboxFolder.ID, inboxPath)
	if err != nil {
		t.Fatalf("IndexEmailFile(INBOX) failed: %v", err)
	}

	b4Path, err := server.Maildir.AddMessage("b4-imports", []byte(rawParent), "S")
	if err != nil {
		t.Fatalf("AddMessage(b4-imports) failed: %v", err)
	}
	b4MsgID, err := mailstore.New(db, nil).IndexEmailFile(b4Folder.ID, b4Path)
	if err != nil {
		t.Fatalf("IndexEmailFile(b4-imports) failed: %v", err)
	}

	// Simulate a saved draft in Drafts replying to <cross-folder-parent@kernel.org>,
	// and pass the draft's own message_id in orig_msg_id (the legacy openEditForMessage behavior)
	rawDraft := "From: Kernel Developer <dev@example.com>\r\n" +
		"To: Kernel Developer <dev@kernel.org>\r\n" +
		"Subject: Re: [PATCH] tracing: fix event trigger\r\n" +
		"Message-ID: <draft-reply-1@example.com>\r\n" +
		"In-Reply-To: <cross-folder-parent@kernel.org>\r\n\r\n" +
		"Looks good to me.\r\n"
	draftPath, err := server.Maildir.AddMessage("Drafts", []byte(rawDraft), "DS")
	if err != nil {
		t.Fatalf("AddMessage(Drafts) failed: %v", err)
	}
	draftDBID, err := mailstore.New(db, nil).IndexEmailFile(draftsFolder.ID, draftPath)
	if err != nil {
		t.Fatalf("IndexEmailFile(Drafts) failed: %v", err)
	}

	sendPayload := fmt.Sprintf(`{
		"to_addr": "dev@kernel.org",
		"subject": "Re: [PATCH] tracing: fix event trigger",
		"body_text": "Looks good to me.",
		"in_reply_to": "<cross-folder-parent@kernel.org>",
		"orig_msg_id": "draft-reply-1@example.com",
		"draft_id": %d
	}`, draftDBID)

	client := &http.Client{}
	req, err := http.NewRequest("POST", ts.URL+"/api/smtp/send", strings.NewReader(sendPayload))
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/smtp/send failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resp.StatusCode = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	// Verify BOTH the INBOX copy and the b4-imports copy are marked is_replied = true
	inboxMsg, err := db.GetMessageByID(inboxMsgID)
	if err != nil {
		t.Fatalf("GetMessageByID(inboxMsgID) failed: %v", err)
	}
	if !inboxMsg.IsReplied {
		t.Errorf("inboxMsg.IsReplied = false, want true")
	}
	if !strings.HasSuffix(inboxMsg.FilePath, ":2,RS") {
		t.Errorf("inboxMsg.FilePath = %q, want suffix :2,RS", inboxMsg.FilePath)
	}

	b4Msg, err := db.GetMessageByID(b4MsgID)
	if err != nil {
		t.Fatalf("GetMessageByID(b4MsgID) failed: %v", err)
	}
	if !b4Msg.IsReplied {
		t.Errorf("b4Msg.IsReplied = false, want true")
	}
	if !strings.HasSuffix(b4Msg.FilePath, ":2,RS") {
		t.Errorf("b4Msg.FilePath = %q, want suffix :2,RS", b4Msg.FilePath)
	}
}

func TestMultiTagToggleCrossFolderSyncAndPrioritySort(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	inboxFolder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(INBOX) failed: %v", err)
	}
	todoFolder, err := db.GetOrCreateFolder(constants.FolderTODO, false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(TODO) failed: %v", err)
	}

	rawP1 := "Subject: [PATCH 1/3] trace: urgent fix\r\nMessage-ID: <todo-prio-1@kernel.org>\r\nFrom: Kernel Developer <dev@example.com>\r\nDate: Mon, 16 Nov 2026 10:00:00 +0000\r\n\r\n--- a/a.c\n+++ b/a.c\n@@ -1 +1 @@\n-a\n+b\n"
	rawP2 := "Subject: [PATCH 2/3] trace: medium fix\r\nMessage-ID: <todo-prio-2@kernel.org>\r\nFrom: Kernel Developer <dev@example.com>\r\nDate: Mon, 16 Nov 2026 11:00:00 +0000\r\n\r\n--- a/b.c\n+++ b/b.c\n@@ -1 +1 @@\n-a\n+b\n"
	rawUntagged := "Subject: [PATCH 3/3] trace: cleanup\r\nMessage-ID: <todo-untagged@kernel.org>\r\nFrom: Kernel Developer <dev@example.com>\r\nDate: Mon, 16 Nov 2026 12:00:00 +0000\r\n\r\n--- a/c.c\n+++ b/c.c\n@@ -1 +1 @@\n-a\n+b\n"

	inboxFile1, err := server.Maildir.AddMessage("INBOX", []byte(rawP1), constants.FlagSeen)
	if err != nil {
		t.Fatalf("AddMessage(INBOX) failed: %v", err)
	}
	inboxID1, err := mailstore.New(db, nil).IndexEmailFile(inboxFolder.ID, inboxFile1)
	if err != nil {
		t.Fatalf("IndexEmailFile(INBOX) failed: %v", err)
	}

	todoFile1, err := server.Maildir.AddMessage(constants.FolderTODO, []byte(rawP1), constants.FlagSeen)
	if err != nil {
		t.Fatalf("AddMessage(TODO 1) failed: %v", err)
	}
	todoID1, err := mailstore.New(db, nil).IndexEmailFile(todoFolder.ID, todoFile1)
	if err != nil {
		t.Fatalf("IndexEmailFile(TODO 1) failed: %v", err)
	}

	todoFile2, err := server.Maildir.AddMessage(constants.FolderTODO, []byte(rawP2), constants.FlagSeen)
	if err != nil {
		t.Fatalf("AddMessage(TODO 2) failed: %v", err)
	}
	todoID2, err := mailstore.New(db, nil).IndexEmailFile(todoFolder.ID, todoFile2)
	if err != nil {
		t.Fatalf("IndexEmailFile(TODO 2) failed: %v", err)
	}

	todoFile3, err := server.Maildir.AddMessage(constants.FolderTODO, []byte(rawUntagged), constants.FlagSeen)
	if err != nil {
		t.Fatalf("AddMessage(TODO 3) failed: %v", err)
	}
	todoID3, err := mailstore.New(db, nil).IndexEmailFile(todoFolder.ID, todoFile3)
	if err != nil {
		t.Fatalf("IndexEmailFile(TODO 3) failed: %v", err)
	}

	client := &http.Client{}
	postTag := func(id int64, payload string) map[string]any {
		t.Helper()
		req, err := http.NewRequest("POST", fmt.Sprintf("%s/api/messages/%d/tag", ts.URL, id), strings.NewReader(payload))
		if err != nil {
			t.Fatalf("http.NewRequest failed: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST /tag failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("resp.StatusCode = %d, want %d", resp.StatusCode, http.StatusOK)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("Decode /tag response failed: %v", err)
		}
		return out
	}

	// 1. Tag INBOX copy with $cl_3 (Green) and then $cl_1 (Red); both must remain attached with $cl_1 as primary
	res1 := postTag(inboxID1, `{"tag": "$cl_3"}`)
	if res1["tag_key"] != "$cl_3" {
		t.Errorf("res1[tag_key] = %v, want $cl_3", res1["tag_key"])
	}

	res2 := postTag(inboxID1, `{"tag": "$cl_1"}`)
	if res2["tag_key"] != "$cl_1" {
		t.Errorf("res2[tag_key] = %v, want $cl_1 (highest priority)", res2["tag_key"])
	}
	tagsSlice, ok := res2["tags"].([]any)
	if !ok || len(tagsSlice) != 2 {
		t.Fatalf("res2[tags] = %#v, want 2 attached tags", res2["tags"])
	}

	// 2. Verify cross-folder sync updated the TODO copy of <todo-prio-1@kernel.org>
	todoMsg1, err := db.GetMessageByID(todoID1)
	if err != nil {
		t.Fatalf("GetMessageByID(todoID1) failed: %v", err)
	}
	if !strings.Contains(todoMsg1.Flags, "$cl_1") || !strings.Contains(todoMsg1.Flags, "$cl_3") {
		t.Errorf("todoMsg1.Flags = %q, want both $cl_1 and $cl_3 synced from INBOX copy", todoMsg1.Flags)
	}

	// 3. Tag TODO patch 2 with $cl_2 (Blue) and verify GET /api/messages?sort_by=tag&sort_order=asc orders $cl_1, $cl_2, untagged
	postTag(todoID2, `{"tag": "$cl_2"}`)

	listReq, err := http.NewRequest("GET", fmt.Sprintf("%s/api/messages?folder_id=%d&sort_by=tag&sort_order=asc&threaded=false", ts.URL, todoFolder.ID), nil)
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	listReq.Header.Set("Authorization", "Bearer "+token)
	listResp, err := client.Do(listReq)
	if err != nil {
		t.Fatalf("GET /api/messages failed: %v", err)
	}
	defer listResp.Body.Close()
	var listed []database.Message
	if err := json.NewDecoder(listResp.Body).Decode(&listed); err != nil {
		t.Fatalf("Decode listed messages failed: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("len(listed) = %d, want 3", len(listed))
	}
	if listed[0].ID != todoID1 || listed[1].ID != todoID2 || listed[2].ID != todoID3 {
		t.Errorf("sorted IDs = [%d, %d, %d], want [%d ($cl_1), %d ($cl_2), %d (untagged)]",
			listed[0].ID, listed[1].ID, listed[2].ID, todoID1, todoID2, todoID3)
	}
	if len(listed[0].Tags) != 2 {
		t.Errorf("len(listed[0].Tags) = %d, want 2", len(listed[0].Tags))
	}

	// 4. Toggle $cl_1 off on TODO copy and verify $cl_3 remains on both TODO and INBOX copies
	resToggleOff := postTag(todoID1, `{"tag": "$cl_1"}`)
	if resToggleOff["tag_key"] != "$cl_3" {
		t.Errorf("resToggleOff[tag_key] = %v, want $cl_3 remaining after toggling $cl_1 off", resToggleOff["tag_key"])
	}
	inboxAfterToggle, err := db.GetMessageByID(inboxID1)
	if err != nil {
		t.Fatalf("GetMessageByID(inboxID1) failed: %v", err)
	}
	if strings.Contains(inboxAfterToggle.Flags, "$cl_1") || !strings.Contains(inboxAfterToggle.Flags, "$cl_3") {
		t.Errorf("inboxAfterToggle.Flags = %q, want $cl_3 only", inboxAfterToggle.Flags)
	}
}

func TestSaveDraftWithAttachmentsAndPreserveOnResave(t *testing.T) {
	srv, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()
	srv.SetSMTP(smtp.NewClient(srv.Config, srv.Maildir, db))

	ts := httptest.NewServer(srv.Router())
	defer ts.Close()

	client := &http.Client{}

	// 1. Save a draft with an attached file encoded as base64
	payload := `{
		"to_addr": "dev@example.com",
		"subject": "Draft with attachment",
		"body_text": "See attached report.",
		"attachments": [
			{
				"filename": "report.md",
				"content_type": "text/markdown",
				"content_base64": "IyBSZXBvcnQKCkFsbCB0ZXN0cyBwYXNzZWQuCg=="
			}
		]
	}`
	req, err := http.NewRequest("POST", ts.URL+"/api/composer/save-draft", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/composer/save-draft failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /api/composer/save-draft status = %d, want %d: %s", resp.StatusCode, http.StatusOK, string(bodyBytes))
	}

	var saveRes struct {
		Success     bool  `json:"success"`
		DBID        int64 `json:"db_id"`
		Attachments []struct {
			Index       int    `json:"index"`
			FileName    string `json:"filename"`
			ContentType string `json:"content_type"`
			Size        int64  `json:"size"`
		} `json:"attachments"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&saveRes); err != nil {
		t.Fatalf("decode save-draft response failed: %v", err)
	}
	if !saveRes.Success || saveRes.DBID == 0 || len(saveRes.Attachments) != 1 {
		t.Fatalf("save-draft response = %+v, want success=true, db_id>0, len(attachments)=1", saveRes)
	}
	if saveRes.Attachments[0].FileName != "report.md" {
		t.Errorf("saveRes.Attachments[0].FileName = %q, want %q", saveRes.Attachments[0].FileName, "report.md")
	}

	// 2. Re-save the draft referencing the existing attachment + adding a second attachment
	resavePayload := fmt.Sprintf(`{
		"to_addr": "dev@example.com",
		"subject": "Draft with two attachments",
		"body_text": "Updated body.",
		"draft_id": %d,
		"attachments": [
			{
				"filename": "report.md",
				"source_message_id": %d,
				"source_attachment_index": 0
			},
			{
				"filename": "notes.txt",
				"content_base64": "aGVsbG8gd29ybGQ="
			}
		]
	}`, saveRes.DBID, saveRes.DBID)

	req2, err := http.NewRequest("POST", ts.URL+"/api/composer/save-draft", strings.NewReader(resavePayload))
	if err != nil {
		t.Fatalf("http.NewRequest failed: %v", err)
	}
	req2.Header.Set("Authorization", "Bearer "+token)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("second POST /api/composer/save-draft failed: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp2.Body)
		t.Fatalf("resave status = %d, want %d: %s", resp2.StatusCode, http.StatusOK, string(bodyBytes))
	}

	var resaveRes struct {
		Success     bool  `json:"success"`
		DBID        int64 `json:"db_id"`
		Attachments []struct {
			Index    int    `json:"index"`
			FileName string `json:"filename"`
		} `json:"attachments"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&resaveRes); err != nil {
		t.Fatalf("decode resave response failed: %v", err)
	}
	if !resaveRes.Success || len(resaveRes.Attachments) != 2 {
		t.Fatalf("resave response = %+v, want success=true and 2 attachments", resaveRes)
	}

	// 3. Download both attachments from the resaved draft and verify exact contents
	dlReq, err := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d/attachments/0", ts.URL, resaveRes.DBID), nil)
	if err != nil {
		t.Fatalf("http.NewRequest attachment 0 failed: %v", err)
	}
	dlReq.Header.Set("Authorization", "Bearer "+token)
	dlResp, err := client.Do(dlReq)
	if err != nil {
		t.Fatalf("GET attachment 0 failed: %v", err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("GET attachment 0 status = %d, want %d", dlResp.StatusCode, http.StatusOK)
	}
	att0Bytes, err := io.ReadAll(dlResp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll attachment 0 failed: %v", err)
	}
	wantAtt0 := "# Report\n\nAll tests passed.\n"
	if string(att0Bytes) != wantAtt0 {
		t.Errorf("attachment 0 = %q, want %q", string(att0Bytes), wantAtt0)
	}

	dlReq1, err := http.NewRequest("GET", fmt.Sprintf("%s/api/messages/%d/attachments/1", ts.URL, resaveRes.DBID), nil)
	if err != nil {
		t.Fatalf("http.NewRequest attachment 1 failed: %v", err)
	}
	dlReq1.Header.Set("Authorization", "Bearer "+token)
	dlResp1, err := client.Do(dlReq1)
	if err != nil {
		t.Fatalf("GET attachment 1 failed: %v", err)
	}
	defer dlResp1.Body.Close()
	if dlResp1.StatusCode != http.StatusOK {
		t.Fatalf("GET attachment 1 status = %d, want %d", dlResp1.StatusCode, http.StatusOK)
	}
	att1Bytes, err := io.ReadAll(dlResp1.Body)
	if err != nil {
		t.Fatalf("io.ReadAll attachment 1 failed: %v", err)
	}
	if string(att1Bytes) != "hello world" {
		t.Errorf("attachment 1 = %q, want %q", string(att1Bytes), "hello world")
	}
}

func TestAPIRepliesToMe(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.Config.SMTP.FromName = "Kernel Developer"
	server.Config.SMTP.FromEmail = "dev@kernel.org"

	ts := httptest.NewServer(server.Router())
	defer ts.Close()
	client := ts.Client()

	// 1. Empty state: GET /api/folders includes Replies to Me with id=-1, is_virtual=true
	// and GET /api/messages?folder_id=-1 returns [] (not null).
	req, err := http.NewRequest("GET", ts.URL+"/api/folders", nil)
	if err != nil {
		t.Fatalf("http.NewRequest /api/folders failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/folders failed: %v", err)
	}
	defer resp.Body.Close()
	var folders []database.Folder
	if err := json.NewDecoder(resp.Body).Decode(&folders); err != nil {
		t.Fatalf("decode folders failed: %v", err)
	}
	if len(folders) == 0 || folders[0].ID != constants.VirtualFolderIDRepliesToMe || !folders[0].IsVirtual || folders[0].Name != constants.FolderRepliesToMe {
		t.Fatalf("expected Replies to Me virtual folder at index 0, got %+v", folders)
	}

	reqEmpty, err := http.NewRequest("GET", fmt.Sprintf("%s/api/messages?folder_id=%d", ts.URL, constants.VirtualFolderIDRepliesToMe), nil)
	if err != nil {
		t.Fatalf("http.NewRequest /api/messages empty failed: %v", err)
	}
	reqEmpty.Header.Set("Authorization", "Bearer "+token)
	respEmpty, err := client.Do(reqEmpty)
	if err != nil {
		t.Fatalf("GET /api/messages?folder_id=-1 failed: %v", err)
	}
	defer respEmpty.Body.Close()
	emptyBody, err := io.ReadAll(respEmpty.Body)
	if err != nil {
		t.Fatalf("io.ReadAll /api/messages empty failed: %v", err)
	}
	if strings.TrimSpace(string(emptyBody)) != "[]" {
		t.Fatalf("expected non-null empty array [], got %q", string(emptyBody))
	}

	// 2. Seed Sent cover letter, unreplied 1/2 in INBOX, replied 2/2 in INBOX + unread reply
	inbox, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder INBOX failed: %v", err)
	}
	sent, err := db.GetOrCreateFolder(constants.FolderSent, false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder Sent failed: %v", err)
	}

	if _, err := db.UpsertMessage(database.MessageRecord{
		MessageID: "api-cover@kernel.org", FolderID: sent.ID,
		Subject: "[PATCH 0/2] api test", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		EpochTimestamp: 1000, IsRead: true,
	}); err != nil {
		t.Fatalf("upsert cover failed: %v", err)
	}
	uid1 := uint32(1)
	if _, err := db.UpsertMessage(database.MessageRecord{
		MessageID: "api-patch-1@kernel.org", FolderID: inbox.ID, IMAPUID: &uid1,
		Subject: "[PATCH 1/2] unreplied", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		InReplyTo: "<api-cover@kernel.org>", EpochTimestamp: 1001, IsPatch: true, IsRead: true,
	}); err != nil {
		t.Fatalf("upsert patch 1 failed: %v", err)
	}
	uid2 := uint32(2)
	if _, err := db.UpsertMessage(database.MessageRecord{
		MessageID: "api-patch-2@kernel.org", FolderID: inbox.ID, IMAPUID: &uid2,
		Subject: "[PATCH 2/2] replied", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		InReplyTo: "<api-cover@kernel.org>", EpochTimestamp: 1002, IsPatch: true, IsRead: true,
	}); err != nil {
		t.Fatalf("upsert patch 2 failed: %v", err)
	}
	uidReply := uint32(3)
	if _, err := db.UpsertMessage(database.MessageRecord{
		MessageID: "api-reply-2@example.com", FolderID: inbox.ID, IMAPUID: &uidReply,
		Subject: "Re: [PATCH 2/2] replied", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<api-patch-2@kernel.org>", ReferencesHeader: "<api-cover@kernel.org> <api-patch-2@kernel.org>",
		EpochTimestamp: 1100, IsRead: false,
	}); err != nil {
		t.Fatalf("upsert reply 2 failed: %v", err)
	}

	req2, err := http.NewRequest("GET", ts.URL+"/api/folders", nil)
	if err != nil {
		t.Fatalf("http.NewRequest /api/folders after seed failed: %v", err)
	}
	req2.Header.Set("Authorization", "Bearer "+token)
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("GET /api/folders after seed failed: %v", err)
	}
	defer resp2.Body.Close()
	var folders2 []database.Folder
	if err := json.NewDecoder(resp2.Body).Decode(&folders2); err != nil {
		t.Fatalf("decode folders after seed failed: %v", err)
	}
	if len(folders2) == 0 {
		t.Fatalf("expected non-empty folders list after seed")
	}
	if folders2[0].UnreadCount != 1 || folders2[0].TotalCount != 2 {
		t.Fatalf("expected Replies to Me counts (unread=1, total=2), got %+v", folders2[0])
	}

	reqMsgs, err := http.NewRequest("GET", fmt.Sprintf("%s/api/messages?folder_id=%d", ts.URL, constants.VirtualFolderIDRepliesToMe), nil)
	if err != nil {
		t.Fatalf("http.NewRequest /api/messages after seed failed: %v", err)
	}
	reqMsgs.Header.Set("Authorization", "Bearer "+token)
	respMsgs, err := client.Do(reqMsgs)
	if err != nil {
		t.Fatalf("GET /api/messages?folder_id=-1 after seed failed: %v", err)
	}
	defer respMsgs.Body.Close()
	var msgs []database.Message
	if err := json.NewDecoder(respMsgs.Body).Decode(&msgs); err != nil {
		t.Fatalf("decode messages failed: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 subtree messages, got %d", len(msgs))
	}
	if msgs[0].MessageID != "api-patch-2@kernel.org" || !msgs[0].IsFromMe || msgs[0].ThreadDepth != 0 {
		t.Fatalf("unexpected root message: %+v", msgs[0])
	}
	if msgs[1].MessageID != "api-reply-2@example.com" || msgs[1].IsFromMe || msgs[1].ThreadDepth != 1 {
		t.Fatalf("unexpected child reply: %+v", msgs[1])
	}
}

type mockFolderSynchronizer struct {
	syncing    bool
	syncCount  int
	eventsHub  *events.Hub
	cancelled  bool
	queueDrain int
}

func (m *mockFolderSynchronizer) Start(context.Context) {}
func (m *mockFolderSynchronizer) SetEvents(hub *events.Hub) {
	m.eventsHub = hub
}
func (m *mockFolderSynchronizer) IsFolderSyncing(int64) bool { return m.syncing }
func (m *mockFolderSynchronizer) SyncFullFolder(int64, string) (int, error) {
	return m.syncCount, nil
}
func (m *mockFolderSynchronizer) GetSyncStatus(folderID int64) imap.SyncStatus {
	return imap.SyncStatus{FolderID: folderID, Status: "completed", Synced: m.syncCount}
}
func (m *mockFolderSynchronizer) CancelFolderSync(int64) bool {
	m.cancelled = true
	return true
}
func (m *mockFolderSynchronizer) ProcessTagSyncQueue() (int, error) {
	return m.queueDrain, nil
}

func TestAPIFolderSynchronizerRouting(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "syncer.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	cfg := config.NewDefaultConfig()
	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	sec, err := security.NewSecurityManager("127.0.0.1", 0, tmpDir, false)
	if err != nil {
		t.Fatalf("NewSecurityManager failed: %v", err)
	}
	hub := events.NewHub()
	mockSync := &mockFolderSynchronizer{syncCount: 12}

	var nilSMTP *smtp.Client
	srv := NewServerWithDeps(Dependencies{
		Config:   cfg,
		DB:       db,
		Maildir:  store,
		Security: sec,
		Syncer:   mockSync,
		SMTP:     nilSMTP,
		Events:   hub,
	})
	if srv.SMTP != nil {
		t.Fatalf("srv.SMTP = %#v, want nil for typed-nil *smtp.Client", srv.SMTP)
	}
	if mockSync.eventsHub != hub {
		t.Errorf("mockSync.eventsHub = %v, want %v", mockSync.eventsHub, hub)
	}

	gmailFolder, err := db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder failed: %v", err)
	}

	ts := httptest.NewServer(srv.Router())
	defer ts.Close()
	client := ts.Client()

	// POST /api/folders/{id}/sync-full routes through s.Syncer even when s.IMAP is nil.
	reqSync, err := http.NewRequest("POST", fmt.Sprintf("%s/api/folders/%d/sync-full", ts.URL, gmailFolder.ID), nil)
	if err != nil {
		t.Fatalf("http.NewRequest sync-full failed: %v", err)
	}
	reqSync.Header.Set("Authorization", "Bearer "+sec.Token)
	respSync, err := client.Do(reqSync)
	if err != nil {
		t.Fatalf("POST sync-full failed: %v", err)
	}
	defer respSync.Body.Close()
	if respSync.StatusCode != http.StatusOK {
		t.Fatalf("sync-full status = %d, want 200", respSync.StatusCode)
	}

	// GET /api/folders/{id}/sync-status
	reqStatus, err := http.NewRequest("GET", fmt.Sprintf("%s/api/folders/%d/sync-status", ts.URL, gmailFolder.ID), nil)
	if err != nil {
		t.Fatalf("http.NewRequest sync-status failed: %v", err)
	}
	reqStatus.Header.Set("Authorization", "Bearer "+sec.Token)
	respStatus, err := client.Do(reqStatus)
	if err != nil {
		t.Fatalf("GET sync-status failed: %v", err)
	}
	defer respStatus.Body.Close()
	if respStatus.StatusCode != http.StatusOK {
		t.Fatalf("sync-status status = %d, want 200", respStatus.StatusCode)
	}

	// POST /api/folders/{id}/sync-cancel
	reqCancel, err := http.NewRequest("POST", fmt.Sprintf("%s/api/folders/%d/sync-cancel", ts.URL, gmailFolder.ID), nil)
	if err != nil {
		t.Fatalf("http.NewRequest sync-cancel failed: %v", err)
	}
	reqCancel.Header.Set("Authorization", "Bearer "+sec.Token)
	respCancel, err := client.Do(reqCancel)
	if err != nil {
		t.Fatalf("POST sync-cancel failed: %v", err)
	}
	defer respCancel.Body.Close()
	if respCancel.StatusCode != http.StatusOK || !mockSync.cancelled {
		t.Fatalf("sync-cancel status=%d cancelled=%v, want (200, true)", respCancel.StatusCode, mockSync.cancelled)
	}
}

func TestLocateMessagesEndpointAndConfigUserEmails(t *testing.T) {
	server, db, token, tmpDir := setupTestAPIServer(t)
	defer os.RemoveAll(tmpDir)
	defer db.Close()

	server.Config.SMTP.FromEmail = "dev@kernel.org"
	server.Config.Patchwork.Email = "dev-alias@example.com"
	server.Config.IMAP.Username = ""

	inbox, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(INBOX) failed: %v", err)
	}
	sent, err := db.GetOrCreateFolder("Sent", false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(Sent) failed: %v", err)
	}

	const msgID = "api-locate-1@kernel.org"
	inboxMsgID, err := db.UpsertMessage(database.MessageRecord{
		MessageID:      msgID,
		FolderID:       inbox.ID,
		FilePath:       "mock/inbox",
		Subject:        "[PATCH] locate endpoint test",
		FromName:       "Kernel Developer",
		FromAddr:       "dev@kernel.org",
		ToAddr:         "reviewer@example.com",
		CcAddr:         "list@vger.kernel.org",
		Date:           "Tue, 15 Dec 2026 10:00:00 +0000",
		EpochTimestamp: 1797328800,
	})
	if err != nil {
		t.Fatalf("UpsertMessage(INBOX) failed: %v", err)
	}
	sentMsgID, err := db.UpsertMessage(database.MessageRecord{
		MessageID:      msgID,
		FolderID:       sent.ID,
		FilePath:       "mock/sent",
		Subject:        "[PATCH] locate endpoint test",
		FromName:       "Kernel Developer",
		FromAddr:       "dev@kernel.org",
		ToAddr:         "reviewer@example.com",
		CcAddr:         "list@vger.kernel.org",
		Date:           "Tue, 15 Dec 2026 10:00:00 +0000",
		EpochTimestamp: 1797328800,
	})
	if err != nil {
		t.Fatalf("UpsertMessage(Sent) failed: %v", err)
	}

	ts := httptest.NewServer(server.Router())
	defer ts.Close()
	client := ts.Client()

	// 1. GET /api/config exposes user_emails
	reqCfg, err := http.NewRequest(http.MethodGet, ts.URL+"/api/config", nil)
	if err != nil {
		t.Fatalf("NewRequest(/api/config) failed: %v", err)
	}
	reqCfg.Header.Set("Authorization", "Bearer "+token)
	respCfg, err := client.Do(reqCfg)
	if err != nil {
		t.Fatalf("GET /api/config failed: %v", err)
	}
	defer respCfg.Body.Close()
	if respCfg.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/config status = %d, want 200", respCfg.StatusCode)
	}
	var cfgPayload struct {
		UserEmails []string `json:"user_emails"`
	}
	if err := json.NewDecoder(respCfg.Body).Decode(&cfgPayload); err != nil {
		t.Fatalf("decode /api/config failed: %v", err)
	}
	if len(cfgPayload.UserEmails) != 2 || cfgPayload.UserEmails[0] != "dev@kernel.org" || cfgPayload.UserEmails[1] != "dev-alias@example.com" {
		t.Errorf("user_emails = %v, want [dev@kernel.org dev-alias@example.com]", cfgPayload.UserEmails)
	}

	// 2. GET /api/messages/locate without q -> 400
	reqBad, err := http.NewRequest(http.MethodGet, ts.URL+"/api/messages/locate", nil)
	if err != nil {
		t.Fatalf("NewRequest(locate bad) failed: %v", err)
	}
	reqBad.Header.Set("Authorization", "Bearer "+token)
	respBad, err := client.Do(reqBad)
	if err != nil {
		t.Fatalf("GET locate bad failed: %v", err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != http.StatusBadRequest {
		t.Errorf("GET /api/messages/locate (empty) status = %d, want 400", respBad.StatusCode)
	}

	// 3. GET /api/messages/locate?q=<lore URL> -> 200 with INBOX before Sent
	loreURL := "https://lore.kernel.org/r/" + msgID
	reqLore, err := http.NewRequest(http.MethodGet, ts.URL+"/api/messages/locate?q="+url.QueryEscape(loreURL), nil)
	if err != nil {
		t.Fatalf("NewRequest(locate lore) failed: %v", err)
	}
	reqLore.Header.Set("Authorization", "Bearer "+token)
	respLore, err := client.Do(reqLore)
	if err != nil {
		t.Fatalf("GET locate lore failed: %v", err)
	}
	defer respLore.Body.Close()
	if respLore.StatusCode != http.StatusOK {
		t.Fatalf("GET locate lore status = %d, want 200", respLore.StatusCode)
	}
	var locatePayload struct {
		Kind            string             `json:"kind"`
		NormalizedQuery string             `json:"normalized_query"`
		Matches         []database.Message `json:"matches"`
	}
	if err := json.NewDecoder(respLore.Body).Decode(&locatePayload); err != nil {
		t.Fatalf("decode locate lore failed: %v", err)
	}
	if locatePayload.Kind != "message_id" || locatePayload.NormalizedQuery != msgID {
		t.Errorf("locate lore meta = (%q, %q), want (message_id, %q)", locatePayload.Kind, locatePayload.NormalizedQuery, msgID)
	}
	if len(locatePayload.Matches) != 2 || locatePayload.Matches[0].ID != inboxMsgID || locatePayload.Matches[1].ID != sentMsgID {
		t.Fatalf("locate lore matches = %+v, want [INBOX:%d, Sent:%d]", locatePayload.Matches, inboxMsgID, sentMsgID)
	}

	// 4. GET /api/messages/locate?q=#<sentMsgID> -> 200 with exact Sent row
	reqID, err := http.NewRequest(http.MethodGet, ts.URL+"/api/messages/locate?q="+url.QueryEscape(fmt.Sprintf("#%d", sentMsgID)), nil)
	if err != nil {
		t.Fatalf("NewRequest(locate id) failed: %v", err)
	}
	reqID.Header.Set("Authorization", "Bearer "+token)
	respID, err := client.Do(reqID)
	if err != nil {
		t.Fatalf("GET locate id failed: %v", err)
	}
	defer respID.Body.Close()
	if respID.StatusCode != http.StatusOK {
		t.Fatalf("GET locate id status = %d, want 200", respID.StatusCode)
	}
	var idPayload struct {
		Kind    string             `json:"kind"`
		Matches []database.Message `json:"matches"`
	}
	if err := json.NewDecoder(respID.Body).Decode(&idPayload); err != nil {
		t.Fatalf("decode locate id failed: %v", err)
	}
	if idPayload.Kind != "id" || len(idPayload.Matches) != 1 || idPayload.Matches[0].ID != sentMsgID {
		t.Fatalf("locate id payload = %+v, want single match %d", idPayload, sentMsgID)
	}

	// 5. Missing message returns JSON with non-null empty matches array
	reqMiss, err := http.NewRequest(http.MethodGet, ts.URL+"/api/messages/locate?q="+url.QueryEscape("<nonexistent@kernel.org>"), nil)
	if err != nil {
		t.Fatalf("NewRequest(locate miss) failed: %v", err)
	}
	reqMiss.Header.Set("Authorization", "Bearer "+token)
	respMiss, err := client.Do(reqMiss)
	if err != nil {
		t.Fatalf("GET locate miss failed: %v", err)
	}
	defer respMiss.Body.Close()
	rawMiss, err := io.ReadAll(respMiss.Body)
	if err != nil {
		t.Fatalf("read locate miss body failed: %v", err)
	}
	if respMiss.StatusCode != http.StatusOK || !strings.Contains(string(rawMiss), `"matches":[]`) {
		t.Errorf("locate miss = (%d, %s), want (200, matches:[])", respMiss.StatusCode, string(rawMiss))
	}
}
