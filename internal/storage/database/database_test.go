package database

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"undined-go/internal/constants"
	"undined-go/internal/storage/maildir"
)

// TestLegacySchemaMigration verifies Rule 2:
// Starts with a legacy database schema lacking new columns and single UNIQUE(message_id) constraint,
// and verifies clean upgrade without error.
func TestLegacySchemaMigration(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "legacy_undined.db")

	// 1. Create a legacy database without imap_uid, flags, review_commit_id, has_notes, is_replied
	// and with single-column UNIQUE(message_id)
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("failed to open raw sqlite: %v", err)
	}

	legacyDDL := `
	CREATE TABLE folders (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL,
		last_synced_uid INTEGER DEFAULT 0,
		sync_enabled BOOLEAN DEFAULT 1
	);

	CREATE TABLE messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		message_id TEXT UNIQUE NOT NULL,
		folder_id INTEGER NOT NULL REFERENCES folders(id),
		file_path TEXT NOT NULL,
		subject TEXT,
		from_name TEXT,
		from_addr TEXT,
		to_addr TEXT,
		cc_addr TEXT,
		date TEXT,
		epoch_timestamp INTEGER,
		in_reply_to TEXT,
		references_header TEXT,
		body_plain TEXT,
		is_patch BOOLEAN DEFAULT 0,
		is_read BOOLEAN DEFAULT 0,
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	);

	INSERT INTO folders (id, name) VALUES (1, 'INBOX'), (2, 'Outbox');
	INSERT INTO messages (id, message_id, folder_id, file_path, subject, from_addr, body_plain)
	VALUES (1, 'legacy-1@kernel.org', 1, '/tmp/legacy-1.eml', 'Legacy Subject', 'dev@kernel.org', 'Legacy body content');
	`
	if _, err := rawDB.Exec(legacyDDL); err != nil {
		t.Fatalf("failed to initialize legacy schema: %v", err)
	}
	rawDB.Close()

	// 2. Open via NewDatabase, which runs safe migrations
	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase failed on legacy database: %v", err)
	}
	defer db.Close()

	// 3. Verify legacy message was migrated
	m, err := db.GetMessageByID(1)
	if err != nil {
		t.Fatalf("failed to fetch migrated message: %v", err)
	}
	if m.MessageID != "legacy-1@kernel.org" {
		t.Errorf("unexpected message_id: %s", m.MessageID)
	}
	if m.Subject != "Legacy Subject" {
		t.Errorf("unexpected subject: %s", m.Subject)
	}

	// 4. Verify new columns exist and can be updated
	if err := db.SetMessageFlags(1, "S"); err != nil {
		t.Errorf("failed to set flags on migrated table: %v", err)
	}
	if err := db.SetMessageReplied(1, true); err != nil {
		t.Errorf("failed to set is_replied on migrated table: %v", err)
	}
	if err := db.SetMessageNotes(1, true); err != nil {
		t.Errorf("failed to set has_notes on migrated table: %v", err)
	}
	if err := db.SetMessageReviewCommit("legacy-1@kernel.org", "abcdef123456"); err != nil {
		t.Errorf("failed to set review commit: %v", err)
	}
	if err := db.SetMessageIsPatch(1, true); err != nil {
		t.Errorf("failed to set is_patch: %v", err)
	}
	m, _ = db.GetMessageByID(1)
	if !m.IsPatch {
		t.Errorf("expected is_patch to be true")
	}
	if err := db.SetMessageIsPatch(1, false); err != nil {
		t.Errorf("failed to reset is_patch: %v", err)
	}
	m, _ = db.GetMessageByID(1)
	if m.IsPatch {
		t.Errorf("expected is_patch to be false")
	}

	// 5. Verify Outbox migrated to TODO
	outboxFolder, _ := db.GetFolderByName(constants.FolderOutbox)
	if outboxFolder != nil {
		t.Errorf("expected Outbox to be migrated, but still found")
	}
	todoFolder, err := db.GetFolderByName(constants.FolderTODO)
	if err != nil || todoFolder == nil {
		t.Errorf("expected TODO folder to exist after Outbox migration")
	}

	// 6. Verify composite unique constraint allows same message_id in a different folder
	folder2, _ := db.GetOrCreateFolder("b4-imports", false)
	_, err = db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, file_path, subject, from_addr, body_plain)
		VALUES ('legacy-1@kernel.org', ?, '/tmp/legacy-copy.eml', 'Copy in b4', 'dev@kernel.org', 'Copy');
	`, folder2.ID)
	if err != nil {
		t.Errorf("expected composite unique constraint to allow same message_id in different folder: %v", err)
	}
}

func TestDatabaseIndexingAndSearch(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_undined.db")

	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to create database: %v", err)
	}
	defer db.Close()

	// 1. Create a test email in maildir
	store := maildir.NewMaildirStore(tmpDir)
	raw := `From: "Kernel Developer" <dev@example.com>
To: linux-trace-kernel@vger.kernel.org
Subject: [PATCH] ftrace: tracepoint kprobe optimization
Date: Mon, 12 Oct 2026 10:00:00 +0900
Message-ID: <patch-1234@kernel.org>
Content-Type: text/plain; charset=utf-8

