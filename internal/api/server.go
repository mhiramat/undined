// Package api implements the REST API and Web UI serving for UndineD.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"undined-go/internal/bridge"
	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/events"
	"undined-go/internal/gmail"
	"undined-go/internal/imap"
	"undined-go/internal/lkml/b4"
	"undined-go/internal/lkml/review"
	"undined-go/internal/patchwork"
	"undined-go/internal/security"
	"undined-go/internal/series"
	"undined-go/internal/service"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/translate"
)

// Dependencies groups external and service dependencies injected into the HTTP API server.
type Dependencies struct {
	Config          *config.Config
	DB              *database.Database
	Maildir         *maildir.MaildirStore
	Security        *security.SecurityManager
	IMAP            *imap.Poller
	Gmail           *gmail.Poller
	GmailTokenStore *gmail.TokenStore
	GmailEndpoints  gmail.Endpoints
	GmailHTTPClient *http.Client
	Syncer          service.FolderSynchronizer
	SMTP            service.MailSender
	B4              *b4.B4Runner
	Review          *review.Runner
	Patchwork       *patchwork.Client
	Translate       *translate.Client
	Series          *series.Manager
	Launcher        *bridge.Launcher
	FrontendDir     string
	Events          *events.Hub
	Bootstrap       *BootstrapStore
	Comments        *service.CommentService
	Messages        *service.MessageService
	Drafts          *service.DraftService
}

// Server encapsulates the UndineD HTTP API and web interface.
type Server struct {
	Config          *config.Config
	DB              *database.Database
	Maildir         *maildir.MaildirStore
	Security        *security.SecurityManager
	IMAP            *imap.Poller
	Gmail           *gmail.Poller
	GmailTokenStore *gmail.TokenStore
	GmailEndpoints  gmail.Endpoints
	GmailHTTPClient *http.Client
	Syncer          service.FolderSynchronizer
	SMTP            service.MailSender
	B4              *b4.B4Runner
	Review          *review.Runner
	Patchwork       *patchwork.Client
	Translate       *translate.Client
	Series          *series.Manager
	Launcher        *bridge.Launcher
	FrontendDir     string
	Events          *events.Hub
	Bootstrap       *BootstrapStore
	Comments        *service.CommentService
	Messages        *service.MessageService
	Drafts          *service.DraftService
	router          *chi.Mux

	logMu              sync.Mutex
	logWriter          io.Writer
	gmailAuthMu        sync.Mutex
	gmailAuthClosed    bool
	gmailOAuthMgr      *gmail.OAuthSessionManager
	fallbackGmailStore *gmail.TokenStore
	gmailLastErrMu     sync.RWMutex
	gmailLastError     string
}

func (s *Server) syncer() service.FolderSynchronizer {
	if s == nil {
		return nil
	}
	if syncer := service.NormalizeFolderSynchronizer(s.Syncer); syncer != nil {
		return syncer
	}
	if s.IMAP != nil {
		return s.IMAP
	}
	if gmailSyncer := service.NormalizeFolderSynchronizer(s.Gmail); gmailSyncer != nil {
		return gmailSyncer
	}
	return nil
}

// NewServerWithDeps initializes the HTTP API Server using explicitly injected dependencies
// without constructing transport/domain managers (such as translate.Client or series.Manager)
// internally.
func NewServerWithDeps(deps Dependencies) *Server {
	syncer := service.NormalizeFolderSynchronizer(deps.Syncer)
	if syncer == nil && deps.IMAP != nil {
		syncer = deps.IMAP
	}
	if syncer == nil {
		syncer = service.NormalizeFolderSynchronizer(deps.Gmail)
	}
	s := &Server{
		Config:          deps.Config,
		DB:              deps.DB,
		Maildir:         deps.Maildir,
		Security:        deps.Security,
		IMAP:            deps.IMAP,
		Gmail:           deps.Gmail,
		GmailTokenStore: deps.GmailTokenStore,
		GmailEndpoints:  deps.GmailEndpoints,
		GmailHTTPClient: deps.GmailHTTPClient,
		Syncer:          syncer,
		SMTP:            service.NormalizeMailSender(deps.SMTP),
		B4:              deps.B4,
		Review:          deps.Review,
		Patchwork:       deps.Patchwork,
		Translate:       deps.Translate,
		Series:          deps.Series,
		Launcher:        deps.Launcher,
		FrontendDir:     deps.FrontendDir,
		Events:          deps.Events,
		Bootstrap:       deps.Bootstrap,
		Comments:        deps.Comments,
		Messages:        deps.Messages,
		Drafts:          deps.Drafts,
	}
	if s.Bootstrap == nil {
		s.Bootstrap = NewBootstrapStore()
	}
	if s.Events != nil {
		activeSyncer := s.syncer()
		if activeSyncer != nil {
			activeSyncer.SetEvents(s.Events)
		}
		if s.IMAP != nil && activeSyncer != s.IMAP {
			s.IMAP.SetEvents(s.Events)
		}
		if s.Gmail != nil && activeSyncer != s.Gmail {
			s.Gmail.SetEvents(s.Events)
		}
		if s.Review != nil {
			s.Review.SetEvents(s.Events)
		}
		if s.Series != nil {
			s.Series.SetEvents(s.Events)
		}
	}
	s.setupRoutes()
	return s
}

