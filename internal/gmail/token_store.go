// Package gmail implements OAuth2 authentication, token storage, and Gmail API
// helpers for UndineD.
package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"undined-go/internal/constants"
)

const (
	maxTokenFileBytes   = 1 << 20 // 1 MiB
	tokenExpiryMargin   = 60 * time.Second
	defaultHTTPTimeout  = 30 * time.Second
	maxOAuthBodyBytes   = 64 * 1024
	tokenTempFilePrefix = ".gmail_oauth_token.*.tmp"
)

var (
	// ErrTokenNotFound is returned when the persisted OAuth token file does not exist.
	ErrTokenNotFound = errors.New("gmail oauth token not found")

	// ErrReauthRequired is returned when the OAuth token cannot be refreshed and requires user re-authentication.
	ErrReauthRequired = errors.New("gmail oauth re-authentication required")

	// ErrUnsafeTokenFile is returned when the OAuth token file is a symlink, non-regular file, or has unsafe permissions.
	ErrUnsafeTokenFile = errors.New("unsafe gmail oauth token file")
)

// StoredToken represents persisted Gmail OAuth2 credentials on disk.
type StoredToken struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Expiry       time.Time `json:"expiry,omitzero"`
	Scope        string    `json:"scope,omitempty"`
	Email        string    `json:"email,omitempty"`
}

// AuthStatus summarizes non-secret Gmail OAuth authentication state for API and UI consumers.
type AuthStatus struct {
	HasToken      bool       `json:"has_token"`
	Authenticated bool       `json:"authenticated"`
	NeedsReauth   bool       `json:"needs_reauth"`
	Email         string     `json:"email"`
	Expiry        *time.Time `json:"expiry,omitempty"`
	Scope         string     `json:"scope"`
}

// TokenStore manages thread-safe, atomic 0600 persistence and refresh of Gmail OAuth2 tokens.
type TokenStore struct {
	mu           sync.Mutex
	dataDir      string
	path         string
	clientID     string
	clientSecret string
	endpoints    Endpoints
	httpClient   *http.Client
	cached       *StoredToken
	cachedStamp  fileStamp
	hasLoaded    bool
	needsReauth  bool
}

type fileStamp struct {
	modTime time.Time
	size    int64
	ino     uint64
}

func fileStampFromInfo(info os.FileInfo) fileStamp {
	stamp := fileStamp{
		modTime: info.ModTime(),
		size:    info.Size(),
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.ino = st.Ino
	}
	return stamp
}

func (a fileStamp) equal(b fileStamp) bool {
	return a.modTime.Equal(b.modTime) && a.size == b.size && a.ino == b.ino
}

// NewTokenStore creates a TokenStore backed by <dataDir>/gmail_oauth_token.json.
func NewTokenStore(dataDir string, clientID, clientSecret string, endpoints Endpoints, httpClient *http.Client) *TokenStore {
	var tokenPath string
	if strings.TrimSpace(dataDir) != "" {
		tokenPath = filepath.Join(dataDir, constants.GmailOAuthTokenFileName)
	}
	return NewTokenStoreAtPath(tokenPath, clientID, clientSecret, endpoints, httpClient)
}

// NewTokenStoreAtPath creates a TokenStore backed by the exact tokenPath file.
func NewTokenStoreAtPath(tokenPath string, clientID, clientSecret string, endpoints Endpoints, httpClient *http.Client) *TokenStore {
	trimmedPath := strings.TrimSpace(tokenPath)
	var dataDir string
	if trimmedPath != "" {
		dataDir = filepath.Dir(trimmedPath)
	}
	if httpClient == nil {
		httpClient = NewHardenedHTTPClient(defaultHTTPTimeout)
	}
	return &TokenStore{
		dataDir:      dataDir,
		path:         trimmedPath,
		clientID:     strings.TrimSpace(clientID),
		clientSecret: strings.TrimSpace(clientSecret),
		endpoints:    resolveEndpoints(endpoints),
		httpClient:   httpClient,
	}
}

// Path returns the filesystem path of the persisted OAuth token file.
func (s *TokenStore) Path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.path
}

