package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPKCEAndStateHelpers(t *testing.T) {
	t.Parallel()

	v1, err := GenerateCodeVerifier()
	if err != nil {
		t.Fatalf("GenerateCodeVerifier() error = %v", err)
	}
	v2, err := GenerateCodeVerifier()
	if err != nil {
		t.Fatalf("GenerateCodeVerifier() second error = %v", err)
	}
	if len(v1) < 43 || len(v1) > 128 {
		t.Fatalf("len(CodeVerifier) = %d, want 43..128", len(v1))
	}
	if v1 == v2 {
		t.Fatalf("GenerateCodeVerifier() produced duplicate verifiers")
	}

	// RFC 7636 Appendix B test vector.
	const rfcVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	const wantRFCChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := CodeChallengeS256(rfcVerifier); got != wantRFCChallenge {
		t.Fatalf("CodeChallengeS256(%q) = %q, want %q", rfcVerifier, got, wantRFCChallenge)
	}

	s1, err := GenerateOAuthState()
	if err != nil {
		t.Fatalf("GenerateOAuthState() error = %v", err)
	}
	s2, err := GenerateOAuthState()
	if err != nil {
		t.Fatalf("GenerateOAuthState() second error = %v", err)
	}
	if len(s1) != 64 {
		t.Fatalf("len(GenerateOAuthState()) = %d, want 64", len(s1))
	}
	if s1 == s2 {
		t.Fatalf("GenerateOAuthState() produced duplicate states")
	}
}

