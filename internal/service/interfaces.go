// Package service implements shared application services for UndineD across
// both the HTTP daemon and standalone MCP STDIO server modes.
package service

import (
	"context"
	"reflect"

	"undined-go/internal/events"
	"undined-go/internal/imap"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
)

func isNilInterfaceValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Slice, reflect.Map, reflect.Chan, reflect.Func:
		return rv.IsNil()
	default:
		return false
	}
}

// MailSender abstracts outbound email transmission across SMTP and Gmail API transports.
type MailSender interface {
	SendRawMessage(rawEmail string, recipients []string) (bool, string, error)
	SendRawMessageNoSave(rawEmail string, recipients []string) (bool, string, error)
	SendMessage(toAddr, subject, bodyText, ccAddr, inReplyTo, references string) (bool, string, error)
	SendMessageWithAttachments(toAddr, subject, bodyText, ccAddr, inReplyTo, references string, attachments []smtp.Attachment) (bool, string, error)
}

// VerifiedMessageIDSender is optionally implemented by mail senders that return a
// server-verified RFC Message-ID (for example, when Gmail API rewrites Message-ID headers).
type VerifiedMessageIDSender interface {
	SendRawMessageVerified(rawEmail string, recipients []string, saveToSent bool) (verifiedMsgID string, err error)
}

// NormalizeMailSender returns nil if sender is nil or holds a typed-nil pointer,
// preventing non-nil interface / nil-pointer panics on nil checks.
func NormalizeMailSender(sender MailSender) MailSender {
	if isNilInterfaceValue(sender) {
		return nil
	}
	return sender
}

// FolderSynchronizer abstracts background polling, manual full-folder sync,
// progress status/cancellation, and tag-sync queue flushing across providers.
type FolderSynchronizer interface {
	Start(ctx context.Context)
	SetEvents(hub *events.Hub)
	IsFolderSyncing(folderID int64) bool
	SyncFullFolder(folderID int64, folderName string) (int, error)
	GetSyncStatus(folderID int64) imap.SyncStatus
	CancelFolderSync(folderID int64) bool
	ProcessTagSyncQueue() (int, error)
}

// NormalizeFolderSynchronizer returns nil if syncer is nil or holds a typed-nil pointer,
// preventing non-nil interface / nil-pointer panics on nil checks.
func NormalizeFolderSynchronizer(syncer FolderSynchronizer) FolderSynchronizer {
	if isNilInterfaceValue(syncer) {
		return nil
	}
	return syncer
}

// RemoteMessageHydrator fetches and caches an unhydrated message body on demand
// from its remote mail provider (IMAP or Gmail).
type RemoteMessageHydrator interface {
	HydrateRemoteMessage(msg *database.Message) (*database.Message, error)
}

// RemoteFlagSyncer extends flag and custom tag synchronization to accept full
// message records so providers can route updates by IMAP UID or Gmail message ID.
type RemoteFlagSyncer interface {
	MarkMessageReadMsg(msg *database.Message, isRead bool) error
	MarkMessageRepliedMsg(msg *database.Message, isReplied bool) error
	UpdateMessageCustomTagsMsg(msg *database.Message, addTags, removeTags []string) error
}

// RemoteTrasher moves or deletes a message on its remote provider before local removal.
type RemoteTrasher interface {
	TrashRemoteMessage(msg *database.Message) error
}

// GmailSyncBackend defines the Gmail synchronization operations consumed by
// MultiProviderCoordinator without importing internal/gmail from internal/service.
type GmailSyncBackend interface {
	FolderSynchronizer
	HydrateMessage(folderName string, folderID int64, gmailMsgID string, messageDBID int64) (*database.Message, error)
	HydrateMessageByRFCMessageID(folderName string, folderID int64, rfcMsgID string, messageDBID int64) (*database.Message, error)
	MarkMessageRead(gmailMsgID string, isRead bool) error
	MarkMessageReplied(gmailMsgID string, isReplied bool) error
	UpdateMessageCustomTags(gmailMsgID string, addTags, removeTags []string) error
	TrashMessage(gmailMsgID string) error
}

// EventPublisher abstracts real-time SSE event publishing so application
// services remain decoupled from whether they run inside the HTTP daemon
// or the standalone MCP STDIO process.
type EventPublisher interface {
	Publish(eventType string, payload any)
}

// NoOpEventPublisher discards published events (used in --mcp-stdio mode where
// the daemon detects database mutations via SQLite data_version polling).
type NoOpEventPublisher struct{}

// Publish satisfies EventPublisher without emitting any events.
func (NoOpEventPublisher) Publish(string, any) {}

