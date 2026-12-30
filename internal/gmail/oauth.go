package gmail

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultOAuthScope is the minimum Gmail API scope required for bidirectional label sync and send.
	DefaultOAuthScope = "https://www.googleapis.com/auth/gmail.modify"
	// MCPReadOnlyOAuthScope is the read-only Gmail API scope for MCP/agentic on-demand message hydration.
	MCPReadOnlyOAuthScope = "https://www.googleapis.com/auth/gmail.readonly"

	defaultOAuthFlowTimeout = 3 * time.Minute
	maxOAuthRedirects       = 10
	oauthVerifierBytes      = 64
	oauthStateBytes         = 32
)

// Endpoints holds the Google OAuth2 and Gmail profile endpoints used during authorization and refresh.
type Endpoints struct {
	AuthURL    string
	TokenURL   string
	RevokeURL  string
	ProfileURL string
}

// DefaultEndpoints returns Google's official OAuth2 and Gmail API endpoints.
func DefaultEndpoints() Endpoints {
	return Endpoints{
		AuthURL:    "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:   "https://oauth2.googleapis.com/token",
		RevokeURL:  "https://oauth2.googleapis.com/revoke",
		ProfileURL: "https://gmail.googleapis.com/gmail/v1/users/me/profile",
	}
}