// NewServer initializes the HTTP API Server for tests and legacy callers.
// Translate and Series must be supplied via NewServerWithDeps or fields if needed.
func NewServer(
	cfg *config.Config,
	db *database.Database,
	store *maildir.MaildirStore,
	sec *security.SecurityManager,
	imapPoller *imap.Poller,
	smtpClient *smtp.Client,
	b4Runner *b4.B4Runner,
	reviewRunner *review.Runner,
	pwClient *patchwork.Client,
	launcher *bridge.Launcher,
	frontendDir string,
	eventsHub ...*events.Hub,
) *Server {
	var hub *events.Hub
	if len(eventsHub) > 0 && eventsHub[0] != nil {
		hub = eventsHub[0]
	} else {
		hub = events.NewHub()
	}

	pub := service.NewEventPublisher(hub)
	msgSvc := service.NewMessageService(cfg, db, store, imapPoller, service.NewLiveIMAPSyncer(imapPoller), pub)
	cmtSvc := service.NewCommentService(db, pub)
	var ms *service.MailStore
	if db != nil && store != nil {
		ms = service.NewMailStore(db, store)
	}

	return NewServerWithDeps(Dependencies{
		Config:      cfg,
		DB:          db,
		Maildir:     store,
		Security:    sec,
		IMAP:        imapPoller,
		SMTP:        smtpClient,
		B4:          b4Runner,
		Review:      reviewRunner,
		Patchwork:   pwClient,
		Launcher:    launcher,
		FrontendDir: frontendDir,
		Events:      hub,
		Comments:    cmtSvc,
		Messages:    msgSvc,
		Drafts:      service.NewDraftService(cfg, db, store, ms, smtpClient, msgSvc, cmtSvc, pub),
	})
}

// SetEventHub overrides or sets the Event Hub instance.
func (s *Server) SetEventHub(hub *events.Hub) {
	s.Events = hub
	pub := service.NewEventPublisher(hub)
	if s.Comments != nil {
		s.Comments.SetEvents(pub)
	}
	if s.Messages != nil {
		s.Messages.SetEvents(pub)
	}
	if s.Drafts != nil {
		s.Drafts.SetEvents(pub)
	}
	activeSyncer := s.syncer()
	if activeSyncer != nil {
		activeSyncer.SetEvents(hub)
	}
	if s.IMAP != nil && activeSyncer != s.IMAP {
		s.IMAP.SetEvents(hub)
	}
	if s.Gmail != nil && activeSyncer != s.Gmail {
		s.Gmail.SetEvents(hub)
	}
	if s.Review != nil {
		s.Review.SetEvents(hub)
	}
	if s.Series != nil {
		s.Series.SetEvents(hub)
	}
}

