package api

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"undined-go/internal/config"
)

// allowExternalFonts reports whether the server configuration explicitly enables
// loading external Google Fonts in the Web UI.
func (s *Server) allowExternalFonts() bool {
	return s.Config != nil && s.Config.General.AllowExternalFonts
}

// SecurityHeadersMiddleware attaches defense-in-depth HTTP security headers
// (CSP, X-Content-Type-Options, X-Frame-Options, and Referrer-Policy) to responses.
func (s *Server) SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")

		p := r.URL.Path
		switch {
		case p == "/" || p == "/login":
			if s.allowExternalFonts() {
				w.Header().Set("Content-Security-Policy",
					"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com; img-src 'self' data: blob:; connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
			} else {
				w.Header().Set("Content-Security-Policy",
					"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; img-src 'self' data: blob:; connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
			}
		default:
			w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		}

		next.ServeHTTP(w, r)
	})
}

// SecurityMiddleware enforces Host validation, Origin CSRF checks, and Token authentication.
func (s *Server) SecurityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// 1. Host Validation (defense against DNS rebinding)
		host := r.Host
		if !s.Security.ValidateHost(host) {
			http.Error(w, "Access denied: Host header validation failed.", http.StatusForbidden)
			return
		}

		// Exempt static and auth routes from token and origin checks
		isExempt := path == "/" ||
			path == "/login" ||
			strings.HasPrefix(path, "/src/") ||
			strings.HasPrefix(path, "/favicon") ||
			path == "/icon.png" ||
			path == "/manifest.webmanifest"

		// 2. Origin Validation on state-changing requests (CSRF protection)
		if r.Method == http.MethodPost || r.Method == http.MethodPut ||
			r.Method == http.MethodDelete || r.Method == http.MethodPatch {
			origin := r.Header.Get("Origin")
			referer := r.Header.Get("Referer")
			secFetchSite := r.Header.Get("Sec-Fetch-Site")
			if !s.Security.ValidateRequestOrigin(r.Method, host, origin, referer, secFetchSite, r.TLS != nil) {
				http.Error(w, "Access denied: Cross-origin requests are blocked.", http.StatusForbidden)
				return
			}
			// If neither Origin nor Referer is present on an API mutation, require
			// explicit Bearer token authentication (disallow cookie-only or query-token mutations without Origin/Referer).
			if !isExempt {
				authHdr := r.Header.Get("Authorization")
				isBearer := strings.HasPrefix(strings.ToLower(authHdr), "bearer ")
				if origin == "" && referer == "" && !isBearer {
					http.Error(w, "Access denied: Missing Origin/Referer header for cookie-authenticated mutation.", http.StatusForbidden)
					return
				}
				// For cookie-authenticated API POSTs, require Content-Type: application/json
				// to block browser simple-request CSRF (text/plain, form-urlencoded, multipart).
				if r.Method == http.MethodPost && !isBearer {
					mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
					if err != nil || mediaType != "application/json" {
						http.Error(w, "Access denied: Content-Type must be application/json for cookie-authenticated API POST.", http.StatusUnsupportedMediaType)
						return
					}
				}
			}
		}

		if isExempt {
			next.ServeHTTP(w, r)
			return
		}

		// 3. Token Authentication
		token := s.Security.ExtractToken(r)

		if !s.Security.IsTokenValid(token) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"detail": "Invalid or missing authentication token",
			})
			return
		}

		next.ServeHTTP(w, r)
	})
}

// CacheControlMiddleware prevents caching for UI HTML, login, and static assets.
func (s *Server) CacheControlMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/" || p == "/login" || strings.HasPrefix(p, "/src/") || strings.HasPrefix(p, "/favicon") || p == "/icon.png" || p == "/manifest.webmanifest" {
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
		}
		next.ServeHTTP(w, r)
	})
}

// SetLogWriter sets a custom writer for REST API access logs (used for testing or custom log sinks).
func (s *Server) SetLogWriter(w io.Writer) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.logWriter = w
}

func (s *Server) writeAccessLog(level, message string) {
	s.logMu.Lock()
	defer s.logMu.Unlock()

	formatted := fmt.Sprintf("%s [%s] [undine.api] %s\n",
		time.Now().Format("2006-01-02 15:04:05"), level, message)

	if s.logWriter != nil {
		_, _ = s.logWriter.Write([]byte(formatted))
	} else {
		_, _ = os.Stderr.WriteString(formatted)
	}

	// Always append to configured log file if available
	logFile := ""
	if s.Config != nil && s.Config.General.LogFile != "" {
		logFile = config.ExpandPath(s.Config.General.LogFile)
	} else {
		home, _ := os.UserHomeDir()
		if home != "" {
			logFile = filepath.Join(home, ".cache", "undined", "undined.log")
		}
	}

	if logFile != "" {
		_ = os.MkdirAll(filepath.Dir(logFile), 0700)
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err == nil {
			defer f.Close()
			_, _ = f.WriteString(formatted)
		}
	}
}

// AccessLogMiddleware logs each REST API access to the logfile.
func (s *Server) AccessLogMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// Filter for REST API and auth accesses (e.g. /api/... and /login)
		isAPI := strings.HasPrefix(path, "/api") || path == "/login"
		if !isAPI {
			next.ServeHTTP(w, r)
			return
		}

		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)

		next.ServeHTTP(ww, r)

		duration := time.Since(start)
		status := ww.Status()
		if status == 0 {
			status = http.StatusOK
		}

		level := "INFO"
		if status >= 500 {
			level = "ERROR"
		} else if status >= 400 {
			level = "WARN"
		}

		clientIP := r.RemoteAddr
		if host, _, err := net.SplitHostPort(clientIP); err == nil {
			clientIP = host
		}

		uri := redactRequestURI(r.URL)

		statusText := http.StatusText(status)
		if statusText == "" {
			statusText = fmt.Sprintf("Status %d", status)
		}

		msg := fmt.Sprintf("REST API access: %s %s - %d %s (from %s in %v)",
			r.Method, uri, status, statusText, clientIP, duration.Round(time.Microsecond))

		s.writeAccessLog(level, msg)
	})
}

var querySecretParamRe = regexp.MustCompile(`(?i)(^|[&;])(token|bootstrap|code|code_verifier|state|access_token|refresh_token|id_token|client_secret)=[^&;]*`)

var secretQueryParamKeys = map[string]bool{
	"token":         true,
	"bootstrap":     true,
	"code":          true,
	"code_verifier": true,
	"state":         true,
	"access_token":  true,
	"refresh_token": true,
	"id_token":      true,
	"client_secret": true,
}

func redactRequestURI(u *url.URL) string {
	if u == nil {
		return ""
	}
	if u.RawQuery != "" {
		q, err := url.ParseQuery(u.RawQuery)
		if err == nil {
			changed := false
			for key := range q {
				if secretQueryParamKeys[strings.ToLower(key)] {
					q.Set(key, "REDACTED")
					changed = true
				}
			}
			if changed {
				cloned := *u
				cloned.RawQuery = q.Encode()
				return cloned.RequestURI()
			}
		} else {
			scrubbed := querySecretParamRe.ReplaceAllString(u.RawQuery, `${1}${2}=REDACTED`)
			if scrubbed != u.RawQuery {
				cloned := *u
				cloned.RawQuery = scrubbed
				return cloned.RequestURI()
			}
		}
	}
	uri := u.RequestURI()
	if uri != "" {
		return uri
	}
	if full := u.String(); full != "" {
		return full
	}
	return u.Path
}
