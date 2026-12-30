package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/events"
	"undined-go/internal/imap"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

type mockGmailSyncCall struct {
	folderID   int64
	folderName string
}

type mockGmailTagCall struct {
	gmailMsgID string
	addTags    []string
	removeTags []string
}

type mockGmailFlagCall struct {
	gmailMsgID string
	val        bool
}

type mockGmailHydrateCall struct {
	folderName  string
	folderID    int64
	gmailMsgID  string
	messageDBID int64
}

type mockGmailBackend struct {
	mu           sync.Mutex
	started      chan struct{}
	stopped      chan struct{}
	eventsHub    *events.Hub
	syncingIDs   map[int64]bool
	statuses     map[int64]imap.SyncStatus
	syncCalls    []mockGmailSyncCall
	cancelCalls  []int64
	queueDrainN  int
	queueDrainEr error
	queueCalls   int

	hydrateFn    func(folderName string, folderID int64, gmailMsgID string, messageDBID int64) (*database.Message, error)
	hydrateCalls []mockGmailHydrateCall

	readCalls    []mockGmailFlagCall
	repliedCalls []mockGmailFlagCall
	tagCalls     []mockGmailTagCall
	trashCalls   []string
	trashErr     error

	notifyCh chan struct{}
}

func newMockGmailBackend() *mockGmailBackend {
	return &mockGmailBackend{
		started:    make(chan struct{}, 1),
		stopped:    make(chan struct{}, 1),
		syncingIDs: make(map[int64]bool),
		statuses:   make(map[int64]imap.SyncStatus),
		notifyCh:   make(chan struct{}, 32),
	}
}

func (m *mockGmailBackend) notify() {
	select {
	case m.notifyCh <- struct{}{}:
	default:
	}
}

func (m *mockGmailBackend) waitForCalls(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		m.mu.Lock()
		ok := cond()
		m.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-m.notifyCh:
		case <-deadline.C:
			t.Fatal("timed out waiting for async gmail backend call")
		}
	}
}

func (m *mockGmailBackend) Start(ctx context.Context) {
	select {
	case m.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	select {
	case m.stopped <- struct{}{}:
	default:
	}
}

func (m *mockGmailBackend) SetEvents(hub *events.Hub) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.eventsHub = hub
}

func (m *mockGmailBackend) IsFolderSyncing(folderID int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.syncingIDs[folderID]
}

func (m *mockGmailBackend) SyncFullFolder(folderID int64, folderName string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncCalls = append(m.syncCalls, mockGmailSyncCall{folderID: folderID, folderName: folderName})
	return 7, nil
}

func (m *mockGmailBackend) GetSyncStatus(folderID int64) imap.SyncStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.statuses[folderID]; ok {
		return st
	}
	return imap.SyncStatus{FolderID: folderID, Status: "idle"}
}

func (m *mockGmailBackend) CancelFolderSync(folderID int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelCalls = append(m.cancelCalls, folderID)
	return true
}

func (m *mockGmailBackend) ProcessTagSyncQueue() (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queueCalls++
	return m.queueDrainN, m.queueDrainEr
}

func (m *mockGmailBackend) HydrateMessage(folderName string, folderID int64, gmailMsgID string, messageDBID int64) (*database.Message, error) {
	m.mu.Lock()
	m.hydrateCalls = append(m.hydrateCalls, mockGmailHydrateCall{
		folderName:  folderName,
		folderID:    folderID,
		gmailMsgID:  gmailMsgID,
		messageDBID: messageDBID,
	})
	fn := m.hydrateFn
	m.mu.Unlock()
	if fn != nil {
		return fn(folderName, folderID, gmailMsgID, messageDBID)
	}
	return nil, errors.New("unexpected gmail hydrate call")
}

func (m *mockGmailBackend) HydrateMessageByRFCMessageID(folderName string, folderID int64, rfcMsgID string, messageDBID int64) (*database.Message, error) {
	return m.HydrateMessage(folderName, folderID, "rfc:"+rfcMsgID, messageDBID)
}