This patch optimizes tracepoint handling for kprobes.
It significantly reduces instruction cache misses.
---
diff --git a/kernel/trace/trace_kprobe.c b/kernel/trace/trace_kprobe.c
`
	msgPath, err := store.AddMessage("b4-imports", []byte(raw), constants.FlagSeen)
	if err != nil {
		t.Fatalf("failed to add message to maildir: %v", err)
	}

	folder, err := db.GetFolderByName("b4-imports")
	if err != nil {
		t.Fatalf("failed to get folder: %v", err)
	}

	// 2. Index file
	id, err := db.IndexEmailFile(folder.ID, msgPath)
	if err != nil {
		t.Fatalf("failed to index email file: %v", err)
	}

	msg, err := db.GetMessageByID(id)
	if err != nil {
		t.Fatalf("failed to get message by id: %v", err)
	}
	if msg.Subject != "[PATCH] ftrace: tracepoint kprobe optimization" {
		t.Errorf("unexpected subject: %s", msg.Subject)
	}
	if !msg.IsRead {
		t.Errorf("expected message to be read")
	}
	if !msg.IsPatch {
		t.Errorf("expected message to be detected as patch")
	}

	// 3. FTS5 Search
	results, err := db.Search("tracepoint kprobe", 10)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) == 0 {
		t.Fatalf("expected at least 1 search match, got 0")
	}
	if results[0].MessageID != "patch-1234@kernel.org" {
		t.Errorf("unexpected match message_id: %s", results[0].MessageID)
	}
}

func TestPatchComments(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := NewDatabase(filepath.Join(tmpDir, "comments.db"))
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	defer db.Close()

	// Save comment
	comment := &PatchComment{
		MessageID: "test-patch-1@kernel.org",
		FilePath:  "kernel/trace/ftrace.c",
		LineNo:    42,
		Side:      "new",
		Text:      "Check return code",
		State:     "draft",
		Author:    "user",
	}

	saved, err := db.SavePatchComment(comment)
	if err != nil {
		t.Fatalf("failed to save comment: %v", err)
	}
	if saved.ID == 0 {
		t.Fatalf("expected positive comment ID")
	}

	// Fetch comments
	comments, err := db.GetMessageComments("test-patch-1@kernel.org")
	if err != nil {
		t.Fatalf("failed to fetch comments: %v", err)
	}
	if len(comments) != 1 || comments[0].LineNo != 42 {
		t.Fatalf("unexpected comments: %v", comments)
	}

	// Discard draft comments
	discarded, err := db.DiscardDraftComments("test-patch-1@kernel.org")
	if err != nil {
		t.Fatalf("failed to discard drafts: %v", err)
	}
	if discarded != 1 {
		t.Fatalf("expected 1 discarded draft comment, got %d", discarded)
	}

	commentsAfter, _ := db.GetMessageComments("test-patch-1@kernel.org")
	if len(commentsAfter) != 0 {
		t.Fatalf("expected 0 comments after discard, got %d", len(commentsAfter))
	}

	// Also test discarding comments with legacy 'submitted' state
	_, _ = db.SavePatchComment(&PatchComment{
		MessageID: "test-patch-1@kernel.org",
		FilePath:  "kernel/trace/trace.c",
		LineNo:    10,
		Side:      "new",
		Text:      "[review] Legacy submitted comment",
		State:     "submitted",
		Author:    "agent",
	})
	discardedSubmitted, err := db.DiscardDraftComments("test-patch-1@kernel.org")
	if err != nil || discardedSubmitted != 1 {
		t.Fatalf("expected 1 discarded comment for submitted state, got %d (err=%v)", discardedSubmitted, err)
	}
}

func TestThreadingCycleDetection(t *testing.T) {
	m1 := &Message{ID: 1, MessageID: "msg-1@kernel.org", EpochTimestamp: 100}
	m2 := &Message{ID: 2, MessageID: "msg-2@kernel.org", InReplyTo: "<msg-1@kernel.org>", EpochTimestamp: 200}
	m3 := &Message{ID: 3, MessageID: "msg-3@kernel.org", InReplyTo: "<msg-2@kernel.org>", EpochTimestamp: 300}
	// Create cycle: m1 replies to m3
	m1.InReplyTo = "<msg-3@kernel.org>"

	messages := []*Message{m1, m2, m3}
	threaded := ThreadMessages(messages, "date", "desc")
	if len(threaded) != 3 {
		t.Fatalf("expected 3 threaded messages, got %d", len(threaded))
	}
}

func TestThreadMessagesHierarchyAndPrefixes(t *testing.T) {
	root := &Message{ID: 1, MessageID: "root@kernel.org", Subject: "RFC: feature", EpochTimestamp: 100}
	reply1 := &Message{ID: 2, MessageID: "reply1@kernel.org", InReplyTo: "<root@kernel.org>", Subject: "Re: RFC: feature", EpochTimestamp: 200}
	reply2 := &Message{ID: 3, MessageID: "reply2@kernel.org", InReplyTo: "<root@kernel.org>", Subject: "Re: RFC: feature", EpochTimestamp: 300}
	nested := &Message{ID: 4, MessageID: "nested@kernel.org", InReplyTo: "<reply1@kernel.org>", Subject: "Re: Re: RFC: feature", EpochTimestamp: 250}

	msgs := []*Message{root, reply1, reply2, nested}
	threaded := ThreadMessages(msgs, "date", "asc")

	if len(threaded) != 4 {
		t.Fatalf("expected 4 threaded messages, got %d", len(threaded))
	}

	// Root should be first
	if threaded[0].ID != 1 || threaded[0].ThreadDepth != 0 || !threaded[0].HasChildren || threaded[0].ThreadPrefix != "" {
		t.Fatalf("unexpected root node: %+v", threaded[0])
	}

	// reply1 is followed by nested
	if threaded[1].ID != 2 || threaded[1].ThreadDepth != 1 || threaded[1].ThreadPrefix != "├─ " {
		t.Fatalf("unexpected reply1 node: %+v", threaded[1])
	}

	if threaded[2].ID != 4 || threaded[2].ThreadDepth != 2 || threaded[2].ThreadPrefix != "│  └─ " {
		t.Fatalf("unexpected nested node: %+v", threaded[2])
	}

	// reply2 is last child
	if threaded[3].ID != 3 || threaded[3].ThreadDepth != 1 || threaded[3].ThreadPrefix != "└─ " {
		t.Fatalf("unexpected reply2 node: %+v", threaded[3])
	}
}

func TestListMessagesWithOptions(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_options.db")
	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	defer db.Close()

	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil || folder == nil {
		t.Fatalf("failed to get or create INBOX folder: %v", err)
	}

	// Insert 3 messages with different timestamps and subjects
	m1ID, _ := db.InsertHeaderSummary(folder.ID, 1, []byte("Message-ID: <m1@example.com>\r\nSubject: Banana\r\nDate: Mon, 12 Oct 2026 10:00:00 +0000\r\n\r\n"), true, "")
	m2ID, _ := db.InsertHeaderSummary(folder.ID, 2, []byte("Message-ID: <m2@example.com>\r\nIn-Reply-To: <m1@example.com>\r\nSubject: Re: Banana\r\nDate: Mon, 12 Oct 2026 11:00:00 +0000\r\n\r\n"), true, "")
	m3ID, _ := db.InsertHeaderSummary(folder.ID, 3, []byte("Message-ID: <m3@example.com>\r\nSubject: Apple\r\nDate: Mon, 12 Oct 2026 09:00:00 +0000\r\n\r\n"), false, "$cl_1")

	if m1ID == 0 || m2ID == 0 || m3ID == 0 {
		t.Fatalf("failed inserting headers")
	}

	// Test 1: Flat list sorted by subject asc
	flat, err := db.ListMessagesWithOptions(&folder.ID, 0, 0, "subject", "asc", false)
	if err != nil {
		t.Fatalf("ListMessagesWithOptions flat failed: %v", err)
	}
	if len(flat) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(flat))
	}
	if flat[0].Subject != "Apple" {
		t.Fatalf("expected Apple first in subject asc sort, got %s", flat[0].Subject)
	}

	// Test 2: Threaded list
	th, err := db.ListMessagesWithOptions(&folder.ID, 0, 0, "date", "desc", true)
	if err != nil {
		t.Fatalf("ListMessagesWithOptions threaded failed: %v", err)
	}
	if len(th) != 3 {
		t.Fatalf("expected 3 threaded messages, got %d", len(th))
	}
	// Banana thread had reply at 11:00, while Apple was 09:00. So Banana thread should be first in date desc.
	if th[0].Subject != "Banana" || !th[0].HasChildren {
		t.Fatalf("expected Banana thread with children first, got %s (has_children: %v)", th[0].Subject, th[0].HasChildren)
	}
	if th[1].Subject != "Re: Banana" || th[1].ThreadDepth != 1 {
		t.Fatalf("expected Re: Banana as child, got %+v", th[1])
	}
}

func TestFindReviewedMessage(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_review_link.db")
	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	defer db.Close()

	// 1. Create a patch message in b4-imports
	b4Folder, err := db.GetOrCreateFolder("b4-imports", true)
	if err != nil {
		t.Fatalf("failed creating b4 folder: %v", err)
	}

	origID, err := db.InsertHeaderSummary(
		b4Folder.ID,
		101,
		[]byte("Message-ID: <patch-123@kernel.org>\r\nSubject: [PATCH] trace: fix race in ring buffer\r\nFrom: Dev <dev@kernel.org>\r\nDate: Sat, 17 Oct 2026 12:00:00 +0000\r\n\r\n"),
		true,
		"",
	)
	if err != nil {
		t.Fatalf("failed inserting patch message: %v", err)
	}

	// Case 1: InReplyTo by MessageID
	aiRev1 := &Message{
		Subject:   "AI review: [PATCH] trace: fix race in ring buffer",
		InReplyTo: "<patch-123@kernel.org>",
	}
	rev1, err := db.FindReviewedMessage(aiRev1)
	if err != nil || rev1 == nil {
		t.Fatalf("Case 1 (InReplyTo msgid) failed: %v", err)
	}
	if rev1.ID != origID || rev1.FolderName != "b4-imports" || rev1.Subject != "[PATCH] trace: fix race in ring buffer" {
		t.Errorf("Case 1 unexpected result: %+v", rev1)
	}

	// Case 2: InReplyTo by id-<num>
	aiRev2 := &Message{
		Subject:   "AI review: [PATCH] trace: fix race in ring buffer",
		InReplyTo: fmt.Sprintf("<id-%d>", origID),
	}
	rev2, err := db.FindReviewedMessage(aiRev2)
	if err != nil || rev2 == nil {
		t.Fatalf("Case 2 (InReplyTo id-num) failed: %v", err)
	}
	if rev2.ID != origID {
		t.Errorf("Case 2 unexpected id: %d, expected %d", rev2.ID, origID)
	}

	// Case 3: Header fallback via raw file
	aiRevFile := filepath.Join(tmpDir, "ai_rev_msg.eml")
	fileContent := fmt.Sprintf("From: AI review\r\nSubject: AI review (failed): [PATCH] trace: fix race in ring buffer\r\nX-Reviewed-Message-DB-ID: %d\r\n\r\nQueued\r\n", origID)
	_ = os.WriteFile(aiRevFile, []byte(fileContent), 0644)

	aiRev3 := &Message{
		Subject:  "AI review (failed): [PATCH] trace: fix race in ring buffer",
		FilePath: aiRevFile,
	}
	rev3, err := db.FindReviewedMessage(aiRev3)
	if err != nil || rev3 == nil {
		t.Fatalf("Case 3 (X-Reviewed header) failed: %v", err)
	}
	if rev3.ID != origID {
		t.Errorf("Case 3 unexpected id: %d", rev3.ID)
	}

	// Case 4: Subject prefix fallback
	aiRev4 := &Message{
		Subject: "AI review: [PATCH] trace: fix race in ring buffer",
	}
	rev4, err := db.FindReviewedMessage(aiRev4)
	if err != nil || rev4 == nil {
		t.Fatalf("Case 4 (subject fallback) failed: %v", err)
	}
	if rev4.ID != origID {
		t.Errorf("Case 4 unexpected id: %d", rev4.ID)
	}
}

func TestThreadMessagesWithoutMessageID(t *testing.T) {
	// IDs 9 (\t), 10 (\n), and 32 (' ') previously collided on empty string in fmtKey(id)
	msgs := []*Message{
		{ID: 9, MessageID: "", Subject: "Msg 9", EpochTimestamp: 100},
		{ID: 10, MessageID: "", Subject: "Msg 10", EpochTimestamp: 200},
		{ID: 32, MessageID: "", Subject: "Msg 32", EpochTimestamp: 300},
	}
	threaded := ThreadMessages(msgs, "date", "asc")
	if len(threaded) != 3 {
		t.Fatalf("expected 3 messages without MessageID to remain distinct, got %d", len(threaded))
	}
}

func TestGetMessageByMsgIDPrefersHydratedRow(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_hydrated_pref.db")
	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	defer db.Close()

	todoFolder, _ := db.GetOrCreateFolder("TODO", false)
	imapFolder, _ := db.GetOrCreateFolder("INBOX", true)

	// 1. Insert hydrated message in TODO (older ID, has body_plain and file_path)
	emlPath := filepath.Join(tmpDir, "todo_patch.eml")
	raw := []byte("Message-ID: <dup-msgid@kernel.org>\r\nFrom: Dev <dev@example.com>\r\nSubject: [PATCH] test\r\nDate: Sat, 22 Aug 2026 23:09:06 +0800\r\n\r\nFull patch body line 1\r\nFull patch body line 2\r\n")
	if err := os.WriteFile(emlPath, raw, 0600); err != nil {
		t.Fatalf("failed to write test eml: %v", err)
	}
	todoMsgID, err := db.IndexEmailFile(todoFolder.ID, emlPath)
	if err != nil {
		t.Fatalf("failed to index hydrated message: %v", err)
	}

	// 2. Insert newer unhydrated IMAP header summary with the same Message-ID in INBOX (higher ID, empty body_plain)
	imapMsgID, err := db.InsertHeaderSummary(imapFolder.ID, 999, raw[:120], false, "")
	if err != nil {
		t.Fatalf("failed to insert header summary: %v", err)
	}
	if imapMsgID <= todoMsgID {
		t.Fatalf("expected imapMsgID (%d) > todoMsgID (%d)", imapMsgID, todoMsgID)
	}

	// 3. GetMessageByMsgID must return the hydrated row with non-empty BodyPlain, not the empty header summary
	resolved, err := db.GetMessageByMsgID("dup-msgid@kernel.org")
	if err != nil || resolved == nil {
		t.Fatalf("GetMessageByMsgID failed: %v", err)
	}
	if resolved.ID != todoMsgID {
		t.Errorf("expected hydrated message ID %d, got unhydrated ID %d", todoMsgID, resolved.ID)
	}
	if resolved.BodyPlain == "" {
		t.Errorf("expected non-empty BodyPlain from GetMessageByMsgID, got empty string")
	}
}

func TestGetDataVersion(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "version_test.db")
	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to create db: %v", err)
	}
	defer db.Close()

	v1, err := db.GetDataVersion()
	if err != nil {
		t.Fatalf("GetDataVersion failed: %v", err)
	}

	// Open a second connection to the same DB to simulate external process commit
	db2, err := NewDatabase(db.DBPath)
	if err != nil {
		t.Fatalf("failed to open second db connection: %v", err)
	}
	defer db2.Close()

	// External commit: create a folder on db2
	_, err = db2.GetOrCreateFolder("EXTERNAL_TEST", false)
	if err != nil {
		t.Fatalf("failed to create folder on db2: %v", err)
	}

	// Now db1 should detect a new data_version
	v2, err := db.GetDataVersion()
	if err != nil {
		t.Fatalf("GetDataVersion failed after external commit: %v", err)
	}
	if v2 == v1 {
		t.Errorf("expected data_version to change after external commit, got %d both times", v1)
	}
}

func TestFindAIReviewMessage(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "ai_review_test.db")
	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to create db: %v", err)
	}
	defer db.Close()

	inboxFolder, _ := db.GetOrCreateFolder("INBOX", false)
	aiFolder, _ := db.GetOrCreateFolder(constants.FolderAIReviews, false)

	// Create a patch message in INBOX
	patchEmlPath := filepath.Join(tmpDir, "patch1.eml")
	patchRaw := "Message-ID: <patch-01@example.com>\r\nFrom: Dev <dev@example.com>\r\nSubject: [PATCH] Fix test bug\r\nDate: Sat, 22 Aug 2026 23:09:06 +0800\r\n\r\n--- a/file\n+++ b/file\n@@ -1,1 +1,1 @@\n-old\n+new\n"
	if err := os.WriteFile(patchEmlPath, []byte(patchRaw), 0600); err != nil {
		t.Fatalf("failed to write patch eml: %v", err)
	}
	patchMsgID, err := db.IndexEmailFile(inboxFolder.ID, patchEmlPath)
	if err != nil {
		t.Fatalf("failed to index patch email: %v", err)
	}
	if err := db.SetMessageReviewCommit("patch-01@example.com", "commit12345678"); err != nil {
		t.Fatalf("failed to set review commit: %v", err)
	}

	patchMsg, err := db.GetMessageByID(patchMsgID)
	if err != nil {
		t.Fatalf("failed to get patch message: %v", err)
	}

	// Before AI review is indexed, FindAIReviewMessage should return nil
	foundRev, err := db.FindAIReviewMessage(patchMsg)
	if err != nil {
		t.Fatalf("FindAIReviewMessage returned error: %v", err)
	}
	if foundRev != nil {
		t.Fatalf("expected nil review message before review created, got %+v", foundRev)
	}

	// Now create an AI review email in AI-reviews folder with matching ReviewCommitID
	reviewEmlPath := filepath.Join(tmpDir, "ai_rev1.eml")
	reviewRaw := "Message-ID: <ai-rev-01@example.com>\r\nFrom: Reviewer <dev@example.com>\r\nSubject: AI review: [PATCH] Fix test bug\r\nDate: Sat, 22 Aug 2026 23:15:00 +0800\r\nIn-Reply-To: <patch-01@example.com>\r\nX-Reviewed-Commit-ID: commit12345678\r\n\r\nReview findings...\n"
	if err := os.WriteFile(reviewEmlPath, []byte(reviewRaw), 0600); err != nil {
		t.Fatalf("failed to write review eml: %v", err)
	}
	revMsgID, err := db.IndexEmailFile(aiFolder.ID, reviewEmlPath)
	if err != nil {
		t.Fatalf("failed to index review email: %v", err)
	}
	if err := db.SetMessageReviewCommit("ai-rev-01@example.com", "commit12345678"); err != nil {
		t.Fatalf("failed to set review commit on review msg: %v", err)
	}

	// FindAIReviewMessage should now find the review message by commit ID
	foundRev, err = db.FindAIReviewMessage(patchMsg)
	if err != nil {
		t.Fatalf("FindAIReviewMessage returned error: %v", err)
	}
	if foundRev == nil {
		t.Fatalf("expected to find AI review message, got nil")
	}
	if foundRev.ID != revMsgID {
		t.Errorf("expected review ID %d, got %d", revMsgID, foundRev.ID)
	}
	if foundRev.FolderName != constants.FolderAIReviews {
		t.Errorf("expected folder name %s, got %s", constants.FolderAIReviews, foundRev.FolderName)
	}
	if foundRev.CommitID != "commit12345678" {
		t.Errorf("expected commit ID commit12345678, got %s", foundRev.CommitID)
	}

	// Test finding by InReplyTo when patch has no commit ID
	patch2EmlPath := filepath.Join(tmpDir, "patch2.eml")
	patch2Raw := "Message-ID: <patch-02@example.com>\r\nFrom: Dev <dev@example.com>\r\nSubject: [PATCH] Second test patch\r\nDate: Sat, 22 Aug 2026 23:20:00 +0800\r\n\r\nDiff content\n"
	if err := os.WriteFile(patch2EmlPath, []byte(patch2Raw), 0600); err != nil {
		t.Fatalf("failed to write patch 2: %v", err)
	}
	patch2MsgID, err := db.IndexEmailFile(inboxFolder.ID, patch2EmlPath)
	if err != nil {
		t.Fatalf("failed to index patch 2: %v", err)
	}
	patch2Msg, _ := db.GetMessageByID(patch2MsgID)

	review2EmlPath := filepath.Join(tmpDir, "ai_rev2.eml")
	review2Raw := "Message-ID: <ai-rev-02@example.com>\r\nFrom: Reviewer <dev@example.com>\r\nSubject: AI review: [PATCH] Second test patch\r\nDate: Sat, 22 Aug 2026 23:25:00 +0800\r\nIn-Reply-To: <patch-02@example.com>\r\n\r\nReview findings 2...\n"
	if err := os.WriteFile(review2EmlPath, []byte(review2Raw), 0600); err != nil {
		t.Fatalf("failed to write review 2: %v", err)
	}
	rev2MsgID, err := db.IndexEmailFile(aiFolder.ID, review2EmlPath)
	if err != nil {
		t.Fatalf("failed to index review 2: %v", err)
	}

	foundRev2, err := db.FindAIReviewMessage(patch2Msg)
	if err != nil {
		t.Fatalf("FindAIReviewMessage for patch2 failed: %v", err)
	}
	if foundRev2 == nil || foundRev2.ID != rev2MsgID {
		t.Errorf("expected review2 ID %d, got %+v", rev2MsgID, foundRev2)
	}
}

func TestDeleteMessagesByIMAPUIDs_WithNullColumns(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	defer db.Close()

	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("failed to create folder: %v", err)
	}

	// Insert message directly with NULLs for nullable columns:
	// review_commit_id, in_reply_to, references_header, body_plain
	_, err = db.DB.Exec(`
		INSERT INTO messages (
			message_id, folder_id, imap_uid, file_path, subject, from_name, from_addr,
			to_addr, cc_addr, date, epoch_timestamp, in_reply_to, references_header,
			body_plain, is_patch, is_read, is_replied, has_notes, flags, review_commit_id
		) VALUES (
			'msg-with-nulls@example.com', ?, 42, '/path/to/msg.eml', 'Subject with NULL columns',
			'Kernel Developer', 'dev@example.com', 'dev@example.com', '', 'Sat, 17 Oct 2026 12:00:00 +0000',
			1760702400, NULL, NULL, NULL, 0, 0, 0, 0, '', NULL
		);
	`, folder.ID)
	if err != nil {
		t.Fatalf("failed to insert message with NULL columns: %v", err)
	}

	// Delete by IMAP UID 42
	deleted, err := db.DeleteMessagesByIMAPUIDs(folder.ID, []uint32{42})
	if err != nil {
		t.Fatalf("DeleteMessagesByIMAPUIDs failed: %v", err)
	}
	if len(deleted) != 1 {
		t.Fatalf("expected 1 deleted message, got %d", len(deleted))
	}
	if deleted[0].MessageID != "msg-with-nulls@example.com" {
		t.Errorf("expected deleted MessageID msg-with-nulls@example.com, got %s", deleted[0].MessageID)
	}
	if deleted[0].FilePath != "/path/to/msg.eml" {
		t.Errorf("expected deleted FilePath /path/to/msg.eml, got %s", deleted[0].FilePath)
	}

	// Verify message no longer in database
	uids, err := db.GetFolderIMAPUIDs(folder.ID)
	if err != nil {
		t.Fatalf("GetFolderIMAPUIDs failed: %v", err)
	}
	if len(uids) != 0 {
		t.Errorf("expected 0 UIDs in folder after deletion, got %v", uids)
	}
}

func TestDeleteMessagesWithoutIMAPUID(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	defer db.Close()

	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("failed to create folder: %v", err)
	}

	// Insert message with NULL imap_uid
	_, err = db.DB.Exec(`
		INSERT INTO messages (
			message_id, folder_id, imap_uid, file_path, subject, from_name, from_addr,
			date, epoch_timestamp
		) VALUES (
			'msg-no-uid@example.com', ?, NULL, '/path/to/orphan.eml', 'Orphan Message',
			'Kernel Developer', 'dev@example.com', 'Sat, 17 Oct 2026 12:00:00 +0000', 1760702400
		);
	`, folder.ID)
	if err != nil {
		t.Fatalf("failed to insert orphan message: %v", err)
	}

	deleted, err := db.DeleteMessagesWithoutIMAPUID(folder.ID)
	if err != nil {
		t.Fatalf("DeleteMessagesWithoutIMAPUID failed: %v", err)
	}
	if len(deleted) != 1 {
		t.Fatalf("expected 1 deleted orphan message, got %d", len(deleted))
	}
	if deleted[0].MessageID != "msg-no-uid@example.com" {
		t.Errorf("expected deleted MessageID msg-no-uid@example.com, got %s", deleted[0].MessageID)
	}

	// Verify it's gone
	var count int
	_ = db.DB.QueryRow("SELECT COUNT(*) FROM messages WHERE folder_id = ?;", folder.ID).Scan(&count)
	if count != 0 {
		t.Errorf("expected 0 messages remaining, got %d", count)
	}
}

func TestExternalMCPCommentAfterInProcessWrites(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "mcp_watcher.db")
	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to init db: %v", err)
	}
	defer db.Close()

	initVer, err := db.GetDataVersion()
	if err != nil {
		t.Fatalf("GetDataVersion failed: %v", err)
	}
	db.SetBaselineVersion(initVer)

	// 1. Perform several in-process writes and verify CheckAndResetExternalChange does not self-trigger
	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder failed: %v", err)
	}
	rawHeader := []byte("Message-ID: <mcp-watch-1@kernel.org>\nSubject: [PATCH] test\nFrom: Kernel Developer <dev@example.com>\nDate: Sat, 24 Oct 2026 12:00:00 +0000\n\n")
	msgID, err := db.InsertHeaderSummary(folder.ID, 1, rawHeader, false, "")
	if err != nil {
		t.Fatalf("InsertHeaderSummary failed: %v", err)
	}
	if err := db.SetMessageRead(msgID, true); err != nil {
		t.Fatalf("SetMessageRead failed: %v", err)
	}
	if err := db.SetMessageReviewCommit("mcp-watch-1@kernel.org", "abc123456789"); err != nil {
		t.Fatalf("SetMessageReviewCommit failed: %v", err)
	}

	verAfterInProc, err := db.GetDataVersion()
	if err != nil {
		t.Fatalf("GetDataVersion after in-process writes failed: %v", err)
	}
	if got := db.CheckAndResetExternalChange(verAfterInProc); got {
		t.Fatalf("CheckAndResetExternalChange() = %v, want false after in-process writes", got)
	}

	// 2. Open external DB connection (simulating undined --mcp-stdio) and save a review comment
	extDB, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to open extDB: %v", err)
	}
	defer extDB.Close()

	_, err = extDB.SavePatchComment(&PatchComment{
		MessageID: "mcp-watch-1@kernel.org",
		FilePath:  "lib/bootconfig.c",
		LineNo:    433,
		Side:      "old",
		State:     "draft",
		Author:    "agent",
		Text:      "External MCP review comment on old side.",
	})
	if err != nil {
		t.Fatalf("extDB.SavePatchComment failed: %v", err)
	}

	// Verify daemon DB detects the external MCP write even after multiple prior in-process writes
	verAfterExt, err := db.GetDataVersion()
	if err != nil {
		t.Fatalf("GetDataVersion after external write failed: %v", err)
	}
	if got := db.CheckAndResetExternalChange(verAfterExt); !got {
		t.Fatalf("CheckAndResetExternalChange() = %v, want true after external MCP comment write", got)
	}

	// 3. Test external write followed by an in-process write before watcher poll
	_, err = extDB.SavePatchComment(&PatchComment{
		MessageID: "mcp-watch-1@kernel.org",
		FilePath:  "lib/bootconfig.c",
		LineNo:    434,
		Side:      "new",
		State:     "draft",
		Author:    "agent",
		Text:      "Second external MCP review comment.",
	})
	if err != nil {
		t.Fatalf("second extDB.SavePatchComment failed: %v", err)
	}

	// In-process write occurs before CheckAndResetExternalChange is called
	if err := db.SetMessageRead(msgID, false); err != nil {
		t.Fatalf("SetMessageRead(false) failed: %v", err)
	}

	verCombined, err := db.GetDataVersion()
	if err != nil {
		t.Fatalf("GetDataVersion after combined writes failed: %v", err)
	}
	if got := db.CheckAndResetExternalChange(verCombined); !got {
		t.Fatalf("CheckAndResetExternalChange() = %v, want true when external write preceded in-process write", got)
	}
}

func TestStartupSanitizeLocalFolderMessages(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sanitize_test.db")

	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to create db: %v", err)
	}

	todoFolder, err := db.GetOrCreateFolder(constants.FolderTODO, false)
	if err != nil {
		t.Fatalf("failed to get TODO folder: %v", err)
	}
	imapFolder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("failed to get INBOX folder: %v", err)
	}

	store := maildir.NewMaildirStore(tmpDir)
	raw1 := []byte("Message-ID: <stale-replied@kernel.org>\r\nFrom: Dev <dev@example.com>\r\nSubject: [PATCH 1/2] test\r\n\r\nBody 1\r\n")
	pathSeenOnly, err := store.AddMessage(constants.FolderTODO, raw1, constants.FlagSeen)
	if err != nil {
		t.Fatalf("failed to add seen message to TODO maildir: %v", err)
	}

	raw2 := []byte("Message-ID: <valid-replied@kernel.org>\r\nFrom: Dev <dev@example.com>\r\nSubject: [PATCH 2/2] test\r\n\r\nBody 2\r\n")
	pathRepliedSeen, err := store.AddMessage(constants.FolderTODO, raw2, constants.FlagReplied+constants.FlagSeen)
	if err != nil {
		t.Fatalf("failed to add replied message to TODO maildir: %v", err)
	}

	// Simulate pre-migration collision state in TODO:
	// Row 1 has imap_uid = 110380, is_replied = 1, flags = "\Answered \Seen $label1", but Maildir file is only :2,S
	res1, err := db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, imap_uid, file_path, subject, from_addr, body_plain, is_read, is_replied, flags)
		VALUES ('stale-replied@kernel.org', ?, 110380, ?, '[PATCH 1/2] test', 'dev@example.com', 'Body 1', 1, 1, '\Answered \Seen $label1');
	`, todoFolder.ID, pathSeenOnly)
	if err != nil {
		t.Fatalf("failed to insert stale TODO row: %v", err)
	}
	id1, err := res1.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId() for row 1 failed: %v", err)
	}

	// Row 2 has Maildir file :2,RS and is genuinely replied
	res2, err := db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, imap_uid, file_path, subject, from_addr, body_plain, is_read, is_replied, flags)
		VALUES ('valid-replied@kernel.org', ?, NULL, ?, '[PATCH 2/2] test', 'dev@example.com', 'Body 2', 1, 1, 'RS');
	`, todoFolder.ID, pathRepliedSeen)
	if err != nil {
		t.Fatalf("failed to insert valid replied TODO row: %v", err)
	}
	id2, err := res2.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId() for row 2 failed: %v", err)
	}

	// Row 3 in INBOX (IMAP folder) has imap_uid = 500 and a stale non-existent file_path from a purged TODO file
	stalePath := filepath.Join(tmpDir, "TODO", "cur", "deleted.devnote2:2,S")
	res3, err := db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, imap_uid, file_path, subject, from_addr, body_plain, is_read, is_replied, flags)
		VALUES ('imap-stale-path@kernel.org', ?, 500, ?, '[PATCH] imap', 'dev@example.com', 'Body 3', 1, 0, '\Seen');
	`, imapFolder.ID, stalePath)
	if err != nil {
		t.Fatalf("failed to insert IMAP row with stale path: %v", err)
	}
	id3, err := res3.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId() for row 3 failed: %v", err)
	}

	db.Close()

	// Re-open database to trigger startup sanitization
	db2, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to reopen db: %v", err)
	}
	defer db2.Close()

	m1, err := db2.GetMessageByID(id1)
	if err != nil {
		t.Fatalf("GetMessageByID(id1) failed: %v", err)
	}
	if m1.IMAPUID != nil {
		t.Errorf("m1.IMAPUID = %v, want nil for local TODO folder", *m1.IMAPUID)
	}
	if !m1.IsRead {
		t.Errorf("m1.IsRead = false, want true (matching :2,S)")
	}
	if m1.IsReplied {
		t.Errorf("m1.IsReplied = true, want false (matching :2,S without R)")
	}
	if m1.Flags != "S $label1" {
		t.Errorf("m1.Flags = %q, want %q", m1.Flags, "S $label1")
	}

	m2, err := db2.GetMessageByID(id2)
	if err != nil {
		t.Fatalf("GetMessageByID(id2) failed: %v", err)
	}
	if !m2.IsRead || !m2.IsReplied {
		t.Errorf("m2 read/replied = %v/%v, want true/true (matching :2,RS)", m2.IsRead, m2.IsReplied)
	}
	if m2.Flags != "RS" {
		t.Errorf("m2.Flags = %q, want %q", m2.Flags, "RS")
	}

	m3, err := db2.GetMessageByID(id3)
	if err != nil {
		t.Fatalf("GetMessageByID(id3) failed: %v", err)
	}
	if m3.IMAPUID == nil || *m3.IMAPUID != 500 {
		t.Errorf("m3.IMAPUID = %v, want 500", m3.IMAPUID)
	}
	if m3.FilePath != "" {
		t.Errorf("m3.FilePath = %q, want empty string for missing stale file", m3.FilePath)
	}
}