// SetIMAP overrides or sets the IMAP Poller and updates dependent services.
func (s *Server) SetIMAP(poller *imap.Poller) {
	s.IMAP = poller
	if _, isIMAPSyncer := s.Syncer.(*imap.Poller); isIMAPSyncer || service.NormalizeFolderSynchronizer(s.Syncer) == nil {
		if poller != nil {
			s.Syncer = poller
		} else if gmailSyncer := service.NormalizeFolderSynchronizer(s.Gmail); gmailSyncer != nil {
			s.Syncer = gmailSyncer
		} else {
			s.Syncer = nil
		}
	}
	if s.IMAP != nil {
		s.IMAP.SetEvents(s.Events)
	}
	if s.Messages != nil {
		activeSyncer := service.NormalizeFolderSynchronizer(s.Syncer)
		if coordSyncer, isCoord := activeSyncer.(service.IMAPSyncer); isCoord {
			s.Messages.SetIMAP(poller, coordSyncer)
		} else {
			s.Messages.SetIMAP(poller, service.NewLiveIMAPSyncer(poller))
			if activeSyncer != nil {
				if _, isIMAPSyncer := activeSyncer.(*imap.Poller); !isIMAPSyncer {
					if rfs, ok := activeSyncer.(service.RemoteFlagSyncer); ok {
						s.Messages.SetRemoteFlagSyncer(rfs)
					}
				}
			}
		}
		if activeSyncer != nil {
			if _, isIMAPSyncer := activeSyncer.(*imap.Poller); !isIMAPSyncer {
				if h, ok := activeSyncer.(service.RemoteMessageHydrator); ok {
					s.Messages.SetRemoteHydrator(h)
				}
				if tr, ok := activeSyncer.(service.RemoteTrasher); ok {
					s.Messages.SetRemoteTrasher(tr)
				}
			}
		}
	}
}

// SetSMTP overrides or sets the mail sender and updates dependent services.
func (s *Server) SetSMTP(client service.MailSender) {
	normalized := service.NormalizeMailSender(client)
	s.SMTP = normalized
	if s.Drafts != nil {
		s.Drafts.SetSMTP(normalized)
	}
	if s.Series != nil {
		s.Series.SMTP = normalized
	}
}

// Router returns the initialized chi http.Handler.
func (s *Server) Router() http.Handler {
	return s.router
}

func (s *Server) setupRoutes() {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(s.AccessLogMiddleware)
	r.Use(middleware.Recoverer)
	r.Use(s.SecurityHeadersMiddleware)
	r.Use(s.SecurityMiddleware)
	r.Use(s.CacheControlMiddleware)

	// Static & Auth Handlers
	r.Get("/", s.handleIndex)
	r.Get("/login", s.handleGetLogin)
	r.Post("/login", s.handlePostLogin)
	r.Get("/favicon.svg", s.handleFaviconSVG)
	r.Get("/favicon.ico", s.handleFaviconICO)
	r.Get("/icon.png", s.handleIconPNG)
	r.Get("/manifest.webmanifest", s.handleWebManifest)

	// Static assets under /src
	if s.FrontendDir != "" {
		srcDir := filepath.Join(s.FrontendDir, "src")
		fs := http.StripPrefix("/src/", http.FileServer(http.Dir(srcDir)))
		r.Get("/src/*", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			fs.ServeHTTP(w, req)
		}))
	}

	// API Routes
	r.Route("/api", func(api chi.Router) {
		api.Post("/auth/bootstrap", s.handleIssueBootstrap)
		api.Get("/auth/gmail/status", s.handleGmailAuthStatus)
		api.Post("/auth/gmail/start", s.handleGmailAuthStart)
		api.Post("/auth/gmail/logout", s.handleGmailAuthLogout)
		api.Get("/events", s.handleEvents)
		api.Get("/config", s.handleGetConfig)
		api.Get("/tags", s.handleGetTags)

		// Folders
		api.Get("/folders", s.handleListFolders)
		api.Post("/folders/{folderID}/sync-full", s.handleSyncFullFolder)
		api.Get("/folders/{folderID}/sync-status", s.handleGetFolderSyncStatus)
		api.Post("/folders/{folderID}/sync-cancel", s.handleCancelFolderSync)

		// Messages
		api.Get("/messages", s.handleListMessages)
		api.Get("/messages/locate", s.handleLocateMessages)
		api.Get("/messages/{id}", s.handleGetMessageDetail)
		api.Get("/messages/{id}/raw-header", s.handleGetMessageRawHeader)
		api.Get("/messages/{id}/mbox-path", s.handleGetMessageMboxPath)
		api.Get("/messages/{id}/attachments/{index}", s.handleGetAttachment)
		api.Get("/messages/{id}/attachments/{index}/{filename}", s.handleGetAttachment)
		api.Delete("/messages/{id}", s.handleDeleteMessage)
		api.Post("/messages/{id}/read", s.handleSetMessageRead)
		api.Post("/messages/{id}/replied", s.handleSetMessageReplied)
		api.Post("/messages/{id}/tag", s.handleSetMessageTag)
		api.Post("/messages/{id}/translate", s.handleTranslateMessage)
		api.Post("/translate", s.handleTranslateText)

		// Comments
		api.Get("/messages/{id}/comments", s.handleGetComments)
		api.Post("/messages/{id}/comments", s.handleSaveComment)
		api.Post("/messages/{id}/comments/discard", s.handleDiscardComments)
		api.Delete("/messages/{id}/comments/{commentID}", s.handleDeleteComment)

		// Full text search
		api.Get("/search", s.handleSearch)

		// LKML / b4
		api.Post("/threads/import-b4", s.handleB4Import)
		api.Post("/patch/apply", s.handleB4Apply)
		api.Post("/patch/apply/abort", s.handleB4Abort)

		// AI Review
		api.Post("/review/trigger", s.handleReviewTrigger)
		api.Get("/review/status", s.handleReviewStatus)
		api.Post("/review/cancel", s.handleReviewCancel)

		// Composer & Editor
		api.Post("/composer/preview-quote", s.handlePreviewQuote)
		api.Post("/composer/open-editor", s.handleOpenEditor)
		api.Post("/composer/save-draft", s.handleSaveDraft)
		api.Post("/smtp/send", s.handleSMTPSend)

		// Patch Series Drafts & Controlled Sequential Send
		api.Get("/series", s.handleListSeries)
		api.Get("/series/{id}", s.handleGetSeries)
		api.Put("/series/{id}/headers", s.handleUpdateSeriesHeaders)
		api.Put("/series/{id}/items/{index}", s.handleUpdateSeriesItem)
		api.Post("/series/{id}/test-send-self", s.handleTestSendSeriesSelf)
		api.Post("/series/{id}/send", s.handleSendSeries)
		api.Post("/series/{id}/cancel", s.handleCancelSeries)
		api.Delete("/series/{id}", s.handleDeleteSeries)

		// Known Addresses
		api.Get("/addresses", s.handleGetAddresses)
		api.Post("/addresses/collect", s.handleCollectAddresses)

		// Patchwork
		api.Get("/patchwork/info", s.handlePatchworkInfo)
		api.Get("/patchwork/my-patches", s.handlePatchworkMyPatches)
		api.Post("/patchwork/sync-todo", s.handlePatchworkSyncTodo)
		api.Get("/patchwork/patches/{patchID}", s.handlePatchworkGetPatch)
		api.Get("/patchwork/patches/{patchID}/checks", s.handlePatchworkGetChecks)
		api.Get("/patchwork/series/{seriesID}", s.handlePatchworkGetSeries)
		api.Patch("/patchwork/patches/{patchID}", s.handlePatchworkUpdatePatch)
		api.Post("/patchwork/patches/{patchID}/delegate-to-me", s.handlePatchworkDelegateToMe)
		api.Get("/patchwork/projects", s.handlePatchworkProjects)
	})

	s.router = r
}

