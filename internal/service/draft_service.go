package service

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/lkml/patch"
	"undined-go/internal/lkml/quote"
	"undined-go/internal/mailid"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/parser"
)

var (
	// ErrStorageNotConfigured is returned when Maildir or SQLite storage is unavailable.
	ErrStorageNotConfigured = errors.New("storage not configured")
	// ErrSMTPNotConfigured is returned when SMTP sending is invoked without a configured client.
	ErrSMTPNotConfigured = errors.New("SMTP client not configured")
)

// ComposerBadRequestError indicates invalid caller input (bad attachment payload, missing
// required fields, or unresolvable target message) for HTTP 400 or MCP tool rejection.
type ComposerBadRequestError struct {
	Reason  string
	Message string
}

// Error implements the error interface using lowercase Go error formatting.
func (e *ComposerBadRequestError) Error() string {
	if e == nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(e.Reason)+": "+e.Message, ".")
}

// ComposerAttachmentInput describes a file attachment provided as base64 data or a reference
// to an existing stored email attachment.
type ComposerAttachmentInput struct {
	FileName              string `json:"filename"`
	ContentType           string `json:"content_type"`
	ContentBase64         string `json:"content_base64"`
	SourceMessageID       int64  `json:"source_message_id,omitempty"`
	SourceAttachmentIndex *int   `json:"source_attachment_index,omitempty"`
}

// PreviewQuoteRequest specifies input for generating an RFC-quoted reply preview.
type PreviewQuoteRequest struct {
	MessageID      string
	GeneralComment string
	Notes          []quote.InlineNote
}

// SaveDraftRequest specifies parameters for saving or overwriting a composer draft.
type SaveDraftRequest struct {
	To          string
	Subject     string
	Body        string
	Cc          string
	InReplyTo   string
	References  string
	CustomFrom  string
	DraftID     int64
	Attachments []ComposerAttachmentInput
}

// SaveDraftResult describes a saved composer draft in Drafts.
type SaveDraftResult struct {
	MessageID   string
	DBID        int64
	FilePath    string
	Attachments []*mailid.Attachment
}

// WriteReplyDraftRequest specifies parameters for creating a reply or review draft email.
type WriteReplyDraftRequest struct {
	TargetMessageID string
	Body            string
	To              string
	Cc              string
	Subject         string
	References      string
	CustomFrom      string
	InlineNotes     []quote.InlineNote
	Attachments     []smtp.Attachment
	AppendSignature bool
}

// WriteReplyDraftResult describes the created reply/review draft.
type WriteReplyDraftResult struct {
	DraftID     int64
	MessageID   string
	Subject     string
	To          string
	Cc          string
	FilePath    string
	Attachments []*mailid.Attachment
}

// CreateMailDraftRequest specifies parameters for composing a new RFC 5322 draft email.
type CreateMailDraftRequest struct {
	To           []string
	Cc           []string
	Subject      string
	Body         string
	InReplyTo    string
	References   []string
	Tags         []string
	ExtraHeaders []smtp.HeaderField
}

// CreateMailDraftResult describes a standalone draft created in Maildir Drafts.
type CreateMailDraftResult struct {
	DraftID     int64
	MessageID   string
	MaildirPath string
}

// SendMessageRequest specifies parameters for sending an email via SMTP and reconciling state.
type SendMessageRequest struct {
	To          string
	Cc          string
	Subject     string
	Body        string
	InReplyTo   string
	References  string
	OrigMsgID   string
	DraftID     int64
	Attachments []ComposerAttachmentInput
}

// SendMessageResult summarizes an SMTP transmission result.
type SendMessageResult struct {
	Success bool
	Message string
}

// DraftService coordinates composer quote merging, attachment resolution, Maildir/SQLite
// draft persistence, and outbound transmission with post-send replied/draft cleanup.
type DraftService struct {
	cfg       *config.Config
	db        *database.Database
	maildir   *maildir.MaildirStore
	mailStore *MailStore
	messages  *MessageService
	comments  *CommentService
	mu        sync.RWMutex
	smtp      MailSender
	events    EventPublisher
}