func TestReconcileSentRepliesAndPreserveRepliedAcrossFolders(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_reconcile_replies.db")
	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase() failed: %v", err)
	}

	inboxFolder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(INBOX) failed: %v", err)
	}
	b4Folder, err := db.GetOrCreateFolder("b4-imports", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(b4-imports) failed: %v", err)
	}
	sentFolder, err := db.GetOrCreateFolder("Sent", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(Sent) failed: %v", err)
	}

	b4CurDir := filepath.Join(tmpDir, "b4-imports", "cur")
	if err := os.MkdirAll(b4CurDir, 0700); err != nil {
		t.Fatalf("os.MkdirAll(b4CurDir) failed: %v", err)
	}
	b4FilePath := filepath.Join(b4CurDir, "1700000100.1.devnote2:2,S")
	rawParent := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"Subject: [PATCH] tracing: fix buffer\r\n" +
		"Message-ID: <replied-parent@kernel.org>\r\n\r\n" +
		"Patch body\r\n"
	if err := os.WriteFile(b4FilePath, []byte(rawParent), 0600); err != nil {
		t.Fatalf("os.WriteFile(b4FilePath) failed: %v", err)
	}

	// Insert parent message into INBOX and b4-imports with is_replied = 0
	inboxID, err := db.InsertHeaderSummary(inboxFolder.ID, 10, []byte(rawParent), true, `\Seen`)
	if err != nil {
		t.Fatalf("InsertHeaderSummary(INBOX) failed: %v", err)
	}
	b4ID, err := db.IndexEmailFile(b4Folder.ID, b4FilePath)
	if err != nil {
		t.Fatalf("IndexEmailFile(b4-imports) failed: %v", err)
	}

	// Insert a sent reply in Sent with in_reply_to = "<replied-parent@kernel.org>"
	if _, err := db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, file_path, in_reply_to, subject, from_addr, to_addr, body_plain, is_read, is_replied, flags)
		VALUES ('sent-reply-1@kernel.org', ?, '', '<replied-parent@kernel.org>', 'Re: [PATCH] tracing: fix buffer', 'dev@example.com', 'dev@kernel.org', 'LGTM', 1, 0, 'S');
	`, sentFolder.ID); err != nil {
		t.Fatalf("failed to insert Sent reply: %v", err)
	}

	db.Close()

	// Re-open database to trigger startup reconcileSentReplies + sanitizeLocalFolderMessages
	db2, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase(reopen) failed: %v", err)
	}
	defer db2.Close()

	inboxMsg, err := db2.GetMessageByID(inboxID)
	if err != nil {
		t.Fatalf("GetMessageByID(inboxID) failed: %v", err)
	}
	if !inboxMsg.IsReplied {
		t.Errorf("inboxMsg.IsReplied = false, want true after Sent reconciliation")
	}
	if !strings.Contains(inboxMsg.Flags, `\Answered`) {
		t.Errorf("inboxMsg.Flags = %q, want substring \\Answered", inboxMsg.Flags)
	}

	b4Msg, err := db2.GetMessageByID(b4ID)
	if err != nil {
		t.Fatalf("GetMessageByID(b4ID) failed: %v", err)
	}
	if !b4Msg.IsReplied {
		t.Errorf("b4Msg.IsReplied = false, want true after Sent reconciliation")
	}
	if !strings.HasSuffix(b4Msg.FilePath, ":2,RS") {
		t.Errorf("b4Msg.FilePath = %q, want suffix :2,RS", b4Msg.FilePath)
	}

	// Verify InsertHeaderSummary without \Answered does NOT overwrite existing is_replied = 1
	if _, err := db2.InsertHeaderSummary(inboxFolder.ID, 10, []byte(rawParent), true, `\Seen`); err != nil {
		t.Fatalf("InsertHeaderSummary(re-sync) failed: %v", err)
	}
	inboxMsgAfterSync, err := db2.GetMessageByID(inboxID)
	if err != nil {
		t.Fatalf("GetMessageByID(inboxID after sync) failed: %v", err)
	}
	if !inboxMsgAfterSync.IsReplied {
		t.Errorf("inboxMsgAfterSync.IsReplied = false, want true preserved on conflict")
	}
}

func TestReconcileBaseCommitPatchesOnStartup(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "base_commit_reconcile.db")
	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}

	b4Folder, err := db.GetOrCreateFolder(constants.FolderB4Imports, false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder failed: %v", err)
	}

	patchBody := "Commit description.\n\nSigned-off-by: Kernel Developer <dev@example.com>\n---\n" +
		"diff --git a/kernel/trace/trace.c b/kernel/trace/trace.c\n" +
		"--- a/kernel/trace/trace.c\n" +
		"+++ b/kernel/trace/trace.c\n" +
		"@@ -1,3 +1,4 @@\n" +
		" int a;\n" +
		"+int b;\n\n" +
		"base-commit: 6628e7d4c6b25c8d18f1345e3a20d21829aae7e4\n" +
		"-- \n2.56.1\n"

	res, err := db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, file_path, subject, from_addr, to_addr, body_plain, is_patch, is_read)
		VALUES ('20261117-base-commit@example.com', ?, '', '[PATCH] trace: lock reader', 'dev@example.com', 'linux-trace-kernel@vger.kernel.org', ?, 0, 1);
	`, b4Folder.ID, patchBody)
	if err != nil {
		t.Fatalf("INSERT message failed: %v", err)
	}
	msgID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("res.LastInsertId() failed: %v", err)
	}
	db.Close()

	db2, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase(reopen) failed: %v", err)
	}
	defer db2.Close()

	reconciled, err := db2.GetMessageByID(msgID)
	if err != nil {
		t.Fatalf("GetMessageByID failed: %v", err)
	}
	if !reconciled.IsPatch {
		t.Errorf("reconciled.IsPatch = false, want true after reconcileBaseCommitPatches")
	}
}