const externalGoogleFontsHTML = `  <link rel="preconnect" href="https://fonts.googleapis.com">
  <link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>
  <link href="https://fonts.googleapis.com/css2?family=JetBrains+Mono:wght@400;500;600;700&display=swap" rel="stylesheet">`

func (s *Server) renderLoginHTML(w http.ResponseWriter, errorMsg string, statusCode int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(statusCode)

	errHTML := ""
	if errorMsg != "" {
		errHTML = fmt.Sprintf(`<div class="error-msg">%s</div>`, html.EscapeString(errorMsg))
	}
	fontLinks := ""
	if s.allowExternalFonts() {
		fontLinks = "\n" + externalGoogleFontsHTML
	}

	const loginTpl = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>UndineD - Authentication</title>
  <link rel="icon" type="image/svg+xml" href="/favicon.svg">
  <link rel="icon" type="image/png" sizes="512x512" href="/icon.png">{{EXTERNAL_FONTS}}
  <style>
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      background-color: #1e1e2e;
      color: #cdd6f4;
      font-family: "JetBrains Mono", monospace;
      display: flex;
      align-items: center;
      justify-content: center;
      min-height: 100vh;
      padding: 20px;
    }
    .login-box {
      background: #181825;
      border: 1px solid #313244;
      border-radius: 8px;
      padding: 32px;
      width: 100%;
      max-width: 500px;
      box-shadow: 0 8px 24px rgba(0, 0, 0, 0.4);
    }
    .brand {
      display: flex;
      align-items: center;
      gap: 12px;
      margin-bottom: 24px;
    }
    .brand h1 {
      font-size: 20px;
      font-weight: 700;
      color: #89b4fa;
      letter-spacing: -0.5px;
    }
    .brand span {
      font-size: 12px;
      color: #a6adc8;
      background: #313244;
      padding: 2px 6px;
      border-radius: 4px;
    }
    p.desc {
      font-size: 13px;
      line-height: 1.5;
      color: #a6adc8;
      margin-bottom: 20px;
    }
    .error-msg {
      background: rgba(243, 139, 168, 0.15);
      border: 1px solid #f38ba8;
      color: #f38ba8;
      padding: 10px 14px;
      border-radius: 6px;
      font-size: 12px;
      margin-bottom: 18px;
    }
    label {
      display: block;
      font-size: 12px;
      font-weight: 600;
      color: #cdd6f4;
      margin-bottom: 8px;
    }
    input[type="password"], input[type="text"] {
      width: 100%;
      padding: 10px 12px;
      background: #11111b;
      border: 1px solid #45475a;
      border-radius: 6px;
      color: #cdd6f4;
      font-family: inherit;
      font-size: 13px;
      margin-bottom: 20px;
      outline: none;
      transition: border-color 0.15s ease;
    }
    input:focus {
      border-color: #89b4fa;
    }
    button {
      width: 100%;
      background: #89b4fa;
      color: #11111b;
      font-family: inherit;
      font-weight: 600;
      font-size: 13px;
      padding: 10px;
      border: none;
      border-radius: 6px;
      cursor: pointer;
      transition: background 0.15s ease;
    }
    button:hover {
      background: #b4befe;
    }
    .hint {
      margin-top: 20px;
      font-size: 11px;
      color: #6c7086;
      line-height: 1.5;
    }
    code {
      color: #a6e3a1;
      background: #11111b;
      padding: 1px 4px;
      border-radius: 3px;
    }
  </style>