func resolveEndpoints(ep Endpoints) Endpoints {
	if ep == (Endpoints{}) {
		return DefaultEndpoints()
	}
	def := DefaultEndpoints()
	if ep.AuthURL == "" {
		ep.AuthURL = def.AuthURL
	}
	if ep.TokenURL == "" {
		ep.TokenURL = def.TokenURL
	}
	if ep.RevokeURL == "" {
		ep.RevokeURL = def.RevokeURL
	}
	// Preserve an empty ProfileURL when the caller supplied custom endpoints
	// so tests can intentionally omit the profile lookup endpoint.
	return ep
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

type oauthErrorResponse struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

type gmailProfileResponse struct {
	EmailAddress string `json:"emailAddress"`
}

// GenerateCodeVerifier generates an RFC 7636 cryptographically random PKCE code verifier.
func GenerateCodeVerifier() (string, error) {
	b := make([]byte, oauthVerifierBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate pkce code verifier: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// CodeChallengeS256 computes the RFC 7636 S256 PKCE code challenge for verifier.
func CodeChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// GenerateOAuthState generates a 256-bit cryptographically random OAuth2 state token.
func GenerateOAuthState() (string, error) {
	b := make([]byte, oauthStateBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate oauth state: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// NewHardenedHTTPClient creates an HTTP client enforcing same-origin, no-downgrade redirects.
// HTTP redirects are permitted only when the original request targets a loopback address.
func NewHardenedHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxOAuthRedirects {
				return fmt.Errorf("stopped after %d redirects", maxOAuthRedirects)
			}
			if len(via) == 0 {
				return nil
			}
			orig := via[0].URL
			if !strings.EqualFold(req.URL.Scheme, orig.Scheme) || !strings.EqualFold(req.URL.Host, orig.Host) {
				return fmt.Errorf("refusing cross-origin or scheme-changing redirect to %s://%s", req.URL.Scheme, req.URL.Host)
			}
			if !strings.EqualFold(req.URL.Scheme, "https") && !isLoopbackHTTPURL(orig) {
				return fmt.Errorf("refusing insecure redirect scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
}

func isLoopbackHTTPURL(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func readLimitedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeded %d byte limit", limit)
	}
	return data, nil
}

// OAuthFlowOptions configures the loopback PKCE OAuth2 authorization flow.
type OAuthFlowOptions struct {
	Port        int
	LoginHint   string
	Scope       string
	Timeout     time.Duration
	OpenBrowser func(authURL string) error
	// ManualURLReader optionally reads a pasted callback URL in headless mode.
	// Callers passing a blocking pipe or reader should close it after flow
	// completion or cancellation to unblock scanner.Scan().
	ManualURLReader io.Reader
	OnURLReady      func(authURL, redirectURI string)
}

type callbackOutcome struct {
	code string
	err  error
}

type preparedLoopbackFlow struct {
	store        *TokenStore
	clientID     string
	clientSecret string
	endpoints    Endpoints
	opts         OAuthFlowOptions
	verifier     string
	state        string
	redirectURI  string
	authURL      string
	listener     net.Listener
	server       *http.Server
	outcomeCh    chan callbackOutcome
	once         sync.Once
	doneCh       chan struct{}
	wg           sync.WaitGroup
}

func prepareLoopbackFlow(store *TokenStore, clientID, clientSecret string, endpoints Endpoints, opts OAuthFlowOptions) (*preparedLoopbackFlow, error) {
	if store == nil {
		return nil, fmt.Errorf("token store is nil")
	}
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if clientID == "" {
		return nil, fmt.Errorf("gmail oauth client_id is required")
	}
	if opts.Port < 0 || opts.Port > 65535 {
		return nil, fmt.Errorf("invalid oauth loopback port %d", opts.Port)
	}

	resolved := resolveEndpoints(endpoints)
	verifier, err := GenerateCodeVerifier()
	if err != nil {
		return nil, err
	}
	challenge := CodeChallengeS256(verifier)
	state, err := GenerateOAuthState()
	if err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", opts.Port))
	if err != nil {
		return nil, fmt.Errorf("failed to bind loopback oauth listener: %w", err)
	}

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close() // best-effort listener cleanup on unexpected addr type
		return nil, fmt.Errorf("unexpected listener address type %T", ln.Addr())
	}
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/oauth2/callback", tcpAddr.Port)

	scope := strings.TrimSpace(opts.Scope)
	if scope == "" {
		scope = DefaultOAuthScope
	}
	opts.Scope = scope

	authURL, err := buildAuthURL(resolved.AuthURL, clientID, redirectURI, state, challenge, opts.LoginHint, scope)
	if err != nil {
		_ = ln.Close() // best-effort listener cleanup on URL build error
		return nil, err
	}

	flow := &preparedLoopbackFlow{
		store:        store,
		clientID:     clientID,
		clientSecret: clientSecret,
		endpoints:    resolved,
		opts:         opts,
		verifier:     verifier,
		state:        state,
		redirectURI:  redirectURI,
		authURL:      authURL,
		listener:     ln,
		outcomeCh:    make(chan callbackOutcome, 1),
		doneCh:       make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/callback", flow.handleCallback)
	flow.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	return flow, nil
}

func buildAuthURL(baseAuthURL, clientID, redirectURI, state, challenge, loginHint, scope string) (string, error) {
	u, err := url.Parse(baseAuthURL)
	if err != nil {
		return "", fmt.Errorf("invalid oauth authorization url: %w", err)
	}
	if strings.TrimSpace(scope) == "" {
		scope = DefaultOAuthScope
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", scope)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	if hint := strings.TrimSpace(loginHint); hint != "" {
		q.Set("login_hint", hint)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (f *preparedLoopbackFlow) sendOutcome(out callbackOutcome) {
	f.once.Do(func() {
		f.outcomeCh <- out
	})
}

func (f *preparedLoopbackFlow) handleCallback(w http.ResponseWriter, r *http.Request) {
	setCallbackSecurityHeaders(w)
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeCallbackHTML(w, "Authorization Error", "Method not allowed.")
		return
	}

	q := r.URL.Query()
	gotState := q.Get("state")
	if subtle.ConstantTimeCompare([]byte(gotState), []byte(f.state)) != 1 {
		w.WriteHeader(http.StatusBadRequest)
		writeCallbackHTML(w, "Authorization Failed", "Invalid OAuth state parameter. Please restart authorization from Undine.")
		return
	}

	if oauthErr := strings.TrimSpace(q.Get("error")); oauthErr != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		msg := oauthErr
		if desc != "" {
			msg = fmt.Sprintf("%s: %s", oauthErr, desc)
		}
		w.WriteHeader(http.StatusBadRequest)
		writeCallbackHTML(w, "Authorization Denied", msg)
		f.sendOutcome(callbackOutcome{err: fmt.Errorf("oauth authorization error: %s", msg)})
		return
	}

	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		w.WriteHeader(http.StatusBadRequest)
		writeCallbackHTML(w, "Authorization Failed", "Authorization code was missing from callback.")
		return
	}

	w.WriteHeader(http.StatusOK)
	writeCallbackHTML(w, "Authorization Complete", "Gmail authorization succeeded. You may close this browser tab and return to Undine.")
	f.sendOutcome(callbackOutcome{code: code})
}

func setCallbackSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
}

func writeCallbackHTML(w http.ResponseWriter, title, message string) {
	safeTitle := html.EscapeString(title)
	safeMsg := html.EscapeString(message)
	// Best-effort HTML body write after status/headers have already been sent.
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>%s</title>
<style>body{font-family:sans-serif;max-width:560px;margin:48px auto;padding:0 16px;color:#1f2937}h1{font-size:1.25rem}</style>
</head>
<body>
<h1>%s</h1>
<p>%s</p>
</body>
</html>
`, safeTitle, safeTitle, safeMsg)
}

func (f *preparedLoopbackFlow) start(ctx context.Context) {
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		if err := f.server.Serve(f.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			f.sendOutcome(callbackOutcome{err: fmt.Errorf("oauth loopback server failed: %w", err)})
		}
	}()

	if f.opts.ManualURLReader != nil {
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			f.readManualURL(ctx)
		}()
	}
}

func (f *preparedLoopbackFlow) readManualURL(ctx context.Context) {
	type scanResult struct {
		line string
		ok   bool
		err  error
	}
	lineCh := make(chan scanResult, 1)
	scanner := bufio.NewScanner(f.opts.ManualURLReader)
	scanner.Buffer(make([]byte, 4096), 64*1024)

	go func() {
		for scanner.Scan() {
			text := strings.TrimSpace(scanner.Text())
			if text == "" {
				continue
			}
			select {
			case lineCh <- scanResult{line: text, ok: true}:
			case <-ctx.Done():
				return
			case <-f.doneCh:
				return
			}
			return
		}
		select {
		case lineCh <- scanResult{ok: false, err: scanner.Err()}:
		case <-ctx.Done():
		case <-f.doneCh:
		}
	}()

	select {
	case <-ctx.Done():
		return
	case <-f.doneCh:
		return
	case res := <-lineCh:
		if !res.ok {
			if res.err != nil {
				f.sendOutcome(callbackOutcome{err: fmt.Errorf("failed reading manual callback url: %w", res.err)})
			}
			return
		}
		code, err := parseManualCallbackURL(res.line, f.state)
		if err != nil {
			f.sendOutcome(callbackOutcome{err: err})
			return
		}
		f.sendOutcome(callbackOutcome{code: code})
	}
}

func parseManualCallbackURL(rawLine, expectedState string) (string, error) {
	cleaned := strings.TrimSpace(rawLine)
	cleaned = strings.Trim(cleaned, `"'<>`)
	u, err := url.Parse(cleaned)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid pasted callback url")
	}
	q := u.Query()
	gotState := q.Get("state")
	if subtle.ConstantTimeCompare([]byte(gotState), []byte(expectedState)) != 1 {
		return "", fmt.Errorf("invalid oauth state in pasted callback url")
	}
	if oauthErr := strings.TrimSpace(q.Get("error")); oauthErr != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		if desc != "" {
			return "", fmt.Errorf("oauth authorization error: %s: %s", oauthErr, desc)
		}
		return "", fmt.Errorf("oauth authorization error: %s", oauthErr)
	}
	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		return "", fmt.Errorf("missing authorization code in pasted callback url")
	}
	return code, nil
}

func (f *preparedLoopbackFlow) shutdownServer() {
	close(f.doneCh)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = f.server.Shutdown(shutdownCtx) // best-effort graceful shutdown of loopback listener
	_ = f.listener.Close()             // ensure listener socket closes even if already closed
	f.wg.Wait()
}

func (f *preparedLoopbackFlow) waitAndExchange(ctx context.Context) (*StoredToken, error) {
	var code string
	select {
	case out := <-f.outcomeCh:
		f.shutdownServer()
		if out.err != nil {
			return nil, out.err
		}
		code = out.code
	case <-ctx.Done():
		f.shutdownServer()
		return nil, fmt.Errorf("oauth authorization cancelled or timed out: %w", ctx.Err())
	}

	httpClient := f.store.httpClientSnapshot()
	tokResp, err := exchangeAuthorizationCode(ctx, httpClient, f.endpoints.TokenURL, f.clientID, f.clientSecret, f.redirectURI, code, f.verifier)
	if err != nil {
		return nil, err
	}

	email := strings.TrimSpace(f.opts.LoginHint)
	if f.endpoints.ProfileURL != "" {
		fetchedEmail, err := fetchProfileEmail(ctx, httpClient, f.endpoints.ProfileURL, tokResp.AccessToken)
		if err != nil {
			return nil, err
		}
		if fetchedEmail != "" {
			email = fetchedEmail
		}
	}

	refreshToken := tokResp.RefreshToken
	scope := tokResp.Scope
	tokenType := tokResp.TokenType
	if existing, err := f.store.Load(); err == nil && existing != nil {
		if refreshToken == "" {
			refreshToken = existing.RefreshToken
		}
		if scope == "" {
			scope = existing.Scope
		}
		if tokenType == "" {
			tokenType = existing.TokenType
		}
		if email == "" {
			email = existing.Email
		}
	}

	if tokenType == "" {
		tokenType = "Bearer"
	}
	if scope == "" {
		scope = strings.TrimSpace(f.opts.Scope)
	}
	if scope == "" {
		scope = DefaultOAuthScope
	}

	stored := &StoredToken{
		AccessToken:  tokResp.AccessToken,
		RefreshToken: refreshToken,
		TokenType:    tokenType,
		Scope:        scope,
		Email:        email,
	}
	if tokResp.ExpiresIn > 0 {
		stored.Expiry = time.Now().Add(time.Duration(tokResp.ExpiresIn) * time.Second)
	}

	if err := f.store.Save(stored); err != nil {
		return nil, fmt.Errorf("failed to persist gmail oauth token: %w", err)
	}
	return stored, nil
}

func (s *TokenStore) httpClientSnapshot() *http.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.httpClient == nil {
		return NewHardenedHTTPClient(defaultHTTPTimeout)
	}
	return s.httpClient
}