// SetCredentials updates the OAuth client credentials used for token refreshes.
func (s *TokenStore) SetCredentials(clientID, clientSecret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clientID = strings.TrimSpace(clientID)
	s.clientSecret = strings.TrimSpace(clientSecret)
}

// SetEndpoints updates the OAuth endpoints used for token refreshes.
func (s *TokenStore) SetEndpoints(endpoints Endpoints) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endpoints = resolveEndpoints(endpoints)
}

// SetHTTPClient replaces the HTTP client used for token refresh requests.
func (s *TokenStore) SetHTTPClient(httpClient *http.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if httpClient == nil {
		s.httpClient = NewHardenedHTTPClient(defaultHTTPTimeout)
		return
	}
	s.httpClient = httpClient
}

// ClearReauth resets the sticky re-authentication flag, e.g. after external token updates.
func (s *TokenStore) ClearReauth() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.needsReauth = false
}

// Load reads and validates the persisted OAuth token from disk.
func (s *TokenStore) Load() (*StoredToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, stamp, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	s.cached = cloneToken(tok)
	s.cachedStamp = stamp
	s.hasLoaded = true
	return cloneToken(tok), nil
}

// Save atomically persists tok to disk with 0600 permissions, refusing symlinks or non-regular files.
func (s *TokenStore) Save(tok *StoredToken) error {
	if tok == nil {
		return fmt.Errorf("cannot save nil gmail oauth token")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(tok)
}

// Delete removes the persisted OAuth token file (ignoring os.ErrNotExist) and clears cached state.
func (s *TokenStore) Delete() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.path != "" {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("failed to remove gmail oauth token file: %w", err)
		}
	}
	s.clearCacheLocked()
	return nil
}

// Status returns the current non-secret authentication status, checking disk if needed.
func (s *TokenStore) Status() AuthStatus {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.syncFromDiskLocked(); err != nil {
		return AuthStatus{}
	}
	if s.cached == nil {
		return AuthStatus{}
	}

	tok := s.cached
	hasToken := tok.AccessToken != "" || tok.RefreshToken != ""
	accessExpired := tok.AccessToken == "" || (!tok.Expiry.IsZero() && !tok.Expiry.After(time.Now()))
	needsReauth := s.needsReauth || (tok.RefreshToken == "" && accessExpired)
	authenticated := hasToken && !needsReauth

	var expiryPtr *time.Time
	if !tok.Expiry.IsZero() {
		exp := tok.Expiry
		expiryPtr = &exp
	}

	return AuthStatus{
		HasToken:      hasToken,
		Authenticated: authenticated,
		NeedsReauth:   needsReauth,
		Email:         tok.Email,
		Expiry:        expiryPtr,
		Scope:         tok.Scope,
	}
}

// ValidAccessToken returns a valid OAuth2 access token, reloading from disk if mtime changed
// and refreshing via the token endpoint if expired or within the expiry margin.
func (s *TokenStore) ValidAccessToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.prepareCachedTokenLocked(); err != nil {
		return "", err
	}

	if s.cached.AccessToken != "" && (s.cached.Expiry.IsZero() || s.cached.Expiry.After(time.Now().Add(tokenExpiryMargin))) {
		return s.cached.AccessToken, nil
	}

	return s.refreshAndSaveLocked(ctx)
}

// ForceRefresh reloads the token from disk if updated and unconditionally performs a
// refresh_token exchange to obtain and persist a fresh access token.
func (s *TokenStore) ForceRefresh(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.prepareCachedTokenLocked(); err != nil {
		return "", err
	}

	return s.refreshAndSaveLocked(ctx)
}

func (s *TokenStore) prepareCachedTokenLocked() error {
	if err := s.syncFromDiskLocked(); err != nil {
		return err
	}
	if s.needsReauth {
		return fmt.Errorf("%w: cached token previously failed refresh", ErrReauthRequired)
	}
	if s.cached == nil {
		return fmt.Errorf("%w: no token loaded", ErrTokenNotFound)
	}
	return nil
}

func (s *TokenStore) refreshAndSaveLocked(ctx context.Context) (string, error) {
	if s.cached.RefreshToken == "" {
		s.needsReauth = true
		return "", fmt.Errorf("%w: refresh token is missing", ErrReauthRequired)
	}

	refreshed, err := s.refreshTokenLocked(ctx, s.cached)
	if err != nil {
		return "", err
	}
	if err := s.saveLocked(refreshed); err != nil {
		return "", fmt.Errorf("failed to persist refreshed token: %w", err)
	}
	return refreshed.AccessToken, nil
}

