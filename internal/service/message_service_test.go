package service

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

type recordedIMAPCall struct {
	op         string
	emailID    int64
	folderID   int64
	folderName string
	imapUID    uint32
	flagVal    bool
	addTags    []string
	removeTags []string
}

type recordingIMAPSyncer struct {
	calls []recordedIMAPCall
}

func (r *recordingIMAPSyncer) MarkMessageRead(folderName string, imapUID uint32, isRead bool) error {
	r.calls = append(r.calls, recordedIMAPCall{
		op:         "read",
		folderName: folderName,
		imapUID:    imapUID,
		flagVal:    isRead,
	})
	return nil
}

func (r *recordingIMAPSyncer) MarkMessageReplied(folderName string, imapUID uint32, isReplied bool) error {
	r.calls = append(r.calls, recordedIMAPCall{
		op:         "replied",
		folderName: folderName,
		imapUID:    imapUID,
		flagVal:    isReplied,
	})
	return nil
}

func (r *recordingIMAPSyncer) UpdateMessageCustomTags(emailID, folderID int64, folderName string, imapUID uint32, addTags, removeTags []string) error {
	r.calls = append(r.calls, recordedIMAPCall{
		op:         "tags",
		emailID:    emailID,
		folderID:   folderID,
		folderName: folderName,
		imapUID:    imapUID,
		addTags:    append([]string(nil), addTags...),
		removeTags: append([]string(nil), removeTags...),
	})
	return nil
}

func setupMessageServiceTestEnv(t *testing.T) (*config.Config, *database.Database, *maildir.MaildirStore, *mailstore.Store, *recordingEventPublisher) {
	t.Helper()
	tmpDir := t.TempDir()
	cfg := config.NewDefaultConfig()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	md := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	ms := mailstore.New(db, md)
	return cfg, db, md, ms, &recordingEventPublisher{}
}

func mustGetMessageByID(t *testing.T, db *database.Database, id int64) *database.Message {
	t.Helper()
	msg, err := db.GetMessageByID(id)
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID(%d) = (%v, %v), want non-nil message", id, msg, err)
	}
	return msg
}

func TestMessageServiceReadAndCrossFolderRepliedPropagation(t *testing.T) {
	cfg, db, md, ms, pub := setupMessageServiceTestEnv(t)
	syncer := &recordingIMAPSyncer{}
	svc := NewMessageService(cfg, db, md, nil, syncer, pub)

	rawEmail := "From: Kernel Developer <dev@kernel.org>\n" +
		"Subject: [PATCH] kernel/test: sample\n" +
		"Message-ID: <shared-copy@kernel.org>\n" +
		"Date: Mon, 1 Jan 2026 00:00:00 +0000\n\n" +
		"Patch body line 1\n"

	inboxID, _, err := ms.StoreAndIndex("INBOX", true, []byte(rawEmail), "", 101)
	if err != nil {
		t.Fatalf("StoreAndIndex INBOX failed: %v", err)
	}
	todoID, _, err := ms.StoreAndIndex(constants.FolderTODO, false, []byte(rawEmail), "S")
	if err != nil {
		t.Fatalf("StoreAndIndex TODO failed: %v", err)
	}
	draftID, _, err := ms.StoreAndIndex(constants.FolderDrafts, false, []byte(rawEmail), "SD")
	if err != nil {
		t.Fatalf("StoreAndIndex Drafts failed: %v", err)
	}

	// SetRead on INBOX message updates DB, Maildir, IMAPSyncer, and SSE
	resRead, err := svc.SetRead(strconv.FormatInt(inboxID, 10), true)
	if err != nil {
		t.Fatalf("SetRead error = %v, want nil", err)
	}
	if !resRead.IsRead || resRead.MessageDBID != inboxID {
		t.Fatalf("SetRead = %+v, want IsRead=true MessageDBID=%d", resRead, inboxID)
	}

	inboxMsg := mustGetMessageByID(t, db, inboxID)
	if !inboxMsg.IsRead || !strings.Contains(inboxMsg.Flags, `\Seen`) {
		t.Errorf("inboxMsg after SetRead = (IsRead:%v Flags:%q), want IsRead=true with \\Seen", inboxMsg.IsRead, inboxMsg.Flags)
	}

	// SetReplied on INBOX updates INBOX + TODO, skips Drafts, emits IMAP & SSE
	pub.events = nil
	syncer.calls = nil
	resReplied, err := svc.SetReplied(strconv.FormatInt(inboxID, 10), true)
	if err != nil {
		t.Fatalf("SetReplied error = %v, want nil", err)
	}
	if !resReplied.IsReplied {
		t.Fatalf("SetReplied = %+v, want IsReplied=true", resReplied)
	}

	inboxAfter := mustGetMessageByID(t, db, inboxID)
	todoAfter := mustGetMessageByID(t, db, todoID)
	draftAfter := mustGetMessageByID(t, db, draftID)
	if !inboxAfter.IsReplied || !todoAfter.IsReplied {
		t.Errorf("replied flags = (inbox:%v todo:%v), want both true", inboxAfter.IsReplied, todoAfter.IsReplied)
	}
	if draftAfter.IsReplied {
		t.Errorf("draftAfter.IsReplied = true, want false (Drafts skipped)")
	}
	if len(syncer.calls) != 1 || syncer.calls[0].op != "replied" || syncer.calls[0].imapUID != 101 {
		t.Errorf("syncer.calls = %+v, want 1 replied call for UID 101", syncer.calls)
	}
	if len(pub.events) != 2 {
		t.Errorf("len(pub.events) = %d, want 2 (INBOX and TODO)", len(pub.events))
	}
}