func exchangeAuthorizationCode(ctx context.Context, httpClient *http.Client, tokenURL, clientID, clientSecret, redirectURI, code, verifier string) (*oauthTokenResponse, error) {
	if httpClient == nil {
		httpClient = NewHardenedHTTPClient(defaultHTTPTimeout)
	}

	form := url.Values{}
	form.Set("code", code)
	form.Set("client_id", clientID)
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	form.Set("redirect_uri", redirectURI)
	form.Set("grant_type", "authorization_code")
	form.Set("code_verifier", verifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create token exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oauth token exchange failed: %w", err)
	}
	defer func() {
		// Response body already read below; close errors are non-actionable.
		_ = resp.Body.Close()
	}()

	body, err := readLimitedBody(resp.Body, maxOAuthBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read oauth token exchange response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var errResp oauthErrorResponse
		_ = json.Unmarshal(body, &errResp) // best-effort diagnostic parse on HTTP error
		if errResp.Error != "" {
			if errResp.ErrorDescription != "" {
				return nil, fmt.Errorf("oauth token exchange failed (%d): %s: %s", resp.StatusCode, errResp.Error, errResp.ErrorDescription)
			}
			return nil, fmt.Errorf("oauth token exchange failed (%d): %s", resp.StatusCode, errResp.Error)
		}
		return nil, fmt.Errorf("oauth token exchange failed with status %d", resp.StatusCode)
	}

	var tokResp oauthTokenResponse
	if err := json.Unmarshal(body, &tokResp); err != nil {
		return nil, fmt.Errorf("failed to decode oauth token exchange response: %w", err)
	}
	if strings.TrimSpace(tokResp.AccessToken) == "" {
		return nil, fmt.Errorf("oauth token exchange response missing access_token")
	}
	return &tokResp, nil
}