func (m *mockGmailBackend) MarkMessageRead(gmailMsgID string, isRead bool) error {
	m.mu.Lock()
	m.readCalls = append(m.readCalls, mockGmailFlagCall{gmailMsgID: gmailMsgID, val: isRead})
	m.mu.Unlock()
	m.notify()
	return nil
}

func (m *mockGmailBackend) MarkMessageReplied(gmailMsgID string, isReplied bool) error {
	m.mu.Lock()
	m.repliedCalls = append(m.repliedCalls, mockGmailFlagCall{gmailMsgID: gmailMsgID, val: isReplied})
	m.mu.Unlock()
	m.notify()
	return nil
}

func (m *mockGmailBackend) UpdateMessageCustomTags(gmailMsgID string, addTags, removeTags []string) error {
	m.mu.Lock()
	m.tagCalls = append(m.tagCalls, mockGmailTagCall{
		gmailMsgID: gmailMsgID,
		addTags:    append([]string(nil), addTags...),
		removeTags: append([]string(nil), removeTags...),
	})
	m.mu.Unlock()
	m.notify()
	return nil
}

func (m *mockGmailBackend) TrashMessage(gmailMsgID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trashCalls = append(m.trashCalls, gmailMsgID)
	return m.trashErr
}

func TestMultiProviderCoordinatorFolderRouting(t *testing.T) {
	cfg, db, md, _, _ := setupMessageServiceTestEnv(t)
	cfg.IMAP.Username = "dev@example.com"
	cfg.IMAP.SyncFolders = []string{"INBOX", "LegacyIMAP"}
	cfg.Gmail.Enabled = true
	cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX", "linux/trace"}

	imapPoller := imap.NewPoller(cfg, md, db)
	gmailMock := newMockGmailBackend()
	coord := NewMultiProviderCoordinator(cfg, db, imapPoller, gmailMock)

	if !coord.HasAnyBackend() {
		t.Fatal("HasAnyBackend() = false, want true")
	}

	gmailExplicit, err := db.GetOrCreateProviderFolder("Gmail-Explicit", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(gmail) failed: %v", err)
	}
	gmailAliasFallback, err := db.GetOrCreateFolder("Gmail-INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(Gmail-INBOX) failed: %v", err)
	}
	imapFallback, err := db.GetOrCreateFolder("LegacyIMAP", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(LegacyIMAP) failed: %v", err)
	}

	gmailMock.mu.Lock()
	gmailMock.syncingIDs[gmailExplicit.ID] = true
	gmailMock.statuses[gmailExplicit.ID] = imap.SyncStatus{FolderID: gmailExplicit.ID, Status: "syncing", Total: 10, Synced: 4}
	gmailMock.queueDrainN = 3
	gmailMock.mu.Unlock()

	if !coord.IsFolderSyncing(gmailExplicit.ID) {
		t.Errorf("IsFolderSyncing(gmail) = false, want true")
	}
	if coord.IsFolderSyncing(imapFallback.ID) {
		t.Errorf("IsFolderSyncing(imap) = true, want false")
	}

	st := coord.GetSyncStatus(gmailExplicit.ID)
	if st.Status != "syncing" || st.Synced != 4 {
		t.Errorf("GetSyncStatus(gmail) = %+v, want status=syncing synced=4", st)
	}

	count, err := coord.SyncFullFolder(gmailAliasFallback.ID, gmailAliasFallback.Name)
	if err != nil || count != 7 {
		t.Fatalf("SyncFullFolder(Gmail-INBOX) = (%d, %v), want (7, nil)", count, err)
	}
	if !coord.CancelFolderSync(gmailExplicit.ID) {
		t.Errorf("CancelFolderSync(gmail) = false, want true")
	}

	// Verify SetEvents forwards to both backends and Start runs/stops cleanly.
	hub := events.NewHub()
	coord.SetEvents(hub)
	if imapPoller.Events != hub {
		t.Errorf("imapPoller.Events = %v, want %v", imapPoller.Events, hub)
	}
	gmailMock.mu.Lock()
	gotHub := gmailMock.eventsHub
	gmailMock.mu.Unlock()
	if gotHub != hub {
		t.Errorf("gmailMock.eventsHub = %v, want %v", gotHub, hub)
	}

	// Verify ProcessTagSyncQueue drains Gmail and IMAP queues cleanly.
	drained, err := coord.ProcessTagSyncQueue()
	if err != nil || drained != 3 {
		t.Fatalf("ProcessTagSyncQueue() = (%d, %v), want (3, nil)", drained, err)
	}

	// Verify an IMAP-routed folder does NOT silently fall back to Gmail when imapPoller is nil.
	gmailOnlyCoord := NewMultiProviderCoordinator(cfg, db, nil, gmailMock)
	if _, err := gmailOnlyCoord.SyncFullFolder(imapFallback.ID, imapFallback.Name); err == nil {
		t.Errorf("SyncFullFolder(imap folder with nil imapPoller) succeeded, want error")
	}

	// Verify Start launches and stops cleanly on context cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		NewMultiProviderCoordinator(cfg, db, nil, gmailMock).Start(ctx)
		close(done)
	}()
	select {
	case <-gmailMock.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for gmail backend Start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for coordinator Start exit")
	}
}