func TestMessageServiceMultiTagPropagationAndBatchQueue(t *testing.T) {
	cfg, db, md, ms, pub := setupMessageServiceTestEnv(t)
	queuedSyncer := NewQueuedIMAPSyncer(db)
	svc := NewMessageService(cfg, db, md, nil, queuedSyncer, pub)

	rawEmail := "From: Kernel Developer <dev@kernel.org>\n" +
		"Subject: [PATCH] trace: tag test\n" +
		"Message-ID: <tag-copy@kernel.org>\n" +
		"Date: Mon, 1 Jan 2026 00:00:00 +0000\n\n" +
		"Tag body\n"

	inboxID, _, err := ms.StoreAndIndex("INBOX", true, []byte(rawEmail), `\Seen`, 202)
	if err != nil {
		t.Fatalf("StoreAndIndex INBOX failed: %v", err)
	}
	b4ID, _, err := ms.StoreAndIndex(constants.FolderB4Imports, false, []byte(rawEmail), "S")
	if err != nil {
		t.Fatalf("StoreAndIndex b4-imports failed: %v", err)
	}

	// 1. Toggle $cl_1 via SetTag across copies and verify imap_sync_queue entry
	tag := "$cl_1"
	tagRes, err := svc.SetTag("tag-copy@kernel.org", &tag, "")
	if err != nil {
		t.Fatalf("SetTag error = %v, want nil", err)
	}
	if tagRes.TagKey == nil || *tagRes.TagKey != "$cl_1" || len(tagRes.Tags) != 1 {
		t.Fatalf("SetTag = %+v, want TagKey=$cl_1 len(Tags)=1", tagRes)
	}

	b4After := mustGetMessageByID(t, db, b4ID)
	if !strings.Contains(b4After.Flags, "$cl_1") {
		t.Errorf("b4After.Flags = %q, want $cl_1 propagated", b4After.Flags)
	}
	inboxAfter := mustGetMessageByID(t, db, inboxID)
	if !strings.Contains(inboxAfter.Flags, "$cl_1") {
		t.Errorf("inboxAfter.Flags = %q, want $cl_1", inboxAfter.Flags)
	}

	pending, err := db.CountPendingIMAPSyncQueue()
	if err != nil || pending != 1 {
		t.Fatalf("CountPendingIMAPSyncQueue = (%d, %v), want (1, nil)", pending, err)
	}

	// 2. Calling SetTag with action="add" retains an existing custom tag even when unconfigured.
	customTag := "UnconfiguredTag"
	addRes, err := svc.SetTag(strconv.FormatInt(b4ID, 10), &customTag, "add")
	if err != nil {
		t.Fatalf("SetTag(add customTag) error = %v, want nil", err)
	}
	if !strings.Contains(addRes.Flags, "UnconfiguredTag") {
		t.Errorf("addRes.Flags = %q, want UnconfiguredTag retained", addRes.Flags)
	}
	idempAddRes, err := svc.SetTag(strconv.FormatInt(b4ID, 10), &customTag, "add")
	if err != nil || !strings.Contains(idempAddRes.Flags, "UnconfiguredTag") {
		t.Errorf("idempotent SetTag(add customTag) = (%+v, %v), want UnconfiguredTag retained", idempAddRes, err)
	}

	// 3. BatchUpdateTags adds $cl_2 and removes $cl_1 across copies atomically
	batchRes, err := svc.BatchUpdateTags(BatchUpdateTagsRequest{
		MessageIDs: []string{"tag-copy@kernel.org"},
		AddTags:    []string{"$cl_2"},
		RemoveTags: []string{"$cl_1"},
		Scope:      "message",
	})
	if err != nil {
		t.Fatalf("BatchUpdateTags error = %v, want nil", err)
	}
	if batchRes.UpdatedCount != 2 || batchRes.IMAPSyncQueuedCount != 1 {
		t.Errorf("batchRes counts = (updated:%d queued:%d), want (2, 1)", batchRes.UpdatedCount, batchRes.IMAPSyncQueuedCount)
	}
	// Step 1 enqueued 1 job ($cl_1), step 2 enqueued 1 job (UnconfiguredTag propagated to INBOX),
	// and step 3 enqueued 1 job ($cl_2/-$cl_1), totaling 3 pending jobs.
	pendingAfter, err := db.CountPendingIMAPSyncQueue()
	if err != nil || pendingAfter != 3 {
		t.Errorf("CountPendingIMAPSyncQueue = (%d, %v), want (3, nil)", pendingAfter, err)
	}

	// 4. ListMessages and Search return non-nil slices with attached Tags
	msgs, err := svc.ListMessages(nil, 10, 0, "date", "desc", false)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("ListMessages = (len %d, %v), want 2", len(msgs), err)
	}
	if len(msgs[0].Tags) != 1 || msgs[0].Tags[0].Key != "$cl_2" {
		t.Errorf("msgs[0].Tags = %+v, want $cl_2", msgs[0].Tags)
	}

	searchRes, err := svc.Search("tag test", 10)
	if err != nil || len(searchRes) == 0 || len(searchRes[0].Tags) != 1 || searchRes[0].Tags[0].Key != "$cl_2" {
		t.Errorf("Search = (%+v, %v), want match with $cl_2 tag", searchRes, err)
	}

	// 5. DeleteMessage removes DB row
	if _, err := svc.DeleteMessage(strconv.FormatInt(inboxID, 10)); err != nil {
		t.Fatalf("DeleteMessage(%d) error = %v, want nil", inboxID, err)
	}
	if _, err := svc.ResolveMessageNoHydrate(strconv.FormatInt(inboxID, 10)); !errors.Is(err, ErrMessageNotFound) {
		t.Errorf("ResolveMessageNoHydrate(%d) after delete err = %v, want ErrMessageNotFound", inboxID, err)
	}

	// 6. When using NoOpIMAPSyncer, BatchUpdateTags keeps IMAPSyncQueued=false cleanly.
	svc.SetIMAP(nil, NoOpIMAPSyncer{})
	b4NoOpRes, err := svc.BatchUpdateTags(BatchUpdateTagsRequest{
		MessageIDs: []string{strconv.FormatInt(b4ID, 10)},
		AddTags:    []string{"$cl_3"},
		Scope:      "message",
	})
	if err != nil || b4NoOpRes.IMAPSyncQueuedCount != 0 || b4NoOpRes.Results[0].IMAPSyncQueued {
		t.Errorf("NoOp BatchUpdateTags = (%+v, %v), want IMAPSyncQueuedCount=0 and per-item IMAPSyncQueued=false", b4NoOpRes, err)
	}
}