// NewEventPublisher wraps hub as an EventPublisher, returning NoOpEventPublisher
// when hub is nil.
func NewEventPublisher(hub *events.Hub) EventPublisher {
	if hub == nil {
		return NoOpEventPublisher{}
	}
	return hub
}

// SafeEventPublisher returns p if non-nil (and not a typed-nil *events.Hub),
// or NoOpEventPublisher otherwise.
func SafeEventPublisher(p EventPublisher) EventPublisher {
	if p == nil {
		return NoOpEventPublisher{}
	}
	if hub, ok := p.(*events.Hub); ok && hub == nil {
		return NoOpEventPublisher{}
	}
	return p
}

// IMAPSyncer abstracts remote IMAP flag and custom keyword tag synchronization
// across daemon (live connection) and standalone MCP (SQLite queue) modes.
type IMAPSyncer interface {
	MarkMessageRead(folderName string, imapUID uint32, isRead bool) error
	MarkMessageReplied(folderName string, imapUID uint32, isReplied bool) error
	UpdateMessageCustomTags(emailID, folderID int64, folderName string, imapUID uint32, addTags, removeTags []string) error
}

// LiveIMAPSyncer forwards flag and custom tag updates immediately through an
// active imap.Poller.
type LiveIMAPSyncer struct {
	poller *imap.Poller
}

// NewLiveIMAPSyncer returns an IMAPSyncer backed by poller, or NoOpIMAPSyncer
// when poller is nil.
func NewLiveIMAPSyncer(poller *imap.Poller) IMAPSyncer {
	if poller == nil {
		return NoOpIMAPSyncer{}
	}
	return &LiveIMAPSyncer{poller: poller}
}

// MarkMessageRead updates the remote \Seen flag via imap.Poller.
func (l *LiveIMAPSyncer) MarkMessageRead(folderName string, imapUID uint32, isRead bool) error {
	if l == nil || l.poller == nil {
		return nil
	}
	return l.poller.MarkIMAPMessageRead(folderName, imapUID, isRead)
}

// MarkMessageReplied updates the remote \Answered flag via imap.Poller.
func (l *LiveIMAPSyncer) MarkMessageReplied(folderName string, imapUID uint32, isReplied bool) error {
	if l == nil || l.poller == nil {
		return nil
	}
	return l.poller.MarkIMAPMessageReplied(folderName, imapUID, isReplied)
}

// UpdateMessageCustomTags updates remote custom IMAP keyword tags via imap.Poller.
func (l *LiveIMAPSyncer) UpdateMessageCustomTags(_ int64, _ int64, folderName string, imapUID uint32, addTags, removeTags []string) error {
	if l == nil || l.poller == nil {
		return nil
	}
	return l.poller.UpdateIMAPMessageCustomTags(folderName, imapUID, addTags, removeTags)
}

// MarkMessageReadMsg updates the remote IMAP \Seen flag when msg has an IMAP UID.
func (l *LiveIMAPSyncer) MarkMessageReadMsg(msg *database.Message, isRead bool) error {
	if l == nil || l.poller == nil || msg == nil || msg.IMAPUID == nil || *msg.IMAPUID == 0 || msg.FolderName == "" {
		return nil
	}
	return l.poller.MarkIMAPMessageRead(msg.FolderName, *msg.IMAPUID, isRead)
}

// MarkMessageRepliedMsg updates the remote IMAP \Answered flag when msg has an IMAP UID.
func (l *LiveIMAPSyncer) MarkMessageRepliedMsg(msg *database.Message, isReplied bool) error {
	if l == nil || l.poller == nil || msg == nil || msg.IMAPUID == nil || *msg.IMAPUID == 0 || msg.FolderName == "" {
		return nil
	}
	return l.poller.MarkIMAPMessageReplied(msg.FolderName, *msg.IMAPUID, isReplied)
}

// UpdateMessageCustomTagsMsg updates remote IMAP custom keyword tags when msg has an IMAP UID.
func (l *LiveIMAPSyncer) UpdateMessageCustomTagsMsg(msg *database.Message, addTags, removeTags []string) error {
	if l == nil || l.poller == nil || msg == nil || msg.IMAPUID == nil || *msg.IMAPUID == 0 || msg.FolderName == "" {
		return nil
	}
	return l.poller.UpdateIMAPMessageCustomTags(msg.FolderName, *msg.IMAPUID, addTags, removeTags)
}

// QueuedIMAPSyncer records custom tag synchronization jobs into SQLite's
// imap_sync_queue for asynchronous execution by the running daemon.
type QueuedIMAPSyncer struct {
	db *database.Database
}