func TestMessageServiceGmailHydration(t *testing.T) {
	cfg, db, md, _, pub := setupMessageServiceTestEnv(t)
	gmailFolder, err := db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder failed: %v", err)
	}

	msgID, err := db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:      gmailFolder.ID,
		MessageID:     "gmail-hydrate-1@kernel.org",
		GmailMsgID:    "gm-hyd-1",
		GmailThreadID: "gt-hyd-1",
		FromName:      "Kernel Developer",
		FromAddr:      "dev@kernel.org",
		Subject:       "Gmail hydrate test",
		Date:          "Mon, 1 Jan 2026 00:00:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary failed: %v", err)
	}

	svc := NewMessageService(cfg, db, md, nil, nil, pub)
	if svc.HasBodyFetcher() {
		t.Fatal("HasBodyFetcher() = true before SetRemoteHydrator, want false")
	}

	msg := mustGetMessageByID(t, db, msgID)
	if _, fetched, err := svc.HydrateFromIMAP(msg); err == nil || fetched {
		t.Fatalf("HydrateFromIMAP(no hydrator) = (fetched=%v, err=%v), want error", fetched, err)
	}

	gmailMock := newMockGmailBackend()
	gmailMock.hydrateFn = func(folderName string, folderID int64, gmailMsgID string, messageDBID int64) (*database.Message, error) {
		if folderName != "Gmail-INBOX" || folderID != gmailFolder.ID || gmailMsgID != "gm-hyd-1" || messageDBID != msgID {
			return nil, errors.New("unexpected hydration parameters")
		}
		if err := db.HydrateMessageBody(messageDBID, "", "Downloaded from Gmail API", false); err != nil {
			return nil, err
		}
		return db.GetMessageByID(messageDBID)
	}
	coord := NewMultiProviderCoordinator(cfg, db, nil, gmailMock)
	svc.SetRemoteHydrator(coord)

	if !svc.HasBodyFetcher() {
		t.Fatal("HasBodyFetcher() = false after SetRemoteHydrator, want true")
	}

	hydrated, fetched, err := svc.HydrateFromIMAP(msg)
	if err != nil || !fetched {
		t.Fatalf("HydrateFromIMAP(gmail) = (fetched=%v, err=%v), want (true, nil)", fetched, err)
	}
	if hydrated.BodyPlain != "Downloaded from Gmail API" {
		t.Errorf("hydrated.BodyPlain = %q, want %q", hydrated.BodyPlain, "Downloaded from Gmail API")
	}
	if len(gmailMock.hydrateCalls) != 1 {
		t.Errorf("len(gmailMock.hydrateCalls) = %d, want 1", len(gmailMock.hydrateCalls))
	}

	// Second call must skip remote fetch since BodyPlain is already cached.
	if _, fetched2, err := svc.HydrateFromIMAP(hydrated); err != nil || fetched2 || len(gmailMock.hydrateCalls) != 1 {
		t.Fatalf("second HydrateFromIMAP = (fetched=%v, err=%v, calls=%d), want (false, nil, 1)", fetched2, err, len(gmailMock.hydrateCalls))
	}

	// Also verify EnsureHydrated routes missing-disk Gmail messages through RemoteMessageHydrator.
	msgID2, err := db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:   gmailFolder.ID,
		MessageID:  "gmail-hydrate-2@kernel.org",
		GmailMsgID: "gm-hyd-2",
		FromName:   "Kernel Developer",
		FromAddr:   "dev@kernel.org",
		Subject:    "EnsureHydrated gmail test",
		Date:       "Mon, 1 Jan 2026 00:00:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(2) failed: %v", err)
	}
	gmailMock.hydrateFn = func(folderName string, folderID int64, gmailMsgID string, messageDBID int64) (*database.Message, error) {
		if err := db.HydrateMessageBody(messageDBID, "", "Lazy hydrated from Gmail", false); err != nil {
			return nil, err
		}
		return db.GetMessageByID(messageDBID)
	}
	ensured := svc.EnsureHydrated(mustGetMessageByID(t, db, msgID2))
	if ensured == nil || ensured.BodyPlain != "Lazy hydrated from Gmail" {
		t.Errorf("EnsureHydrated(gmail) = %+v, want BodyPlain=%q", ensured, "Lazy hydrated from Gmail")
	}
}

