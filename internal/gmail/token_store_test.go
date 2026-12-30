package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
)

func TestTokenStoreSaveLoadDeleteAndPermissions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store := NewTokenStore(dir, "client-id", "client-secret", Endpoints{}, nil)

	if _, err := store.Load(); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("Load() error = %v, want %v", err, ErrTokenNotFound)
	}
	if got := store.Status(); got.HasToken || got.Authenticated || got.NeedsReauth {
		t.Fatalf("Status() on missing file = %+v, want all false", got)
	}

	expiry := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	want := &StoredToken{
		AccessToken:  "access-secret-1",
		RefreshToken: "refresh-secret-1",
		TokenType:    "Bearer",
		Expiry:       expiry,
		Scope:        DefaultOAuthScope,
		Email:        "dev@example.com",
	}
	if err := store.Save(want); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	tokenPath := filepath.Join(dir, constants.GmailOAuthTokenFileName)
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("os.Stat(%q) error = %v", tokenPath, err)
	}
	if gotPerm := info.Mode().Perm(); gotPerm != 0600 {
		t.Fatalf("token file perm = %04o, want 0600", gotPerm)
	}

	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken || got.Email != want.Email || !got.Expiry.Equal(want.Expiry) {
		t.Fatalf("Load() = %+v, want %+v", got, want)
	}

	status := store.Status()
	if !status.HasToken || !status.Authenticated || status.NeedsReauth {
		t.Fatalf("Status() = %+v, want HasToken=true Authenticated=true NeedsReauth=false", status)
	}
	if status.Email != want.Email || status.Scope != want.Scope || status.Expiry == nil || !status.Expiry.Equal(expiry) {
		t.Fatalf("Status() metadata = %+v, want email=%q scope=%q expiry=%v", status, want.Email, want.Scope, expiry)
	}

	rawStatus, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("json.Marshal(status) error = %v", err)
	}
	if containsAny(string(rawStatus), want.AccessToken, want.RefreshToken) {
		t.Fatalf("Status() JSON leaked secret token: %s", string(rawStatus))
	}

	if err := store.Delete(); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := store.Delete(); err != nil {
		t.Fatalf("second Delete() error = %v", err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("Load() after Delete() error = %v, want %v", err, ErrTokenNotFound)
	}
}

func TestTokenStoreRejectsSymlinkAndUnsafePermissions(t *testing.T) {
	t.Parallel()

	t.Run("reject_symlink_on_load_and_save", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := filepath.Join(dir, "target.json")
		if err := os.WriteFile(target, []byte(`{"access_token":"abc"}`), 0600); err != nil {
			t.Fatalf("os.WriteFile() error = %v", err)
		}
		linkPath := filepath.Join(dir, constants.GmailOAuthTokenFileName)
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatalf("os.Symlink() error = %v", err)
		}

		store := NewTokenStore(dir, "client-id", "client-secret", Endpoints{}, nil)
		if _, err := store.Load(); !errors.Is(err, ErrUnsafeTokenFile) {
			t.Fatalf("Load() symlink error = %v, want %v", err, ErrUnsafeTokenFile)
		}
		if _, err := store.ValidAccessToken(context.Background()); !errors.Is(err, ErrUnsafeTokenFile) {
			t.Fatalf("ValidAccessToken() symlink error = %v, want %v", err, ErrUnsafeTokenFile)
		}
		if err := store.Save(&StoredToken{AccessToken: "new"}); !errors.Is(err, ErrUnsafeTokenFile) {
			t.Fatalf("Save() over symlink error = %v, want %v", err, ErrUnsafeTokenFile)
		}
	})

	t.Run("reject_unsafe_permissions_0644", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		tokenPath := filepath.Join(dir, constants.GmailOAuthTokenFileName)
		if err := os.WriteFile(tokenPath, []byte(`{"access_token":"abc"}`), 0644); err != nil {
			t.Fatalf("os.WriteFile() error = %v", err)
		}

		store := NewTokenStore(dir, "client-id", "client-secret", Endpoints{}, nil)
		if _, err := store.Load(); !errors.Is(err, ErrUnsafeTokenFile) {
			t.Fatalf("Load() 0644 error = %v, want %v", err, ErrUnsafeTokenFile)
		}
		if _, err := store.ValidAccessToken(context.Background()); !errors.Is(err, ErrUnsafeTokenFile) {
			t.Fatalf("ValidAccessToken() 0644 error = %v, want %v", err, ErrUnsafeTokenFile)
		}
	})

	t.Run("reject_directory_at_token_path", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		tokenPath := filepath.Join(dir, constants.GmailOAuthTokenFileName)
		if err := os.Mkdir(tokenPath, 0700); err != nil {
			t.Fatalf("os.Mkdir() error = %v", err)
		}

		store := NewTokenStore(dir, "client-id", "client-secret", Endpoints{}, nil)
		if _, err := store.Load(); !errors.Is(err, ErrUnsafeTokenFile) {
			t.Fatalf("Load() directory error = %v, want %v", err, ErrUnsafeTokenFile)
		}
	})
}

