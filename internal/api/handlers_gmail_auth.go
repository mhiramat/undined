package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/gmail"
)

const (
	maxGmailAuthRequestBodyBytes = 64 * 1024
	maxGmailAuthErrorLen         = 512
	gmailWebOAuthTimeout         = 5 * time.Minute
	gmailRevokeTimeout           = 10 * time.Second
)

var gmailErrSecretParamRe = regexp.MustCompile(`([?&;](?:code|code_verifier|state|token|access_token|refresh_token|client_secret)=)[^&\s;"']*`)

// GmailAuthStatus represents the non-secret Gmail authentication and configuration status
// exposed via REST API and SSE events.
type GmailAuthStatus struct {
	Enabled            bool       `json:"enabled"`
	UseForSend         bool       `json:"use_for_send"`
	ConfiguredEmail    string     `json:"configured_email"`
	SyncLabels         []string   `json:"sync_labels"`
	HasCredentials     bool       `json:"has_credentials"`
	AuthState          string     `json:"auth_state"`
	AuthenticatedEmail string     `json:"authenticated_email"`
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
	LastError          string     `json:"last_error"`
}

func (s *Server) acquireGmailOAuthManager() (*gmail.OAuthSessionManager, bool) {
	s.gmailAuthMu.Lock()
	defer s.gmailAuthMu.Unlock()
	if s.gmailAuthClosed {
		return nil, false
	}
	if s.gmailOAuthMgr == nil {
		s.gmailOAuthMgr = gmail.NewOAuthSessionManager()
	}
	return s.gmailOAuthMgr, true
}

func (s *Server) isGmailOAuthActive() bool {
	s.gmailAuthMu.Lock()
	mgr := s.gmailOAuthMgr
	s.gmailAuthMu.Unlock()
	return mgr != nil && mgr.IsActive()
}

func (s *Server) cancelActiveGmailOAuth() {
	if s == nil {
		return
	}
	s.gmailAuthMu.Lock()
	mgr := s.gmailOAuthMgr
	s.gmailAuthMu.Unlock()
	if mgr != nil {
		mgr.CancelActive()
	}
}

// CancelGmailOAuth marks Gmail OAuth closed for shutdown and cancels any active
// in-flight Gmail OAuth2 loopback authorization session.
func (s *Server) CancelGmailOAuth() {
	if s == nil {
		return
	}
	s.gmailAuthMu.Lock()
	s.gmailAuthClosed = true
	mgr := s.gmailOAuthMgr
	s.gmailAuthMu.Unlock()
	if mgr != nil {
		mgr.Close()
	}
}

func (s *Server) setGmailLastError(msg string) {
	s.gmailLastErrMu.Lock()
	defer s.gmailLastErrMu.Unlock()
	s.gmailLastError = strings.TrimSpace(msg)
}

func (s *Server) lastGmailError() string {
	s.gmailLastErrMu.RLock()
	defer s.gmailLastErrMu.RUnlock()
	return s.gmailLastError
}

func (s *Server) resolvedGmailEndpoints() gmail.Endpoints {
	if s.GmailEndpoints == (gmail.Endpoints{}) {
		return gmail.DefaultEndpoints()
	}
	def := gmail.DefaultEndpoints()
	ep := s.GmailEndpoints
	if ep.AuthURL == "" {
		ep.AuthURL = def.AuthURL
	}
	if ep.TokenURL == "" {
		ep.TokenURL = def.TokenURL
	}
	if ep.RevokeURL == "" {
		ep.RevokeURL = def.RevokeURL
	}
	return ep
}

func resolveAPIGmailDataDir(cfg *config.Config) string {
	if cfg != nil {
		if trimmed := strings.TrimSpace(cfg.General.DataDir); trimmed != "" {
			return config.ExpandPath(trimmed)
		}
		if trimmedDB := strings.TrimSpace(cfg.General.DBPath); trimmedDB != "" {
			return filepath.Dir(config.ExpandPath(trimmedDB))
		}
	}
	return config.ExpandPath(constants.DefaultDataDir)
}

