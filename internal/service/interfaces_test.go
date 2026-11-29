package service

import (
	"path/filepath"
	"testing"

	"undined-go/internal/events"
	"undined-go/internal/storage/database"
)

func TestEventPublisherHelpers(t *testing.T) {
	p := NewEventPublisher(nil)
	if _, ok := p.(NoOpEventPublisher); !ok {
		t.Fatalf("NewEventPublisher(nil) = %T, want NoOpEventPublisher", p)
	}
	p.Publish("test.event", map[string]string{"k": "v"})

	safe := SafeEventPublisher(nil)
	if _, ok := safe.(NoOpEventPublisher); !ok {
		t.Fatalf("SafeEventPublisher(nil) = %T, want NoOpEventPublisher", safe)
	}
	safe.Publish("test.event", nil)

	var nilHub *events.Hub
	typedNilSafe := SafeEventPublisher(nilHub)
	if _, ok := typedNilSafe.(NoOpEventPublisher); !ok {
		t.Fatalf("SafeEventPublisher((*events.Hub)(nil)) = %T, want NoOpEventPublisher", typedNilSafe)
	}
	typedNilSafe.Publish("test.event", nil)

	hub := events.NewHub()
	live := NewEventPublisher(hub)
	if got := SafeEventPublisher(live); got != live {
		t.Fatalf("SafeEventPublisher(live) = %v, want %v", got, live)
	}
	live.Publish("review.comment_added", map[string]int{"id": 1})
	if got := hub.RingSize(); got != 1 {
		t.Errorf("hub.RingSize() = %d, want 1", got)
	}
}

func TestIMAPSyncerHelpersAndQueuedSyncer(t *testing.T) {
	liveNil := NewLiveIMAPSyncer(nil)
	if _, ok := liveNil.(NoOpIMAPSyncer); !ok {
		t.Fatalf("NewLiveIMAPSyncer(nil) = %T, want NoOpIMAPSyncer", liveNil)
	}
	queuedNil := NewQueuedIMAPSyncer(nil)
	if _, ok := queuedNil.(NoOpIMAPSyncer); !ok {
		t.Fatalf("NewQueuedIMAPSyncer(nil) = %T, want NoOpIMAPSyncer", queuedNil)
	}
	if _, ok := NewQueuedIMAPSyncer(&database.Database{}).(NoOpIMAPSyncer); !ok {
		t.Fatalf("NewQueuedIMAPSyncer(empty) = %T, want NoOpIMAPSyncer", NewQueuedIMAPSyncer(&database.Database{}))
	}

	var nilLive *LiveIMAPSyncer
	if err := nilLive.MarkMessageRead("INBOX", 1, true); err != nil {
		t.Errorf("(*LiveIMAPSyncer)(nil).MarkMessageRead() = %v, want nil", err)
	}
	if err := nilLive.MarkMessageReplied("INBOX", 1, true); err != nil {
		t.Errorf("(*LiveIMAPSyncer)(nil).MarkMessageReplied() = %v, want nil", err)
	}
	if err := nilLive.UpdateMessageCustomTags(1, 1, "INBOX", 1, []string{"$cl_1"}, nil); err != nil {
		t.Errorf("(*LiveIMAPSyncer)(nil).UpdateMessageCustomTags() = %v, want nil", err)
	}

	var nilQueued *QueuedIMAPSyncer
	if err := nilQueued.UpdateMessageCustomTags(1, 1, "INBOX", 1, []string{"$cl_1"}, nil); err != nil {
		t.Errorf("(*QueuedIMAPSyncer)(nil).UpdateMessageCustomTags() = %v, want nil", err)
	}

	safe := SafeIMAPSyncer(nil)
	if err := safe.MarkMessageRead("INBOX", 1, true); err != nil {
		t.Errorf("SafeIMAPSyncer(nil).MarkMessageRead() = %v, want nil", err)
	}
	if err := safe.MarkMessageReplied("INBOX", 1, true); err != nil {
		t.Errorf("SafeIMAPSyncer(nil).MarkMessageReplied() = %v, want nil", err)
	}
	if err := safe.UpdateMessageCustomTags(1, 1, "INBOX", 1, []string{"$cl_1"}, nil); err != nil {
		t.Errorf("SafeIMAPSyncer(nil).UpdateMessageCustomTags() = %v, want nil", err)
	}

	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "service_syncer.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	inboxFolder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(INBOX) failed: %v", err)
	}
	res, err := db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, file_path, imap_uid, subject)
		VALUES ('svc-sync-1@example.com', ?, '', 99, 'Service test');
	`, inboxFolder.ID)
	if err != nil {
		t.Fatalf("INSERT message failed: %v", err)
	}
	emailID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId failed: %v", err)
	}

	syncer := NewQueuedIMAPSyncer(db)
	if got := SafeIMAPSyncer(syncer); got != syncer {
		t.Fatalf("SafeIMAPSyncer(syncer) = %v, want %v", got, syncer)
	}
	if err := syncer.MarkMessageRead("INBOX", 99, true); err != nil {
		t.Errorf("QueuedIMAPSyncer.MarkMessageRead() = %v, want nil", err)
	}
	if err := syncer.MarkMessageReplied("INBOX", 99, true); err != nil {
		t.Errorf("QueuedIMAPSyncer.MarkMessageReplied() = %v, want nil", err)
	}
	if err := syncer.UpdateMessageCustomTags(emailID, inboxFolder.ID, "INBOX", 99, []string{"$cl_3"}, []string{"$cl_1"}); err != nil {
		t.Fatalf("QueuedIMAPSyncer.UpdateMessageCustomTags() failed: %v", err)
	}

	items, err := db.ListPendingIMAPSyncQueue(10)
	if err != nil {
		t.Fatalf("ListPendingIMAPSyncQueue failed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("len(ListPendingIMAPSyncQueue) = %d, want 1", len(items))
	}
	if items[0].EmailID != emailID || items[0].IMAPUID != 99 {
		t.Errorf("queued item = %+v, want EmailID=%d IMAPUID=99", items[0], emailID)
	}
	if len(items[0].AddTags) != 1 || items[0].AddTags[0] != "$cl_3" {
		t.Errorf("items[0].AddTags = %v, want [$cl_3]", items[0].AddTags)
	}
	if len(items[0].RemoveTags) != 1 || items[0].RemoveTags[0] != "$cl_1" {
		t.Errorf("items[0].RemoveTags = %v, want [$cl_1]", items[0].RemoveTags)
	}
}

func TestNewMailStore(t *testing.T) {
	ms := NewMailStore(nil, nil)
	if ms == nil {
		t.Fatal("NewMailStore(nil, nil) = nil, want non-nil *MailStore")
	}
}