// NewQueuedIMAPSyncer returns an IMAPSyncer that persists tag sync work to db,
// or NoOpIMAPSyncer when db is nil or uninitialized.
func NewQueuedIMAPSyncer(db *database.Database) IMAPSyncer {
	if db == nil || db.DB == nil {
		return NoOpIMAPSyncer{}
	}
	return &QueuedIMAPSyncer{db: db}
}

// MarkMessageRead is a no-op in offline/queued mode.
func (q *QueuedIMAPSyncer) MarkMessageRead(string, uint32, bool) error {
	return nil
}

// MarkMessageReplied is a no-op in offline/queued mode.
func (q *QueuedIMAPSyncer) MarkMessageReplied(string, uint32, bool) error {
	return nil
}

// UpdateMessageCustomTags enqueues a pending IMAP custom tag sync job in SQLite.
func (q *QueuedIMAPSyncer) UpdateMessageCustomTags(emailID, folderID int64, folderName string, imapUID uint32, addTags, removeTags []string) error {
	if q == nil || q.db == nil {
		return nil
	}
	return q.db.EnqueueIMAPTagSync(emailID, folderID, folderName, imapUID, addTags, removeTags)
}

// MarkMessageReadMsg is a no-op in offline/queued mode.
func (q *QueuedIMAPSyncer) MarkMessageReadMsg(*database.Message, bool) error {
	return nil
}

// MarkMessageRepliedMsg is a no-op in offline/queued mode.
func (q *QueuedIMAPSyncer) MarkMessageRepliedMsg(*database.Message, bool) error {
	return nil
}

// UpdateMessageCustomTagsMsg enqueues either a Gmail label sync job or an IMAP
// custom tag sync job into SQLite's imap_sync_queue based on msg's remote ref.
func (q *QueuedIMAPSyncer) UpdateMessageCustomTagsMsg(msg *database.Message, addTags, removeTags []string) error {
	if q == nil || q.db == nil || msg == nil {
		return nil
	}
	if msg.GmailMsgID != "" {
		return q.db.EnqueueGmailTagSync(msg.ID, msg.FolderID, msg.FolderName, msg.GmailMsgID, addTags, removeTags)
	}
	if msg.IMAPUID != nil && *msg.IMAPUID > 0 {
		return q.db.EnqueueIMAPTagSync(msg.ID, msg.FolderID, msg.FolderName, *msg.IMAPUID, addTags, removeTags)
	}
	return nil
}

// NoOpIMAPSyncer implements IMAPSyncer and RemoteFlagSyncer by ignoring all remote sync requests.
type NoOpIMAPSyncer struct{}

// MarkMessageRead satisfies IMAPSyncer as a no-op.
func (NoOpIMAPSyncer) MarkMessageRead(string, uint32, bool) error { return nil }

// MarkMessageReplied satisfies IMAPSyncer as a no-op.
func (NoOpIMAPSyncer) MarkMessageReplied(string, uint32, bool) error { return nil }

// UpdateMessageCustomTags satisfies IMAPSyncer as a no-op.
func (NoOpIMAPSyncer) UpdateMessageCustomTags(int64, int64, string, uint32, []string, []string) error {
	return nil
}

// MarkMessageReadMsg satisfies RemoteFlagSyncer as a no-op.
func (NoOpIMAPSyncer) MarkMessageReadMsg(*database.Message, bool) error { return nil }

// MarkMessageRepliedMsg satisfies RemoteFlagSyncer as a no-op.
func (NoOpIMAPSyncer) MarkMessageRepliedMsg(*database.Message, bool) error { return nil }

// UpdateMessageCustomTagsMsg satisfies RemoteFlagSyncer as a no-op.
func (NoOpIMAPSyncer) UpdateMessageCustomTagsMsg(*database.Message, []string, []string) error {
	return nil
}

// SafeIMAPSyncer returns s if non-nil, or NoOpIMAPSyncer otherwise.
func SafeIMAPSyncer(s IMAPSyncer) IMAPSyncer {
	if isNilInterfaceValue(s) {
		return NoOpIMAPSyncer{}
	}
	return s
}

var (
	_ EventPublisher     = (*events.Hub)(nil)
	_ EventPublisher     = NoOpEventPublisher{}
	_ MailSender         = (*smtp.Client)(nil)
	_ FolderSynchronizer = (*imap.Poller)(nil)
	_ IMAPSyncer         = (*LiveIMAPSyncer)(nil)
	_ IMAPSyncer         = (*QueuedIMAPSyncer)(nil)
	_ IMAPSyncer         = NoOpIMAPSyncer{}
	_ RemoteFlagSyncer   = (*LiveIMAPSyncer)(nil)
	_ RemoteFlagSyncer   = (*QueuedIMAPSyncer)(nil)
	_ RemoteFlagSyncer   = NoOpIMAPSyncer{}
)