func TestHardenedHTTPClientRejectsDowngradeAndCrossOriginRedirects(t *testing.T) {
	t.Parallel()

	client := NewHardenedHTTPClient(5 * time.Second)

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	crossOriginSrc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer crossOriginSrc.Close()

	if _, err := client.Get(crossOriginSrc.URL); err == nil {
		t.Fatalf("Get(crossOriginSrc) succeeded, want redirect rejection")
	}

	sameOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/done", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer sameOrigin.Close()

	resp, err := client.Get(sameOrigin.URL + "/start")
	if err != nil {
		t.Fatalf("Get(sameOrigin) error = %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("resp.Body.Close() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sameOrigin status = %d, want 200", resp.StatusCode)
	}

	// Verify https -> http downgrade rejection via CheckRedirect directly.
	httpsReq, err := http.NewRequest(http.MethodGet, "https://oauth2.googleapis.com/token", nil)
	if err != nil {
		t.Fatalf("http.NewRequest(https) error = %v", err)
	}
	httpReq, err := http.NewRequest(http.MethodGet, "http://oauth2.googleapis.com/token", nil)
	if err != nil {
		t.Fatalf("http.NewRequest(http) error = %v", err)
	}
	if err := client.CheckRedirect(httpReq, []*http.Request{httpsReq}); err == nil {
		t.Fatalf("CheckRedirect(https -> http) = nil, want downgrade rejection")
	}
}

func TestRunLoopbackAuthFlowHTTPAndStateValidation(t *testing.T) {
	t.Parallel()

	var capturedChallenge string
	var capturedRedirectURI string

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm() error = %v", err)
			}
			if got := r.FormValue("grant_type"); got != "authorization_code" {
				t.Errorf("grant_type = %q, want authorization_code", got)
			}
			if got := r.FormValue("code"); got != "auth-code-123" {
				t.Errorf("code = %q, want auth-code-123", got)
			}
			if got := r.FormValue("redirect_uri"); got != capturedRedirectURI {
				t.Errorf("redirect_uri = %q, want %q", got, capturedRedirectURI)
			}
			verifier := r.FormValue("code_verifier")
			if gotChallenge := CodeChallengeS256(verifier); gotChallenge != capturedChallenge {
				t.Errorf("CodeChallengeS256(verifier) = %q, want %q", gotChallenge, capturedChallenge)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "fresh-access-xyz",
				"refresh_token": "fresh-refresh-xyz",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"scope":         DefaultOAuthScope,
			}); err != nil {
				t.Errorf("Encode(/token) error = %v", err)
			}
		case "/profile":
			if got := r.Header.Get("Authorization"); got != "Bearer fresh-access-xyz" {
				t.Errorf("Authorization = %q, want Bearer fresh-access-xyz", got)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]string{
				"emailAddress": "dev@example.com",
			}); err != nil {
				t.Errorf("Encode(/profile) error = %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(oauthSrv.Close)

	dir := t.TempDir()
	endpoints := Endpoints{
		AuthURL:    oauthSrv.URL + "/auth",
		TokenURL:   oauthSrv.URL + "/token",
		ProfileURL: oauthSrv.URL + "/profile",
	}
	store := NewTokenStore(dir, "test-client-id", "test-client-secret", endpoints, oauthSrv.Client())

	callbackErrCh := make(chan error, 1)
	opts := OAuthFlowOptions{
		Timeout:   10 * time.Second,
		LoginHint: "hint@example.com",
		OnURLReady: func(authURL, redirectURI string) {
			capturedRedirectURI = redirectURI
			parsed, err := url.Parse(authURL)
			if err != nil {
				callbackErrCh <- err
				return
			}
			q := parsed.Query()
			capturedChallenge = q.Get("code_challenge")
			if q.Get("code_challenge_method") != "S256" {
				callbackErrCh <- fmt.Errorf("code_challenge_method = %q, want S256", q.Get("code_challenge_method"))
				return
			}
			if q.Get("login_hint") != "hint@example.com" {
				callbackErrCh <- fmt.Errorf("login_hint = %q, want hint@example.com", q.Get("login_hint"))
				return
			}

			state := q.Get("state")
			go func() {
				// First attempt with wrong state must return 400 and security headers.
				badResp, err := http.Get(redirectURI + "?code=auth-code-123&state=wrong-state")
				if err != nil {
					callbackErrCh <- err
					return
				}
				if closeErr := badResp.Body.Close(); closeErr != nil {
					callbackErrCh <- closeErr
					return
				}
				if badResp.StatusCode != http.StatusBadRequest {
					callbackErrCh <- fmt.Errorf("mismatched state status = %d, want 400", badResp.StatusCode)
					return
				}
				if got := badResp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
					callbackErrCh <- fmt.Errorf("X-Content-Type-Options = %q, want nosniff", got)
					return
				}
				if got := badResp.Header.Get("X-Frame-Options"); got != "DENY" {
					callbackErrCh <- fmt.Errorf("X-Frame-Options = %q, want DENY", got)
					return
				}

				// Valid callback completes flow.
				goodResp, err := http.Get(redirectURI + "?code=auth-code-123&state=" + url.QueryEscape(state))
				if err != nil {
					callbackErrCh <- err
					return
				}
				if closeErr := goodResp.Body.Close(); closeErr != nil {
					callbackErrCh <- closeErr
					return
				}
				if goodResp.StatusCode != http.StatusOK {
					callbackErrCh <- fmt.Errorf("valid callback status = %d, want 200", goodResp.StatusCode)
					return
				}
				callbackErrCh <- nil
			}()
		},
	}

	tok, err := RunLoopbackAuthFlow(context.Background(), store, "test-client-id", "test-client-secret", endpoints, opts)
	if err != nil {
		t.Fatalf("RunLoopbackAuthFlow() error = %v", err)
	}
	if cbErr := <-callbackErrCh; cbErr != nil {
		t.Fatalf("callback sequence error = %v", cbErr)
	}
	if tok.AccessToken != "fresh-access-xyz" || tok.RefreshToken != "fresh-refresh-xyz" || tok.Email != "dev@example.com" {
		t.Fatalf("RunLoopbackAuthFlow() token = %+v", tok)
	}
}