func TestMessageServiceHydrateAndValidationGuards(t *testing.T) {
	cfg, db, md, ms, pub := setupMessageServiceTestEnv(t)
	svc := NewMessageService(cfg, db, md, nil, nil, pub)

	rawEmail := "From: Kernel Developer <dev@kernel.org>\n" +
		"Subject: Hydrate Disk Test\n" +
		"Message-ID: <hydrate-disk@kernel.org>\n" +
		"Date: Mon, 1 Jan 2026 00:00:00 +0000\n\n" +
		"Hydrated body from disk\n"

	id, _, err := ms.StoreAndIndex("b4-imports", false, []byte(rawEmail), "S")
	if err != nil {
		t.Fatalf("StoreAndIndex failed: %v", err)
	}
	if err := db.UpdateMessageSubjectAndBody(id, "Hydrate Disk Test", ""); err != nil {
		t.Fatalf("clear body failed: %v", err)
	}

	msg, err := svc.ResolveAndHydrateFromDisk("hydrate-disk@kernel.org")
	if err != nil || !strings.Contains(msg.BodyPlain, "Hydrated body from disk") {
		t.Fatalf("ResolveAndHydrateFromDisk = (%+v, %v), want hydrated body", msg, err)
	}

	// Empty ID sentinel and nil-receiver EnsureHydrated safety
	if _, err := svc.ResolveMessageNoHydrate("   "); !errors.Is(err, ErrEmptyMessageID) {
		t.Errorf("ResolveMessageNoHydrate(blank) err = %v, want ErrEmptyMessageID", err)
	}
	var nilSvc *MessageService
	var uid uint32 = 42
	if got := nilSvc.EnsureHydrated(&database.Message{IMAPUID: &uid}); got == nil || got.IMAPUID == nil || *got.IMAPUID != 42 {
		t.Errorf("(*MessageService)(nil).EnsureHydrated = %+v, want unchanged message", got)
	}

	// Non-nil empty Search result
	emptySearch, err := svc.Search("nonexistent_token_xyz", 10)
	if err != nil || emptySearch == nil || len(emptySearch) != 0 {
		t.Fatalf("Search(empty) = (%#v, %v), want non-nil empty slice", emptySearch, err)
	}

	// Validation errors map to InvalidParamsError
	_, err = svc.BatchUpdateTags(BatchUpdateTagsRequest{
		MessageIDs:     []string{"hydrate-disk@kernel.org"},
		AddTags:        []string{"$cl_1"},
		ReplaceTags:    []string{"$cl_2"},
		HasReplaceTags: true,
	})
	var inv *InvalidParamsError
	if !errors.As(err, &inv) {
		t.Errorf("BatchUpdateTags(replace+add) err = %T (%v), want *InvalidParamsError", err, err)
	}

	// Nil / uninitialized DB guards
	uninitSvc := NewMessageService(cfg, &database.Database{}, md, nil, nil, nil)
	if _, err := uninitSvc.ListMessages(nil, 10, 0, "date", "desc", true); !errors.Is(err, ErrDatabaseNotInitialized) {
		t.Errorf("uninit ListMessages err = %v, want ErrDatabaseNotInitialized", err)
	}
	if _, err := uninitSvc.Search("test", 10); !errors.Is(err, ErrDatabaseNotInitialized) {
		t.Errorf("uninit Search err = %v, want ErrDatabaseNotInitialized", err)
	}
}