func indexGmailTestCopy(
	t *testing.T,
	db *database.Database,
	md *maildir.MaildirStore,
	folderName string,
	localOnly bool,
	msgID string,
	gmailMsgID string,
	flags string,
) (int64, string) {
	t.Helper()
	provider := constants.SyncProviderGmail
	if localOnly {
		provider = ""
	}
	folder, err := db.GetOrCreateProviderFolder(folderName, provider, !localOnly)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(%s) failed: %v", folderName, err)
	}
	raw := "From: Kernel Developer <dev@kernel.org>\n" +
		"Subject: [PATCH] gmail sync test\n" +
		"Message-ID: <" + msgID + ">\n" +
		"Date: Mon, 1 Jan 2026 00:00:00 +0000\n\nBody\n"
	path, err := md.AddMessage(folderName, []byte(raw), "")
	if err != nil {
		t.Fatalf("AddMessage(%s) failed: %v", folderName, err)
	}
	id, err := db.UpsertMessage(database.MessageRecord{
		MessageID:     msgID,
		FolderID:      folder.ID,
		GmailMsgID:    gmailMsgID,
		GmailThreadID: "gt-shared",
		FilePath:      path,
		Subject:       "[PATCH] gmail sync test",
		FromName:      "Kernel Developer",
		FromAddr:      "dev@kernel.org",
		Date:          "Mon, 1 Jan 2026 00:00:00 +0000",
		BodyPlain:     "Body\n",
		Flags:         flags,
	})
	if err != nil {
		t.Fatalf("UpsertMessage(%s) failed: %v", folderName, err)
	}
	return id, path
}