func TestRunLoopbackAuthFlowManualURLReader(t *testing.T) {
	t.Parallel()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "manual-access",
				"refresh_token": "manual-refresh",
				"expires_in":    3600,
			}); err != nil {
				t.Errorf("Encode(/token) error = %v", err)
			}
		case "/profile":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]string{
				"emailAddress": "dev@example.com",
			}); err != nil {
				t.Errorf("Encode(/profile) error = %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(oauthSrv.Close)

	dir := t.TempDir()
	endpoints := Endpoints{
		AuthURL:    oauthSrv.URL + "/auth",
		TokenURL:   oauthSrv.URL + "/token",
		ProfileURL: oauthSrv.URL + "/profile",
	}

	t.Run("accepts_valid_pasted_url", func(t *testing.T) {
		t.Parallel()
		store := NewTokenStore(t.TempDir(), "cid", "csec", endpoints, oauthSrv.Client())
		pr, pw := io.Pipe()
		t.Cleanup(func() {
			// Best-effort pipe cleanup on test completion to unblock any reader.
			_ = pr.Close()
			_ = pw.Close()
		})

		writeErrCh := make(chan error, 1)
		tok, err := RunLoopbackAuthFlow(context.Background(), store, "cid", "csec", endpoints, OAuthFlowOptions{
			Timeout:         10 * time.Second,
			ManualURLReader: pr,
			OnURLReady: func(authURL, redirectURI string) {
				u, parseErr := url.Parse(authURL)
				if parseErr != nil {
					writeErrCh <- parseErr
					return
				}
				state := u.Query().Get("state")
				go func() {
					_, writeErr := fmt.Fprintf(pw, "%s?code=pasted-code&state=%s\n", redirectURI, url.QueryEscape(state))
					writeErrCh <- writeErr
				}()
			},
		})
		if err != nil {
			t.Fatalf("RunLoopbackAuthFlow(manual) error = %v", err)
		}
		if writeErr := <-writeErrCh; writeErr != nil {
			t.Fatalf("pipe write error = %v", writeErr)
		}
		if tok.AccessToken != "manual-access" || tok.Email != "dev@example.com" {
			t.Fatalf("manual token = %+v", tok)
		}
	})

	t.Run("rejects_mismatched_state_in_pasted_url", func(t *testing.T) {
		t.Parallel()
		store := NewTokenStore(dir, "cid", "csec", endpoints, oauthSrv.Client())
		pr, pw := io.Pipe()
		t.Cleanup(func() {
			// Best-effort pipe cleanup on test completion to unblock any reader.
			_ = pr.Close()
			_ = pw.Close()
		})

		writeErrCh := make(chan error, 1)
		_, err := RunLoopbackAuthFlow(context.Background(), store, "cid", "csec", endpoints, OAuthFlowOptions{
			Timeout:         5 * time.Second,
			ManualURLReader: pr,
			OnURLReady: func(authURL, redirectURI string) {
				go func() {
					_, writeErr := fmt.Fprintf(pw, "%s?code=pasted-code&state=bad-state\n", redirectURI)
					writeErrCh <- writeErr
				}()
			},
		})
		if writeErr := <-writeErrCh; writeErr != nil {
			t.Fatalf("pipe write error = %v", writeErr)
		}
		if err == nil || !strings.Contains(err.Error(), "state") {
			t.Fatalf("RunLoopbackAuthFlow(bad manual state) error = %v, want state error", err)
		}
	})
}

func TestRevokeTokenPostsFormBodyWithoutQueryParams(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.RawQuery != "" {
			t.Errorf("r.URL.RawQuery = %q, want empty (token must not be in URL query)", r.URL.RawQuery)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
			t.Errorf("Content-Type = %q, want application/x-www-form-urlencoded", ct)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		if got := r.FormValue("token"); got != "secret-refresh-token" {
			t.Errorf("body token = %q, want secret-refresh-token", got)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := RevokeToken(context.Background(), srv.Client(), srv.URL, "secret-refresh-token"); err != nil {
		t.Fatalf("RevokeToken() error = %v", err)
	}
}

func TestOAuthSessionManagerSingleFlightAndCompletion(t *testing.T) {
	t.Parallel()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "async-access",
				"refresh_token": "async-refresh",
				"expires_in":    3600,
			}); err != nil {
				t.Errorf("Encode(/token) error = %v", err)
			}
		case "/profile":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]string{
				"emailAddress": "dev@example.com",
			}); err != nil {
				t.Errorf("Encode(/profile) error = %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthSrv.Close()

	endpoints := Endpoints{
		AuthURL:    oauthSrv.URL + "/auth",
		TokenURL:   oauthSrv.URL + "/token",
		ProfileURL: oauthSrv.URL + "/profile",
	}
	store := NewTokenStore(t.TempDir(), "cid", "csec", endpoints, oauthSrv.Client())
	mgr := NewOAuthSessionManager()

	var firstErr error
	var wg sync.WaitGroup
	wg.Add(1)
	_, _, err := mgr.StartAsyncFlow(context.Background(), store, "cid", "csec", endpoints, OAuthFlowOptions{
		Timeout: 10 * time.Second,
	}, func(_ *StoredToken, cbErr error) {
		defer wg.Done()
		firstErr = cbErr
	})
	if err != nil {
		t.Fatalf("first StartAsyncFlow() error = %v", err)
	}
	if !mgr.IsActive() {
		t.Fatalf("IsActive() = false after StartAsyncFlow, want true")
	}

	// Starting a second session cancels the first and completes cleanly.
	doneCh := make(chan error, 1)
	var secondToken *StoredToken
	authURL2, expiresIn, err := mgr.StartAsyncFlow(context.Background(), store, "cid", "csec", endpoints, OAuthFlowOptions{
		Timeout: 10 * time.Second,
	}, func(tok *StoredToken, cbErr error) {
		secondToken = tok
		doneCh <- cbErr
	})
	if err != nil {
		t.Fatalf("second StartAsyncFlow() error = %v", err)
	}
	if expiresIn != 10 {
		t.Fatalf("expiresInSec = %d, want 10", expiresIn)
	}

	wg.Wait()
	if firstErr == nil {
		t.Fatalf("first session callback err = nil, want cancellation error")
	}

	parsed, err := url.Parse(authURL2)
	if err != nil {
		t.Fatalf("url.Parse(authURL2) error = %v", err)
	}
	q := parsed.Query()
	resp, err := http.Get(q.Get("redirect_uri") + "?code=async-code&state=" + url.QueryEscape(q.Get("state")))
	if err != nil {
		t.Fatalf("GET callback error = %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("resp.Body.Close() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", resp.StatusCode)
	}

	if cbErr := <-doneCh; cbErr != nil {
		t.Fatalf("second session onComplete error = %v", cbErr)
	}
	if secondToken == nil || secondToken.AccessToken != "async-access" {
		t.Fatalf("secondToken = %+v, want AccessToken=async-access", secondToken)
	}
	if mgr.IsActive() {
		t.Fatalf("IsActive() = true after completion, want false")
	}

	// CancelActive on idle manager is a safe no-op.
	mgr.CancelActive()
}

func TestRunLoopbackAuthFlowPreservesRefreshTokenAndEscapesErrorHTML(t *testing.T) {
	t.Parallel()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"access_token": "reauth-access-only",
				"expires_in":   3600,
			}); err != nil {
				t.Errorf("Encode(/token) error = %v", err)
			}
		case "/profile":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]string{
				"emailAddress": "dev@example.com",
			}); err != nil {
				t.Errorf("Encode(/profile) error = %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(oauthSrv.Close)

	endpoints := Endpoints{
		AuthURL:    oauthSrv.URL + "/auth",
		TokenURL:   oauthSrv.URL + "/token",
		ProfileURL: oauthSrv.URL + "/profile",
	}

	t.Run("preserves_prior_refresh_token", func(t *testing.T) {
		t.Parallel()
		store := NewTokenStore(t.TempDir(), "cid", "csec", endpoints, oauthSrv.Client())
		if err := store.Save(&StoredToken{
			AccessToken:  "old-access",
			RefreshToken: "existing-refresh-token",
			Email:        "dev@example.com",
		}); err != nil {
			t.Fatalf("store.Save() error = %v", err)
		}

		cbErrCh := make(chan error, 1)
		tok, err := RunLoopbackAuthFlow(context.Background(), store, "cid", "csec", endpoints, OAuthFlowOptions{
			Timeout: 10 * time.Second,
			OnURLReady: func(authURL, redirectURI string) {
				u, parseErr := url.Parse(authURL)
				if parseErr != nil {
					cbErrCh <- parseErr
					return
				}
				state := u.Query().Get("state")
				go func() {
					resp, getErr := http.Get(redirectURI + "?code=c1&state=" + url.QueryEscape(state))
					if getErr != nil {
						cbErrCh <- getErr
						return
					}
					cbErrCh <- resp.Body.Close()
				}()
			},
		})
		if err != nil {
			t.Fatalf("RunLoopbackAuthFlow() error = %v", err)
		}
		if cbErr := <-cbErrCh; cbErr != nil {
			t.Fatalf("callback request error = %v", cbErr)
		}
		if tok.RefreshToken != "existing-refresh-token" {
			t.Fatalf("tok.RefreshToken = %q, want existing-refresh-token", tok.RefreshToken)
		}
	})

	t.Run("escapes_html_in_oauth_error_page", func(t *testing.T) {
		t.Parallel()
		store := NewTokenStore(t.TempDir(), "cid", "csec", endpoints, oauthSrv.Client())
		type bodyResult struct {
			body string
			err  error
		}
		bodyCh := make(chan bodyResult, 1)

		_, err := RunLoopbackAuthFlow(context.Background(), store, "cid", "csec", endpoints, OAuthFlowOptions{
			Timeout: 10 * time.Second,
			OnURLReady: func(authURL, redirectURI string) {
				u, parseErr := url.Parse(authURL)
				if parseErr != nil {
					bodyCh <- bodyResult{err: parseErr}
					return
				}
				state := u.Query().Get("state")
				go func() {
					cbURL := redirectURI + "?error=access_denied&error_description=" +
						url.QueryEscape("<script>alert(1)</script>") +
						"&state=" + url.QueryEscape(state)
					resp, getErr := http.Get(cbURL)
					if getErr != nil {
						bodyCh <- bodyResult{err: getErr}
						return
					}
					data, readErr := io.ReadAll(resp.Body)
					closeErr := resp.Body.Close()
					if readErr != nil {
						bodyCh <- bodyResult{err: readErr}
						return
					}
					if closeErr != nil {
						bodyCh <- bodyResult{err: closeErr}
						return
					}
					bodyCh <- bodyResult{body: string(data)}
				}()
			},
		})
		if err == nil {
			t.Fatalf("RunLoopbackAuthFlow() error = nil, want oauth error")
		}
		res := <-bodyCh
		if res.err != nil {
			t.Fatalf("error callback HTTP read error = %v", res.err)
		}
		if strings.Contains(res.body, "<script>") {
			t.Fatalf("callback HTML failed to escape script tag: %s", res.body)
		}
		if !strings.Contains(res.body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
			t.Fatalf("callback HTML missing escaped description: %s", res.body)
		}
	})
}

func TestReadLimitedBodyRejectsOversizedPayload(t *testing.T) {
	t.Parallel()

	oversized := strings.NewReader(strings.Repeat("a", maxOAuthBodyBytes+1))
	if _, err := readLimitedBody(oversized, maxOAuthBodyBytes); err == nil {
		t.Fatalf("readLimitedBody() = nil on oversized body, want error")
	}
}

func TestOAuthSessionManagerCloseAndConcurrentStartAsyncFlow(t *testing.T) {
	t.Parallel()

	store := NewTokenStore(t.TempDir(), "cid", "csec", Endpoints{}, nil)
	mgr := NewOAuthSessionManager()

	var wg sync.WaitGroup
	startErrs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := mgr.StartAsyncFlow(context.Background(), store, "cid", "csec", Endpoints{}, OAuthFlowOptions{
				Timeout: 5 * time.Second,
			}, nil)
			startErrs <- err
		}()
	}

	time.Sleep(5 * time.Millisecond)
	mgr.Close()
	wg.Wait()
	close(startErrs)

	for err := range startErrs {
		if err != nil && !errors.Is(err, ErrOAuthManagerClosed) {
			t.Errorf("unexpected StartAsyncFlow error during Close race: %v", err)
		}
	}
	if mgr.IsActive() {
		t.Fatalf("IsActive() = true after Close(), want false")
	}

	if _, _, err := mgr.StartAsyncFlow(context.Background(), store, "cid", "csec", Endpoints{}, OAuthFlowOptions{}, nil); !errors.Is(err, ErrOAuthManagerClosed) {
		t.Fatalf("StartAsyncFlow after Close() error = %v, want ErrOAuthManagerClosed", err)
	}
}

func TestCallbackSecurityHeadersIncludeFrameAncestors(t *testing.T) {
	t.Parallel()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer oauthSrv.Close()

	endpoints := Endpoints{
		AuthURL:  oauthSrv.URL + "/auth",
		TokenURL: oauthSrv.URL + "/token",
	}
	store := NewTokenStore(t.TempDir(), "cid", "csec", endpoints, oauthSrv.Client())
	mgr := NewOAuthSessionManager()
	defer mgr.Close()

	authURL, _, err := mgr.StartAsyncFlow(context.Background(), store, "cid", "csec", endpoints, OAuthFlowOptions{
		Timeout: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("StartAsyncFlow() error = %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}
	resp, err := http.Get(u.Query().Get("redirect_uri") + "?state=wrong")
	if err != nil {
		t.Fatalf("GET callback error = %v", err)
	}
	_ = resp.Body.Close()

	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("callback Content-Security-Policy = %q, want frame-ancestors 'none'", csp)
	}
}
