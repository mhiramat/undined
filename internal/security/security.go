// Package security enforces multi-user POSIX token authentication, DNS rebinding mitigation,
// and CSRF origin defense for UndineD.
package security

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"undined-go/internal/constants"
)

// SecurityManager coordinates authentication and request validation.
type SecurityManager struct {
	Host           string
	Port           int
	DataDir        string
	TokenPath      string
	Token          string
	AllowedHosts   map[string]struct{}
	AllowedOrigins map[string]struct{}
}

// NewSecurityManager initializes the security context, creating or loading the 0600 auth token.
func NewSecurityManager(host string, port int, dataDir string, forceRenew ...bool) (*SecurityManager, error) {
	if host == "" {
		host = constants.DefaultHost
	}
	if port <= 0 {
		port = constants.DefaultPort
	}
	if dataDir == "" {
		dataDir = constants.DefaultDataDir
	}

	sm := &SecurityManager{
		Host:           host,
		Port:           port,
		DataDir:        dataDir,
		TokenPath:      filepath.Join(dataDir, constants.AuthTokenFileName),
		AllowedHosts:   make(map[string]struct{}),
		AllowedOrigins: make(map[string]struct{}),
	}

	// Register allowed Host headers and exact Origins for the configured port.
	sm.registerHostAndOrigin(port)

	renew := len(forceRenew) > 0 && forceRenew[0]
	var token string
	var err error
	if renew {
		token, err = sm.RenewToken()
	} else {
		token, err = sm.initToken()
	}
	if err != nil {
		return nil, fmt.Errorf("failed to initialize auth token: %w", err)
	}
	sm.Token = token

	return sm, nil
}

// normalizeOrigin canonicalizes a scheme and host[:port] into a lowercase
// origin string, stripping redundant default ports (:80 for http, :443 for https).
func normalizeOrigin(scheme, host string) string {
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	host = strings.ToLower(strings.TrimSpace(host))
	if h, p, err := net.SplitHostPort(host); err == nil {
		if (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
			if strings.Contains(h, ":") {
				host = "[" + h + "]"
			} else {
				host = h
			}
		}
	}
	return scheme + "://" + host
}

// AddAllowedHosts registers additional trusted Host header values (host or host:port),
// e.g. ChromeOS Crostini VM hostnames such as "penguin.linux.test".
// Entries containing wildcards, whitespace, schemes, or path separators are ignored.
// Call before serving HTTP requests.
func (sm *SecurityManager) AddAllowedHosts(hosts []string) {
	if sm == nil {
		return
	}
	if sm.AllowedHosts == nil {
		sm.AllowedHosts = make(map[string]struct{})
	}
	for _, raw := range hosts {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h == "" || strings.ContainsAny(h, "* \t\r\n/@") || strings.Contains(h, "://") {
			continue
		}
		sm.AllowedHosts[h] = struct{}{}
		if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
			unbracketed := strings.Trim(h, "[]")
			if unbracketed != "" {
				sm.AllowedHosts[unbracketed] = struct{}{}
			}
		} else if ip := net.ParseIP(h); ip != nil && strings.Contains(h, ":") {
			sm.AllowedHosts["["+h+"]"] = struct{}{}
		}
	}
}

// AddAllowedOrigins registers additional trusted origins (exact scheme://host[:port]),
// e.g. an HTTPS reverse proxy origin. Invalid or non-http(s) entries are ignored.
// Call before serving HTTP requests.
func (sm *SecurityManager) AddAllowedOrigins(origins []string) {
	if sm == nil {
		return
	}
	if sm.AllowedOrigins == nil {
		sm.AllowedOrigins = make(map[string]struct{})
	}
	for _, raw := range origins {
		trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
		if trimmed == "" {
			continue
		}
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			continue
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			continue
		}
		sm.AllowedOrigins[normalizeOrigin(scheme, u.Host)] = struct{}{}
	}
}

// RegisterPort registers an additional listening port in AllowedHosts and AllowedOrigins
// (for example, when binding to ephemeral port 0). Call before serving HTTP requests.
func (sm *SecurityManager) RegisterPort(port int) {
	if sm == nil || port <= 0 {
		return
	}
	sm.Port = port
	sm.registerHostAndOrigin(port)
}

