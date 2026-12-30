package service

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/imap"
	"undined-go/internal/mailid"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/parser"
)

const (
	// MaxUpdateEmailTagsMessageIDs caps how many message IDs update_email_tags accepts per call.
	MaxUpdateEmailTagsMessageIDs = 100
	// MaxTagsPerEmail caps how many custom tags may remain attached to a single email.
	MaxTagsPerEmail = 32
	// MaxTagKeywordLength caps the byte length of an IMAP keyword tag token.
	MaxTagKeywordLength = 64
)

var (
	// ErrMessageNotFound is returned when a requested message ID does not resolve in SQLite.
	ErrMessageNotFound = errors.New("message not found")
	// ErrEmptyMessageID is returned when an empty or whitespace-only message identifier is given.
	ErrEmptyMessageID = errors.New("message ID cannot be empty")

	validTagKeywordRe = regexp.MustCompile(`^[A-Za-z0-9$_\-.]{1,64}$`)
)

// InvalidParamsError indicates invalid tool or service arguments (maps to JSON-RPC -32602 in MCP).
type InvalidParamsError struct {
	Message string
}

// Error implements the error interface.
func (e *InvalidParamsError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// NewInvalidParamsError formats an InvalidParamsError.
func NewInvalidParamsError(format string, args ...any) error {
	return &InvalidParamsError{Message: fmt.Sprintf(format, args...)}
}

// ValidateTagKeyword validates a custom tag keyword against RFC 3501 flag-keyword constraints.
func ValidateTagKeyword(tag string) error {
	if tag == "" {
		return NewInvalidParamsError("invalid tag syntax: tag must not be empty")
	}
	if strings.HasPrefix(tag, `\`) {
		return NewInvalidParamsError("invalid tag syntax: system flag disallowed (%q)", tag)
	}
	if len(tag) > MaxTagKeywordLength {
		return NewInvalidParamsError("invalid tag syntax: tag exceeds %d characters (%q)", MaxTagKeywordLength, tag)
	}
	for _, r := range tag {
		if r == '\r' || r == '\n' || r < 0x20 || r == 0x7f {
			return NewInvalidParamsError("invalid tag syntax: control characters disallowed")
		}
		if r == ' ' || r == '\t' {
			return NewInvalidParamsError("invalid tag syntax: whitespace disallowed (%q)", tag)
		}
		if r == '*' || r == '%' {
			return NewInvalidParamsError("invalid tag syntax: wildcard characters disallowed (%q)", tag)
		}
	}
	if !validTagKeywordRe.MatchString(tag) {
		return NewInvalidParamsError("invalid tag syntax: disallowed characters in tag %q (allowed: [A-Za-z0-9$_\\-.])", tag)
	}
	if database.IsStandardSystemFlagToken(tag) {
		return NewInvalidParamsError("invalid tag syntax: standard IMAP/Maildir system flag token disallowed (%q)", tag)
	}
	return nil
}

// CanonicalizeTagKey maps tag case-insensitively to its configured key in cfg.Tags when defined.
func CanonicalizeTagKey(cfg *config.Config, tag string) string {
	if cfg != nil {
		for k := range cfg.Tags {
			if strings.EqualFold(k, tag) {
				return k
			}
		}
	}
	return tag
}

// SortTagList returns a sorted copy of tags ordered by priority rank, then case-insensitively.
func SortTagList(tags []string) []string {
	out := make([]string, len(tags))
	copy(out, tags)
	sort.SliceStable(out, func(i, j int) bool {
		ri := config.TagPriorityRank(out[i])
		rj := config.TagPriorityRank(out[j])
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(out[i]) < strings.ToLower(out[j])
	})
	return out
}

// SetReadResult summarizes a single message read/unread state mutation.
type SetReadResult struct {
	MessageDBID int64
	IsRead      bool
	FilePath    string
}

// SetRepliedResult summarizes a replied flag mutation across matching copies.
type SetRepliedResult struct {
	MessageDBID int64
	IsReplied   bool
	FilePath    string
}

// SetTagResult summarizes a single-message (and matching copies) tag update.
type SetTagResult struct {
	MessageDBID int64
	Flags       string
	TagKey      *string
	TagName     *string
	TagColor    *string
	Tags        []database.MessageTag
}

// BatchUpdateTagsRequest specifies a bulk custom keyword tag mutation.
type BatchUpdateTagsRequest struct {
	MessageIDs     []string
	AddTags        []string
	RemoveTags     []string
	ReplaceTags    []string
	HasReplaceTags bool
	Scope          string
	Folder         *string
	DryRun         bool
}

// BatchUpdateTagItem captures per-message before/after tag state from BatchUpdateTags.
type BatchUpdateTagItem struct {
	ID             int64    `json:"id"`
	MessageID      string   `json:"message_id"`
	FolderName     string   `json:"folder_name"`
	BeforeTags     []string `json:"before_tags"`
	AfterTags      []string `json:"after_tags"`
	Changed        bool     `json:"changed"`
	IMAPSyncQueued bool     `json:"imap_sync_queued"`
}

// BatchUpdateTagsResult summarizes a bulk tag update or dry run.
type BatchUpdateTagsResult struct {
	DryRun              bool                 `json:"dry_run"`
	Scope               string               `json:"scope"`
	FolderFilter        any                  `json:"folder_filter"`
	UpdatedCount        int                  `json:"updated_count"`
	UnchangedCount      int                  `json:"unchanged_count"`
	IMAPSyncQueuedCount int                  `json:"imap_sync_queued_count"`
	Results             []BatchUpdateTagItem `json:"results"`
	NotFound            []string             `json:"not_found"`
	CanonicalAddTags    []string             `json:"-"`
	CanonicalRemoveTags []string             `json:"-"`
}

// IMAPBodyFetcher downloads an uncached email body from IMAP on demand without marking it read.
type IMAPBodyFetcher interface {
	FetchAndHydrateMessage(folderName string, folderID int64, imapUID uint32, messageDBID int64) (*database.Message, error)
}

// MessageService coordinates message resolution, read-path hydration, read/replied/tag
// state mutations with cross-folder propagation, remote provider synchronization, and SSE events.
type MessageService struct {
	cfg            *config.Config
	db             *database.Database
	maildir        *maildir.MaildirStore
	mu             sync.RWMutex
	poller         *imap.Poller // Optional daemon poller used only for lazy body hydration.
	bodyFetcher    IMAPBodyFetcher
	remoteHydrator RemoteMessageHydrator
	imapSync       IMAPSyncer
	remoteFlagSync RemoteFlagSyncer
	remoteTrasher  RemoteTrasher
	events         EventPublisher
}

// NewMessageService creates a MessageService combining storage, IMAP/remote sync, and SSE publishing.
func NewMessageService(
	cfg *config.Config,
	db *database.Database,
	store *maildir.MaildirStore,
	poller *imap.Poller,
	syncer IMAPSyncer,
	publisher EventPublisher,
) *MessageService {
	safeSyncer := SafeIMAPSyncer(syncer)
	svc := &MessageService{
		cfg:      cfg,
		db:       db,
		maildir:  store,
		poller:   poller,
		imapSync: safeSyncer,
		events:   SafeEventPublisher(publisher),
	}
	if poller != nil {
		svc.bodyFetcher = poller
	}
	if rfs, ok := safeSyncer.(RemoteFlagSyncer); ok && !isNilInterfaceValue(rfs) {
		svc.remoteFlagSync = rfs
	}
	return svc
}

// SetEvents updates the EventPublisher used when message state changes.
func (s *MessageService) SetEvents(publisher EventPublisher) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = SafeEventPublisher(publisher)
}

// SetIMAP updates the poller (lazy hydration) and IMAPSyncer used by s.
func (s *MessageService) SetIMAP(poller *imap.Poller, syncer IMAPSyncer) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.poller = poller
	if poller != nil {
		s.bodyFetcher = poller
	} else {
		s.bodyFetcher = nil
	}
	safeSyncer := SafeIMAPSyncer(syncer)
	s.imapSync = safeSyncer
	if rfs, ok := safeSyncer.(RemoteFlagSyncer); ok && !isNilInterfaceValue(rfs) {
		s.remoteFlagSync = rfs
	} else {
		s.remoteFlagSync = nil
	}
}

// SetBodyFetcher sets a custom on-demand IMAP body fetcher (e.g. for testing).
func (s *MessageService) SetBodyFetcher(fetcher IMAPBodyFetcher) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if isNilInterfaceValue(fetcher) {
		s.bodyFetcher = nil
		return
	}
	s.bodyFetcher = fetcher
}

// SetRemoteHydrator configures a multi-provider remote body hydrator (IMAP/Gmail).
func (s *MessageService) SetRemoteHydrator(hydrator RemoteMessageHydrator) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if isNilInterfaceValue(hydrator) {
		s.remoteHydrator = nil
		return
	}
	s.remoteHydrator = hydrator
}

// SetRemoteFlagSyncer configures a multi-provider remote flag/tag syncer (IMAP/Gmail).
func (s *MessageService) SetRemoteFlagSyncer(syncer RemoteFlagSyncer) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if isNilInterfaceValue(syncer) {
		s.remoteFlagSync = nil
		return
	}
	s.remoteFlagSync = syncer
}

// SetRemoteTrasher configures a remote message trasher (e.g. Gmail Trash API).
func (s *MessageService) SetRemoteTrasher(trasher RemoteTrasher) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if isNilInterfaceValue(trasher) {
		s.remoteTrasher = nil
		return
	}
	s.remoteTrasher = trasher
}

// HasBodyFetcher reports whether an on-demand remote body hydrator or IMAP fetcher is configured.
func (s *MessageService) HasBodyFetcher() bool {
	return s.getBodyFetcher() != nil || s.getRemoteHydrator() != nil
}

func (s *MessageService) getBodyFetcher() IMAPBodyFetcher {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bodyFetcher
}

func (s *MessageService) getRemoteHydrator() RemoteMessageHydrator {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.remoteHydrator
}

func (s *MessageService) getRemoteTrasher() RemoteTrasher {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.remoteTrasher
}

func (s *MessageService) publisher() EventPublisher {
	if s == nil {
		return NoOpEventPublisher{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return SafeEventPublisher(s.events)
}

func (s *MessageService) getIMAP() (*imap.Poller, IMAPSyncer) {
	if s == nil {
		return nil, NoOpIMAPSyncer{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.poller, SafeIMAPSyncer(s.imapSync)
}

func (s *MessageService) getRemoteSyncers() (IMAPSyncer, RemoteFlagSyncer) {
	if s == nil {
		return NoOpIMAPSyncer{}, NoOpIMAPSyncer{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	safeSyncer := SafeIMAPSyncer(s.imapSync)
	rfs := s.remoteFlagSync
	if isNilInterfaceValue(rfs) {
		if candidate, ok := safeSyncer.(RemoteFlagSyncer); ok && !isNilInterfaceValue(candidate) {
			rfs = candidate
		} else {
			rfs = nil
		}
	}
	return safeSyncer, rfs
}

func (s *MessageService) hasDB() bool {
	return s != nil && s.db != nil && s.db.DB != nil
}

func dispatchRemoteSync(syncer IMAPSyncer, rfs RemoteFlagSyncer, fn func()) {
	if _, isLive := syncer.(*LiveIMAPSyncer); isLive {
		go fn()
		return
	}
	if _, isCoord := syncer.(*MultiProviderCoordinator); isCoord {
		go fn()
		return
	}
	if _, isCoord := rfs.(*MultiProviderCoordinator); isCoord {
		go fn()
		return
	}
	fn()
}

// ResolveMessageNoHydrate resolves a message by numeric DB ID or RFC Message-ID
// without reading files or triggering remote IMAP hydration.
func (s *MessageService) ResolveMessageNoHydrate(idOrMsgID string) (*database.Message, error) {
	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}
	trimmed := strings.TrimSpace(idOrMsgID)
	if trimmed == "" {
		return nil, ErrEmptyMessageID
	}

	if idVal, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if msg, err := s.db.GetMessageByID(idVal); err == nil && msg != nil {
			return msg, nil
		}
	}

	cleaned := mailid.CleanMsgID(trimmed)
	if cleaned != "" {
		if msg, err := s.db.GetMessageByMsgID(cleaned); err == nil && msg != nil {
			return msg, nil
		}
	}

	if cleaned != trimmed {
		if msg, err := s.db.GetMessageByMsgID(trimmed); err == nil && msg != nil {
			return msg, nil
		}
	}

	return nil, fmt.Errorf("%w: %s", ErrMessageNotFound, trimmed)
}

// ResolveMessageURLOrID unescapes URL-encoded message identifiers and resolves
// them from SQLite without triggering hydration.
func (s *MessageService) ResolveMessageURLOrID(idOrMsgID string) (*database.Message, error) {
	if unescaped, err := url.PathUnescape(idOrMsgID); err == nil && unescaped != "" {
		idOrMsgID = unescaped
	}
	return s.ResolveMessageNoHydrate(idOrMsgID)
}

// LocateResult holds all database copies matching a message locate query
// (internal numeric DB ID, RFC Message-ID, or Lore/public-inbox archive URL).
type LocateResult struct {
	Query           string              `json:"query"`
	NormalizedQuery string              `json:"normalized_query"`
	Kind            string              `json:"kind"`
	Matches         []*database.Message `json:"matches"`
}

func locateFolderPriority(folderName string) int {
	switch {
	case strings.EqualFold(folderName, constants.FolderInbox):
		return 0
	case strings.EqualFold(folderName, constants.FolderTODO):
		return 2
	case strings.EqualFold(folderName, constants.FolderB4Imports):
		return 3
	case strings.EqualFold(folderName, constants.FolderSent):
		return 4
	case strings.EqualFold(folderName, constants.FolderDrafts),
		strings.EqualFold(folderName, constants.FolderOutbox):
		return 5
	case strings.EqualFold(folderName, constants.FolderAIReviews):
		return 6
	case strings.EqualFold(folderName, constants.FolderTrash):
		return 7
	default:
		return 1
	}
}

// LocateMessages resolves a numeric database ID, RFC Message-ID, or Lore URL
// across all folders in SQLite without triggering remote hydration. Matches are
// returned sorted by folder priority (INBOX first, then synced/custom folders,
// then local/special folders) with resolved tag metadata attached.
func (s *MessageService) LocateMessages(rawQuery string) (*LocateResult, error) {
	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}
	trimmed := strings.TrimSpace(rawQuery)
	if trimmed == "" {
		return nil, ErrEmptyMessageID
	}

	parsed := mailid.ParseLocateQuery(trimmed)
	res := &LocateResult{
		Query:           trimmed,
		NormalizedQuery: parsed.Normalized,
		Kind:            parsed.Kind,
		Matches:         make([]*database.Message, 0),
	}

	switch parsed.Kind {
	case mailid.LocateKindID:
		msg, err := s.db.GetMessageByID(parsed.DBID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && msg != nil {
			msg.BodyPlain = ""
			s.AttachTagInfo(msg)
			res.Matches = append(res.Matches, msg)
		} else if !parsed.ExplicitID {
			copies, cErr := s.db.GetMessagesByMsgID(parsed.Normalized)
			if cErr != nil {
				return nil, cErr
			}
			if len(copies) > 0 {
				res.Kind = mailid.LocateKindMessageID
				for _, m := range copies {
					m.BodyPlain = ""
					s.AttachTagInfo(m)
					res.Matches = append(res.Matches, m)
				}
			}
		}
	case mailid.LocateKindMessageID:
		copies, err := s.db.GetMessagesByMsgID(parsed.MessageID)
		if err != nil {
			return nil, err
		}
		for _, m := range copies {
			m.BodyPlain = ""
			s.AttachTagInfo(m)
			res.Matches = append(res.Matches, m)
		}
	default:
		return res, nil
	}

	sort.SliceStable(res.Matches, func(i, j int) bool {
		pi := locateFolderPriority(res.Matches[i].FolderName)
		pj := locateFolderPriority(res.Matches[j].FolderName)
		if pi != pj {
			return pi < pj
		}
		fi := strings.ToLower(res.Matches[i].FolderName)
		fj := strings.ToLower(res.Matches[j].FolderName)
		if fi != fj {
			return fi < fj
		}
		return res.Matches[i].ID < res.Matches[j].ID
	})

	return res, nil
}

// HydrateBodyFromDisk backfills BodyPlain from m.FilePath if missing in SQLite.
func (s *MessageService) HydrateBodyFromDisk(m *database.Message) {
	if m == nil || m.BodyPlain != "" || m.FilePath == "" {
		return
	}
	data, err := os.ReadFile(m.FilePath)
	if err != nil {
		return
	}
	parsed, err := parser.ParseEmail(data)
	if err != nil || parsed.BodyPlain == "" {
		return
	}
	m.BodyPlain = parsed.BodyPlain
	if s.hasDB() {
		// Best-effort cache backfill; callers already have the in-memory BodyPlain.
		_ = s.db.UpdateMessageSubjectAndBody(m.ID, m.Subject, m.BodyPlain)
	}
}

// ResolveAndHydrateFromDisk resolves a message by DB ID or Message-ID and
// backfills BodyPlain from its Maildir file on disk if empty.
func (s *MessageService) ResolveAndHydrateFromDisk(idOrMsgID string) (*database.Message, error) {
	msg, err := s.ResolveMessageNoHydrate(idOrMsgID)
	if err != nil {
		return nil, err
	}
	s.HydrateBodyFromDisk(msg)
	return msg, nil
}

// EnsureHydrated lazily fetches missing remote bodies (Gmail or IMAP) for msg without publishing SSE events.
func (s *MessageService) EnsureHydrated(msg *database.Message) *database.Message {
	// Best-effort hydration; remote fetch errors are already logged by ensureHydratedWithError.
	hydrated, _ := s.ensureHydratedWithError(msg)
	return hydrated
}

// ensureHydratedWithError lazily fetches missing remote bodies (Gmail or IMAP) for msg without publishing SSE events,
// returning both the resulting message and any remote fetch error encountered.
func (s *MessageService) ensureHydratedWithError(msg *database.Message) (*database.Message, error) {
	if msg == nil || !s.hasDB() {
		return msg, nil
	}
	needHydrate := msg.FilePath == ""
	if !needHydrate && msg.HasRemoteRef() {
		if _, err := os.Stat(msg.FilePath); os.IsNotExist(err) {
			needHydrate = true
		}
	}
	if !needHydrate || !msg.HasRemoteRef() {
		return msg, nil
	}

	if msg.GmailMsgID != "" {
		if hydrator := s.getRemoteHydrator(); hydrator != nil {
			hydrated, hErr := hydrator.HydrateRemoteMessage(msg)
			if hErr != nil {
				log.Printf("Warning: on-demand Gmail body fetch failed for message %d: %v", msg.ID, hErr)
				return msg, hErr
			}
			if hydrated != nil {
				return hydrated, nil
			}
		}
		return msg, nil
	}

	if msg.IMAPUID != nil && *msg.IMAPUID > 0 {
		if hydrator := s.getRemoteHydrator(); hydrator != nil {
			hydrated, hErr := hydrator.HydrateRemoteMessage(msg)
			if hErr != nil {
				log.Printf("Warning: on-demand remote body fetch failed for message %d: %v", msg.ID, hErr)
				return msg, hErr
			}
			if hydrated != nil {
				return hydrated, nil
			}
		}
		if fetcher := s.getBodyFetcher(); fetcher != nil {
			folder, fErr := s.db.GetFolderByID(msg.FolderID)
			if fErr != nil {
				log.Printf("Warning: on-demand IMAP body fetch failed to resolve folder %d for message %d: %v", msg.FolderID, msg.ID, fErr)
				return msg, fErr
			}
			if folder != nil {
				hydrated, hErr := fetcher.FetchAndHydrateMessage(folder.Name, msg.FolderID, *msg.IMAPUID, msg.ID)
				if hErr != nil {
					log.Printf("Warning: on-demand IMAP body fetch failed for message %d (%s): %v", msg.ID, folder.Name, hErr)
					return msg, hErr
				}
				if hydrated != nil {
					return hydrated, nil
				}
			}
			return msg, nil
		}
	}
	return msg, nil
}

// HydrateFromIMAP downloads the full RFC822 body for msg from its remote provider
// (Gmail or IMAP) on demand when not yet cached locally on disk. It never marks
// the message as read and never emits SSE events.
// Returns (resultingMsg, fetchedFromRemote, err).
func (s *MessageService) HydrateFromIMAP(msg *database.Message) (*database.Message, bool, error) {
	if msg == nil || !s.hasDB() {
		return msg, false, nil
	}
	if msg.BodyPlain != "" {
		return msg, false, nil
	}
	if msg.FilePath != "" {
		if _, err := os.Stat(msg.FilePath); err == nil {
			s.HydrateBodyFromDisk(msg)
			return msg, false, nil
		}
	}
	if !msg.HasRemoteRef() {
		return msg, false, nil
	}

	if msg.GmailMsgID != "" {
		hydrator := s.getRemoteHydrator()
		if hydrator == nil {
			return msg, false, errors.New("Gmail hydration is not configured")
		}
		hydrated, err := hydrator.HydrateRemoteMessage(msg)
		if err != nil {
			return msg, false, err
		}
		if hydrated == nil {
			return msg, false, fmt.Errorf("Gmail hydration returned empty message for ID %d", msg.ID)
		}
		if hydrated.FolderName == "" && msg.FolderID > 0 {
			if folder, fErr := s.db.GetFolderByID(msg.FolderID); fErr == nil && folder != nil {
				hydrated.FolderName = folder.Name
			}
		}
		return hydrated, true, nil
	}

	fetcher := s.getBodyFetcher()
	hydrator := s.getRemoteHydrator()
	if fetcher == nil && hydrator == nil {
		return msg, false, errors.New("IMAP hydration is not configured")
	}
	folder, err := s.db.GetFolderByID(msg.FolderID)
	if err != nil {
		return msg, false, fmt.Errorf("resolve folder %d for hydration: %w", msg.FolderID, err)
	}
	if folder == nil {
		return msg, false, fmt.Errorf("folder %d not found for hydration", msg.FolderID)
	}
	var hydrated *database.Message
	if hydrator != nil {
		hydrated, err = hydrator.HydrateRemoteMessage(msg)
	} else {
		hydrated, err = fetcher.FetchAndHydrateMessage(folder.Name, msg.FolderID, *msg.IMAPUID, msg.ID)
	}
	if err != nil {
		return msg, false, err
	}
	if hydrated == nil {
		return msg, false, fmt.Errorf("IMAP hydration returned empty message for ID %d", msg.ID)
	}
	if hydrated.FolderName == "" {
		hydrated.FolderName = folder.Name
	}
	return hydrated, true, nil
}

func resolveMessageTags(cfg *config.Config, flags string) (tags []database.MessageTag, tagKey, tagName, tagColor *string) {
	tags = make([]database.MessageTag, 0)
	if cfg == nil {
		return tags, nil, nil, nil
	}
	for _, rt := range cfg.ResolveTags(flags) {
		tags = append(tags, database.MessageTag{
			Key:   rt.Key,
			Tag:   rt.Tag,
			Color: rt.Color,
		})
	}
	if len(tags) > 0 {
		primary := tags[0]
		tagKey = &primary.Key
		tagName = &primary.Tag
		tagColor = &primary.Color
	}
	return tags, tagKey, tagName, tagColor
}

// AttachTagInfo resolves custom tag metadata onto m (initializing Tags to a non-nil slice).
func (s *MessageService) AttachTagInfo(m *database.Message) {
	if m == nil {
		return
	}
	var cfg *config.Config
	if s != nil {
		cfg = s.cfg
	}
	tags, tagKey, tagName, tagColor := resolveMessageTags(cfg, m.Flags)
	m.Tags = tags
	m.TagKey = tagKey
	m.TagName = tagName
	m.TagColor = tagColor
	if m.ReviewCommitID != "" {
		m.ReviewCommitIDHyphen = m.ReviewCommitID
	}
}

// ListMessages queries messages from SQLite and populates resolved tag metadata.
func (s *MessageService) ListMessages(folderID *int64, limit, offset int, sortBy, sortOrder string, threaded bool) ([]*database.Message, error) {
	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}
	if folderID != nil && constants.IsVirtualFolderID(*folderID) {
		return s.listRepliesToMeMessages(limit, offset, sortBy, sortOrder, threaded)
	}
	msgs, err := s.db.ListMessagesWithOptions(folderID, limit, offset, sortBy, sortOrder, threaded)
	if err != nil {
		return nil, err
	}
	if msgs == nil {
		msgs = make([]*database.Message, 0)
	}
	for _, m := range msgs {
		s.AttachTagInfo(m)
	}
	return msgs, nil
}

// Search performs FTS5 message search and attaches resolved tag metadata (never returns nil).
func (s *MessageService) Search(query string, limit int) ([]*database.SearchResult, error) {
	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}
	results, err := s.db.Search(query, limit)
	if err != nil {
		return nil, err
	}
	if results == nil {
		results = make([]*database.SearchResult, 0)
	}
	var cfg *config.Config
	if s != nil {
		cfg = s.cfg
	}
	for _, item := range results {
		if item == nil {
			continue
		}
		tags, tagKey, tagName, tagColor := resolveMessageTags(cfg, item.Flags)
		item.Tags = tags
		item.TagKey = tagKey
		item.TagName = tagName
		item.TagColor = tagColor
	}
	return results, nil
}

// DeleteMessage deletes the resolved message from SQLite and its backing Maildir file.
// For Gmail-backed messages in synced folders, it moves the remote message to Trash first
// and removes all non-local-only Gmail-synced copies on success while keeping local copies intact.
func (s *MessageService) DeleteMessage(idOrMsgID string) (*database.Message, error) {
	msg, err := s.ResolveMessageURLOrID(idOrMsgID)
	if err != nil {
		return nil, err
	}

	trasher := s.getRemoteTrasher()
	if msg.GmailMsgID != "" && !database.IsLocalOnlyFolder(msg.FolderName) && trasher != nil {
		if err := trasher.TrashRemoteMessage(msg); err != nil {
			return nil, err
		}
		deletedCopies, err := s.db.DeleteGmailSyncedCopiesByGmailMsgID(msg.GmailMsgID)
		if err != nil {
			return nil, err
		}
		deletedTarget := false
		for _, copyMsg := range deletedCopies {
			if copyMsg == nil {
				continue
			}
			if copyMsg.ID == msg.ID {
				deletedTarget = true
			}
			if copyMsg.FilePath != "" && s.maildir != nil {
				// Best-effort cleanup of Maildir file after DB row deletion succeeds.
				_ = s.maildir.DeleteMessage(copyMsg.FilePath)
			}
		}
		if !deletedTarget {
			if err := s.db.DeleteMessage(msg.ID); err != nil {
				return nil, err
			}
			if msg.FilePath != "" && s.maildir != nil {
				// Best-effort cleanup of Maildir file after DB row deletion succeeds.
				_ = s.maildir.DeleteMessage(msg.FilePath)
			}
		}
		return msg, nil
	}

	if err := s.db.DeleteMessage(msg.ID); err != nil {
		return nil, err
	}
	if msg.FilePath != "" && s.maildir != nil {
		// Best-effort cleanup of Maildir file after DB row deletion succeeds.
		_ = s.maildir.DeleteMessage(msg.FilePath)
	}
	return msg, nil
}

func updateSystemFlagTokens(flags string, add bool, canonicalToken string, matchTokens ...string) (string, []string) {
	fields := strings.Fields(flags)
	out := make([]string, 0, len(fields)+1)
	found := false
	for _, f := range fields {
		matched := false
		for _, m := range matchTokens {
			if f == m {
				matched = true
				break
			}
		}
		if matched {
			if add {
				found = true
				out = append(out, f)
			}
		} else {
			out = append(out, f)
		}
	}
	if add && !found {
		out = append(out, canonicalToken)
	}
	return strings.Join(out, " "), out
}

type systemFlagUpdateSpec struct {
	stateKey       string
	stateVal       bool
	maildirFlag    string
	canonicalToken string
	matchTokens    []string
	setDBState     func(id int64, val bool) error
	syncIMAP       func(syncer IMAPSyncer, folderName string, uid uint32, val bool) error
	syncRemote     func(rfs RemoteFlagSyncer, msg *database.Message, val bool) error
	flagLabel      string
}

func (s *MessageService) applySystemFlagUpdate(
	msg *database.Message,
	spec systemFlagUpdateSpec,
	syncer IMAPSyncer,
	rfs RemoteFlagSyncer,
	skipRemoteSync bool,
	pub EventPublisher,
) (string, error) {
	if err := spec.setDBState(msg.ID, spec.stateVal); err != nil {
		return msg.FilePath, fmt.Errorf("update %s in database for message %d: %w", spec.stateKey, msg.ID, err)
	}

	newFlags, newFlagsSlice := updateSystemFlagTokens(msg.Flags, spec.stateVal, spec.canonicalToken, spec.matchTokens...)
	if err := s.db.SetMessageFlags(msg.ID, newFlags); err != nil {
		return msg.FilePath, fmt.Errorf("update flags in database for message %d: %w", msg.ID, err)
	}

	newPath := msg.FilePath
	if s.maildir != nil && msg.FilePath != "" {
		var flagErr error
		if spec.stateVal {
			newPath, flagErr = s.maildir.AddFlag(msg.FilePath, spec.maildirFlag)
		} else {
			newPath, flagErr = s.maildir.RemoveFlag(msg.FilePath, spec.maildirFlag)
		}
		if flagErr != nil {
			log.Printf("Warning: failed to update Maildir %s flag for message %d: %v", spec.flagLabel, msg.ID, flagErr)
		} else if newPath != msg.FilePath {
			if err := s.db.SetMessageFilePath(msg.ID, newPath); err != nil {
				log.Printf("Warning: failed to update file_path for message %d: %v", msg.ID, err)
			}
		}
	}

	if !skipRemoteSync && msg.HasRemoteRef() && !database.IsLocalOnlyFolder(msg.FolderName) {
		msgCopy := *msg
		val := spec.stateVal
		label := spec.flagLabel
		if rfs != nil && spec.syncRemote != nil {
			fn := spec.syncRemote
			dispatchRemoteSync(syncer, rfs, func() {
				if err := fn(rfs, &msgCopy, val); err != nil {
					log.Printf("Warning: failed to update remote %s flag for message %d (%s): %v", label, msgCopy.ID, msgCopy.FolderName, err)
				}
			})
		} else if msg.IMAPUID != nil && *msg.IMAPUID > 0 && msg.FolderName != "" && syncer != nil && spec.syncIMAP != nil {
			folderName := msg.FolderName
			uid := *msg.IMAPUID
			fn := spec.syncIMAP
			dispatchRemoteSync(syncer, rfs, func() {
				if err := fn(syncer, folderName, uid, val); err != nil {
					log.Printf("Warning: failed to update IMAP %s flag for message %d (UID %d in %s): %v", label, msgCopy.ID, uid, folderName, err)
				}
			})
		}
	}

	pub.Publish("message.updated", map[string]any{
		"message_id":    msg.MessageID,
		"message_db_id": msg.ID,
		"folder":        msg.FolderName,
		"folder_id":     msg.FolderID,
		spec.stateKey:   spec.stateVal,
		"flags":         newFlagsSlice,
	})

	return newPath, nil
}

// SetRead updates read state in SQLite, Maildir flags, remote IMAP/Gmail via syncers, and SSE.
func (s *MessageService) SetRead(idOrMsgID string, isRead bool) (*SetReadResult, error) {
	msg, err := s.ResolveMessageURLOrID(idOrMsgID)
	if err != nil {
		return nil, err
	}

	syncer, rfs := s.getRemoteSyncers()
	newPath, err := s.applySystemFlagUpdate(msg, systemFlagUpdateSpec{
		stateKey:       "is_read",
		stateVal:       isRead,
		maildirFlag:    constants.FlagSeen,
		canonicalToken: `\Seen`,
		matchTokens:    []string{`\Seen`, "Seen", "S"},
		setDBState:     s.db.SetMessageRead,
		syncIMAP: func(syncer IMAPSyncer, folderName string, uid uint32, val bool) error {
			return syncer.MarkMessageRead(folderName, uid, val)
		},
		syncRemote: func(rfs RemoteFlagSyncer, target *database.Message, val bool) error {
			return rfs.MarkMessageReadMsg(target, val)
		},
		flagLabel: "read",
	}, syncer, rfs, false, s.publisher())
	if err != nil {
		return nil, err
	}

	return &SetReadResult{
		MessageDBID: msg.ID,
		IsRead:      isRead,
		FilePath:    newPath,
	}, nil
}

func (s *MessageService) markCopiesReplied(target *database.Message, isReplied bool) (string, error) {
	if target == nil || !s.hasDB() {
		return "", nil
	}
	seenIDs := make(map[int64]bool)
	targets := []*database.Message{target}
	seenIDs[target.ID] = true

	if target.MessageID != "" {
		if copies, err := s.db.GetMessagesByMsgID(target.MessageID); err == nil {
			for _, c := range copies {
				if c != nil && !seenIDs[c.ID] && c.FolderName != constants.FolderDrafts && c.FolderName != constants.FolderSent {
					seenIDs[c.ID] = true
					targets = append(targets, c)
				}
			}
		}
	}

	primaryNewPath := target.FilePath
	pub := s.publisher()
	syncer, rfs := s.getRemoteSyncers()
	spec := systemFlagUpdateSpec{
		stateKey:       "is_replied",
		stateVal:       isReplied,
		maildirFlag:    constants.FlagReplied,
		canonicalToken: `\Answered`,
		matchTokens:    []string{`\Answered`, "Answered", "R"},
		setDBState:     s.db.SetMessageReplied,
		syncIMAP: func(syncer IMAPSyncer, folderName string, uid uint32, val bool) error {
			return syncer.MarkMessageReplied(folderName, uid, val)
		},
		syncRemote: func(rfs RemoteFlagSyncer, target *database.Message, val bool) error {
			return rfs.MarkMessageRepliedMsg(target, val)
		},
		flagLabel: "replied",
	}

	seenGmailIDs := make(map[string]bool)
	var firstErr error
	for _, msg := range targets {
		skipRemote := false
		if msg.GmailMsgID != "" && !database.IsLocalOnlyFolder(msg.FolderName) {
			if seenGmailIDs[msg.GmailMsgID] {
				skipRemote = true
			} else {
				seenGmailIDs[msg.GmailMsgID] = true
			}
		}
		newPath, err := s.applySystemFlagUpdate(msg, spec, syncer, rfs, skipRemote, pub)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if msg.ID == target.ID {
			primaryNewPath = newPath
		}
	}
	return primaryNewPath, firstErr
}

// MarkMessageAndCopiesReplied marks target and all non-Draft/non-Sent copies sharing
// its Message-ID as replied across SQLite, Maildir, IMAPSyncer, and SSE.
func (s *MessageService) MarkMessageAndCopiesReplied(target *database.Message, isReplied bool) string {
	newPath, err := s.markCopiesReplied(target, isReplied)
	if err != nil {
		log.Printf("Warning: partial failure marking replied copies: %v", err)
	}
	return newPath
}

// SetReplied resolves a message and marks it and its copies replied.
func (s *MessageService) SetReplied(idOrMsgID string, isReplied bool) (*SetRepliedResult, error) {
	msg, err := s.ResolveMessageURLOrID(idOrMsgID)
	if err != nil {
		return nil, err
	}
	newPath, err := s.markCopiesReplied(msg, isReplied)
	if err != nil {
		return nil, err
	}
	return &SetRepliedResult{
		MessageDBID: msg.ID,
		IsReplied:   isReplied,
		FilePath:    newPath,
	}, nil
}

func computeFlagTokenDiff(oldFlags, newFlags string) (addFlags, removeFlags []string) {
	oldTokens := strings.Fields(oldFlags)
	newTokens := strings.Fields(newFlags)

	oldMap := make(map[string]bool, len(oldTokens))
	for _, t := range oldTokens {
		oldMap[t] = true
	}
	newMap := make(map[string]bool, len(newTokens))
	for _, t := range newTokens {
		newMap[t] = true
	}

	for _, t := range newTokens {
		if !oldMap[t] {
			addFlags = append(addFlags, t)
		}
	}
	for _, t := range oldTokens {
		if !newMap[t] {
			removeFlags = append(removeFlags, t)
		}
	}
	return addFlags, removeFlags
}

func dispatchCustomTagSync(syncer IMAPSyncer, rfs RemoteFlagSyncer, target *database.Message, addTags, removeTags []string) {
	if target == nil || (len(addTags) == 0 && len(removeTags) == 0) {
		return
	}
	if target.GmailMsgID != "" {
		if rfs != nil {
			msgCopy := *target
			dispatchRemoteSync(syncer, rfs, func() {
				if err := rfs.UpdateMessageCustomTagsMsg(&msgCopy, addTags, removeTags); err != nil {
					log.Printf("Warning: failed to update Gmail custom tags for message %d (gmail_msg_id=%s): %v", msgCopy.ID, msgCopy.GmailMsgID, err)
				}
			})
		}
		return
	}
	if target.IMAPUID != nil && *target.IMAPUID > 0 && target.FolderName != "" {
		if rfs != nil {
			msgCopy := *target
			dispatchRemoteSync(syncer, rfs, func() {
				if err := rfs.UpdateMessageCustomTagsMsg(&msgCopy, addTags, removeTags); err != nil {
					log.Printf("Warning: failed to update IMAP custom tags for message %d (UID %d in %s): %v", msgCopy.ID, *msgCopy.IMAPUID, msgCopy.FolderName, err)
				}
			})
		} else if syncer != nil {
			tID := target.ID
			folderID := target.FolderID
			folderName := target.FolderName
			uid := *target.IMAPUID
			dispatchRemoteSync(syncer, rfs, func() {
				if err := syncer.UpdateMessageCustomTags(tID, folderID, folderName, uid, addTags, removeTags); err != nil {
					log.Printf("Warning: failed to update IMAP custom tags for message %d (UID %d in %s): %v", tID, uid, folderName, err)
				}
			})
		}
	}
}

// SetTag toggles, adds, removes, replaces, or clears custom color tags on the
// resolved message and all non-Draft/non-AI-review copies sharing its Message-ID.
func (s *MessageService) SetTag(idOrMsgID string, tag *string, action string) (*SetTagResult, error) {
	msg, err := s.ResolveMessageURLOrID(idOrMsgID)
	if err != nil {
		return nil, err
	}

	allTags := make(map[string]config.TagDefinition)
	if s.cfg != nil {
		allTags = s.cfg.Tags
	}
	lowerTagMap := make(map[string]string)
	for k, v := range allTags {
		lowerTagMap[strings.ToLower(k)] = k
		if v.Tag != "" && lowerTagMap[strings.ToLower(v.Tag)] == "" {
			lowerTagMap[strings.ToLower(v.Tag)] = k
		}
	}

	isRecognizedTagToken := func(tok string) (string, bool) {
		if _, ok := allTags[tok]; ok {
			return tok, true
		}
		if k, ok := lowerTagMap[strings.ToLower(tok)]; ok {
			return k, true
		}
		return "", false
	}

	currentTokens := strings.Fields(msg.Flags)
	var currentCustomTags []string
	seenCustomLower := make(map[string]bool)
	for _, t := range currentTokens {
		if canonKey, ok := isRecognizedTagToken(t); ok {
			lower := strings.ToLower(canonKey)
			if !seenCustomLower[lower] {
				seenCustomLower[lower] = true
				currentCustomTags = append(currentCustomTags, canonKey)
			}
		}
	}

	var newCustomTags []string
	if tag == nil || strings.TrimSpace(*tag) == "" {
		if strings.EqualFold(action, "set") || strings.EqualFold(action, "toggle") {
			newCustomTags = currentCustomTags
		}
	} else {
		reqClean := strings.TrimSpace(*tag)
		targetKey := reqClean
		if matchedKey, ok := lowerTagMap[strings.ToLower(reqClean)]; ok {
			targetKey = matchedKey
		}
		targetLower := strings.ToLower(targetKey)
		hasTarget := seenCustomLower[targetLower]
		if !hasTarget {
			for _, tok := range currentTokens {
				if strings.EqualFold(tok, targetKey) {
					hasTarget = true
					break
				}
			}
		}

		switch strings.ToLower(strings.TrimSpace(action)) {
		case "replace":
			newCustomTags = []string{targetKey}
		case "set", "add":
			newCustomTags = append(newCustomTags, currentCustomTags...)
			// Keep/append targetKey when absent from recognized custom tags because
			// buildUpdatedFlags strips matching unrecognized spellings below.
			if !seenCustomLower[targetLower] {
				newCustomTags = append(newCustomTags, targetKey)
			}
		case "clear", "remove":
			for _, ct := range currentCustomTags {
				if !strings.EqualFold(ct, targetKey) {
					newCustomTags = append(newCustomTags, ct)
				}
			}
		default: // "" or "toggle"
			if hasTarget {
				for _, ct := range currentCustomTags {
					if !strings.EqualFold(ct, targetKey) {
						newCustomTags = append(newCustomTags, ct)
					}
				}
			} else {
				newCustomTags = append(newCustomTags, currentCustomTags...)
				newCustomTags = append(newCustomTags, targetKey)
			}
		}
	}

	buildUpdatedFlags := func(origFlags string) string {
		var kept []string
		for _, tok := range strings.Fields(origFlags) {
			if _, isTag := isRecognizedTagToken(tok); !isTag {
				if tag != nil && strings.EqualFold(tok, strings.TrimSpace(*tag)) {
					continue
				}
				kept = append(kept, tok)
			}
		}
		kept = append(kept, newCustomTags...)
		return strings.Join(kept, " ")
	}

	targets := []*database.Message{msg}
	seenIDs := map[int64]bool{msg.ID: true}
	if msg.MessageID != "" && !msg.IsAIReview && msg.FolderName != constants.FolderDrafts && msg.FolderName != constants.FolderAIReviews {
		if copies, err := s.db.GetMessagesByMsgID(msg.MessageID); err == nil {
			for _, c := range copies {
				if c == nil || seenIDs[c.ID] {
					continue
				}
				if c.IsAIReview || c.FolderName == constants.FolderDrafts || c.FolderName == constants.FolderAIReviews {
					continue
				}
				seenIDs[c.ID] = true
				targets = append(targets, c)
			}
		}
	}

	newFlags := buildUpdatedFlags(msg.Flags)
	msgTags, tagKey, tagName, tagColor := resolveMessageTags(s.cfg, newFlags)
	pub := s.publisher()
	syncer, rfs := s.getRemoteSyncers()
	seenGmailIDs := make(map[string]bool)

	for _, targetMsg := range targets {
		targetNewFlags := buildUpdatedFlags(targetMsg.Flags)
		if err := s.db.SetMessageFlags(targetMsg.ID, targetNewFlags); err != nil {
			log.Printf("Warning: failed to update flags for message %d: %v", targetMsg.ID, err)
		}

		if targetMsg.HasRemoteRef() && !database.IsLocalOnlyFolder(targetMsg.FolderName) {
			addFlags, removeFlags := computeFlagTokenDiff(targetMsg.Flags, targetNewFlags)
			if len(addFlags) > 0 || len(removeFlags) > 0 {
				if targetMsg.GmailMsgID != "" {
					if !seenGmailIDs[targetMsg.GmailMsgID] {
						seenGmailIDs[targetMsg.GmailMsgID] = true
						dispatchCustomTagSync(syncer, rfs, targetMsg, addFlags, removeFlags)
					}
				} else {
					dispatchCustomTagSync(syncer, rfs, targetMsg, addFlags, removeFlags)
				}
			}
		}

		var eventTagKey, eventTagName, eventTagColor any
		if tagKey != nil {
			eventTagKey = *tagKey
		}
		if tagName != nil {
			eventTagName = *tagName
		}
		if tagColor != nil {
			eventTagColor = *tagColor
		}
		pub.Publish("message.updated", map[string]any{
			"message_id":    targetMsg.MessageID,
			"message_db_id": targetMsg.ID,
			"folder":        targetMsg.FolderName,
			"folder_id":     targetMsg.FolderID,
			"tag":           eventTagKey,
			"tag_name":      eventTagName,
			"tag_color":     eventTagColor,
			"tags":          msgTags,
			"flags":         strings.Fields(targetNewFlags),
		})
	}

	return &SetTagResult{
		MessageDBID: msg.ID,
		Flags:       newFlags,
		TagKey:      tagKey,
		TagName:     tagName,
		TagColor:    tagColor,
		Tags:        msgTags,
	}, nil
}

func validateAndCanonicalizeTags(cfg *config.Config, raw []string) (map[string]string, []string, error) {
	seen := make(map[string]string, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		if err := ValidateTagKeyword(r); err != nil {
			return nil, nil, err
		}
		canon := CanonicalizeTagKey(cfg, r)
		lower := strings.ToLower(canon)
		if _, dup := seen[lower]; !dup {
			seen[lower] = canon
			out = append(out, canon)
		}
	}
	return seen, out, nil
}

// BatchUpdateTags validates and executes atomic multi-message/thread tag updates
// with IMAP sync queueing (or live sync) and SSE notifications.
func (s *MessageService) BatchUpdateTags(req BatchUpdateTagsRequest) (*BatchUpdateTagsResult, error) {
	if len(req.MessageIDs) == 0 {
		return nil, NewInvalidParamsError("message_ids is required and must contain between 1 and %d items", MaxUpdateEmailTagsMessageIDs)
	}
	if len(req.MessageIDs) > MaxUpdateEmailTagsMessageIDs {
		return nil, NewInvalidParamsError("message_ids exceeds maximum of %d items", MaxUpdateEmailTagsMessageIDs)
	}
	for i, mid := range req.MessageIDs {
		if strings.TrimSpace(mid) == "" {
			return nil, NewInvalidParamsError("message_ids[%d] must not be empty", i)
		}
	}

	if req.HasReplaceTags && (len(req.AddTags) > 0 || len(req.RemoveTags) > 0) {
		return nil, NewInvalidParamsError("replace_tags cannot be combined with add_tags or remove_tags")
	}
	if !req.HasReplaceTags && len(req.AddTags) == 0 && len(req.RemoveTags) == 0 {
		return nil, NewInvalidParamsError("must specify at least one of add_tags, remove_tags, or replace_tags")
	}

	scope := strings.TrimSpace(req.Scope)
	if scope == "" {
		scope = "message"
	}
	if scope != "message" && scope != "thread" {
		return nil, NewInvalidParamsError("invalid scope %q: expected 'message' or 'thread'", scope)
	}

	var cfg *config.Config
	if s != nil {
		cfg = s.cfg
	}

	addSet, addTags, err := validateAndCanonicalizeTags(cfg, req.AddTags)
	if err != nil {
		return nil, err
	}
	_, removeTags, err := validateAndCanonicalizeTags(cfg, req.RemoveTags)
	if err != nil {
		return nil, err
	}
	for _, canon := range removeTags {
		if _, conflict := addSet[strings.ToLower(canon)]; conflict {
			return nil, NewInvalidParamsError("tag %q cannot appear in both add_tags and remove_tags", canon)
		}
	}
	removeSet := make(map[string]string, len(removeTags))
	for _, rt := range removeTags {
		removeSet[strings.ToLower(rt)] = rt
	}

	var replaceTags []string
	if req.HasReplaceTags {
		_, rep, err := validateAndCanonicalizeTags(cfg, req.ReplaceTags)
		if err != nil {
			return nil, err
		}
		if len(rep) > MaxTagsPerEmail {
			return nil, NewInvalidParamsError("tag count %d exceeds maximum of %d tags per email", len(rep), MaxTagsPerEmail)
		}
		replaceTags = SortTagList(rep)
	}

	var folderPtr *string
	if req.Folder != nil {
		trimmed := strings.TrimSpace(*req.Folder)
		if trimmed != "" {
			if constants.IsRepliesToMeFolder(trimmed) {
				return nil, NewInvalidParamsError("folder %q is a virtual folder; omit 'folder' to update all real folder copies or specify a concrete folder name", trimmed)
			}
			folderPtr = &trimmed
		}
	}

	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}

	notFound := make([]string, 0)
	seedMessages := make([]*database.Message, 0, len(req.MessageIDs))
	for _, rawID := range req.MessageIDs {
		msg, resErr := s.ResolveMessageNoHydrate(rawID)
		if resErr != nil || msg == nil {
			notFound = append(notFound, rawID)
			continue
		}
		seedMessages = append(seedMessages, msg)
	}

	expanded := make([]*database.Message, 0, len(seedMessages))
	if scope == "thread" {
		seenThreads := make(map[string]struct{})
		for _, seed := range seedMessages {
			expanded = append(expanded, seed)
			cleanMid := mailid.CleanMsgID(seed.MessageID)
			if cleanMid == "" {
				continue
			}
			if _, done := seenThreads[cleanMid]; done {
				continue
			}
			seenThreads[cleanMid] = struct{}{}
			if threadMsgs, tErr := s.db.GetThreadHierarchy(cleanMid); tErr == nil {
				expanded = append(expanded, threadMsgs...)
			}
		}
	} else {
		expanded = append(expanded, seedMessages...)
	}

	targetByID := make(map[int64]*database.Message)
	seenMsgIDs := make(map[string]struct{})
	addCandidate := func(m *database.Message) {
		if m == nil {
			return
		}
		if folderPtr != nil {
			if m.FolderName != *folderPtr {
				return
			}
		} else if m.IsAIReview || m.FolderName == constants.FolderDrafts || m.FolderName == constants.FolderAIReviews {
			return
		}
		targetByID[m.ID] = m
	}

	for _, m := range expanded {
		addCandidate(m)
		cleanMid := mailid.CleanMsgID(m.MessageID)
		if cleanMid == "" {
			continue
		}
		if _, done := seenMsgIDs[cleanMid]; done {
			continue
		}
		seenMsgIDs[cleanMid] = struct{}{}
		if copies, cErr := s.db.GetMessagesByMsgID(cleanMid); cErr == nil {
			for _, copyMsg := range copies {
				addCandidate(copyMsg)
			}
		}
	}

	targets := make([]*database.Message, 0, len(targetByID))
	for _, m := range targetByID {
		targets = append(targets, m)
	}
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].ID < targets[j].ID
	})

	type plannedUpdate struct {
		msg              *database.Message
		beforeTags       []string
		afterTags        []string
		addedTags        []string
		removedTags      []string
		changed          bool
		newFlags         string
		enqueueIMAPSync  bool
		enqueueGmailSync bool
	}

	seenGmailIDs := make(map[string]bool)
	planned := make([]plannedUpdate, 0, len(targets))
	for _, m := range targets {
		beforeTags := database.ExtractUserTagsFromFlags(m.Flags)
		beforeMap := make(map[string]string, len(beforeTags))
		for _, bt := range beforeTags {
			beforeMap[strings.ToLower(bt)] = bt
		}

		var afterTags []string
		if req.HasReplaceTags {
			afterTags = make([]string, len(replaceTags))
			copy(afterTags, replaceTags)
		} else {
			afterMap := make(map[string]string, len(beforeTags)+len(addTags))
			for _, bt := range beforeTags {
				lower := strings.ToLower(bt)
				if _, shouldRemove := removeSet[lower]; shouldRemove {
					continue
				}
				afterMap[lower] = bt
			}
			for _, at := range addTags {
				lower := strings.ToLower(at)
				if _, exists := afterMap[lower]; !exists {
					afterMap[lower] = at
				}
			}
			afterTags = make([]string, 0, len(afterMap))
			for _, v := range afterMap {
				afterTags = append(afterTags, v)
			}
			afterTags = SortTagList(afterTags)
		}

		if len(afterTags) > MaxTagsPerEmail {
			return nil, NewInvalidParamsError("message %d would have %d tags, exceeding maximum of %d", m.ID, len(afterTags), MaxTagsPerEmail)
		}

		afterMap := make(map[string]string, len(afterTags))
		for _, at := range afterTags {
			afterMap[strings.ToLower(at)] = at
		}

		added := make([]string, 0)
		for _, at := range afterTags {
			if _, existed := beforeMap[strings.ToLower(at)]; !existed {
				added = append(added, at)
			}
		}
		removed := make([]string, 0)
		for _, bt := range beforeTags {
			if _, stillPresent := afterMap[strings.ToLower(bt)]; !stillPresent {
				removed = append(removed, bt)
			}
		}

		changed := len(added) > 0 || len(removed) > 0
		sysFlags := database.ExtractSystemFlagsFromFlags(m.Flags)
		newFlagTokens := make([]string, 0, len(sysFlags)+len(afterTags))
		newFlagTokens = append(newFlagTokens, sysFlags...)
		newFlagTokens = append(newFlagTokens, afterTags...)
		newFlags := strings.Join(newFlagTokens, " ")

		hasValidIMAPUID := m.IMAPUID != nil && *m.IMAPUID > 0
		hasValidGmailID := m.GmailMsgID != ""
		remoteEligible := !req.DryRun && changed && !database.IsLocalOnlyFolder(m.FolderName)

		enqueueGmail := false
		enqueueIMAP := false
		if remoteEligible && hasValidGmailID {
			if !seenGmailIDs[m.GmailMsgID] {
				seenGmailIDs[m.GmailMsgID] = true
				enqueueGmail = true
			}
		} else if remoteEligible && hasValidIMAPUID {
			enqueueIMAP = true
		}

		planned = append(planned, plannedUpdate{
			msg:              m,
			beforeTags:       beforeTags,
			afterTags:        afterTags,
			addedTags:        added,
			removedTags:      removed,
			changed:          changed,
			newFlags:         newFlags,
			enqueueIMAPSync:  enqueueIMAP,
			enqueueGmailSync: enqueueGmail,
		})
	}

	syncer, rfs := s.getRemoteSyncers()
	dbQueue, isQueuedSyncer := syncer.(*QueuedIMAPSyncer)
	useDBQueue := isQueuedSyncer && dbQueue != nil

	updatedCount := 0
	unchangedCount := 0
	ops := make([]database.TagUpdateOp, 0, len(planned))
	directSyncOps := make([]database.TagUpdateOp, 0)
	sseUpdates := make([]map[string]any, 0, len(planned))
	results := make([]BatchUpdateTagItem, 0, len(planned))

	for _, p := range planned {
		queuedFlag := useDBQueue && (p.enqueueIMAPSync || p.enqueueGmailSync)
		if p.changed {
			updatedCount++
			if !req.DryRun {
				var uid uint32
				if p.msg.IMAPUID != nil {
					uid = *p.msg.IMAPUID
				}
				op := database.TagUpdateOp{
					EmailID:          p.msg.ID,
					FolderID:         p.msg.FolderID,
					FolderName:       p.msg.FolderName,
					IMAPUID:          uid,
					GmailMsgID:       p.msg.GmailMsgID,
					NewFlags:         p.newFlags,
					AfterTags:        p.afterTags,
					AddTags:          p.addedTags,
					RemoveTags:       p.removedTags,
					EnqueueIMAPSync:  useDBQueue && p.enqueueIMAPSync,
					EnqueueGmailSync: useDBQueue && p.enqueueGmailSync,
				}
				ops = append(ops, op)
				if !useDBQueue && (p.enqueueIMAPSync || p.enqueueGmailSync) {
					directSyncOps = append(directSyncOps, op)
				}
				sseUpdates = append(sseUpdates, map[string]any{
					"id":         p.msg.ID,
					"folder":     p.msg.FolderName,
					"message_id": p.msg.MessageID,
					"tags":       p.afterTags,
				})
			}
		} else {
			unchangedCount++
		}

		results = append(results, BatchUpdateTagItem{
			ID:             p.msg.ID,
			MessageID:      p.msg.MessageID,
			FolderName:     p.msg.FolderName,
			BeforeTags:     p.beforeTags,
			AfterTags:      p.afterTags,
			Changed:        p.changed,
			IMAPSyncQueued: queuedFlag,
		})
	}

	imapSyncQueuedCount := 0
	if !req.DryRun && len(ops) > 0 {
		queued, dbErr := s.db.BatchUpdateEmailTags(ops)
		if dbErr != nil {
			return nil, fmt.Errorf("failed to persist tag updates: %w", dbErr)
		}
		imapSyncQueuedCount = queued

		for _, syncOp := range directSyncOps {
			var uidPtr *uint32
			if syncOp.IMAPUID > 0 {
				uid := syncOp.IMAPUID
				uidPtr = &uid
			}
			target := &database.Message{
				ID:         syncOp.EmailID,
				FolderID:   syncOp.FolderID,
				FolderName: syncOp.FolderName,
				IMAPUID:    uidPtr,
				GmailMsgID: syncOp.GmailMsgID,
			}
			dispatchCustomTagSync(syncer, rfs, target, syncOp.AddTags, syncOp.RemoveTags)
		}

		if len(sseUpdates) > 0 {
			s.publisher().Publish("email_tags_updated", map[string]any{
				"updates": sseUpdates,
			})
		}
	}

	var folderFilterVal any
	if folderPtr != nil {
		folderFilterVal = *folderPtr
	}

	return &BatchUpdateTagsResult{
		DryRun:              req.DryRun,
		Scope:               scope,
		FolderFilter:        folderFilterVal,
		UpdatedCount:        updatedCount,
		UnchangedCount:      unchangedCount,
		IMAPSyncQueuedCount: imapSyncQueuedCount,
		Results:             results,
		NotFound:            notFound,
		CanonicalAddTags:    addTags,
		CanonicalRemoveTags: removeTags,
	}, nil
}