func TestMessageServiceDeleteMessageGmailTrash(t *testing.T) {
	cfg, db, md, _, pub := setupMessageServiceTestEnv(t)
	gmailMock := newMockGmailBackend()
	coord := NewMultiProviderCoordinator(cfg, db, nil, gmailMock)
	svc := NewMessageService(cfg, db, md, nil, coord, pub)
	svc.SetRemoteTrasher(coord)

	inboxID, inboxPath := indexGmailTestCopy(t, db, md, "Gmail-INBOX", false, "gmail-del@kernel.org", "gm-del-1", "")
	lkmlID, lkmlPath := indexGmailTestCopy(t, db, md, "Gmail-LKML", false, "gmail-del@kernel.org", "gm-del-1", "")
	todoID, todoPath := indexGmailTestCopy(t, db, md, constants.FolderTODO, true, "gmail-del@kernel.org", "gm-del-1", "")

	// 1. Remote Trash failure must leave all DB rows and Maildir files intact.
	gmailMock.mu.Lock()
	gmailMock.trashErr = errors.New("gmail API unavailable")
	gmailMock.mu.Unlock()

	if _, err := svc.DeleteMessage(strconv.FormatInt(inboxID, 10)); err == nil {
		t.Fatal("DeleteMessage(gmail error) = nil, want error")
	}
	for _, id := range []int64{inboxID, lkmlID, todoID} {
		if m, err := db.GetMessageByID(id); err != nil || m == nil {
			t.Fatalf("message %d missing after failed TrashRemoteMessage: err=%v", id, err)
		}
	}
	for _, p := range []string{inboxPath, lkmlPath, todoPath} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("maildir file %s missing after failed TrashRemoteMessage: %v", p, err)
		}
	}

	// 2. Remote Trash success deletes all Gmail-synced copies while keeping local TODO copy.
	gmailMock.mu.Lock()
	gmailMock.trashErr = nil
	gmailMock.mu.Unlock()

	deletedMsg, err := svc.DeleteMessage(strconv.FormatInt(inboxID, 10))
	if err != nil {
		t.Fatalf("DeleteMessage(gmail success) failed: %v", err)
	}
	if deletedMsg == nil || deletedMsg.ID != inboxID {
		t.Fatalf("DeleteMessage returned %+v, want ID=%d", deletedMsg, inboxID)
	}

	for _, id := range []int64{inboxID, lkmlID} {
		if m, err := db.GetMessageByID(id); err == nil && m != nil {
			t.Errorf("Gmail-synced copy %d still exists after DeleteMessage", id)
		}
	}
	for _, p := range []string{inboxPath, lkmlPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("Gmail-synced maildir file %s still exists after DeleteMessage (err=%v)", p, err)
		}
	}

	if todoAfter, err := db.GetMessageByID(todoID); err != nil || todoAfter == nil {
		t.Fatalf("TODO copy %d was deleted, want preserved (err=%v)", todoID, err)
	}
	if _, err := os.Stat(todoPath); err != nil {
		t.Errorf("TODO maildir file %s was deleted, want preserved: %v", todoPath, err)
	}

	// 3. Deleting the local-only TODO copy does not call remote Trash again.
	gmailMock.mu.Lock()
	beforeTrashCalls := len(gmailMock.trashCalls)
	gmailMock.mu.Unlock()

	if _, err := svc.DeleteMessage(strconv.FormatInt(todoID, 10)); err != nil {
		t.Fatalf("DeleteMessage(TODO) failed: %v", err)
	}
	gmailMock.mu.Lock()
	afterTrashCalls := len(gmailMock.trashCalls)
	gmailMock.mu.Unlock()
	if afterTrashCalls != beforeTrashCalls {
		t.Errorf("TrashMessage call count changed from %d to %d on local TODO delete", beforeTrashCalls, afterTrashCalls)
	}
}