func (sm *SecurityManager) registerHostAndOrigin(port int) {
	if sm.AllowedHosts == nil {
		sm.AllowedHosts = make(map[string]struct{})
	}
	if sm.AllowedOrigins == nil {
		sm.AllowedOrigins = make(map[string]struct{})
	}

	cleanHost := strings.Trim(sm.Host, "[]")
	portStr := strconv.Itoa(port)
	hosts := []string{
		net.JoinHostPort(cleanHost, portStr),
		net.JoinHostPort("localhost", portStr),
		net.JoinHostPort("127.0.0.1", portStr),
		net.JoinHostPort("::1", portStr),
		cleanHost,
		"localhost",
		"127.0.0.1",
		"::1",
		"[::1]",
	}
	if strings.Contains(cleanHost, ":") {
		hosts = append(hosts, "["+cleanHost+"]")
	}
	for _, h := range hosts {
		sm.AllowedHosts[strings.ToLower(h)] = struct{}{}
	}

	origins := []string{
		fmt.Sprintf("http://%s", net.JoinHostPort(cleanHost, portStr)),
		fmt.Sprintf("http://%s", net.JoinHostPort("localhost", portStr)),
		fmt.Sprintf("http://%s", net.JoinHostPort("127.0.0.1", portStr)),
		fmt.Sprintf("http://%s", net.JoinHostPort("::1", portStr)),
	}
	if port == 80 {
		h := cleanHost
		if strings.Contains(h, ":") {
			h = "[" + h + "]"
		}
		origins = append(origins,
			fmt.Sprintf("http://%s", h),
			"http://localhost",
			"http://127.0.0.1",
			"http://[::1]",
		)
	}
	for _, o := range origins {
		if u, err := url.Parse(strings.TrimRight(o, "/")); err == nil && u.Scheme != "" && u.Host != "" {
			sm.AllowedOrigins[normalizeOrigin(u.Scheme, u.Host)] = struct{}{}
		}
	}
}

// RenewToken generates a fresh 256-bit cryptographically secure token,
// writes it atomically to a 0600 temp file and renames it into sm.TokenPath,
// refusing to overwrite symlinks, and updates sm.Token.
func (sm *SecurityManager) RenewToken() (string, error) {
	if err := os.MkdirAll(sm.DataDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create data dir %s: %w", sm.DataDir, err)
	}

	if info, err := os.Lstat(sm.TokenPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing to overwrite symlink at %s", sm.TokenPath)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("auth token path %s is not a regular file", sm.TokenPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("failed to stat token path %s: %w", sm.TokenPath, err)
	}

	// Generate 32 cryptographically secure random bytes (64 hex characters)
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate random token: %w", err)
	}
	token := hex.EncodeToString(b)

	// Write atomically via a private 0600 temp file and rename so looser
	// permissions on a pre-existing file are never preserved.
	tmpFile, err := os.CreateTemp(sm.DataDir, ".auth_token.*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp token file: %w", err)
	}
	tmpPath := tmpFile.Name()
	closed := false
	cleanup := true
	defer func() {
		if !closed {
			_ = tmpFile.Close() // best-effort close on error path
		}
		if cleanup {
			_ = os.Remove(tmpPath) // best-effort temp file cleanup on error path
		}
	}()

	if err := tmpFile.Chmod(0600); err != nil {
		return "", fmt.Errorf("failed to set 0600 mode on temp token file: %w", err)
	}
	if _, err := tmpFile.WriteString(token); err != nil {
		return "", fmt.Errorf("failed to write token: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		return "", fmt.Errorf("failed to sync temp token file: %w", err)
	}
	closed = true
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("failed to close temp token file: %w", err)
	}
	if err := os.Rename(tmpPath, sm.TokenPath); err != nil {
		return "", fmt.Errorf("failed to atomically replace token file: %w", err)
	}
	cleanup = false

	sm.Token = token
	return token, nil
}

// initToken validates and loads an existing 0600 token file, or generates a fresh one.
// Symlinks are rejected; existing files with group/world permissions are rotated to 0600.
func (sm *SecurityManager) initToken() (string, error) {
	if err := os.MkdirAll(sm.DataDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create data dir %s: %w", sm.DataDir, err)
	}

	info, err := os.Lstat(sm.TokenPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sm.RenewToken()
		}
		return "", fmt.Errorf("failed to stat token file %s: %w", sm.TokenPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("refusing to load auth token from symlink %s", sm.TokenPath)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("auth token path %s is not a regular file", sm.TokenPath)
	}
	if info.Mode().Perm()&0077 != 0 {
		// Token file was readable/writable by group or others; rotate atomically to 0600.
		return sm.RenewToken()
	}

	data, err := os.ReadFile(sm.TokenPath)
	if err != nil {
		return "", fmt.Errorf("failed to read token file %s: %w", sm.TokenPath, err)
	}
	existing := strings.TrimSpace(string(data))
	if len(existing) == 64 {
		if _, decErr := hex.DecodeString(existing); decErr == nil {
			return existing, nil
		}
	}

	return sm.RenewToken()
}