func TestMessageServiceDetailAttachmentAndRawHeaders(t *testing.T) {
	cfg, db, md, ms, _ := setupMessageServiceTestEnv(t)

	folder, err := db.GetOrCreateFolder("INBOX", false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder failed: %v", err)
	}

	rawMultipart := strings.Join([]string{
		"From: Kernel Developer <dev@kernel.org>",
		"To: linux-kernel@vger.kernel.org",
		"Subject: [PATCH] ftrace: sample attachment test",
		"Message-ID: <detail-svc-1@kernel.org>",
		"MIME-Version: 1.0",
		"Content-Type: multipart/mixed; boundary=\"bnd123\"",
		"",
		"--bnd123",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Summary body",
		"---",
		" kernel/trace/ftrace.c | 2 +-",
		" 1 file changed, 1 insertion(+), 1 deletion(-)",
		"",
		"diff --git a/kernel/trace/ftrace.c b/kernel/trace/ftrace.c",
		"--- a/kernel/trace/ftrace.c",
		"+++ b/kernel/trace/ftrace.c",
		"@@ -1 +1 @@",
		"-old",
		"+new",
		"",
		"--bnd123",
		"Content-Type: text/plain; name=\"trace.log\"",
		"Content-Disposition: attachment; filename=\"trace.log\"",
		"",
		"sample log bytes",
		"--bnd123--",
		"",
	}, "\r\n")

	diskPath, err := md.AddMessage("INBOX", []byte(rawMultipart), "")
	if err != nil {
		t.Fatalf("AddMessage failed: %v", err)
	}
	msgID, err := ms.IndexEmailFile(folder.ID, diskPath)
	if err != nil {
		t.Fatalf("IndexEmailFile failed: %v", err)
	}

	svc := NewMessageService(cfg, db, md, nil, nil, nil)
	cmtSvc := NewCommentService(db, nil)

	if _, err := cmtSvc.SaveComment(&database.PatchComment{
		MessageID: "detail-svc-1@kernel.org",
		FilePath:  "kernel/trace/ftrace.c",
		LineNo:    1,
		Side:      "new",
		Text:      "Looks clean",
	}); err != nil {
		t.Fatalf("SaveComment failed: %v", err)
	}

	gotID, ok := svc.LookupLocalMessageID("detail-svc-1@kernel.org")
	if !ok || gotID != msgID {
		t.Fatalf("LookupLocalMessageID = (%d, %v), want (%d, true)", gotID, ok, msgID)
	}

	detail, err := svc.GetMessageDetail(strconv.FormatInt(msgID, 10), cmtSvc, nil)
	if err != nil {
		t.Fatalf("GetMessageDetail failed: %v", err)
	}
	if detail.Message == nil || detail.Message.ID != msgID {
		t.Fatalf("detail.Message = %+v, want ID %d", detail.Message, msgID)
	}
	if len(detail.Attachments) != 1 || detail.Attachments[0].FileName != "trace.log" {
		t.Fatalf("detail.Attachments = %+v, want 1 attachment named trace.log", detail.Attachments)
	}
	if detail.Patch == nil || !detail.Patch.IsPatch {
		t.Fatalf("detail.Patch = %+v, want parsed IsPatch=true", detail.Patch)
	}
	if len(detail.Comments) != 1 || detail.Comments[0].Text != "Looks clean" {
		t.Fatalf("detail.Comments = %+v, want 1 comment", detail.Comments)
	}
	wantLoreURL := "https://lore.kernel.org/r/detail-svc-1@kernel.org"
	if detail.LoreURL != wantLoreURL {
		t.Errorf("detail.LoreURL = %q, want %q", detail.LoreURL, wantLoreURL)
	}

	att, err := svc.GetAttachment(strconv.FormatInt(msgID, 10), 0)
	if err != nil {
		t.Fatalf("GetAttachment(0) failed: %v", err)
	}
	if att.FileName != "trace.log" || string(att.Payload) != "sample log bytes" {
		t.Errorf("GetAttachment(0) = (%q, %q), want (trace.log, sample log bytes)", att.FileName, string(att.Payload))
	}
	if _, err := svc.GetAttachment(strconv.FormatInt(msgID, 10), 99); !errors.Is(err, ErrAttachmentOutOfBounds) {
		t.Errorf("GetAttachment(99) err = %v, want ErrAttachmentOutOfBounds", err)
	}
	if _, err := svc.GetAttachment(strconv.FormatInt(msgID, 10), -1); !errors.Is(err, ErrAttachmentOutOfBounds) {
		t.Errorf("GetAttachment(-1) err = %v, want ErrAttachmentOutOfBounds", err)
	}

	hdrs, err := svc.GetRawHeaders("detail-svc-1@kernel.org")
	if err != nil {
		t.Fatalf("GetRawHeaders failed: %v", err)
	}
	if hdrs.MessageID != "<detail-svc-1@kernel.org>" || !strings.Contains(hdrs.RawHeaders, "MIME-Version: 1.0") {
		t.Errorf("GetRawHeaders = %+v, want wrapped Message-ID and MIME-Version header", hdrs)
	}

	// Verify DB-only fallback (no FilePath on disk): synthesized headers & ErrMessageFileMissing.
	noFileID, err := db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:  folder.ID,
		MessageID: "no-file-hdr@kernel.org",
		FromName:  "Kernel Developer",
		FromAddr:  "dev@kernel.org",
		ToAddr:    "linux-kernel@vger.kernel.org",
		Subject:   "No backing file",
		Date:      "Mon, 1 Jan 2026 00:00:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary failed: %v", err)
	}
	if _, err := svc.GetAttachment(strconv.FormatInt(noFileID, 10), 0); !errors.Is(err, ErrMessageFileMissing) {
		t.Errorf("GetAttachment(no file) err = %v, want ErrMessageFileMissing", err)
	}
	synthHdrs, err := svc.GetRawHeaders("no-file-hdr@kernel.org")
	if err != nil {
		t.Fatalf("GetRawHeaders(no file) failed: %v", err)
	}
	if !strings.Contains(synthHdrs.RawHeaders, "Subject: No backing file") {
		t.Errorf("synthesized RawHeaders = %q, want Subject: No backing file", synthHdrs.RawHeaders)
	}
}