func (s *TokenStore) clearCacheLocked() {
	s.cached = nil
	s.cachedStamp = fileStamp{}
	s.hasLoaded = false
	s.needsReauth = false
}

func (s *TokenStore) syncFromDiskLocked() error {
	if s.path == "" {
		s.clearCacheLocked()
		return fmt.Errorf("gmail oauth token path is not configured")
	}

	info, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.clearCacheLocked()
			return fmt.Errorf("%w: %s", ErrTokenNotFound, s.path)
		}
		return fmt.Errorf("failed to stat gmail oauth token file: %w", err)
	}
	if err := validateTokenFileInfo(info); err != nil {
		return err
	}

	diskStamp := fileStampFromInfo(info)
	if !s.hasLoaded || !diskStamp.equal(s.cachedStamp) {
		tok, stamp, err := s.loadLocked()
		if err != nil {
			return err
		}
		s.cached = cloneToken(tok)
		s.cachedStamp = stamp
		s.hasLoaded = true
		s.needsReauth = false
	}
	return nil
}

func (s *TokenStore) loadLocked() (*StoredToken, fileStamp, error) {
	if s.path == "" {
		return nil, fileStamp{}, fmt.Errorf("gmail oauth token path is not configured")
	}

	linfo, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fileStamp{}, fmt.Errorf("%w: %s", ErrTokenNotFound, s.path)
		}
		return nil, fileStamp{}, fmt.Errorf("failed to stat gmail oauth token file: %w", err)
	}
	if err := validateTokenFileInfo(linfo); err != nil {
		return nil, fileStamp{}, err
	}

	f, err := os.OpenFile(s.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fileStamp{}, fmt.Errorf("%w: %s", ErrTokenNotFound, s.path)
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, fileStamp{}, fmt.Errorf("%w: token path is a symlink", ErrUnsafeTokenFile)
		}
		return nil, fileStamp{}, fmt.Errorf("failed to open gmail oauth token file: %w", err)
	}
	defer func() {
		// Read-only file; close errors do not affect already-read bytes.
		_ = f.Close()
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, fileStamp{}, fmt.Errorf("failed to stat opened gmail oauth token file: %w", err)
	}
	if err := validateTokenFileInfo(info); err != nil {
		return nil, fileStamp{}, err
	}

	data, err := io.ReadAll(io.LimitReader(f, maxTokenFileBytes+1))
	if err != nil {
		return nil, fileStamp{}, fmt.Errorf("failed to read gmail oauth token file: %w", err)
	}
	if int64(len(data)) > maxTokenFileBytes {
		return nil, fileStamp{}, fmt.Errorf("gmail oauth token file exceeds %d byte limit", maxTokenFileBytes)
	}

	var tok StoredToken
	if err := json.Unmarshal(data, &tok); err != nil {
		return nil, fileStamp{}, fmt.Errorf("failed to parse gmail oauth token json: %w", err)
	}
	return &tok, fileStampFromInfo(info), nil
}

func (s *TokenStore) saveLocked(tok *StoredToken) error {
	if s.path == "" || s.dataDir == "" {
		return fmt.Errorf("gmail oauth token path is not configured")
	}

	if err := os.MkdirAll(s.dataDir, 0700); err != nil {
		return fmt.Errorf("failed to create token directory: %w", err)
	}

	if info, err := os.Lstat(s.path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: refusing to overwrite symlink", ErrUnsafeTokenFile)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: token path is not a regular file", ErrUnsafeTokenFile)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to stat token path: %w", err)
	}

	cloned := cloneToken(tok)
	encoded, err := json.MarshalIndent(cloned, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal gmail oauth token: %w", err)
	}
	encoded = append(encoded, '\n')

	tmpFile, err := os.CreateTemp(s.dataDir, tokenTempFilePrefix)
	if err != nil {
		return fmt.Errorf("failed to create temp token file: %w", err)
	}
	tmpPath := tmpFile.Name()
	closed := false
	cleanup := true
	defer func() {
		if !closed {
			_ = tmpFile.Close() // best-effort close on error path
		}
		if cleanup {
			_ = os.Remove(tmpPath) // best-effort cleanup on error path
		}
	}()

	if err := tmpFile.Chmod(0600); err != nil {
		return fmt.Errorf("failed to set 0600 mode on temp token file: %w", err)
	}
	if _, err := tmpFile.Write(encoded); err != nil {
		return fmt.Errorf("failed to write temp token file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("failed to sync temp token file: %w", err)
	}
	closed = true
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temp token file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("failed to atomically replace token file: %w", err)
	}
	cleanup = false

	var stamp fileStamp
	if info, err := os.Lstat(s.path); err == nil {
		stamp = fileStampFromInfo(info)
	}

	s.cached = cloned
	s.cachedStamp = stamp
	s.hasLoaded = true
	s.needsReauth = false
	return nil
}