// IsTokenValid checks whether the provided token matches sm.Token using constant-time comparison.
func (sm *SecurityManager) IsTokenValid(provided string) bool {
	provided = strings.TrimSpace(provided)
	if provided == "" || sm.Token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(sm.Token)) == 1
}

// TokenFingerprint returns the hex-encoded SHA-256 hash of the auth token.
func (sm *SecurityManager) TokenFingerprint() string {
	h := sha256.Sum256([]byte(sm.Token))
	return hex.EncodeToString(h[:])
}

// GetTokenFingerprint is an alias for TokenFingerprint retained for backward compatibility.
func (sm *SecurityManager) GetTokenFingerprint() string {
	return sm.TokenFingerprint()
}

// ValidateHost ensures the incoming Host header matches allowed interfaces (DNS rebinding defense).
func (sm *SecurityManager) ValidateHost(hostHeader string) bool {
	hostHeader = strings.ToLower(strings.TrimSpace(hostHeader))
	if hostHeader == "" {
		return false
	}
	if _, ok := sm.AllowedHosts[hostHeader]; ok {
		return true
	}
	if h, _, err := net.SplitHostPort(hostHeader); err == nil {
		if _, ok := sm.AllowedHosts[h]; ok {
			return true
		}
	}
	return false
}

// ValidateOrigin ensures state-modifying requests originate from statically registered
// allowed origins. Prefer ValidateRequestOrigin in HTTP middleware so SSH and VM
// port-forwarded requests matching a validated Host header are supported safely.
func (sm *SecurityManager) ValidateOrigin(method, originHeader, refererHeader string) bool {
	return sm.ValidateRequestOrigin(method, "", originHeader, refererHeader, "", false)
}

// ValidateRequestOrigin enforces CSRF defense for state-modifying requests.
// It rejects browser cross-site / same-site (cross-port) fetches via Sec-Fetch-Site
// when present, and requires Origin (or Referer origin) to either appear in
// AllowedOrigins or exactly match <scheme>://<hostHeader> when hostHeader itself
// passes ValidateHost. This permits SSH/VM port forwarding to any local port while
// still blocking cross-port localhost CSRF and DNS rebinding.
func (sm *SecurityManager) ValidateRequestOrigin(method, hostHeader, originHeader, refererHeader, secFetchSite string, isTLS bool) bool {
	method = strings.ToUpper(method)
	// Read-only methods don't mutate state
	if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
		return true
	}

	// Defense-in-depth: modern browsers always set Sec-Fetch-Site on fetches and
	// form submissions. Reject cross-site and cross-port (same-site) mutations.
	if sfs := strings.ToLower(strings.TrimSpace(secFetchSite)); sfs != "" {
		if sfs != "same-origin" && sfs != "none" {
			return false
		}
	}

	var candOrigin string
	switch {
	case strings.TrimSpace(originHeader) != "":
		u, err := url.Parse(strings.TrimRight(strings.TrimSpace(originHeader), "/"))
		if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return false
		}
		candOrigin = normalizeOrigin(scheme, u.Host)
	case strings.TrimSpace(refererHeader) != "":
		u, err := url.Parse(strings.TrimSpace(refererHeader))
		if err != nil || u.Host == "" {
			return false
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return false
		}
		candOrigin = normalizeOrigin(scheme, u.Host)
	default:
		// Neither Origin nor Referer provided (e.g. CLI curl or MCP client);
		// SecurityMiddleware separately requires Authorization: Bearer for API mutations.
		return true
	}

	if _, ok := sm.AllowedOrigins[candOrigin]; ok {
		return true
	}

	// Allow exact same-origin requests whose target Host header is validated
	// (supports SSH -L <local_port>:127.0.0.1:<remote_port> and VM port forwarding).
	trimmedHost := strings.TrimSpace(hostHeader)
	if trimmedHost != "" && sm.ValidateHost(trimmedHost) {
		expectedScheme := "http"
		if isTLS {
			expectedScheme = "https"
		}
		if candOrigin == normalizeOrigin(expectedScheme, trimmedHost) {
			return true
		}
	}

	return false
}

// ExtractToken extracts the authentication token from the Bearer header or session cookie.
// URL query parameter authentication (?token=) is intentionally not accepted for API routes.
func (sm *SecurityManager) ExtractToken(r *http.Request) string {
	// 1. Authorization: Bearer <token>
	authHdr := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
		return strings.TrimSpace(authHdr[7:])
	}

	// 2. Cookie undine_session
	if cookie, err := r.Cookie(constants.SessionCookieName); err == nil && cookie.Value != "" {
		return strings.TrimSpace(cookie.Value)
	}

	return ""
}