func TestMessageServiceGmailTagDeduplicationLiveAndQueued(t *testing.T) {
	// Part A: Live MultiProviderCoordinator deduplicates outbound Gmail tag & replied calls.
	cfg, db, md, _, pub := setupMessageServiceTestEnv(t)
	gmailMock := newMockGmailBackend()
	coord := NewMultiProviderCoordinator(cfg, db, nil, gmailMock)
	liveSvc := NewMessageService(cfg, db, md, nil, coord, pub)
	liveSvc.SetRemoteHydrator(coord)
	liveSvc.SetRemoteTrasher(coord)

	inboxID, _ := indexGmailTestCopy(t, db, md, "Gmail-INBOX", false, "gmail-dedup@kernel.org", "gm-dedup-1", "")
	lkmlID, _ := indexGmailTestCopy(t, db, md, "Gmail-LKML", false, "gmail-dedup@kernel.org", "gm-dedup-1", "")
	todoID, _ := indexGmailTestCopy(t, db, md, constants.FolderTODO, true, "gmail-dedup@kernel.org", "gm-dedup-1", "")

	tag1 := "$cl_1"
	if _, err := liveSvc.SetTag(strconv.FormatInt(inboxID, 10), &tag1, "add"); err != nil {
		t.Fatalf("SetTag(live) failed: %v", err)
	}
	gmailMock.waitForCalls(t, func() bool { return len(gmailMock.tagCalls) >= 1 })
	// Allow a brief settle window to verify no duplicate goroutine fires.
	time.Sleep(30 * time.Millisecond)

	gmailMock.mu.Lock()
	if len(gmailMock.tagCalls) != 1 {
		t.Fatalf("live SetTag tagCalls = %d, want 1 deduplicated call: %+v", len(gmailMock.tagCalls), gmailMock.tagCalls)
	}
	if gmailMock.tagCalls[0].gmailMsgID != "gm-dedup-1" || len(gmailMock.tagCalls[0].addTags) != 1 || gmailMock.tagCalls[0].addTags[0] != "$cl_1" {
		t.Errorf("live SetTag call[0] = %+v, want gmailMsgID=gm-dedup-1 addTags=[$cl_1]", gmailMock.tagCalls[0])
	}
	gmailMock.tagCalls = nil
	gmailMock.mu.Unlock()

	for _, id := range []int64{inboxID, lkmlID, todoID} {
		m := mustGetMessageByID(t, db, id)
		if !strings.Contains(m.Flags, "$cl_1") {
			t.Errorf("copy %d flags = %q, want $cl_1", id, m.Flags)
		}
	}

	// SetReplied on Gmail copies deduplicates MarkMessageReplied by gmail_msg_id.
	if _, err := liveSvc.SetReplied(strconv.FormatInt(inboxID, 10), true); err != nil {
		t.Fatalf("SetReplied(live) failed: %v", err)
	}
	gmailMock.waitForCalls(t, func() bool { return len(gmailMock.repliedCalls) >= 1 })
	time.Sleep(30 * time.Millisecond)
	gmailMock.mu.Lock()
	if len(gmailMock.repliedCalls) != 1 || gmailMock.repliedCalls[0].gmailMsgID != "gm-dedup-1" || !gmailMock.repliedCalls[0].val {
		t.Errorf("live SetReplied calls = %+v, want 1 call (gm-dedup-1, true)", gmailMock.repliedCalls)
	}
	gmailMock.mu.Unlock()

	// BatchUpdateTags in live mode deduplicates Gmail tag sync across multiple labels.
	batchLive, err := liveSvc.BatchUpdateTags(BatchUpdateTagsRequest{
		MessageIDs: []string{"gmail-dedup@kernel.org"},
		AddTags:    []string{"$cl_2"},
		RemoveTags: []string{"$cl_1"},
		Scope:      "message",
	})
	if err != nil {
		t.Fatalf("BatchUpdateTags(live) failed: %v", err)
	}
	if batchLive.UpdatedCount != 3 || batchLive.IMAPSyncQueuedCount != 0 {
		t.Errorf("batchLive counts = (updated:%d queued:%d), want (3, 0)", batchLive.UpdatedCount, batchLive.IMAPSyncQueuedCount)
	}
	gmailMock.waitForCalls(t, func() bool { return len(gmailMock.tagCalls) >= 1 })
	time.Sleep(30 * time.Millisecond)
	gmailMock.mu.Lock()
	if len(gmailMock.tagCalls) != 1 {
		t.Fatalf("live BatchUpdateTags tagCalls = %d, want 1 deduplicated call: %+v", len(gmailMock.tagCalls), gmailMock.tagCalls)
	}
	gmailMock.mu.Unlock()

	// Part B: Queued MCP mode enqueues deduplicated Gmail jobs into imap_sync_queue.
	queuedSyncer := NewQueuedIMAPSyncer(db)
	queuedSvc := NewMessageService(cfg, db, md, nil, queuedSyncer, pub)

	tag3 := "$cl_3"
	if _, err := queuedSvc.SetTag(strconv.FormatInt(inboxID, 10), &tag3, "add"); err != nil {
		t.Fatalf("SetTag(queued) failed: %v", err)
	}
	pending1, err := db.ListPendingGmailSyncQueue(10)
	if err != nil || len(pending1) != 1 {
		t.Fatalf("ListPendingGmailSyncQueue after SetTag = (len=%d, err=%v), want 1", len(pending1), err)
	}
	if pending1[0].GmailMsgID != "gm-dedup-1" {
		t.Errorf("pending1[0].GmailMsgID = %q, want gm-dedup-1", pending1[0].GmailMsgID)
	}

	batchQueued, err := queuedSvc.BatchUpdateTags(BatchUpdateTagsRequest{
		MessageIDs: []string{"gmail-dedup@kernel.org"},
		AddTags:    []string{"$cl_4"},
		RemoveTags: []string{"$cl_3"},
		Scope:      "message",
	})
	if err != nil {
		t.Fatalf("BatchUpdateTags(queued) failed: %v", err)
	}
	if batchQueued.UpdatedCount != 3 || batchQueued.IMAPSyncQueuedCount != 1 {
		t.Fatalf("batchQueued counts = (updated:%d queued:%d), want (3, 1)", batchQueued.UpdatedCount, batchQueued.IMAPSyncQueuedCount)
	}
	queuedTrueCount := 0
	for _, r := range batchQueued.Results {
		if r.IMAPSyncQueued {
			queuedTrueCount++
		}
	}
	if queuedTrueCount != 1 {
		t.Errorf("batchQueued queuedTrueCount = %d, want 1", queuedTrueCount)
	}

	pending2, err := db.ListPendingGmailSyncQueue(10)
	if err != nil || len(pending2) != 2 {
		t.Fatalf("ListPendingGmailSyncQueue after BatchUpdateTags = (len=%d, err=%v), want 2", len(pending2), err)
	}
	if err := db.MarkGmailSyncQueueDone(pending2[1].ID); err != nil {
		t.Fatalf("MarkGmailSyncQueueDone failed: %v", err)
	}

	// Verify mixed IMAP + Gmail thread copies queue one Gmail job and one IMAP job.
	ms := mailstore.New(db, md)
	imapRaw := "From: Kernel Developer <dev@kernel.org>\n" +
		"Subject: Re: [PATCH] gmail sync test\n" +
		"Message-ID: <imap-reply@kernel.org>\n" +
		"In-Reply-To: <gmail-dedup@kernel.org>\n" +
		"Date: Mon, 1 Jan 2026 01:00:00 +0000\n\nReply body\n"
	if _, _, err := ms.StoreAndIndex("INBOX", true, []byte(imapRaw), "", 88); err != nil {
		t.Fatalf("StoreAndIndex(INBOX) failed: %v", err)
	}
	mixedBatch, err := queuedSvc.BatchUpdateTags(BatchUpdateTagsRequest{
		MessageIDs: []string{"imap-reply@kernel.org"},
		AddTags:    []string{"$cl_5"},
		Scope:      "thread",
	})
	if err != nil {
		t.Fatalf("BatchUpdateTags(mixed thread) failed: %v", err)
	}
	if mixedBatch.IMAPSyncQueuedCount != 2 {
		t.Errorf("mixedBatch.IMAPSyncQueuedCount = %d, want 2 (1 Gmail + 1 IMAP)", mixedBatch.IMAPSyncQueuedCount)
	}
	imapPending, err := db.CountPendingIMAPSyncQueue()
	if err != nil || imapPending != 1 {
		t.Errorf("CountPendingIMAPSyncQueue = (%d, %v), want (1, nil)", imapPending, err)
	}
}