func fetchProfileEmail(ctx context.Context, httpClient *http.Client, profileURL, accessToken string) (string, error) {
	if httpClient == nil {
		httpClient = NewHardenedHTTPClient(defaultHTTPTimeout)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, profileURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create gmail profile request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gmail profile request failed: %w", err)
	}
	defer func() {
		// Response body already read below; close errors are non-actionable.
		_ = resp.Body.Close()
	}()

	body, err := readLimitedBody(resp.Body, maxOAuthBodyBytes)
	if err != nil {
		return "", fmt.Errorf("failed to read gmail profile response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gmail profile request failed with status %d", resp.StatusCode)
	}

	var prof gmailProfileResponse
	if err := json.Unmarshal(body, &prof); err != nil {
		return "", fmt.Errorf("failed to decode gmail profile response: %w", err)
	}
	return strings.TrimSpace(prof.EmailAddress), nil
}

// RunLoopbackAuthFlow runs a blocking loopback PKCE OAuth2 authorization flow, exchanges the code,
// optionally queries Gmail profile email, and persists the resulting token atomically into store.
func RunLoopbackAuthFlow(ctx context.Context, store *TokenStore, clientID, clientSecret string, endpoints Endpoints, opts OAuthFlowOptions) (*StoredToken, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultOAuthFlowTimeout
	}
	flowCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	flow, err := prepareLoopbackFlow(store, clientID, clientSecret, endpoints, opts)
	if err != nil {
		return nil, err
	}

	flow.start(flowCtx)

	if opts.OnURLReady != nil {
		opts.OnURLReady(flow.authURL, flow.redirectURI)
	}
	if opts.OpenBrowser != nil {
		if err := opts.OpenBrowser(flow.authURL); err != nil {
			if opts.OnURLReady == nil && opts.ManualURLReader == nil {
				flow.shutdownServer()
				return nil, fmt.Errorf("failed to open browser: %w", err)
			}
		}
	}

	return flow.waitAndExchange(flowCtx)
}

