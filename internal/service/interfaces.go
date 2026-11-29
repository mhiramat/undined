// Package service implements shared application services for UndineD across
// both the HTTP daemon and standalone MCP STDIO server modes.
package service

import (
	"undined-go/internal/events"
	"undined-go/internal/imap"
	"undined-go/internal/storage/database"
)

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

// NoOpIMAPSyncer implements IMAPSyncer by ignoring all remote IMAP sync requests.
type NoOpIMAPSyncer struct{}

// MarkMessageRead satisfies IMAPSyncer as a no-op.
func (NoOpIMAPSyncer) MarkMessageRead(string, uint32, bool) error { return nil }

// MarkMessageReplied satisfies IMAPSyncer as a no-op.
func (NoOpIMAPSyncer) MarkMessageReplied(string, uint32, bool) error { return nil }

// UpdateMessageCustomTags satisfies IMAPSyncer as a no-op.
func (NoOpIMAPSyncer) UpdateMessageCustomTags(int64, int64, string, uint32, []string, []string) error {
	return nil
}

// SafeIMAPSyncer returns s if non-nil, or NoOpIMAPSyncer otherwise.
func SafeIMAPSyncer(s IMAPSyncer) IMAPSyncer {
	if s == nil {
		return NoOpIMAPSyncer{}
	}
	return s
}

var (
	_ EventPublisher = (*events.Hub)(nil)
	_ EventPublisher = NoOpEventPublisher{}
	_ IMAPSyncer     = (*LiveIMAPSyncer)(nil)
	_ IMAPSyncer     = (*QueuedIMAPSyncer)(nil)
	_ IMAPSyncer     = NoOpIMAPSyncer{}
)