func TestNormalizeMailSenderAndTypedNilSafety(t *testing.T) {
	var nilSMTP *smtp.Client
	if got := NormalizeMailSender(nil); got != nil {
		t.Errorf("NormalizeMailSender(nil) = %v, want nil", got)
	}
	if got := NormalizeMailSender(nilSMTP); got != nil {
		t.Errorf("NormalizeMailSender((*smtp.Client)(nil)) = %#v, want nil", got)
	}

	_, db, md, _, pub := setupMessageServiceTestEnv(t)
	cfg := config.NewDefaultConfig()
	draftSvc := NewDraftService(cfg, db, md, nil, nilSMTP, nil, nil, pub)
	_, err := draftSvc.SendMessage(SendMessageRequest{
		To:      "dev@example.com",
		Subject: "Typed nil test",
		Body:    "Body",
	})
	if !errors.Is(err, ErrSMTPNotConfigured) {
		t.Errorf("DraftService.SendMessage with typed-nil *smtp.Client err = %v, want ErrSMTPNotConfigured", err)
	}
	draftSvc.SetSMTP(nilSMTP)
	if draftSvc.smtpClient() != nil {
		t.Errorf("draftSvc.smtpClient() after SetSMTP(typed-nil) = %#v, want nil", draftSvc.smtpClient())
	}
}