// ErrOAuthManagerClosed is returned when StartAsyncFlow is called after Close.
var ErrOAuthManagerClosed = errors.New("gmail oauth session manager closed")

type oauthSession struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// OAuthSessionManager coordinates non-blocking, single-flight loopback OAuth2 flows for the Web UI.
type OAuthSessionManager struct {
	startMu sync.Mutex
	mu      sync.Mutex
	closed  bool
	active  *oauthSession
}

// NewOAuthSessionManager creates an OAuthSessionManager.
func NewOAuthSessionManager() *OAuthSessionManager {
	return &OAuthSessionManager{}
}

// IsActive reports whether an asynchronous OAuth2 authorization session is currently pending.
func (m *OAuthSessionManager) IsActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active != nil
}

// Close marks the manager closed, rejecting subsequent StartAsyncFlow calls, and cancels any
// active OAuth2 authorization session while waiting for its listener to shut down.
func (m *OAuthSessionManager) Close() {
	if m == nil {
		return
	}
	m.startMu.Lock()
	m.mu.Lock()
	m.closed = true
	sess := m.active
	m.active = nil
	m.mu.Unlock()
	m.startMu.Unlock()

	if sess != nil {
		sess.cancel()
		<-sess.done
	}
}

// CancelActive cancels any active OAuth2 authorization session and waits for its listener to shut down.
func (m *OAuthSessionManager) CancelActive() {
	m.mu.Lock()
	sess := m.active
	m.active = nil
	m.mu.Unlock()

	if sess != nil {
		sess.cancel()
		<-sess.done
	}
}

// StartAsyncFlow cancels any prior pending session, binds a loopback listener synchronously,
// and waits asynchronously for the OAuth2 callback before invoking onComplete.
func (m *OAuthSessionManager) StartAsyncFlow(ctx context.Context, store *TokenStore, clientID, clientSecret string, endpoints Endpoints, opts OAuthFlowOptions, onComplete func(*StoredToken, error)) (authURL string, expiresInSec int, err error) {
	m.startMu.Lock()
	defer m.startMu.Unlock()

	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return "", 0, ErrOAuthManagerClosed
	}

	m.CancelActive()

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultOAuthFlowTimeout
	}
	flowCtx, cancel := context.WithTimeout(ctx, timeout)

	flow, err := prepareLoopbackFlow(store, clientID, clientSecret, endpoints, opts)
	if err != nil {
		cancel()
		return "", 0, err
	}

	sess := &oauthSession{
		cancel: cancel,
		done:   make(chan struct{}),
	}

	m.mu.Lock()
	m.active = sess
	m.mu.Unlock()

	flow.start(flowCtx)

	if opts.OnURLReady != nil {
		opts.OnURLReady(flow.authURL, flow.redirectURI)
	}

	go func() {
		defer close(sess.done)
		defer cancel()

		tok, waitErr := flow.waitAndExchange(flowCtx)

		m.mu.Lock()
		if m.active == sess {
			m.active = nil
		}
		m.mu.Unlock()

		if onComplete != nil {
			onComplete(tok, waitErr)
		}
	}()

	return flow.authURL, int(timeout.Seconds()), nil
}

// RevokeToken revokes an OAuth2 access or refresh token via a form-encoded POST request body.
func RevokeToken(ctx context.Context, httpClient *http.Client, revokeURL, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return fmt.Errorf("oauth token is required for revocation")
	}
	if strings.TrimSpace(revokeURL) == "" {
		revokeURL = DefaultEndpoints().RevokeURL
	}
	if httpClient == nil {
		httpClient = NewHardenedHTTPClient(defaultHTTPTimeout)
	}

	form := url.Values{}
	form.Set("token", token)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("failed to create token revocation request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("oauth token revocation failed: %w", err)
	}
	defer func() {
		// Response body already read below; close errors are non-actionable.
		_ = resp.Body.Close()
	}()

	body, err := readLimitedBody(resp.Body, maxOAuthBodyBytes)
	if err != nil {
		return fmt.Errorf("failed to read oauth revocation response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var errResp oauthErrorResponse
		_ = json.Unmarshal(body, &errResp) // best-effort diagnostic parse on HTTP error
		if errResp.Error != "" {
			return fmt.Errorf("oauth token revocation failed (%d): %s", resp.StatusCode, errResp.Error)
		}
		return fmt.Errorf("oauth token revocation failed with status %d", resp.StatusCode)
	}
	return nil
}