type mockIMAPBodyFetcher struct {
	calls int
	fn    func(folderName string, folderID int64, imapUID uint32, messageDBID int64) (*database.Message, error)
}

func (m *mockIMAPBodyFetcher) FetchAndHydrateMessage(folderName string, folderID int64, imapUID uint32, messageDBID int64) (*database.Message, error) {
	m.calls++
	if m.fn != nil {
		return m.fn(folderName, folderID, imapUID, messageDBID)
	}
	return nil, errors.New("unexpected fetch")
}

func TestMessageServiceHydrateFromIMAP(t *testing.T) {
	cfg, db, md, _, pub := setupMessageServiceTestEnv(t)
	svc := NewMessageService(cfg, db, md, nil, nil, pub)

	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder failed: %v", err)
	}

	var uid uint32 = 501
	msgID, err := db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:  folder.ID,
		IMAPUID:   &uid,
		MessageID: "hydrate-imap-1@kernel.org",
		FromName:  "Kernel Developer",
		FromAddr:  "dev@kernel.org",
		Subject:   "Needs IMAP body",
		Date:      "Mon, 1 Jan 2026 00:00:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary failed: %v", err)
	}

	msg, err := db.GetMessageByID(msgID)
	if err != nil {
		t.Fatalf("GetMessageByID failed: %v", err)
	}

	// Without body fetcher configured, HydrateFromIMAP returns an error.
	if svc.HasBodyFetcher() {
		t.Fatalf("HasBodyFetcher() = true, want false before wiring")
	}
	if _, fetched, err := svc.HydrateFromIMAP(msg); err == nil || fetched {
		t.Fatalf("HydrateFromIMAP(no fetcher) = (fetched=%v, err=%v), want error", fetched, err)
	}

	// Local-only message without IMAPUID is a no-op without error.
	localID, err := db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:  folder.ID,
		MessageID: "hydrate-local-only@kernel.org",
		FromName:  "Kernel Developer",
		FromAddr:  "dev@kernel.org",
		Subject:   "Local only",
		Date:      "Mon, 1 Jan 2026 00:00:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(local) failed: %v", err)
	}
	localMsg, err := db.GetMessageByID(localID)
	if err != nil {
		t.Fatalf("GetMessageByID(local) failed: %v", err)
	}
	if _, fetched, err := svc.HydrateFromIMAP(localMsg); err != nil || fetched {
		t.Fatalf("HydrateFromIMAP(no UID) = (fetched=%v, err=%v), want (false, nil)", fetched, err)
	}

	// Wire mock fetcher and verify on-demand hydration succeeds and persists body.
	fetcher := &mockIMAPBodyFetcher{
		fn: func(folderName string, folderID int64, imapUID uint32, messageDBID int64) (*database.Message, error) {
			if folderName != "INBOX" || imapUID != 501 || messageDBID != msgID {
				return nil, fmt.Errorf("unexpected args (%q, %d, %d, %d)", folderName, folderID, imapUID, messageDBID)
			}
			if err := db.HydrateMessageBody(messageDBID, "", "Downloaded from mock IMAP", false); err != nil {
				return nil, err
			}
			return db.GetMessageByID(messageDBID)
		},
	}
	svc.SetBodyFetcher(fetcher)
	if !svc.HasBodyFetcher() {
		t.Fatalf("HasBodyFetcher() = false, want true after SetBodyFetcher")
	}

	hydrated, fetched, err := svc.HydrateFromIMAP(msg)
	if err != nil || !fetched {
		t.Fatalf("HydrateFromIMAP() = (fetched=%v, err=%v), want (true, nil)", fetched, err)
	}
	if hydrated.BodyPlain != "Downloaded from mock IMAP" {
		t.Errorf("hydrated.BodyPlain = %q, want %q", hydrated.BodyPlain, "Downloaded from mock IMAP")
	}
	if fetcher.calls != 1 {
		t.Errorf("fetcher.calls = %d, want 1", fetcher.calls)
	}

	// Second call on already-hydrated message must not invoke fetcher again.
	if _, fetched2, err := svc.HydrateFromIMAP(hydrated); err != nil || fetched2 || fetcher.calls != 1 {
		t.Fatalf("second HydrateFromIMAP() = (fetched=%v, err=%v, calls=%d), want (false, nil, 1)", fetched2, err, fetcher.calls)
	}
}