func TestEnqueueIMAPTagSync(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := NewDatabase(filepath.Join(tmpDir, "enqueue_sync.db"))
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
		VALUES ('enqueue-sync-1@example.com', ?, '', 42, 'Tag sync subject');
	`, inboxFolder.ID)
	if err != nil {
		t.Fatalf("INSERT message failed: %v", err)
	}
	emailID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId failed: %v", err)
	}

	// Skip conditions: nil database, empty folder, zero UID, local-only folder, empty tag diffs
	var nilDB *Database
	if err := nilDB.EnqueueIMAPTagSync(emailID, inboxFolder.ID, "INBOX", 42, []string{"$cl_1"}, nil); err != nil {
		t.Fatalf("nil Database.EnqueueIMAPTagSync failed: %v", err)
	}
	if err := db.EnqueueIMAPTagSync(emailID, inboxFolder.ID, "   ", 42, []string{"$cl_1"}, nil); err != nil {
		t.Fatalf("EnqueueIMAPTagSync(empty folder) failed: %v", err)
	}
	if err := db.EnqueueIMAPTagSync(emailID, inboxFolder.ID, "INBOX", 0, []string{"$cl_1"}, nil); err != nil {
		t.Fatalf("EnqueueIMAPTagSync(uid=0) failed: %v", err)
	}
	if err := db.EnqueueIMAPTagSync(emailID, inboxFolder.ID, constants.FolderDrafts, 42, []string{"$cl_1"}, nil); err != nil {
		t.Fatalf("EnqueueIMAPTagSync(Drafts) failed: %v", err)
	}
	if err := db.EnqueueIMAPTagSync(emailID, inboxFolder.ID, "INBOX", 42, nil, nil); err != nil {
		t.Fatalf("EnqueueIMAPTagSync(empty tags) failed: %v", err)
	}

	if err := db.EnqueueIMAPTagSync(emailID, inboxFolder.ID, "INBOX", 42, []string{"$cl_1"}, []string{"$cl_2"}); err != nil {
		t.Fatalf("EnqueueIMAPTagSync(valid) failed: %v", err)
	}

	items, err := db.ListPendingIMAPSyncQueue(10)
	if err != nil {
		t.Fatalf("ListPendingIMAPSyncQueue failed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("len(ListPendingIMAPSyncQueue) = %d, want 1", len(items))
	}
	if items[0].EmailID != emailID || items[0].IMAPUID != 42 || items[0].FolderName != "INBOX" {
		t.Errorf("queued item = %+v, want EmailID=%d IMAPUID=42 FolderName=INBOX", items[0], emailID)
	}
	if len(items[0].AddTags) != 1 || items[0].AddTags[0] != "$cl_1" || len(items[0].RemoveTags) != 1 || items[0].RemoveTags[0] != "$cl_2" {
		t.Errorf("queued tags = add:%v remove:%v, want add:[$cl_1] remove:[$cl_2]", items[0].AddTags, items[0].RemoveTags)
	}
}