func TestCoordinatorHydratesLegacyIMAPRowViaGmailWhenMigrated(t *testing.T) {
	_, db, md, _, pub := setupMessageServiceTestEnv(t)
	cfg := config.NewDefaultConfig()
	cfg.IMAP.Enabled = false
	cfg.Gmail.Enabled = true
	cfg.Gmail.SyncLabels = []string{"kernel.org/dev"}

	folder, err := db.GetOrCreateProviderFolder("kernel.org/dev", constants.SyncProviderIMAP, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder failed: %v", err)
	}
	uid := uint32(55)
	msgID, err := db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:  folder.ID,
		IMAPUID:   &uid,
		MessageID: "legacy-imap-55@kernel.org",
		FromName:  "Kernel Developer",
		FromAddr:  "dev@kernel.org",
		Subject:   "Legacy IMAP message in migrated Gmail folder",
		Date:      "Tue, 30 Dec 2026 12:00:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary failed: %v", err)
	}

	gmailMock := &mockGmailBackend{
		hydrateFn: func(folderName string, folderID int64, gmailMsgID string, messageDBID int64) (*database.Message, error) {
			if gmailMsgID != "rfc:legacy-imap-55@kernel.org" {
				return nil, fmt.Errorf("unexpected gmailMsgID %q", gmailMsgID)
			}
			if err := db.SetMessageGmailIDs(messageDBID, "gm-resolved-55", "gt-55"); err != nil {
				return nil, err
			}
			if err := db.HydrateMessageBody(messageDBID, "", "Hydrated via Gmail rfc822msgid fallback", false); err != nil {
				return nil, err
			}
			return db.GetMessageByID(messageDBID)
		},
	}

	coord := NewMultiProviderCoordinator(cfg, db, nil, gmailMock)
	svc := NewMessageService(cfg, db, md, nil, nil, pub)
	svc.SetRemoteHydrator(coord)

	detail, err := svc.GetMessageDetail(fmt.Sprintf("%d", msgID), nil, nil)
	if err != nil {
		t.Fatalf("GetMessageDetail() error = %v", err)
	}
	if detail.HydrationError != "" {
		t.Fatalf("detail.HydrationError = %q, want empty", detail.HydrationError)
	}
	if detail.Message.BodyPlain != "Hydrated via Gmail rfc822msgid fallback" {
		t.Errorf("detail.Message.BodyPlain = %q, want %q", detail.Message.BodyPlain, "Hydrated via Gmail rfc822msgid fallback")
	}
	if detail.Message.GmailMsgID != "gm-resolved-55" || detail.Message.IMAPUID != nil {
		t.Errorf("reconciled IDs = (gmail=%q, imap_uid=%v), want (gm-resolved-55, nil)", detail.Message.GmailMsgID, detail.Message.IMAPUID)
	}
}