func (s *Server) resolveGmailTokenStore() *gmail.TokenStore {
	var store *gmail.TokenStore
	if s.GmailTokenStore != nil {
		store = s.GmailTokenStore
	} else if s.Gmail != nil && s.Gmail.TokenStore() != nil {
		store = s.Gmail.TokenStore()
	} else if s.Config != nil {
		s.gmailAuthMu.Lock()
		if s.fallbackGmailStore == nil {
			dataDir := resolveAPIGmailDataDir(s.Config)
			s.fallbackGmailStore = gmail.NewTokenStore(dataDir, "", "", s.GmailEndpoints, s.GmailHTTPClient)
		}
		store = s.fallbackGmailStore
		s.gmailAuthMu.Unlock()
	}

	if store != nil {
		if s.GmailEndpoints != (gmail.Endpoints{}) {
			store.SetEndpoints(s.GmailEndpoints)
		}
		if s.GmailHTTPClient != nil {
			store.SetHTTPClient(s.GmailHTTPClient)
		}
	}
	return store
}

func (s *Server) buildGmailAuthStatusSnapshot() GmailAuthStatus {
	snapshot := GmailAuthStatus{
		SyncLabels: make([]string, 0),
		AuthState:  "disabled",
		LastError:  s.lastGmailError(),
	}

	if s.Config == nil {
		return snapshot
	}

	snapshot.Enabled = s.Config.Gmail.Enabled
	snapshot.UseForSend = s.Config.Gmail.UseForSend
	snapshot.ConfiguredEmail = strings.TrimSpace(s.Config.Gmail.Email)
	if len(s.Config.Gmail.SyncLabels) > 0 {
		snapshot.SyncLabels = make([]string, len(s.Config.Gmail.SyncLabels))
		copy(snapshot.SyncLabels, s.Config.Gmail.SyncLabels)
	}

	if !snapshot.Enabled {
		snapshot.AuthState = "disabled"
		return snapshot
	}

	snapshot.HasCredentials = s.Config.Gmail.HasClientCredentialsConfigured()

	var tokenStatus gmail.AuthStatus
	if store := s.resolveGmailTokenStore(); store != nil {
		tokenStatus = store.Status()
	}
	snapshot.AuthenticatedEmail = strings.TrimSpace(tokenStatus.Email)
	if tokenStatus.Expiry != nil && !tokenStatus.Expiry.IsZero() {
		exp := *tokenStatus.Expiry
		snapshot.ExpiresAt = &exp
	}

	switch {
	case !snapshot.HasCredentials:
		snapshot.AuthState = "unconfigured"
	case s.isGmailOAuthActive():
		snapshot.AuthState = "auth_in_progress"
	case tokenStatus.NeedsReauth:
		snapshot.AuthState = "needs_reauth"
	case tokenStatus.Authenticated:
		snapshot.AuthState = "authenticated"
	default:
		snapshot.AuthState = "unauthenticated"
	}

	return snapshot
}

func decodeOptionalJSONBody(r *http.Request, dst any) error {
	if r == nil || r.Body == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxGmailAuthRequestBodyBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxGmailAuthRequestBodyBytes {
		return errors.New("request body too large")
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	return json.Unmarshal(data, dst)
}

func sanitizeGmailAuthError(err error) string {
	if err == nil {
		return ""
	}
	msg := gmailErrSecretParamRe.ReplaceAllString(err.Error(), "${1}REDACTED")
	msg = strings.TrimSpace(msg)
	if len(msg) > maxGmailAuthErrorLen {
		msg = msg[:maxGmailAuthErrorLen]
	}
	return msg
}

func (s *Server) handleGmailAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.buildGmailAuthStatusSnapshot())
}

