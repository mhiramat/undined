package main

import (
	"errors"
	"fmt"
	"log"

	"undined-go/internal/api"
	"undined-go/internal/bridge"
	"undined-go/internal/config"
	"undined-go/internal/events"
	"undined-go/internal/imap"
	"undined-go/internal/lkml/b4"
	"undined-go/internal/lkml/review"
	"undined-go/internal/mcp"
	"undined-go/internal/patchwork"
	"undined-go/internal/security"
	"undined-go/internal/series"
	"undined-go/internal/service"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
	"undined-go/internal/translate"
)

// BaseRuntime holds storage and LKML subsystem dependencies shared by both
// the MCP STDIO mode and the full UndineD daemon mode.
type BaseRuntime struct {
	Config    *config.Config
	Maildir   *maildir.MaildirStore
	DB        *database.Database
	B4        *b4.B4Runner
	Patchwork *patchwork.Client
}

// Close releases underlying storage resources held by BaseRuntime.
func (r *BaseRuntime) Close() error {
	if r != nil && r.DB != nil {
		return r.DB.Close()
	}
	return nil
}

// InitBaseRuntime opens Maildir/SQLite storage, runs startup reconciliation when
// requested, and constructs shared LKML runners.
func InitBaseRuntime(cfg *config.Config, reconcile bool) (*BaseRuntime, error) {
	if cfg == nil {
		return nil, errors.New("configuration must not be nil")
	}

	store := maildir.NewMaildirStore(cfg.General.MaildirPath)
	db, err := database.NewDatabase(cfg.General.DBPath)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize database at %s: %w", cfg.General.DBPath, err)
	}

	if reconcile {
		if err := mailstore.New(db, store).ReconcileOnStartup(); err != nil {
			log.Printf("Warning: startup mailstore reconciliation completed with warnings: %v", err)
		}
	}

	return &BaseRuntime{
		Config:    cfg,
		Maildir:   store,
		DB:        db,
		B4:        b4.NewB4Runner(cfg, store, db),
		Patchwork: patchwork.NewClient(cfg, db, store),
	}, nil
}

// BuildMCPServer wires the standalone --mcp-stdio server with NoOpEventPublisher
// and QueuedIMAPSyncer so out-of-process MCP calls remain decoupled from daemon memory.
// When IMAP credentials are configured, an inactive *imap.Poller is wired solely for
// explicit opt-in body hydration (get_email / get_thread_context with hydrate=true).
// Precondition: base and base.Config must be non-nil (returned from InitBaseRuntime).
func BuildMCPServer(base *BaseRuntime) *mcp.Server {
	ms := service.NewMailStore(base.DB, base.Maildir)
	pub := service.NoOpEventPublisher{}
	cmtSvc := service.NewCommentService(base.DB, pub)
	var poller *imap.Poller
	if base.Config.IMAP.Username != "" {
		poller = imap.NewPoller(base.Config, base.Maildir, base.DB)
	}
	msgSvc := service.NewMessageService(
		base.Config,
		base.DB,
		base.Maildir,
		poller,
		service.NewQueuedIMAPSyncer(base.DB),
		pub,
	)
	draftSvc := service.NewDraftService(base.Config, base.DB, base.Maildir, ms, nil, msgSvc, cmtSvc, pub)
	seriesMgr := series.NewManager(base.Config, base.DB, base.Maildir, nil, nil)

	return mcp.NewServerWithDeps(mcp.Dependencies{
		Config:    base.Config,
		Maildir:   base.Maildir,
		DB:        base.DB,
		B4:        base.B4,
		Patchwork: base.Patchwork,
		Comments:  cmtSvc,
		Messages:  msgSvc,
		Drafts:    draftSvc,
		Series:    seriesMgr,
	})
}

// DaemonRuntime bundles the wired HTTP API server and live background subsystems
// for the main UndineD daemon process.
type DaemonRuntime struct {
	APIServer *api.Server
	Poller    *imap.Poller
	Events    *events.Hub
}

// BuildDaemonRuntime constructs and wires all live services, background runners,
// and the HTTP REST API server for the main daemon process.
// Precondition: base and base.Config must be non-nil (returned from InitBaseRuntime).
func BuildDaemonRuntime(base *BaseRuntime, sec *security.SecurityManager, frontendDir string) *DaemonRuntime {
	if sec != nil {
		sec.AddAllowedHosts(base.Config.General.AllowedHosts)
		sec.AddAllowedOrigins(base.Config.General.AllowedOrigins)
	}
	hub := events.NewHub()
	pub := service.NewEventPublisher(hub)

	var poller *imap.Poller
	if base.Config.IMAP.Username != "" {
		poller = imap.NewPoller(base.Config, base.Maildir, base.DB)
	}

	reviewRunner := review.NewRunner(base.Config, base.Maildir, base.DB)
	smtpClient := smtp.NewClient(base.Config, base.Maildir, base.DB)
	launcher := bridge.NewLauncher(base.Config, base.DB)
	translateClient := translate.NewClient(base.Config)
	seriesMgr := series.NewManager(base.Config, base.DB, base.Maildir, smtpClient, hub)

	ms := service.NewMailStore(base.DB, base.Maildir)
	cmtSvc := service.NewCommentService(base.DB, pub)
	msgSvc := service.NewMessageService(
		base.Config,
		base.DB,
		base.Maildir,
		poller,
		service.NewLiveIMAPSyncer(poller),
		pub,
	)
	draftSvc := service.NewDraftService(base.Config, base.DB, base.Maildir, ms, smtpClient, msgSvc, cmtSvc, pub)

	apiServer := api.NewServerWithDeps(api.Dependencies{
		Config:      base.Config,
		DB:          base.DB,
		Maildir:     base.Maildir,
		Security:    sec,
		IMAP:        poller,
		SMTP:        smtpClient,
		B4:          base.B4,
		Review:      reviewRunner,
		Patchwork:   base.Patchwork,
		Translate:   translateClient,
		Series:      seriesMgr,
		Launcher:    launcher,
		FrontendDir: frontendDir,
		Events:      hub,
		Comments:    cmtSvc,
		Messages:    msgSvc,
		Drafts:      draftSvc,
	})

	return &DaemonRuntime{
		APIServer: apiServer,
		Poller:    poller,
		Events:    hub,
	}
}