// NewDraftService constructs a DraftService wiring storage, composer collaborators, mail sender, and SSE.
func NewDraftService(
	cfg *config.Config,
	db *database.Database,
	store *maildir.MaildirStore,
	ms *MailStore,
	sender MailSender,
	messages *MessageService,
	comments *CommentService,
	publisher EventPublisher,
) *DraftService {
	pub := SafeEventPublisher(publisher)
	if ms == nil && db != nil && store != nil {
		ms = NewMailStore(db, store)
	}
	if messages == nil {
		messages = NewMessageService(cfg, db, store, nil, nil, pub)
	}
	if comments == nil {
		comments = NewCommentService(db, pub)
	}
	return &DraftService{
		cfg:       cfg,
		db:        db,
		maildir:   store,
		mailStore: ms,
		messages:  messages,
		comments:  comments,
		smtp:      NormalizeMailSender(sender),
		events:    pub,
	}
}

// SetEvents updates the SSE EventPublisher used when drafts are saved or mail is sent.
func (s *DraftService) SetEvents(publisher EventPublisher) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = SafeEventPublisher(publisher)
}

// SetSMTP overrides the mail sender used by SendMessage.
func (s *DraftService) SetSMTP(client MailSender) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.smtp = NormalizeMailSender(client)
}

func (s *DraftService) publisher() EventPublisher {
	if s == nil {
		return NoOpEventPublisher{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return SafeEventPublisher(s.events)
}

func (s *DraftService) smtpClient() MailSender {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return NormalizeMailSender(s.smtp)
}

func (s *DraftService) signature() string {
	if s == nil || s.cfg == nil {
		return ""
	}
	return s.cfg.SMTP.EffectiveSignature()
}

func (s *DraftService) hasDB() bool {
	return s != nil && s.db != nil && s.db.DB != nil
}

func (s *DraftService) hasStorage() bool {
	return s.hasDB() && s.maildir != nil
}

func (s *DraftService) store() *MailStore {
	if s == nil {
		return NewMailStore(nil, nil)
	}
	if s.mailStore != nil {
		return s.mailStore
	}
	return NewMailStore(s.db, s.maildir)
}

func (s *DraftService) messageSvc() *MessageService {
	if s == nil {
		return NewMessageService(nil, nil, nil, nil, nil, NoOpEventPublisher{})
	}
	if s.messages != nil {
		return s.messages
	}
	return NewMessageService(s.cfg, s.db, s.maildir, nil, nil, s.publisher())
}

func (s *DraftService) commentSvc() *CommentService {
	if s == nil {
		return NewCommentService(nil, NoOpEventPublisher{})
	}
	if s.comments != nil {
		return s.comments
	}
	return NewCommentService(s.db, s.publisher())
}

// FormatReferencesHeader normalizes a list of References strings (and optional In-Reply-To)
// into a space-delimited, deduplicated, angle-bracketed Message-ID header value.
func FormatReferencesHeader(refs []string, fallbackInReplyTo string) string {
	seen := make(map[string]struct{})
	formatted := make([]string, 0, len(refs)+1)
	for _, r := range refs {
		for _, id := range mailid.ExtractMsgIDs(r) {
			if _, exists := seen[id]; !exists {
				seen[id] = struct{}{}
				formatted = append(formatted, "<"+id+">")
			}
		}
	}
	if fallbackInReplyTo != "" {
		if cleaned := mailid.CleanMsgID(fallbackInReplyTo); cleaned != "" {
			if _, exists := seen[cleaned]; !exists {
				seen[cleaned] = struct{}{}
				formatted = append(formatted, "<"+cleaned+">")
			}
		}
	}
	return strings.Join(formatted, " ")
}

func buildAttachmentMeta(atts []smtp.Attachment) []*mailid.Attachment {
	meta := make([]*mailid.Attachment, 0, len(atts))
	for i, att := range atts {
		meta = append(meta, &mailid.Attachment{
			Index:       i,
			FileName:    att.FileName,
			ContentType: att.ContentType,
			Size:        int64(len(att.Data)),
		})
	}
	return meta
}

func resolveConfiguredTagTokens(cfg *config.Config, tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	tokens := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, raw := range tags {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		resolved := trimmed
		if cfg != nil && len(cfg.Tags) > 0 {
			// Match canonical keys first, then fall back to display labels so key collisions
			// cannot depend on Go map iteration order.
			matchedKey := ""
			for key := range cfg.Tags {
				if strings.EqualFold(key, trimmed) {
					matchedKey = key
					break
				}
			}
			if matchedKey == "" {
				for key, def := range cfg.Tags {
					if strings.EqualFold(def.Tag, trimmed) {
						matchedKey = key
						break
					}
				}
			}
			if matchedKey != "" {
				resolved = matchedKey
			}
		}
		resolved = strings.Map(func(r rune) rune {
			if r <= 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, resolved)
		if resolved == "" {
			continue
		}
		lower := strings.ToLower(resolved)
		if _, ok := seen[lower]; !ok {
			seen[lower] = struct{}{}
			tokens = append(tokens, resolved)
		}
	}
	return tokens
}

func (s *DraftService) saveRawDraftToFolder(raw []byte, replaceDraftID int64) (dbID int64, dbMsgID, savedPath string, err error) {
	if !s.hasStorage() {
		return 0, "", "", ErrStorageNotConfigured
	}
	if err := s.maildir.EnsureFolder(constants.FolderDrafts); err != nil {
		return 0, "", "", fmt.Errorf("ensure Drafts folder: %w", err)
	}
	draftFolder, err := s.db.GetOrCreateFolder(constants.FolderDrafts, false)
	if err != nil {
		return 0, "", "", fmt.Errorf("get Drafts folder: %w", err)
	}

	savedPath, err = s.maildir.AddMessage(constants.FolderDrafts, raw, constants.FlagDraft)
	if err != nil {
		return 0, "", "", fmt.Errorf("write draft to Maildir: %w", err)
	}

	dbID, err = s.store().IndexEmailFile(draftFolder.ID, savedPath)
	if err != nil {
		// Best-effort cleanup of Maildir file when SQLite indexing fails.
		_ = s.maildir.DeleteMessage(savedPath)
		return 0, "", "", fmt.Errorf("failed to index draft message: %w", err)
	}

	if replaceDraftID > 0 && replaceDraftID != dbID {
		if prevDraft, getErr := s.db.GetMessageByID(replaceDraftID); getErr == nil && prevDraft != nil && prevDraft.FolderID == draftFolder.ID {
			if delErr := s.db.DeleteMessage(prevDraft.ID); delErr == nil && prevDraft.FilePath != "" {
				// Best-effort cleanup of replaced Maildir draft file after DB deletion.
				_ = s.maildir.DeleteMessage(prevDraft.FilePath)
			}
		}
	}

	if savedMsg, getErr := s.db.GetMessageByID(dbID); getErr == nil && savedMsg != nil {
		dbMsgID = savedMsg.MessageID
	}
	return dbID, dbMsgID, savedPath, nil
}

// PreviewQuote renders an RFC-quoted reply preview for req, loading saved inline
// review comments from SQLite when req.Notes is empty.
func (s *DraftService) PreviewQuote(req PreviewQuoteRequest) (string, error) {
	if !s.hasDB() {
		return "", ErrDatabaseNotInitialized
	}
	msg, err := s.messageSvc().ResolveMessageURLOrID(req.MessageID)
	if err != nil || msg == nil {
		if err != nil {
			return "", err
		}
		return "", ErrMessageNotFound
	}
	msg = s.messageSvc().EnsureHydrated(msg)

	notes := req.Notes
	if len(notes) == 0 {
		// Fall back to empty notes if DB comment lookup fails so quote preview still renders.
		dbComments, _ := s.commentSvc().ListComments(msg.MessageID, "")
		for _, c := range dbComments {
			notes = append(notes, quote.InlineNote{
				File:   c.FilePath,
				LineNo: c.LineNo,
				Side:   c.Side,
				Text:   c.Text,
			})
		}
	}

	parsed := patch.Parse(msg.BodyPlain)
	return quote.MergePatchReviewQuote(
		msg.Date, msg.FromName, msg.FromAddr, msg.BodyPlain,
		parsed, notes, req.GeneralComment, s.signature(),
	), nil
}

// ResolveComposerAttachments decodes uploaded base64 attachments or extracts existing
// MIME attachments referenced by source message ID and index.
func (s *DraftService) ResolveComposerAttachments(inputs []ComposerAttachmentInput) ([]smtp.Attachment, error) {
	if len(inputs) == 0 {
		return nil, nil
	}

	resolved := make([]smtp.Attachment, 0, len(inputs))
	cachedSourceAtts := make(map[int64][]*parser.Attachment)
	var totalBytes int64

	for idx, item := range inputs {
		var data []byte
		fileName := strings.TrimSpace(item.FileName)
		contentType := strings.TrimSpace(item.ContentType)

		if item.ContentBase64 != "" {
			b64 := strings.TrimSpace(item.ContentBase64)
			if strings.HasPrefix(b64, "data:") {
				if comma := strings.Index(b64, ","); comma != -1 {
					b64 = b64[comma+1:]
				}
			}
			decoded, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return nil, &ComposerBadRequestError{
					Reason:  "Invalid attachment",
					Message: fmt.Sprintf("invalid base64 data for attachment %d (%s): %v", idx+1, fileName, err),
				}
			}
			data = decoded
		} else if item.SourceMessageID > 0 && item.SourceAttachmentIndex != nil && *item.SourceAttachmentIndex >= 0 {
			atts, ok := cachedSourceAtts[item.SourceMessageID]
			if !ok {
				if !s.hasDB() {
					return nil, &ComposerBadRequestError{
						Reason:  "Storage unavailable",
						Message: fmt.Sprintf("database not configured for source attachment %d", idx+1),
					}
				}
				srcMsg, err := s.db.GetMessageByID(item.SourceMessageID)
				if err != nil || srcMsg == nil || srcMsg.FilePath == "" {
					return nil, &ComposerBadRequestError{
						Reason:  "Source attachment not found",
						Message: fmt.Sprintf("source message %d not found for attachment %d", item.SourceMessageID, idx+1),
					}
				}
				rawBytes, err := os.ReadFile(srcMsg.FilePath)
				if err != nil {
					return nil, &ComposerBadRequestError{
						Reason:  "Source attachment unreadable",
						Message: fmt.Sprintf("failed to read source message %d: %v", item.SourceMessageID, err),
					}
				}
				extracted, err := parser.ExtractAttachments(rawBytes)
				if err != nil {
					return nil, &ComposerBadRequestError{
						Reason:  "Source attachment parse failed",
						Message: fmt.Sprintf("failed to extract attachments from message %d: %v", item.SourceMessageID, err),
					}
				}
				atts = extracted
				cachedSourceAtts[item.SourceMessageID] = atts
			}
			attIdx := *item.SourceAttachmentIndex
			if attIdx >= len(atts) {
				return nil, &ComposerBadRequestError{
					Reason:  "Source attachment out of range",
					Message: fmt.Sprintf("source attachment index %d out of range for message %d", attIdx, item.SourceMessageID),
				}
			}
			srcAtt := atts[attIdx]
			data = srcAtt.Payload
			if fileName == "" {
				fileName = srcAtt.FileName
			}
			if contentType == "" {
				contentType = srcAtt.ContentType
			}
		} else {
			return nil, &ComposerBadRequestError{
				Reason:  "Missing attachment data",
				Message: fmt.Sprintf("attachment %d (%s) is missing content_base64 or source reference", idx+1, fileName),
			}
		}

		totalBytes += int64(len(data))
		if totalBytes > smtp.MaxAttachmentTotalBytes {
			return nil, &ComposerBadRequestError{
				Reason:  "Attachment size exceeded",
				Message: fmt.Sprintf("total attachment size exceeds maximum limit of %d bytes", smtp.MaxAttachmentTotalBytes),
			}
		}

		if contentType == "" {
			contentType = smtp.DetectAttachmentContentType(fileName, data)
		}
		fileName = parser.SanitizeAttachmentFileName(fileName, idx, contentType)

		resolved = append(resolved, smtp.Attachment{
			FileName:    fileName,
			ContentType: contentType,
			Data:        data,
		})
	}

	return resolved, nil
}

// SaveDraft builds an RFC 5322 MIME draft, persists it to Maildir/SQLite Drafts
// (replacing req.DraftID when specified), and publishes draft.created or draft.updated.
func (s *DraftService) SaveDraft(req SaveDraftRequest) (*SaveDraftResult, error) {
	if !s.hasStorage() {
		return nil, ErrStorageNotConfigured
	}
	attachments, err := s.ResolveComposerAttachments(req.Attachments)
	if err != nil {
		return nil, err
	}

	raw := smtp.BuildMessageWithAttachments(
		s.cfg,
		req.To,
		req.Subject,
		req.Body,
		req.Cc,
		req.InReplyTo,
		req.References,
		req.CustomFrom,
		attachments,
	)

	dbID, msgID, savedPath, err := s.saveRawDraftToFolder([]byte(raw), req.DraftID)
	if err != nil {
		return nil, err
	}

	eventType := "draft.created"
	if req.DraftID > 0 {
		eventType = "draft.updated"
	}
	s.publisher().Publish(eventType, map[string]any{
		"draft_id":  dbID,
		"subject":   req.Subject,
		"recipient": req.To,
	})

	return &SaveDraftResult{
		MessageID:   msgID,
		DBID:        dbID,
		FilePath:    savedPath,
		Attachments: buildAttachmentMeta(attachments),
	}, nil
}

// WriteReplyDraft composes an RFC 5322 reply/review draft (auto-filling recipients,
// Subject, In-Reply-To/References, inline quote merge, signature, and attachments)
// and stores it in Maildir/SQLite Drafts without dialing SMTP.
func (s *DraftService) WriteReplyDraft(req WriteReplyDraftRequest) (*WriteReplyDraftResult, error) {
	if !s.hasStorage() {
		return nil, ErrStorageNotConfigured
	}

	targetMsgID := strings.TrimSpace(req.TargetMessageID)
	toAddr := req.To
	ccAddr := req.Cc
	subject := req.Subject
	references := req.References
	bodyText := req.Body

	var orig *database.Message
	if targetMsgID != "" {
		var lookupErr error
		orig, lookupErr = s.messageSvc().ResolveAndHydrateFromDisk(targetMsgID)
		if lookupErr != nil && !errors.Is(lookupErr, ErrMessageNotFound) {
			return nil, lookupErr
		}
	}
	if targetMsgID != "" && orig == nil && (toAddr == "" || subject == "") {
		return nil, &ComposerBadRequestError{
			Reason:  "Message not found",
			Message: fmt.Sprintf("Message not found: %s", targetMsgID),
		}
	}

	fromEmail := constants.DefaultFromEmail
	if s.cfg != nil && s.cfg.SMTP.FromEmail != "" {
		fromEmail = s.cfg.SMTP.FromEmail
	}

	inReplyToHdr := ""
	if orig != nil {
		if toAddr == "" {
			autoTo, autoCc := parser.BuildReplyRecipients(orig.FromAddr, orig.ToAddr, orig.CcAddr, fromEmail)
			toAddr = autoTo
			if ccAddr == "" {
				ccAddr = autoCc
			}
		}
		if subject == "" {
			cleanSubj := strings.TrimSpace(orig.Subject)
			if !strings.HasPrefix(strings.ToLower(cleanSubj), "re:") {
				subject = "Re: " + cleanSubj
			} else {
				subject = cleanSubj
			}
		}
		parentID := mailid.CleanMsgID(orig.MessageID)
		if parentID != "" {
			inReplyToHdr = fmt.Sprintf("<%s>", parentID)
		}
		if references == "" {
			parentRefs := strings.TrimSpace(orig.ReferencesHeader)
			if parentRefs != "" {
				if parentID != "" && !strings.Contains(parentRefs, parentID) {
					references = fmt.Sprintf("%s <%s>", parentRefs, parentID)
				} else {
					references = parentRefs
				}
			} else if parentID != "" {
				references = fmt.Sprintf("<%s>", parentID)
			}
		}
	} else if targetMsgID != "" {
		cleaned := mailid.CleanMsgID(targetMsgID)
		if cleaned != "" {
			inReplyToHdr = fmt.Sprintf("<%s>", cleaned)
			if references == "" {
				references = fmt.Sprintf("<%s>", cleaned)
			}
		}
	}

	if len(req.InlineNotes) > 0 && orig != nil {
		parsed := patch.Parse(orig.BodyPlain)
		bodyText = quote.MergePatchReviewQuote(
			orig.Date, orig.FromName, orig.FromAddr, orig.BodyPlain,
			parsed, req.InlineNotes, bodyText, s.signature(),
		)
	}

	if req.AppendSignature {
		sig := s.signature()
		if sig != "" && !strings.Contains(bodyText, strings.TrimSpace(sig)) {
			bodyText = strings.TrimRight(bodyText, "\n") + "\n\n" + sig + "\n"
		}
	}

	if strings.TrimSpace(bodyText) == "" && len(req.Attachments) == 0 {
		return nil, &ComposerBadRequestError{
			Reason:  "Empty body",
			Message: "Draft body text is required",
		}
	}

	if strings.TrimSpace(subject) == "" {
		subject = "(no subject)"
	}

	rawMsg := smtp.BuildMessageWithAttachments(
		s.cfg,
		toAddr,
		subject,
		bodyText,
		ccAddr,
		inReplyToHdr,
		references,
		req.CustomFrom,
		req.Attachments,
	)

	dbID, msgID, savedPath, err := s.saveRawDraftToFolder([]byte(rawMsg), 0)
	if err != nil {
		return nil, err
	}

	s.publisher().Publish("draft.created", map[string]any{
		"draft_id":  dbID,
		"subject":   subject,
		"recipient": toAddr,
	})

	return &WriteReplyDraftResult{
		DraftID:     dbID,
		MessageID:   msgID,
		Subject:     subject,
		To:          toAddr,
		Cc:          ccAddr,
		FilePath:    savedPath,
		Attachments: buildAttachmentMeta(req.Attachments),
	}, nil
}

// CreateMailDraft constructs a standalone plain-text RFC 5322 draft in Maildir Drafts
// and applies optional custom tag flags without dialing SMTP.
func (s *DraftService) CreateMailDraft(req CreateMailDraftRequest) (*CreateMailDraftResult, error) {
	if !s.hasStorage() {
		return nil, ErrStorageNotConfigured
	}
	if len(req.To) == 0 {
		return nil, &ComposerBadRequestError{
			Reason:  "Invalid parameters",
			Message: "to is required and must contain at least one recipient",
		}
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		return nil, &ComposerBadRequestError{
			Reason:  "Invalid parameters",
			Message: "subject is required",
		}
	}
	if strings.TrimSpace(req.Body) == "" {
		return nil, &ComposerBadRequestError{
			Reason:  "Invalid parameters",
			Message: "body is required",
		}
	}

	inReplyTo := strings.TrimSpace(req.InReplyTo)
	referencesHdr := FormatReferencesHeader(req.References, inReplyTo)

	rawMsg, msgID := smtp.BuildPlainTextMessage(s.cfg, smtp.PlainTextMessageOptions{
		To:           strings.Join(req.To, ", "),
		Cc:           strings.Join(req.Cc, ", "),
		Subject:      subject,
		Body:         req.Body,
		InReplyTo:    inReplyTo,
		References:   referencesHdr,
		ExtraHeaders: req.ExtraHeaders,
	})

	dbID, _, savedPath, err := s.saveRawDraftToFolder([]byte(rawMsg), 0)
	if err != nil {
		return nil, err
	}

	if tagTokens := resolveConfiguredTagTokens(s.cfg, req.Tags); len(tagTokens) > 0 {
		existingFlags := ""
		if msg, getErr := s.db.GetMessageByID(dbID); getErr == nil && msg != nil {
			existingFlags = msg.Flags
		}
		allTokens := strings.Fields(existingFlags)
		seen := make(map[string]struct{}, len(allTokens))
		for _, tok := range allTokens {
			seen[strings.ToLower(tok)] = struct{}{}
		}
		for _, tok := range tagTokens {
			if _, ok := seen[strings.ToLower(tok)]; !ok {
				seen[strings.ToLower(tok)] = struct{}{}
				allTokens = append(allTokens, tok)
			}
		}
		if err := s.db.SetMessageFlags(dbID, strings.Join(allTokens, " ")); err != nil {
			return nil, fmt.Errorf("apply draft tags: %w", err)
		}
	}

	s.publisher().Publish("draft.created", map[string]any{
		"draft_id":  dbID,
		"subject":   subject,
		"recipient": strings.Join(req.To, ", "),
	})

	return &CreateMailDraftResult{
		DraftID:     dbID,
		MessageID:   msgID,
		MaildirPath: savedPath,
	}, nil
}

// SendMessage transmits an email via SMTP, records known recipients, propagates replied
// status and discards draft review comments on the parent email, deletes any source draft,
// and emits mail.sync_completed for Sent.
func (s *DraftService) SendMessage(req SendMessageRequest) (*SendMessageResult, error) {
	smtpClient := s.smtpClient()
	if smtpClient == nil {
		return nil, ErrSMTPNotConfigured
	}

	attachments, err := s.ResolveComposerAttachments(req.Attachments)
	if err != nil {
		return nil, err
	}

	ok, msg, err := smtpClient.SendMessageWithAttachments(
		req.To,
		req.Subject,
		req.Body,
		req.Cc,
		req.InReplyTo,
		req.References,
		attachments,
	)
	if err != nil {
		return nil, err
	}

	if s.hasDB() {
		if req.To != "" || req.Cc != "" {
			// Best-effort address-book autocompletion recording.
			_ = s.db.RecordKnownAddressesFromHeaders(req.To, req.Cc)
		}

		msgSvc := s.messageSvc()
		cmtSvc := s.commentSvc()
		seenMsgIDs := make(map[int64]bool)
		for _, ref := range []string{req.OrigMsgID, req.InReplyTo} {
			if strings.TrimSpace(ref) == "" {
				continue
			}
			// Best-effort lookup; In-Reply-To may reference an unindexed external Message-ID.
			if orig, _ := msgSvc.ResolveMessageURLOrID(ref); orig != nil {
				if (req.DraftID > 0 && orig.ID == req.DraftID) || orig.FolderName == constants.FolderDrafts || orig.FolderName == constants.FolderSent {
					continue
				}
				if seenMsgIDs[orig.ID] {
					continue
				}
				seenMsgIDs[orig.ID] = true
				_ = msgSvc.MarkMessageAndCopiesReplied(orig, true)
				// Best-effort draft comment cleanup after successful reply transmission.
				_, _ = cmtSvc.DiscardDraftComments(orig.MessageID)
			}
		}

		if req.DraftID > 0 {
			if draftFolder, err := s.db.GetFolderByName(constants.FolderDrafts); err == nil && draftFolder != nil {
				if draftMsg, err := s.db.GetMessageByID(req.DraftID); err == nil && draftMsg != nil && draftMsg.FolderID == draftFolder.ID {
					if delErr := s.db.DeleteMessage(draftMsg.ID); delErr == nil && s.maildir != nil && draftMsg.FilePath != "" {
						// Best-effort cleanup of sent draft file from Maildir.
						_ = s.maildir.DeleteMessage(draftMsg.FilePath)
					}
				}
			}
		}
	}

	s.publisher().Publish("mail.sync_completed", map[string]any{
		"folder":    constants.FolderSent,
		"new_count": 1,
		"timestamp": time.Now().Unix(),
	})

	return &SendMessageResult{
		Success: ok,
		Message: msg,
	}, nil
}