func (s *Server) handleGmailAuthStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.Config == nil || !s.Config.Gmail.Enabled {
		writeJSONError(w, http.StatusBadRequest, "Gmail synchronization is disabled")
		return
	}

	var req map[string]any
	if err := decodeOptionalJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	clientID, clientSecret, err := s.Config.Gmail.ResolveClientCredentials()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "Gmail OAuth client credentials are not configured or could not be resolved")
		return
	}

	mgr, ok := s.acquireGmailOAuthManager()
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "Server is shutting down")
		return
	}

	store := s.resolveGmailTokenStore()
	if store == nil {
		writeJSONError(w, http.StatusInternalServerError, "Gmail token store unavailable")
		return
	}
	store.SetCredentials(clientID, clientSecret)

	endpoints := s.resolvedGmailEndpoints()

	authURL, expiresInSec, err := mgr.StartAsyncFlow(
		context.Background(),
		store,
		clientID,
		clientSecret,
		endpoints,
		gmail.OAuthFlowOptions{
			LoginHint: strings.TrimSpace(s.Config.Gmail.Email),
			Timeout:   gmailWebOAuthTimeout,
			OnURLReady: func(_, _ string) {
				s.setGmailLastError("")
			},
		},
		func(tok *gmail.StoredToken, cbErr error) {
			if cbErr == nil && tok != nil {
				s.setGmailLastError("")
				store.ClearReauth()
				if s.Gmail != nil {
					s.Gmail.ClearReauthBackoff()
					s.Gmail.TriggerImmediateSync()
				}
				if s.Events != nil {
					s.Events.Publish("auth.gmail_updated", s.buildGmailAuthStatusSnapshot())
				}
				return
			}
			if cbErr != nil && !errors.Is(cbErr, context.Canceled) {
				s.setGmailLastError(sanitizeGmailAuthError(cbErr))
				if s.Events != nil {
					s.Events.Publish("auth.gmail_updated", s.buildGmailAuthStatusSnapshot())
				}
			}
		},
	)
	if err != nil {
		if errors.Is(err, gmail.ErrOAuthManagerClosed) {
			writeJSONError(w, http.StatusServiceUnavailable, "Server is shutting down")
			return
		}
		s.setGmailLastError(sanitizeGmailAuthError(err))
		writeJSONError(w, http.StatusInternalServerError, "Failed to start Gmail authorization flow")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"auth_url":       authURL,
		"expires_in_sec": expiresInSec,
	})
}

func (s *Server) handleGmailAuthLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		NoRevoke bool `json:"no_revoke"`
	}
	if err := decodeOptionalJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	s.cancelActiveGmailOAuth()

	store := s.resolveGmailTokenStore()
	if store != nil {
		tok, loadErr := store.Load()
		if !req.NoRevoke && loadErr == nil && tok != nil {
			tokToRevoke := strings.TrimSpace(tok.RefreshToken)
			if tokToRevoke == "" {
				tokToRevoke = strings.TrimSpace(tok.AccessToken)
			}
			if tokToRevoke != "" {
				revokeCtx, cancel := context.WithTimeout(r.Context(), gmailRevokeTimeout)
				endpoints := s.resolvedGmailEndpoints()
				if revokeErr := gmail.RevokeToken(revokeCtx, s.GmailHTTPClient, endpoints.RevokeURL, tokToRevoke); revokeErr != nil {
					log.Printf("Warning: Gmail OAuth token revocation failed: %v", revokeErr)
				}
				cancel()
			}
		}

		if err := store.Delete(); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "Failed to delete Gmail OAuth token")
			return
		}
	}

	s.setGmailLastError("")
	if s.Gmail != nil {
		s.Gmail.ClearReauthBackoff()
	}

	snapshot := s.buildGmailAuthStatusSnapshot()
	if s.Events != nil {
		s.Events.Publish("auth.gmail_updated", snapshot)
	}
	writeJSON(w, http.StatusOK, snapshot)
}