</head>
<body>
  <div class="login-box">
    <div class="brand">
      <h1>UndineD</h1>
      <span>Plaintext MUA</span>
    </div>
    <p class="desc">Authentication required to protect local mail server access in multi-user environments.</p>
    {{ERROR}}
    <form action="/login" method="POST">
      <label for="token">Authentication Token</label>
      <input type="password" id="token" name="token" placeholder="Paste 64-character token..." required autofocus autocomplete="off" />
      <button type="submit">Log In</button>
    </form>
    <div class="hint">
      Find your session token in <code>~/.local/share/undined/auth_token</code> or check your daemon startup terminal output.
    </div>
  </div>
</body>
</html>`

	doc := strings.ReplaceAll(loginTpl, "{{ERROR}}", errHTML)
	doc = strings.ReplaceAll(doc, "{{EXTERNAL_FONTS}}", fontLinks)
	_, _ = w.Write([]byte(doc))
}

func (s *Server) setSessionCookieAndRedirect(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     constants.SessionCookieName,
		Value:    s.Security.Token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	// 1. Startup URL bootstrap (?token=...)
	tokenParam := r.URL.Query().Get("token")
	if tokenParam != "" {
		if s.Security.IsTokenValid(tokenParam) {
			s.setSessionCookieAndRedirect(w, r)
			return
		}
		s.renderLoginHTML(w, "Invalid token provided in URL.", http.StatusUnauthorized)
		return
	}

	// 1b. Ephemeral one-time launcher bootstrap (?bootstrap=...)
	if r.URL.Query().Has("bootstrap") {
		if r.Method == http.MethodGet && s.Bootstrap != nil && s.Bootstrap.Consume(r.URL.Query().Get("bootstrap")) {
			s.setSessionCookieAndRedirect(w, r)
			return
		}
		s.renderLoginHTML(w, "Invalid or expired bootstrap token.", http.StatusUnauthorized)
		return
	}

	// 2. Cookie authentication
	cookie, err := r.Cookie(constants.SessionCookieName)
	if err == nil && s.Security.IsTokenValid(cookie.Value) {
		indexPath := filepath.Join(s.FrontendDir, "index.html")
		data, readErr := os.ReadFile(indexPath)
		if readErr != nil {
			w.Header().Set("Content-Type", "application/json")
			// Ignore write error on client disconnect.
			_, _ = w.Write([]byte(`{"status":"UndineD Backend Active (frontend/index.html not found)"}`))
			return
		}
		htmlStr := string(data)
		if s.allowExternalFonts() && strings.Contains(htmlStr, "</head>") {
			htmlStr = strings.Replace(htmlStr, "</head>", externalGoogleFontsHTML+"\n</head>", 1)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// Ignore write error on client disconnect.
		_, _ = w.Write([]byte(htmlStr))
		return
	}

	// 3. Unauthenticated access -> Render login HTML
	s.renderLoginHTML(w, "", http.StatusUnauthorized)
}

func (s *Server) handleGetLogin(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(constants.SessionCookieName)
	if err == nil && s.Security.IsTokenValid(cookie.Value) {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	s.renderLoginHTML(w, "", http.StatusOK)
}

func (s *Server) handlePostLogin(w http.ResponseWriter, r *http.Request) {
	token := r.FormValue("token")
	if token == "" {
		// Try JSON body
		var body struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		token = body.Token
	}

	if s.Security.IsTokenValid(token) {
		s.setSessionCookieAndRedirect(w, r)
		return
	}

	s.renderLoginHTML(w, "Invalid authentication token. Please check your token and try again.", http.StatusUnauthorized)
}

func (s *Server) serveFrontendFile(w http.ResponseWriter, r *http.Request, filename, contentType string) bool {
	if s.FrontendDir == "" {
		return false
	}
	filePath := filepath.Join(s.FrontendDir, filename)
	info, err := os.Stat(filePath)
	if err != nil || info.IsDir() {
		return false
	}
	w.Header().Set("Content-Type", contentType)
	http.ServeFile(w, r, filePath)
	return true
}

func (s *Server) handleFaviconSVG(w http.ResponseWriter, r *http.Request) {
	if s.serveFrontendFile(w, r, "favicon.svg", "image/svg+xml") {
		return
	}
	http.NotFound(w, r)
}

func (s *Server) handleFaviconICO(w http.ResponseWriter, r *http.Request) {
	if s.serveFrontendFile(w, r, "favicon.ico", "image/x-icon") {
		return
	}
	s.handleFaviconSVG(w, r)
}

func (s *Server) handleIconPNG(w http.ResponseWriter, r *http.Request) {
	if s.serveFrontendFile(w, r, "icon.png", "image/png") {
		return
	}
	http.NotFound(w, r)
}

func (s *Server) handleWebManifest(w http.ResponseWriter, r *http.Request) {
	if s.serveFrontendFile(w, r, "manifest.webmanifest", "application/manifest+json") {
		return
	}
	http.NotFound(w, r)
}

func (s *Server) handleIssueBootstrap(w http.ResponseWriter, r *http.Request) {
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authHdr) < 7 || !strings.EqualFold(authHdr[:7], "bearer ") {
		writeJSONError(w, http.StatusUnauthorized, "Bearer token authentication required")
		return
	}
	bearerToken := strings.TrimSpace(authHdr[7:])
	if s.Security == nil || !s.Security.IsTokenValid(bearerToken) {
		writeJSONError(w, http.StatusUnauthorized, "Bearer token authentication required")
		return
	}
	if s.Bootstrap == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "Bootstrap token store unavailable")
		return
	}

	nonce, err := s.Bootstrap.Issue(DefaultBootstrapTTL)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Failed to issue bootstrap token")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"bootstrap_token": nonce,
		"ttl_seconds":     int(DefaultBootstrapTTL / time.Second),
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.Events == nil {
		http.Error(w, "Event streaming unavailable", http.StatusServiceUnavailable)
		return
	}
	s.Events.ServeHTTP(w, r)
}

// StartDataVersionWatcher begins monitoring SQLite PRAGMA data_version
// to emit system.resync_required when external processes (e.g. CLI or MCP) modify undine.db.
func (s *Server) StartDataVersionWatcher(ctx context.Context, checkInterval time.Duration) {
	if s.DB == nil || s.Events == nil {
		return
	}
	if checkInterval <= 0 {
		checkInterval = 2 * time.Second
	}
	go func() {
		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()

		lastVer, err := s.DB.GetDataVersion()
		if err != nil {
			return
		}
		s.DB.SetBaselineVersion(lastVer)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				currVer, err := s.DB.GetDataVersion()
				if err != nil {
					continue
				}
				if s.DB.CheckAndResetExternalChange(currVer) {
					s.Events.Publish("system.resync_required", map[string]any{
						"reason": "external_db_change",
					})
					if syncer := s.syncer(); syncer != nil && ctx.Err() == nil {
						go func() {
							if ctx.Err() != nil {
								return
							}
							if _, qErr := syncer.ProcessTagSyncQueue(); qErr != nil {
								log.Printf("Warning: tag sync queue flush after external DB change failed: %v", qErr)
							}
						}()
					}
				}
			}
		}
	}()
}