func (s *TokenStore) refreshTokenLocked(ctx context.Context, current *StoredToken) (*StoredToken, error) {
	if s.clientID == "" {
		return nil, fmt.Errorf("gmail oauth client_id is not configured")
	}
	tokenURL := s.endpoints.TokenURL
	if tokenURL == "" {
		tokenURL = DefaultEndpoints().TokenURL
	}

	form := url.Values{}
	form.Set("client_id", s.clientID)
	if s.clientSecret != "" {
		form.Set("client_secret", s.clientSecret)
	}
	form.Set("refresh_token", current.RefreshToken)
	form.Set("grant_type", "refresh_token")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to build token refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	client := s.httpClient
	if client == nil {
		client = NewHardenedHTTPClient(defaultHTTPTimeout)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gmail token refresh request failed: %w", err)
	}
	defer func() {
		// Response body already read below; close errors are non-actionable.
		_ = resp.Body.Close()
	}()

	body, err := readLimitedBody(resp.Body, maxOAuthBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read gmail token refresh response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var errResp oauthErrorResponse
		_ = json.Unmarshal(body, &errResp) // best-effort diagnostic parse on HTTP error
		if resp.StatusCode == http.StatusBadRequest && (errResp.Error == "invalid_grant" || errResp.Error == "unauthorized_client") {
			s.needsReauth = true
			desc := strings.TrimSpace(errResp.ErrorDescription)
			if desc == "" {
				desc = errResp.Error
			}
			return nil, fmt.Errorf("%w: %s", ErrReauthRequired, desc)
		}
		if errResp.Error != "" {
			return nil, fmt.Errorf("gmail token refresh failed (%d): %s", resp.StatusCode, errResp.Error)
		}
		return nil, fmt.Errorf("gmail token refresh failed with status %d", resp.StatusCode)
	}

	var tokResp oauthTokenResponse
	if err := json.Unmarshal(body, &tokResp); err != nil {
		return nil, fmt.Errorf("failed to parse gmail token refresh response: %w", err)
	}
	if strings.TrimSpace(tokResp.AccessToken) == "" {
		return nil, fmt.Errorf("gmail token refresh response missing access_token")
	}

	updated := &StoredToken{
		AccessToken:  tokResp.AccessToken,
		RefreshToken: tokResp.RefreshToken,
		TokenType:    tokResp.TokenType,
		Scope:        tokResp.Scope,
		Email:        current.Email,
	}
	if updated.RefreshToken == "" {
		updated.RefreshToken = current.RefreshToken
	}
	if updated.TokenType == "" {
		updated.TokenType = current.TokenType
	}
	if updated.Scope == "" {
		updated.Scope = current.Scope
	}
	if tokResp.ExpiresIn > 0 {
		updated.Expiry = time.Now().Add(time.Duration(tokResp.ExpiresIn) * time.Second)
	}
	return updated, nil
}

func validateTokenFileInfo(info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: token path is a symlink", ErrUnsafeTokenFile)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: token path is not a regular file", ErrUnsafeTokenFile)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%w: token file mode %04o grants group or other access", ErrUnsafeTokenFile, info.Mode().Perm())
	}
	return nil
}

func cloneToken(tok *StoredToken) *StoredToken {
	if tok == nil {
		return nil
	}
	cp := *tok
	return &cp
}