func TestMessageServiceLocateMessagesAndSelfAddresses(t *testing.T) {
	cfg, db, md, _, _ := setupMessageServiceTestEnv(t)
	cfg.SMTP.FromEmail = "dev@kernel.org"
	cfg.IMAP.Username = "dev-alt@example.com"
	cfg.Patchwork.Email = "alpha@example.com"

	svc := NewMessageService(cfg, db, md, nil, nil, nil)

	gotAddrs := svc.SelfAddresses()
	wantAddrs := []string{"dev@kernel.org", "alpha@example.com", "dev-alt@example.com"}
	if len(gotAddrs) != len(wantAddrs) {
		t.Fatalf("SelfAddresses() = %v, want %v", gotAddrs, wantAddrs)
	}
	for i := range wantAddrs {
		if gotAddrs[i] != wantAddrs[i] {
			t.Errorf("SelfAddresses()[%d] = %q, want %q", i, gotAddrs[i], wantAddrs[i])
		}
	}

	trashFolder, err := db.GetOrCreateFolder("Trash", false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(Trash) failed: %v", err)
	}
	sentFolder, err := db.GetOrCreateFolder("Sent", false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(Sent) failed: %v", err)
	}
	customFolder, err := db.GetOrCreateFolder("linux-trace", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(linux-trace) failed: %v", err)
	}
	inboxFolder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(INBOX) failed: %v", err)
	}

	const sharedMsgID = "locate-multi-1@kernel.org"
	insert := func(folderID int64, msgID, subj string) int64 {
		t.Helper()
		id, iErr := db.UpsertMessage(database.MessageRecord{
			MessageID:      msgID,
			FolderID:       folderID,
			FilePath:       "mock/path",
			Subject:        subj,
			FromName:       "Kernel Developer",
			FromAddr:       "dev@kernel.org",
			ToAddr:         "reviewer@example.com",
			CcAddr:         "list@vger.kernel.org",
			Date:           "Tue, 15 Dec 2026 10:00:00 +0000",
			EpochTimestamp: 1797328800,
			BodyPlain:      "large body text should be omitted in locate response",
		})
		if iErr != nil {
			t.Fatalf("UpsertMessage(%d, %s) failed: %v", folderID, msgID, iErr)
		}
		return id
	}

	trashID := insert(trashFolder.ID, sharedMsgID, "[PATCH] locate test")
	sentID := insert(sentFolder.ID, sharedMsgID, "[PATCH] locate test")
	customID := insert(customFolder.ID, sharedMsgID, "[PATCH] locate test")
	inboxID := insert(inboxFolder.ID, sharedMsgID, "[PATCH] locate test")

	// Locate by Message-ID returns all copies sorted by folder priority: INBOX, linux-trace, Sent, Trash.
	res, err := svc.LocateMessages("<" + sharedMsgID + ">")
	if err != nil {
		t.Fatalf("LocateMessages(msgid) failed: %v", err)
	}
	if res.Kind != "message_id" || res.NormalizedQuery != sharedMsgID {
		t.Errorf("LocateMessages meta = (%q, %q), want (message_id, %q)", res.Kind, res.NormalizedQuery, sharedMsgID)
	}
	if len(res.Matches) != 4 {
		t.Fatalf("LocateMessages(msgid) returned %d matches, want 4", len(res.Matches))
	}
	wantOrder := []int64{inboxID, customID, sentID, trashID}
	for i, wantID := range wantOrder {
		if res.Matches[i].ID != wantID {
			t.Errorf("match[%d].ID = %d (folder=%q), want %d", i, res.Matches[i].ID, res.Matches[i].FolderName, wantID)
		}
		if res.Matches[i].BodyPlain != "" {
			t.Errorf("match[%d].BodyPlain = %q, want empty", i, res.Matches[i].BodyPlain)
		}
	}

	// Locate by Lore URL extracts the Message-ID cleanly.
	loreRes, err := svc.LocateMessages("https://lore.kernel.org/r/" + sharedMsgID + "/T/#u")
	if err != nil {
		t.Fatalf("LocateMessages(lore URL) failed: %v", err)
	}
	if len(loreRes.Matches) != 4 || loreRes.NormalizedQuery != sharedMsgID {
		t.Errorf("LocateMessages(lore URL) = (len=%d, norm=%q), want (4, %q)", len(loreRes.Matches), loreRes.NormalizedQuery, sharedMsgID)
	}

	// Locate by explicit internal DB ID returns only that exact row.
	idRes, err := svc.LocateMessages(fmt.Sprintf("#%d", sentID))
	if err != nil {
		t.Fatalf("LocateMessages(#id) failed: %v", err)
	}
	if idRes.Kind != "id" || len(idRes.Matches) != 1 || idRes.Matches[0].ID != sentID || idRes.Matches[0].FolderName != "Sent" {
		t.Fatalf("LocateMessages(#%d) = %+v, want single Sent match", sentID, idRes)
	}

	// Missing message returns non-nil empty slice.
	missRes, err := svc.LocateMessages("<missing@kernel.org>")
	if err != nil {
		t.Fatalf("LocateMessages(missing) failed: %v", err)
	}
	if missRes.Matches == nil || len(missRes.Matches) != 0 {
		t.Errorf("LocateMessages(missing).Matches = %#v, want non-nil empty slice", missRes.Matches)
	}

	// Blank query returns ErrEmptyMessageID.
	if _, err := svc.LocateMessages("   "); !errors.Is(err, ErrEmptyMessageID) {
		t.Errorf("LocateMessages(blank) err = %v, want ErrEmptyMessageID", err)
	}
}

