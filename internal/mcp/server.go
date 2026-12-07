// Package mcp implements the Model Context Protocol (MCP) server for Project Undine.
// It exposes tools to AI coding agents over JSON-RPC 2.0 (STDIO) and provides
// structured access logging to ensure auditing and traceability.
package mcp

import (
	"context"
	"fmt"
	"io"
	"sync"

	"undined-go/internal/config"
	"undined-go/internal/events"
	"undined-go/internal/lkml/b4"
	"undined-go/internal/patchwork"
	"undined-go/internal/series"
	"undined-go/internal/service"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
)

// Dependencies groups pre-initialized components injected into the MCP server.
type Dependencies struct {
	Config     *config.Config
	ConfigPath string
	Maildir    *maildir.MaildirStore
	DB         *database.Database
	B4         *b4.B4Runner
	Patchwork  *patchwork.Client
	Events     *events.Hub
	Comments   *service.CommentService
	Messages   *service.MessageService
	Drafts     *service.DraftService
	Series     *series.Manager
}

// Server implements the MCP server for UndineD.
type Server struct {
	Config     *config.Config
	ConfigPath string
	Maildir    *maildir.MaildirStore
	DB         *database.Database
	B4         *b4.B4Runner
	Patchwork  *patchwork.Client
	Events     *events.Hub
	Comments   *service.CommentService
	Messages   *service.MessageService
	Drafts     *service.DraftService
	Series     *series.Manager

	logMu     sync.Mutex
	logWriter io.Writer
}

// NewServerWithDeps creates a new MCP Server with explicitly injected dependencies.
func NewServerWithDeps(deps Dependencies) *Server {
	return &Server{
		Config:     deps.Config,
		ConfigPath: deps.ConfigPath,
		Maildir:    deps.Maildir,
		DB:         deps.DB,
		B4:         deps.B4,
		Patchwork:  deps.Patchwork,
		Events:     deps.Events,
		Comments:   deps.Comments,
		Messages:   deps.Messages,
		Drafts:     deps.Drafts,
		Series:     deps.Series,
	}
}

// NewServer creates a new MCP Server from pre-constructed core dependencies for tests and
// convenience callers, without performing implicit config loading or storage opening.
func NewServer(
	cfg *config.Config,
	store *maildir.MaildirStore,
	db *database.Database,
	b4Runner *b4.B4Runner,
	pwClient *patchwork.Client,
) *Server {
	msgSvc := service.NewMessageService(cfg, db, store, nil, service.NewQueuedIMAPSyncer(db), nil)
	cmtSvc := service.NewCommentService(db, nil)
	var ms *service.MailStore
	if db != nil && store != nil {
		ms = service.NewMailStore(db, store)
	}

	return NewServerWithDeps(Dependencies{
		Config:    cfg,
		Maildir:   store,
		DB:        db,
		B4:        b4Runner,
		Patchwork: pwClient,
		Comments:  cmtSvc,
		Messages:  msgSvc,
		Drafts:    service.NewDraftService(cfg, db, store, ms, nil, msgSvc, cmtSvc, nil),
		Series:    series.NewManager(cfg, db, store, nil, nil),
	})
}

// SetEventHub attaches an optional SSE Event Hub so MCP draft staging can broadcast live updates.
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
	if s.Series != nil {
		s.Series.SetEvents(hub)
	}
}

func (s *Server) seriesManager() *series.Manager {
	if s.Series != nil {
		return s.Series
	}
	return series.NewManager(s.Config, s.DB, s.Maildir, nil, s.Events)
}

func (s *Server) messageService() *service.MessageService {
	if s.Messages != nil {
		return s.Messages
	}
	return service.NewMessageService(s.Config, s.DB, s.Maildir, nil, service.NewQueuedIMAPSyncer(s.DB), service.NewEventPublisher(s.Events))
}

func (s *Server) commentService() *service.CommentService {
	if s.DB != nil && s.Comments != nil {
		return s.Comments
	}
	return service.NewCommentService(s.DB, service.NewEventPublisher(s.Events))
}

func (s *Server) draftService() *service.DraftService {
	if s.Drafts != nil {
		return s.Drafts
	}
	return service.NewDraftService(s.Config, s.DB, s.Maildir, nil, nil, s.messageService(), s.Comments, service.NewEventPublisher(s.Events))
}

// CallTool executes a named tool with provided arguments and returns structured result.
func (s *Server) CallTool(ctx context.Context, name string, args map[string]interface{}) (interface{}, error) {
	if args == nil {
		args = make(map[string]interface{})
	}

	switch name {
	case "list_folders":
		return s.toolListFolders(args)
	case "list_recent_emails":
		return s.toolListRecentEmails(args)
	case "search_emails":
		return s.toolSearchEmails(args)
	case "get_email", "get_message", "fetch_email", "read_email":
		return s.toolGetEmail(args)
	case "get_thread_context":
		return s.toolGetThreadContext(args)
	case "import_patch_series_b4":
		return s.toolImportPatchSeriesB4(ctx, args)
	case "write_draft_message", "write_draft", "save_draft", "create_draft", "save_draft_message":
		return s.toolWriteDraftMessage(name, args)
	case "create_review_draft":
		return s.toolCreateReviewDraft(args)
	case "create_mail_draft":
		return s.toolCreateMailDraft(args)
	case "stage_patch_series":
		return s.toolStagePatchSeries(args)
	case "export_thread_mbox":
		return s.toolExportThreadMbox(args)
	case "get_patchwork_patch_info":
		return s.toolGetPatchworkPatchInfo(ctx, args)
	case "list_my_delegated_patches":
		return s.toolListMyDelegatedPatches(ctx, args)
	case "update_patchwork_patch":
		return s.toolUpdatePatchworkPatch(ctx, args)
	case "post_review_comment", "post_diff_comment", "add_diff_comment":
		return s.toolPostReviewComment(name, args)
	case "update_email_tags":
		return s.toolUpdateEmailTags(args)
	case "list_tags":
		return s.toolListTags(args)
	case "get_user_identity":
		return s.toolGetUserIdentity(args)
	case "list_threads":
		return s.toolListThreads(args)
	default:
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
}