func TestTokenStoreRefreshPreservesRefreshTokenAndHandlesMtimeReload(t *testing.T) {
	t.Parallel()

	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("token endpoint method = %s, want POST", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		if got := r.FormValue("grant_type"); got != "refresh_token" {
			t.Errorf("grant_type = %q, want refresh_token", got)
		}
		if got := r.FormValue("refresh_token"); got != "keep-refresh-token" {
			t.Errorf("refresh_token = %q, want keep-refresh-token", got)
		}
		if got := r.FormValue("client_id"); got != "cid" {
			t.Errorf("client_id = %q, want cid", got)
		}
		if got := r.FormValue("client_secret"); got != "csec" {
			t.Errorf("client_secret = %q, want csec", got)
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"access_token": "refreshed-access-1",
			"expires_in":   3600,
			"token_type":   "Bearer",
		}); err != nil {
			t.Errorf("Encode() error = %v", err)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	endpoints := Endpoints{TokenURL: srv.URL}
	storeA := NewTokenStore(dir, "cid", "csec", endpoints, srv.Client())
	storeB := NewTokenStore(dir, "cid", "csec", endpoints, srv.Client())

	initial := &StoredToken{
		AccessToken:  "expired-access",
		RefreshToken: "keep-refresh-token",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(-5 * time.Minute),
		Scope:        DefaultOAuthScope,
		Email:        "dev@example.com",
	}
	if err := storeA.Save(initial); err != nil {
		t.Fatalf("storeA.Save() error = %v", err)
	}

	gotToken, err := storeA.ValidAccessToken(context.Background())
	if err != nil {
		t.Fatalf("storeA.ValidAccessToken() error = %v", err)
	}
	if gotToken != "refreshed-access-1" {
		t.Fatalf("ValidAccessToken() = %q, want refreshed-access-1", gotToken)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1", got)
	}

	loaded, err := storeA.Load()
	if err != nil {
		t.Fatalf("storeA.Load() error = %v", err)
	}
	if loaded.RefreshToken != "keep-refresh-token" {
		t.Fatalf("loaded.RefreshToken = %q, want keep-refresh-token", loaded.RefreshToken)
	}
	if loaded.Email != "dev@example.com" {
		t.Fatalf("loaded.Email = %q, want dev@example.com", loaded.Email)
	}

	// Simulate another process updating the file on disk (e.g., CLI refresh or re-auth).
	externalUpdate := &StoredToken{
		AccessToken:  "external-fresh-access",
		RefreshToken: "external-refresh",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
		Scope:        DefaultOAuthScope,
		Email:        "dev@example.com",
	}
	if err := storeB.Save(externalUpdate); err != nil {
		t.Fatalf("storeB.Save() error = %v", err)
	}

	gotAfterExternal, err := storeA.ValidAccessToken(context.Background())
	if err != nil {
		t.Fatalf("storeA.ValidAccessToken() after external write error = %v", err)
	}
	if gotAfterExternal != "external-fresh-access" {
		t.Fatalf("ValidAccessToken() after external write = %q, want external-fresh-access", gotAfterExternal)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls after external reload = %d, want 1 (no extra refresh)", got)
	}
}

func TestTokenStoreStickyInvalidGrantClearedOnResave(t *testing.T) {
	t.Parallel()

	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		if err := json.NewEncoder(w).Encode(map[string]string{
			"error":             "invalid_grant",
			"error_description": "Token has been expired or revoked.",
		}); err != nil {
			t.Errorf("Encode() error = %v", err)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	endpoints := Endpoints{TokenURL: srv.URL}
	store := NewTokenStore(dir, "cid", "csec", endpoints, srv.Client())
	externalStore := NewTokenStore(dir, "cid", "csec", endpoints, srv.Client())

	if err := store.Save(&StoredToken{
		AccessToken:  "expired",
		RefreshToken: "revoked-refresh",
		Expiry:       time.Now().Add(-time.Minute),
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	if _, err := store.ValidAccessToken(context.Background()); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("first ValidAccessToken() error = %v, want %v", err, ErrReauthRequired)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1", got)
	}

	// Second call must hit sticky needsReauth without calling token endpoint again.
	if _, err := store.ValidAccessToken(context.Background()); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("second ValidAccessToken() error = %v, want %v", err, ErrReauthRequired)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls on sticky reauth = %d, want 1", got)
	}

	status := store.Status()
	if !status.HasToken || status.Authenticated || !status.NeedsReauth {
		t.Fatalf("Status() during sticky reauth = %+v, want HasToken=true Authenticated=false NeedsReauth=true", status)
	}

	// Re-saving externally (e.g., CLI login) clears sticky needsReauth via mtime/inode reload.
	if err := externalStore.Save(&StoredToken{
		AccessToken:  "fresh-after-reauth",
		RefreshToken: "fresh-refresh",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("externalStore.Save() error = %v", err)
	}

	tok, err := store.ValidAccessToken(context.Background())
	if err != nil {
		t.Fatalf("ValidAccessToken() after external re-save error = %v", err)
	}
	if tok != "fresh-after-reauth" {
		t.Fatalf("ValidAccessToken() = %q, want fresh-after-reauth", tok)
	}
	status = store.Status()
	if !status.Authenticated || status.NeedsReauth {
		t.Fatalf("Status() after re-save = %+v, want Authenticated=true NeedsReauth=false", status)
	}
}

func TestTokenStoreConcurrentValidAccessTokenSingleRefresh(t *testing.T) {
	t.Parallel()

	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"access_token": "concurrent-fresh",
			"expires_in":   3600,
		}); err != nil {
			t.Errorf("Encode() error = %v", err)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	store := NewTokenStore(dir, "cid", "csec", Endpoints{TokenURL: srv.URL}, srv.Client())
	if err := store.Save(&StoredToken{
		AccessToken:  "expiring-soon",
		RefreshToken: "ref",
		Expiry:       time.Now().Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	tokens := make(chan string, workers)

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, err := store.ValidAccessToken(context.Background())
			if err != nil {
				errs <- err
				return
			}
			tokens <- tok
		}()
	}
	wg.Wait()
	close(errs)
	close(tokens)

	for err := range errs {
		t.Fatalf("concurrent ValidAccessToken() error = %v", err)
	}
	for tok := range tokens {
		if tok != "concurrent-fresh" {
			t.Fatalf("concurrent ValidAccessToken() = %q, want concurrent-fresh", tok)
		}
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("concurrent refreshCalls = %d, want 1", got)
	}
}

func containsAny(haystack string, needles ...string) bool {
	for _, n := range needles {
		if n != "" && strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

func TestNewTokenStoreAtPathAndMCPPollerIsolation(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	customMCPTokenPath := filepath.Join(tmpDir, "agent-tokens", "mcp_gmail.json")

	// Save a human token in <dataDir>/gmail_oauth_token.json.
	humanStore := NewTokenStore(dataDir, "human-cid", "human-csec", Endpoints{}, nil)
	if err := humanStore.Save(&StoredToken{
		AccessToken:  "human-only-access-token",
		RefreshToken: "human-only-refresh-token",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("humanStore.Save() error = %v", err)
	}

	// MCP poller without MCP client credentials must disable MCP Gmail access even if human or MCP token files exist.
	cfgNoMCPCreds := config.NewDefaultConfig()
	cfgNoMCPCreds.General.DataDir = dataDir
	cfgNoMCPCreds.Gmail.Enabled = true
	cfgNoMCPCreds.Gmail.ClientID = "human-cid"
	cfgNoMCPCreds.Gmail.ClientSecret = "human-csec"

	mcpPollerDisabled := NewMCPPoller(cfgNoMCPCreds, nil, nil)
	if mcpPollerDisabled.TokenStore() != nil || mcpPollerDisabled.Client != nil {
		t.Fatalf("NewMCPPoller(no MCP credentials) = (tokenStore=%v, client=%v), want (nil, nil)", mcpPollerDisabled.TokenStore(), mcpPollerDisabled.Client)
	}
	if _, err := mcpPollerDisabled.HydrateMessage("Gmail-INBOX", 1, "gm-1", 1); err == nil || !strings.Contains(err.Error(), "gmail MCP access is disabled") {
		t.Fatalf("HydrateMessage(no MCP credentials) error = %v, want disabled error", err)
	}

	// Save a separate MCP token at customMCPTokenPath.
	mcpStore := NewTokenStoreAtPath(customMCPTokenPath, "mcp-cid", "mcp-csec", Endpoints{}, nil)
	if err := mcpStore.Save(&StoredToken{
		AccessToken:  "mcp-agent-access-token",
		RefreshToken: "mcp-agent-refresh-token",
		Scope:        MCPReadOnlyOAuthScope,
		Expiry:       time.Now().Add(time.Hour),
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("mcpStore.Save() error = %v", err)
	}

	// Even when customMCPTokenPath exists on disk, omitting MCP credentials keeps MCP access disabled.
	cfgTokenOnly := config.NewDefaultConfig()
	cfgTokenOnly.General.DataDir = dataDir
	cfgTokenOnly.Gmail.Enabled = true
	cfgTokenOnly.Gmail.MCPTokenFile = customMCPTokenPath
	mcpPollerTokenOnly := NewMCPPoller(cfgTokenOnly, nil, nil)
	if mcpPollerTokenOnly.TokenStore() != nil || mcpPollerTokenOnly.Client != nil {
		t.Fatalf("NewMCPPoller(token file without MCP credentials) = (tokenStore=%v, client=%v), want (nil, nil)", mcpPollerTokenOnly.TokenStore(), mcpPollerTokenOnly.Client)
	}
	if _, err := mcpPollerTokenOnly.HydrateMessage("Gmail-INBOX", 1, "gm-1", 1); err == nil || !strings.Contains(err.Error(), "gmail MCP access is disabled") {
		t.Fatalf("HydrateMessage(token file without MCP credentials) error = %v, want disabled error", err)
	}

	// With MCP credentials configured but no default MCP token file, MCP must NOT see the human token.
	cfgDefaultToken := config.NewDefaultConfig()
	cfgDefaultToken.General.DataDir = dataDir
	cfgDefaultToken.Gmail.Enabled = true
	cfgDefaultToken.Gmail.ClientID = "human-cid"
	cfgDefaultToken.Gmail.ClientSecret = "human-csec"
	cfgDefaultToken.Gmail.MCPClientID = "mcp-cid"
	cfgDefaultToken.Gmail.MCPClientSecret = "mcp-csec"

	mcpPollerDefault := NewMCPPoller(cfgDefaultToken, nil, nil)
	if mcpPollerDefault.TokenStore().Path() != filepath.Join(dataDir, constants.GmailMCPOAuthTokenFileName) {
		t.Fatalf("default MCP token path = %q, want %q", mcpPollerDefault.TokenStore().Path(), filepath.Join(dataDir, constants.GmailMCPOAuthTokenFileName))
	}
	if _, err := mcpPollerDefault.TokenStore().ValidAccessToken(context.Background()); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("MCP ValidAccessToken() with only human token = %v, want ErrTokenNotFound", err)
	}

	// With both MCP credentials and customMCPTokenPath configured, NewMCPPoller uses it exclusively.
	cfgCustom := config.NewDefaultConfig()
	cfgCustom.General.DataDir = dataDir
	cfgCustom.Gmail.Enabled = true
	cfgCustom.Gmail.MCPTokenFile = customMCPTokenPath
	cfgCustom.Gmail.MCPClientID = "mcp-cid"
	cfgCustom.Gmail.MCPClientSecret = "mcp-csec"

	mcpPollerCustom := NewMCPPoller(cfgCustom, nil, nil)
	if mcpPollerCustom.TokenStore().Path() != customMCPTokenPath {
		t.Fatalf("custom MCP token path = %q, want %q", mcpPollerCustom.TokenStore().Path(), customMCPTokenPath)
	}
	tok, err := mcpPollerCustom.TokenStore().ValidAccessToken(context.Background())
	if err != nil {
		t.Fatalf("MCP ValidAccessToken(custom) error = %v", err)
	}
	if tok != "mcp-agent-access-token" {
		t.Fatalf("MCP ValidAccessToken(custom) = %q, want %q", tok, "mcp-agent-access-token")
	}
}