type mockFailingRemoteHydrator struct {
	err   error
	calls int
}

func (m *mockFailingRemoteHydrator) HydrateRemoteMessage(msg *database.Message) (*database.Message, error) {
	m.calls++
	return nil, m.err
}

func TestGetMessageDetailPropagatesHydrationError(t *testing.T) {
	cfg, db, md, _, _ := setupMessageServiceTestEnv(t)
	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder failed: %v", err)
	}

	uid := uint32(701)
	msgID, err := db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:  folder.ID,
		IMAPUID:   &uid,
		MessageID: "hydrate-err-imap@kernel.org",
		FromName:  "Kernel Developer",
		FromAddr:  "dev@kernel.org",
		Subject:   "IMAP hydration error test",
		Date:      "Tue, 30 Dec 2026 10:00:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary failed: %v", err)
	}

	svc := NewMessageService(cfg, db, md, nil, nil, nil)
	shouldFail := true
	svc.SetBodyFetcher(&mockIMAPBodyFetcher{
		fn: func(folderName string, folderID int64, imapUID uint32, messageDBID int64) (*database.Message, error) {
			if shouldFail {
				return nil, errors.New("IMAP login failed for user dev@example.com: Invalid credentials (Failure)")
			}
			if err := db.HydrateMessageBody(messageDBID, "", "Recovered body from IMAP", false); err != nil {
				return nil, err
			}
			return db.GetMessageByID(messageDBID)
		},
	})

	detail, err := svc.GetMessageDetail(fmt.Sprintf("%d", msgID), nil, nil)
	if err != nil {
		t.Fatalf("GetMessageDetail() returned unexpected error: %v", err)
	}
	if detail.HydrationError == "" || !strings.Contains(detail.HydrationError, "Invalid credentials") {
		t.Errorf("detail.HydrationError = %q, want substring %q", detail.HydrationError, "Invalid credentials")
	}
	if detail.Message.BodyPlain != "" {
		t.Errorf("detail.Message.BodyPlain = %q, want empty on failed hydration", detail.Message.BodyPlain)
	}

	// Once credentials recover, retrying GetMessageDetail hydrates the body and clears HydrationError.
	shouldFail = false
	detailOK, err := svc.GetMessageDetail(fmt.Sprintf("%d", msgID), nil, nil)
	if err != nil {
		t.Fatalf("GetMessageDetail(retry) returned unexpected error: %v", err)
	}
	if detailOK.HydrationError != "" {
		t.Errorf("detailOK.HydrationError = %q, want empty after recovery", detailOK.HydrationError)
	}
	if detailOK.Message.BodyPlain != "Recovered body from IMAP" {
		t.Errorf("detailOK.Message.BodyPlain = %q, want %q", detailOK.Message.BodyPlain, "Recovered body from IMAP")
	}

	// Also verify Gmail RemoteMessageHydrator error propagation.
	gmailFolder, err := db.GetOrCreateFolder("Gmail-INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(Gmail-INBOX) failed: %v", err)
	}
	gmailRowID, err := db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:   gmailFolder.ID,
		GmailMsgID: "gm-err-1",
		MessageID:  "hydrate-err-gmail@kernel.org",
		FromName:   "Kernel Developer",
		FromAddr:   "dev@kernel.org",
		Subject:    "Gmail hydration error test",
		Date:       "Tue, 30 Dec 2026 10:05:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(gmail) failed: %v", err)
	}
	hydrator := &mockFailingRemoteHydrator{err: errors.New("gmail OAuth token expired")}
	svc.SetRemoteHydrator(hydrator)

	gmailDetail, err := svc.GetMessageDetail(fmt.Sprintf("%d", gmailRowID), nil, nil)
	if err != nil {
		t.Fatalf("GetMessageDetail(gmail) returned unexpected error: %v", err)
	}
	if hydrator.calls != 1 {
		t.Errorf("hydrator.calls = %d, want 1", hydrator.calls)
	}
	if !strings.Contains(gmailDetail.HydrationError, "gmail OAuth token expired") {
		t.Errorf("gmailDetail.HydrationError = %q, want substring %q", gmailDetail.HydrationError, "gmail OAuth token expired")
	}
}
