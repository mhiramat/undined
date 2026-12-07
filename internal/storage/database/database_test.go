package database

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"undined-go/internal/constants"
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

	folder, err := db.GetFolderByName("b4-imports")
	if err != nil {
		t.Fatalf("failed to get folder: %v", err)
	}

	// 1. Upsert message record directly
	id, err := db.UpsertMessage(MessageRecord{
		MessageID:      "patch-1234@kernel.org",
		FolderID:       folder.ID,
		FilePath:       filepath.Join(tmpDir, "b4-imports", "cur", "patch-1234:2,S"),
		Subject:        "[PATCH] ftrace: tracepoint kprobe optimization",
		FromName:       "Kernel Developer",
		FromAddr:       "dev@example.com",
		ToAddr:         "linux-trace-kernel@vger.kernel.org",
		Date:           "Mon, 12 Oct 2026 10:00:00 +0900",
		EpochTimestamp: 1791766800,
		BodyPlain:      "This patch optimizes tracepoint handling for kprobes.\nIt significantly reduces instruction cache misses.\n---\ndiff --git a/kernel/trace/trace_kprobe.c b/kernel/trace/trace_kprobe.c\n",
		IsPatch:        true,
		IsRead:         true,
		Flags:          constants.FlagSeen,
	})
	if err != nil {
		t.Fatalf("failed to upsert message: %v", err)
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

	// 2. FTS5 Search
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
	uid1, uid2, uid3 := uint32(1), uint32(2), uint32(3)
	m1ID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      "m1@example.com",
		FolderID:       folder.ID,
		IMAPUID:        &uid1,
		Subject:        "Banana",
		Date:           "Mon, 12 Oct 2026 10:00:00 +0000",
		EpochTimestamp: 1791799200,
		IsRead:         true,
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(m1) failed: %v", err)
	}
	m2ID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      "m2@example.com",
		FolderID:       folder.ID,
		IMAPUID:        &uid2,
		InReplyTo:      "<m1@example.com>",
		Subject:        "Re: Banana",
		Date:           "Mon, 12 Oct 2026 11:00:00 +0000",
		EpochTimestamp: 1791802800,
		IsRead:         true,
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(m2) failed: %v", err)
	}
	m3ID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      "m3@example.com",
		FolderID:       folder.ID,
		IMAPUID:        &uid3,
		Subject:        "Apple",
		Date:           "Mon, 12 Oct 2026 09:00:00 +0000",
		EpochTimestamp: 1791795600,
		IsRead:         false,
		Flags:          "$cl_1",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(m3) failed: %v", err)
	}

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

	uid101 := uint32(101)
	origID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      "patch-123@kernel.org",
		FolderID:       b4Folder.ID,
		IMAPUID:        &uid101,
		Subject:        "[PATCH] trace: fix race in ring buffer",
		FromName:       "Dev",
		FromAddr:       "dev@kernel.org",
		Date:           "Sat, 17 Oct 2026 12:00:00 +0000",
		EpochTimestamp: 1792238400,
		IsRead:         true,
	})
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
	todoMsgID, err := db.UpsertMessage(MessageRecord{
		MessageID:      "dup-msgid@kernel.org",
		FolderID:       todoFolder.ID,
		FilePath:       emlPath,
		FromName:       "Dev",
		FromAddr:       "dev@example.com",
		Subject:        "[PATCH] test",
		Date:           "Sat, 22 Aug 2026 23:09:06 +0800",
		EpochTimestamp: 1787411346,
		BodyPlain:      "Full patch body line 1\r\nFull patch body line 2\r\n",
	})
	if err != nil {
		t.Fatalf("failed to upsert hydrated message: %v", err)
	}

	// 2. Insert newer unhydrated IMAP header summary with the same Message-ID in INBOX (higher ID, empty body_plain)
	uid999 := uint32(999)
	imapMsgID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      "dup-msgid@kernel.org",
		FolderID:       imapFolder.ID,
		IMAPUID:        &uid999,
		FromName:       "Dev",
		FromAddr:       "dev@example.com",
		Subject:        "[PATCH] test",
		Date:           "Sat, 22 Aug 2026 23:09:06 +0800",
		EpochTimestamp: 1787411346,
	})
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
	patchMsgID, err := db.UpsertMessage(MessageRecord{
		MessageID:      "patch-01@example.com",
		FolderID:       inboxFolder.ID,
		FilePath:       patchEmlPath,
		FromName:       "Dev",
		FromAddr:       "dev@example.com",
		Subject:        "[PATCH] Fix test bug",
		Date:           "Sat, 22 Aug 2026 23:09:06 +0800",
		EpochTimestamp: 1787411346,
		BodyPlain:      "--- a/file\n+++ b/file\n@@ -1,1 +1,1 @@\n-old\n+new\n",
		IsPatch:        true,
	})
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
	revMsgID, err := db.UpsertMessage(MessageRecord{
		MessageID:      "ai-rev-01@example.com",
		FolderID:       aiFolder.ID,
		FilePath:       reviewEmlPath,
		FromName:       "Reviewer",
		FromAddr:       "dev@example.com",
		Subject:        "AI review: [PATCH] Fix test bug",
		Date:           "Sat, 22 Aug 2026 23:15:00 +0800",
		EpochTimestamp: 1787411700,
		InReplyTo:      "<patch-01@example.com>",
		BodyPlain:      "Review findings...\n",
	})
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
	patch2MsgID, err := db.UpsertMessage(MessageRecord{
		MessageID:      "patch-02@example.com",
		FolderID:       inboxFolder.ID,
		FilePath:       patch2EmlPath,
		FromName:       "Dev",
		FromAddr:       "dev@example.com",
		Subject:        "[PATCH] Second test patch",
		Date:           "Sat, 22 Aug 2026 23:20:00 +0800",
		EpochTimestamp: 1787412000,
		BodyPlain:      "Diff content\n",
	})
	if err != nil {
		t.Fatalf("failed to index patch 2: %v", err)
	}
	patch2Msg, _ := db.GetMessageByID(patch2MsgID)

	review2EmlPath := filepath.Join(tmpDir, "ai_rev2.eml")
	rev2MsgID, err := db.UpsertMessage(MessageRecord{
		MessageID:      "ai-rev-02@example.com",
		FolderID:       aiFolder.ID,
		FilePath:       review2EmlPath,
		FromName:       "Reviewer",
		FromAddr:       "dev@example.com",
		Subject:        "AI review: [PATCH] Second test patch",
		Date:           "Sat, 22 Aug 2026 23:25:00 +0800",
		EpochTimestamp: 1787412300,
		InReplyTo:      "<patch-02@example.com>",
		BodyPlain:      "Review findings 2...\n",
	})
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
	uid1 := uint32(1)
	msgID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      "mcp-watch-1@kernel.org",
		FolderID:       folder.ID,
		IMAPUID:        &uid1,
		Subject:        "[PATCH] test",
		FromName:       "Kernel Developer",
		FromAddr:       "dev@example.com",
		Date:           "Sat, 24 Oct 2026 12:00:00 +0000",
		EpochTimestamp: 1792843200,
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary failed: %v", err)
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

func TestUpsertHeaderSummaryUIDOrderingAndCacheInvalidation(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := NewDatabase(filepath.Join(tmpDir, "upsert_uid_guard.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	folder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil || folder == nil {
		t.Fatalf("GetOrCreateFolder(INBOX) failed: %v", err)
	}

	const sharedMsgID = "dup-uid-test@kernel.org"
	uid100 := uint32(100)
	uid200 := uint32(200)

	// 1. Seed hydrated message at UID 100.
	origID, err := db.UpsertMessage(MessageRecord{
		MessageID:      sharedMsgID,
		FolderID:       folder.ID,
		IMAPUID:        &uid100,
		FilePath:       "old.eml",
		Subject:        "[TEST] old",
		FromName:       "Kernel Developer",
		FromAddr:       "dev@kernel.org",
		Date:           "Mon, 30 Nov 2026 01:00:00 +0000",
		EpochTimestamp: 1796000400,
		BodyPlain:      "old body",
		IsPatch:        true,
		IsRead:         true,
		Flags:          `\Seen $cl_1`,
	})
	if err != nil {
		t.Fatalf("UpsertMessage(uid100) failed: %v", err)
	}

	// 2. Re-syncing the same UID 100 must preserve cached body fields.
	sameUIDRowID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      sharedMsgID,
		FolderID:       folder.ID,
		IMAPUID:        &uid100,
		Subject:        "[TEST] old",
		FromName:       "Kernel Developer",
		FromAddr:       "dev@kernel.org",
		Date:           "Mon, 30 Nov 2026 01:00:00 +0000",
		EpochTimestamp: 1796000400,
		IsRead:         true,
		Flags:          `\Seen $cl_1`,
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(same uid100) failed: %v", err)
	}
	if sameUIDRowID != origID {
		t.Errorf("UpsertHeaderSummary(same uid100) id = %d, want %d", sameUIDRowID, origID)
	}
	afterSame, err := db.GetMessageByID(origID)
	if err != nil {
		t.Fatalf("GetMessageByID after same UID sync failed: %v", err)
	}
	if afterSame.FilePath != "old.eml" || afterSame.BodyPlain != "old body" || !afterSame.IsPatch {
		t.Errorf("same-UID sync altered cached fields: file_path=%q body_plain=%q is_patch=%v, want old.eml / old body / true",
			afterSame.FilePath, afterSame.BodyPlain, afterSame.IsPatch)
	}

	// 3. Syncing newer UID 200 with the same Message-ID must update metadata and clear stale cached body fields.
	newerRowID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      sharedMsgID,
		FolderID:       folder.ID,
		IMAPUID:        &uid200,
		Subject:        "[PATCH] prod",
		FromName:       "Kernel Developer",
		FromAddr:       "dev@kernel.org",
		Date:           "Tue, 01 Dec 2026 02:00:00 +0000",
		EpochTimestamp: 1796090400,
		IsRead:         true,
		Flags:          `\Seen $cl_2`,
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(uid200) failed: %v", err)
	}
	if newerRowID != origID {
		t.Errorf("UpsertHeaderSummary(uid200) id = %d, want %d", newerRowID, origID)
	}
	afterNewer, err := db.GetMessageByID(origID)
	if err != nil {
		t.Fatalf("GetMessageByID after UID 200 sync failed: %v", err)
	}
	if afterNewer.IMAPUID == nil {
		t.Fatalf("afterNewer.IMAPUID = nil, want %d", uid200)
	}
	if *afterNewer.IMAPUID != uid200 {
		t.Errorf("imap_uid = %d, want %d", *afterNewer.IMAPUID, uid200)
	}
	if afterNewer.Subject != "[PATCH] prod" {
		t.Errorf("subject = %q, want %q", afterNewer.Subject, "[PATCH] prod")
	}
	if afterNewer.FilePath != "" || afterNewer.BodyPlain != "" || afterNewer.IsPatch {
		t.Errorf("stale cache not cleared: file_path=%q body_plain=%q is_patch=%v, want empty / empty / false",
			afterNewer.FilePath, afterNewer.BodyPlain, afterNewer.IsPatch)
	}

	readTags := func() []string {
		t.Helper()
		var out []string
		rows, qErr := db.DB.Query("SELECT tag FROM email_tags WHERE email_id = ? ORDER BY tag;", origID)
		if qErr != nil {
			t.Fatalf("query email_tags failed: %v", qErr)
		}
		defer rows.Close()
		for rows.Next() {
			var tag string
			if scanErr := rows.Scan(&tag); scanErr != nil {
				t.Fatalf("scan email_tags failed: %v", scanErr)
			}
			out = append(out, tag)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			t.Fatalf("iterate email_tags failed: %v", rowsErr)
		}
		return out
	}

	if tags := readTags(); len(tags) != 1 || tags[0] != "$cl_2" {
		t.Errorf("email_tags after UID 200 sync = %v, want [$cl_2]", tags)
	}

	// 4. Hydrate UID 200 with full production body.
	if _, err := db.UpsertMessage(MessageRecord{
		MessageID:      sharedMsgID,
		FolderID:       folder.ID,
		IMAPUID:        &uid200,
		FilePath:       "prod.eml",
		Subject:        "[PATCH] prod",
		FromName:       "Kernel Developer",
		FromAddr:       "dev@kernel.org",
		Date:           "Tue, 01 Dec 2026 02:00:00 +0000",
		EpochTimestamp: 1796090400,
		BodyPlain:      "prod body",
		IsPatch:        true,
		IsRead:         true,
		Flags:          `\Seen $cl_2`,
	}); err != nil {
		t.Fatalf("UpsertMessage(uid200) failed: %v", err)
	}

	// 5. Re-syncing older UID 100 must be ignored without overwriting UID 200, cached body, or email_tags.
	skippedID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      sharedMsgID,
		FolderID:       folder.ID,
		IMAPUID:        &uid100,
		Subject:        "[TEST] old",
		FromName:       "Kernel Developer",
		FromAddr:       "dev@kernel.org",
		Date:           "Mon, 30 Nov 2026 01:00:00 +0000",
		EpochTimestamp: 1796000400,
		IsRead:         true,
		Flags:          `\Seen $cl_1`,
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(stale uid100) failed: %v", err)
	}
	if skippedID != origID {
		t.Errorf("UpsertHeaderSummary(stale uid100) id = %d, want %d", skippedID, origID)
	}
	afterOlder, err := db.GetMessageByID(origID)
	if err != nil {
		t.Fatalf("GetMessageByID after stale UID 100 sync failed: %v", err)
	}
	if afterOlder.IMAPUID == nil {
		t.Fatalf("afterOlder.IMAPUID = nil, want %d", uid200)
	}
	if *afterOlder.IMAPUID != uid200 {
		t.Errorf("imap_uid = %d, want %d (older UID regressed newer UID)", *afterOlder.IMAPUID, uid200)
	}
	if afterOlder.Subject != "[PATCH] prod" || afterOlder.FilePath != "prod.eml" || afterOlder.BodyPlain != "prod body" || !afterOlder.IsPatch {
		t.Errorf("older UID overwrote newer UID state: subject=%q file_path=%q body_plain=%q is_patch=%v, want [PATCH] prod / prod.eml / prod body / true",
			afterOlder.Subject, afterOlder.FilePath, afterOlder.BodyPlain, afterOlder.IsPatch)
	}
	if afterOlder.Flags != `\Seen $cl_2` {
		t.Errorf("flags after stale UID 100 sync = %q, want %q", afterOlder.Flags, `\Seen $cl_2`)
	}

	if tags := readTags(); len(tags) != 1 || tags[0] != "$cl_2" {
		t.Errorf("email_tags after stale UID 100 sync = %v, want [$cl_2]", tags)
	}
}

func TestSearchWithOptions_RestrictMessageIDs(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := NewDatabase(filepath.Join(tmpDir, "search_restrict.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	inbox, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder failed: %v", err)
	}

	id1, err := db.UpsertMessage(MessageRecord{
		MessageID: "srch-1@example.com", FolderID: inbox.ID,
		Subject: "fprobe fix", FromAddr: "dev@kernel.org",
		BodyPlain: "uniquefprobetoken in body 1", EpochTimestamp: 100,
	})
	if err != nil {
		t.Fatalf("UpsertMessage 1 failed: %v", err)
	}
	id2, err := db.UpsertMessage(MessageRecord{
		MessageID: "srch-2@example.com", FolderID: inbox.ID,
		Subject: "fprobe reply", FromAddr: "reviewer@example.com",
		BodyPlain: "uniquefprobetoken in body 2", EpochTimestamp: 200,
	})
	if err != nil {
		t.Fatalf("UpsertMessage 2 failed: %v", err)
	}

	// Empty allowed set must return empty non-nil slice
	emptyRes, err := db.SearchWithOptions("uniquefprobetoken", SearchOptions{
		RestrictMessageIDs: true,
		AllowedMessageIDs:  map[int64]struct{}{},
	})
	if err != nil || emptyRes == nil || len(emptyRes) != 0 {
		t.Fatalf("empty restriction = (%v, %v), want empty non-nil slice", emptyRes, err)
	}

	// Small set (<=400) exercises SQL IN branch
	smallRes, err := db.SearchWithOptions("uniquefprobetoken", SearchOptions{
		RestrictMessageIDs: true,
		AllowedMessageIDs:  map[int64]struct{}{id2: {}},
	})
	if err != nil || len(smallRes) != 1 || smallRes[0].ID != id2 {
		t.Fatalf("small restriction = (%v, %v), want [%d]", smallRes, err, id2)
	}

	// Large set (>400) exercises Go post-filter branch without hitting SQLite bind limits
	largeAllowed := make(map[int64]struct{}, 450)
	largeAllowed[id1] = struct{}{}
	for i := int64(10000); i < 10449; i++ {
		largeAllowed[i] = struct{}{}
	}
	largeRes, err := db.SearchWithOptions("uniquefprobetoken", SearchOptions{
		Limit:              10,
		RestrictMessageIDs: true,
		AllowedMessageIDs:  largeAllowed,
	})
	if err != nil || len(largeRes) != 1 || largeRes[0].ID != id1 {
		t.Fatalf("large restriction = (%v, %v), want [%d]", largeRes, err, id1)
	}
}

func TestPreGmailSchemaMigration(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "pre_gmail.db")

	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("sql.Open failed: %v", err)
	}

	preGmailDDL := `
	CREATE TABLE folders (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL,
		last_synced_uid INTEGER DEFAULT 0,
		sync_enabled BOOLEAN DEFAULT 1
	);

	CREATE TABLE messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		message_id TEXT NOT NULL,
		folder_id INTEGER NOT NULL REFERENCES folders(id),
		imap_uid INTEGER,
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
		is_replied BOOLEAN DEFAULT 0,
		has_notes BOOLEAN DEFAULT 0,
		flags TEXT DEFAULT '',
		review_commit_id TEXT,
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(folder_id, message_id)
	);

	CREATE TABLE imap_sync_queue (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		email_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
		folder_id INTEGER NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
		folder_name TEXT NOT NULL,
		imap_uid INTEGER NOT NULL,
		add_tags TEXT NOT NULL DEFAULT '',
		remove_tags TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending',
		attempts INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);

	INSERT INTO folders (id, name, last_synced_uid, sync_enabled) VALUES (10, 'INBOX', 55, 1);
	INSERT INTO messages (id, message_id, folder_id, imap_uid, file_path, subject, from_addr, body_plain)
	VALUES (100, 'pre-gmail-1@kernel.org', 10, 55, '', 'Pre-Gmail Subject', 'dev@kernel.org', 'Body text');
	INSERT INTO imap_sync_queue (id, email_id, folder_id, folder_name, imap_uid, add_tags, status, created_at, updated_at)
	VALUES (1, 100, 10, 'INBOX', 55, '$cl_1', 'pending', 1000, 1000);
	`
	if _, err := rawDB.Exec(preGmailDDL); err != nil {
		rawDB.Close()
		t.Fatalf("failed to seed pre-Gmail schema: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("rawDB.Close failed: %v", err)
	}

	db, err := NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase on pre-Gmail DB failed: %v", err)
	}
	defer db.Close()

	// Verify idx_messages_gmail_id was created cleanly.
	var idxCount int
	if err := db.DB.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_gmail_id';",
	).Scan(&idxCount); err != nil {
		t.Fatalf("query sqlite_master for idx_messages_gmail_id failed: %v", err)
	}
	if idxCount != 1 {
		t.Errorf("idx_messages_gmail_id count = %d, want 1", idxCount)
	}

	// Verify existing rows survived migration and new columns scan cleanly.
	folder, err := db.GetFolderByID(10)
	if err != nil {
		t.Fatalf("GetFolderByID(10) failed: %v", err)
	}
	if folder.SyncProvider != "" || folder.GmailLabelID != "" || folder.GmailHistoryID != "" {
		t.Errorf("migrated folder = %+v, want empty Gmail fields", folder)
	}

	msg, err := db.GetMessageByID(100)
	if err != nil {
		t.Fatalf("GetMessageByID(100) failed: %v", err)
	}
	if msg.GmailMsgID != "" || msg.GmailThreadID != "" || !msg.HasRemoteRef() {
		t.Errorf("migrated msg = {GmailMsgID:%q GmailThreadID:%q HasRemoteRef:%v}, want empty Gmail IDs and HasRemoteRef=true",
			msg.GmailMsgID, msg.GmailThreadID, msg.HasRemoteRef())
	}

	pendingIMAP, err := db.ListPendingIMAPSyncQueue(10)
	if err != nil {
		t.Fatalf("ListPendingIMAPSyncQueue failed: %v", err)
	}
	if len(pendingIMAP) != 1 || pendingIMAP[0].ID != 1 || pendingIMAP[0].GmailMsgID != "" {
		t.Errorf("ListPendingIMAPSyncQueue = %+v, want 1 migrated IMAP item", pendingIMAP)
	}
}

func TestGmailFolderMessageAndTagLabelCRUD(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := NewDatabase(filepath.Join(tmpDir, "gmail_crud.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	// Empty label table returns initialized non-nil slice.
	initLabels, err := db.ListGmailTagLabels()
	if err != nil {
		t.Fatalf("ListGmailTagLabels(empty) failed: %v", err)
	}
	if initLabels == nil || len(initLabels) != 0 {
		t.Errorf("ListGmailTagLabels(empty) = %#v, want non-nil empty slice", initLabels)
	}

	// Provider folder creation and upgrade from empty provider.
	plainFolder, err := db.GetOrCreateFolder("LKML", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(LKML) failed: %v", err)
	}
	if plainFolder.SyncProvider != "" {
		t.Errorf("plainFolder.SyncProvider = %q, want empty", plainFolder.SyncProvider)
	}
	upgraded, err := db.GetOrCreateProviderFolder("LKML", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(LKML) failed: %v", err)
	}
	if upgraded.ID != plainFolder.ID || upgraded.SyncProvider != constants.SyncProviderGmail {
		t.Errorf("upgraded folder = %+v, want ID=%d SyncProvider=%q", upgraded, plainFolder.ID, constants.SyncProviderGmail)
	}

	// Update Gmail metadata without clobbering existing fields when empty string is passed.
	if err := db.UpdateFolderGmailMeta(upgraded.ID, "Label_123", "9001"); err != nil {
		t.Fatalf("UpdateFolderGmailMeta failed: %v", err)
	}
	if err := db.UpdateFolderGmailMeta(upgraded.ID, "Label_456", ""); err != nil {
		t.Fatalf("UpdateFolderGmailMeta(label only) failed: %v", err)
	}
	if err := db.UpdateFolderGmailHistoryID(upgraded.ID, "9002"); err != nil {
		t.Fatalf("UpdateFolderGmailHistoryID failed: %v", err)
	}
	reloadedFolder, err := db.GetFolderByName("LKML")
	if err != nil {
		t.Fatalf("GetFolderByName(LKML) failed: %v", err)
	}
	if reloadedFolder.GmailLabelID != "Label_456" || reloadedFolder.GmailHistoryID != "9002" {
		t.Errorf("reloadedFolder Gmail meta = (%q, %q), want (Label_456, 9002)",
			reloadedFolder.GmailLabelID, reloadedFolder.GmailHistoryID)
	}

	// Verify ListFolders exposes Gmail metadata too.
	allFolders, err := db.ListFolders()
	if err != nil {
		t.Fatalf("ListFolders failed: %v", err)
	}
	var foundLKML bool
	for _, f := range allFolders {
		if f.ID == upgraded.ID {
			foundLKML = true
			if f.SyncProvider != constants.SyncProviderGmail || f.GmailLabelID != "Label_456" || f.GmailHistoryID != "9002" {
				t.Errorf("ListFolders LKML = %+v, want gmail/Label_456/9002", f)
			}
		}
	}
	if !foundLKML {
		t.Fatalf("ListFolders missing LKML folder")
	}

	// Upsert Gmail message and test UpsertHeaderSummary cache invalidation on gmail_msg_id change.
	inboxFolder, err := db.GetOrCreateProviderFolder("INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(INBOX) failed: %v", err)
	}
	todoFolder, err := db.GetFolderByName(constants.FolderTODO)
	if err != nil {
		t.Fatalf("GetFolderByName(TODO) failed: %v", err)
	}

	const sharedMid = "gmail-dup@kernel.org"
	gID1, err := db.UpsertMessage(MessageRecord{
		MessageID:      sharedMid,
		FolderID:       inboxFolder.ID,
		GmailMsgID:     "gmsg-1",
		GmailThreadID:  "gthr-1",
		FilePath:       "cached1.eml",
		Subject:        "[PATCH] old copy",
		FromAddr:       "dev@kernel.org",
		BodyPlain:      "cached body",
		IsPatch:        true,
		EpochTimestamp: 1000,
	})
	if err != nil {
		t.Fatalf("UpsertMessage(gmsg-1) failed: %v", err)
	}

	// Same gmail_msg_id header upsert preserves cached body/file/patch.
	if _, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      sharedMid,
		FolderID:       inboxFolder.ID,
		GmailMsgID:     "gmsg-1",
		GmailThreadID:  "gthr-1",
		Subject:        "[PATCH] old copy",
		FromAddr:       "dev@kernel.org",
		EpochTimestamp: 1000,
	}); err != nil {
		t.Fatalf("UpsertHeaderSummary(same gmsg-1) failed: %v", err)
	}
	sameMsg, err := db.GetMessageByID(gID1)
	if err != nil {
		t.Fatalf("GetMessageByID(gID1) failed: %v", err)
	}
	if sameMsg.FilePath != "cached1.eml" || sameMsg.BodyPlain != "cached body" || !sameMsg.IsPatch || !sameMsg.HasRemoteRef() {
		t.Errorf("same gmail_msg_id altered cached fields: %+v", sameMsg)
	}

	// Different gmail_msg_id for same Message-ID clears stale cached body fields.
	if _, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:      sharedMid,
		FolderID:       inboxFolder.ID,
		GmailMsgID:     "gmsg-2",
		GmailThreadID:  "gthr-2",
		Subject:        "[PATCH] new copy",
		FromAddr:       "dev@kernel.org",
		EpochTimestamp: 2000,
	}); err != nil {
		t.Fatalf("UpsertHeaderSummary(gmsg-2) failed: %v", err)
	}
	changedMsg, err := db.GetMessageByID(gID1)
	if err != nil {
		t.Fatalf("GetMessageByID(gID1 after change) failed: %v", err)
	}
	if changedMsg.GmailMsgID != "gmsg-2" || changedMsg.GmailThreadID != "gthr-2" {
		t.Errorf("changedMsg Gmail IDs = (%q, %q), want (gmsg-2, gthr-2)", changedMsg.GmailMsgID, changedMsg.GmailThreadID)
	}
	if changedMsg.FilePath != "" || changedMsg.BodyPlain != "" || changedMsg.IsPatch {
		t.Errorf("changedMsg stale cache not cleared: file=%q body=%q is_patch=%v",
			changedMsg.FilePath, changedMsg.BodyPlain, changedMsg.IsPatch)
	}

	// Insert same gmail_msg_id in LKML (remote) and TODO (local-only), plus an orphan without remote ref.
	if _, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:     sharedMid,
		FolderID:      upgraded.ID,
		GmailMsgID:    "gmsg-2",
		GmailThreadID: "gthr-2",
		Subject:       "[PATCH] new copy",
		FromAddr:      "dev@kernel.org",
	}); err != nil {
		t.Fatalf("UpsertHeaderSummary(LKML) failed: %v", err)
	}
	todoID, err := db.UpsertMessage(MessageRecord{
		MessageID:     sharedMid,
		FolderID:      todoFolder.ID,
		GmailMsgID:    "gmsg-2",
		GmailThreadID: "gthr-2",
		FilePath:      "todo.eml",
		Subject:       "[PATCH] new copy",
		FromAddr:      "dev@kernel.org",
	})
	if err != nil {
		t.Fatalf("UpsertMessage(TODO) failed: %v", err)
	}
	if _, err := db.UpsertMessage(MessageRecord{
		MessageID: "orphan-in-inbox@kernel.org",
		FolderID:  inboxFolder.ID,
		Subject:   "Orphan",
	}); err != nil {
		t.Fatalf("UpsertMessage(orphan) failed: %v", err)
	}

	// DeleteMessagesWithoutRemoteRef deletes only the orphan without IMAP UID or GmailMsgID.
	orphans, err := db.DeleteMessagesWithoutRemoteRef(inboxFolder.ID)
	if err != nil {
		t.Fatalf("DeleteMessagesWithoutRemoteRef failed: %v", err)
	}
	if len(orphans) != 1 || orphans[0].MessageID != "orphan-in-inbox@kernel.org" {
		t.Errorf("DeleteMessagesWithoutRemoteRef = %+v, want [orphan-in-inbox@kernel.org]", orphans)
	}

	folderIDs, err := db.GetFolderGmailMsgIDs(inboxFolder.ID)
	if err != nil {
		t.Fatalf("GetFolderGmailMsgIDs failed: %v", err)
	}
	if len(folderIDs) != 1 || folderIDs[0] != "gmsg-2" {
		t.Errorf("GetFolderGmailMsgIDs = %v, want [gmsg-2]", folderIDs)
	}

	allCopies, err := db.GetMessagesByGmailMsgID("gmsg-2")
	if err != nil {
		t.Fatalf("GetMessagesByGmailMsgID failed: %v", err)
	}
	if len(allCopies) != 3 {
		t.Fatalf("len(GetMessagesByGmailMsgID) = %d, want 3", len(allCopies))
	}

	// DeleteGmailSyncedCopiesByGmailMsgID deletes INBOX + LKML copies, preserving TODO copy.
	deletedRemote, err := db.DeleteGmailSyncedCopiesByGmailMsgID("gmsg-2")
	if err != nil {
		t.Fatalf("DeleteGmailSyncedCopiesByGmailMsgID failed: %v", err)
	}
	if len(deletedRemote) != 2 {
		t.Fatalf("len(DeleteGmailSyncedCopiesByGmailMsgID) = %d, want 2", len(deletedRemote))
	}
	remainingCopies, err := db.GetMessagesByGmailMsgID("gmsg-2")
	if err != nil {
		t.Fatalf("GetMessagesByGmailMsgID(after delete) failed: %v", err)
	}
	if len(remainingCopies) != 1 || remainingCopies[0].ID != todoID {
		t.Errorf("remaining copies after DeleteGmailSyncedCopiesByGmailMsgID = %+v, want only TODO id=%d", remainingCopies, todoID)
	}

	// DeleteMessagesByGmailMsgIDs on a specific folder.
	if _, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:  "del-by-gid@kernel.org",
		FolderID:   inboxFolder.ID,
		GmailMsgID: "gmsg-del-1",
		Subject:    "To delete",
	}); err != nil {
		t.Fatalf("UpsertHeaderSummary(del) failed: %v", err)
	}
	delFolderMsgs, err := db.DeleteMessagesByGmailMsgIDs(inboxFolder.ID, []string{"gmsg-del-1"})
	if err != nil {
		t.Fatalf("DeleteMessagesByGmailMsgIDs failed: %v", err)
	}
	if len(delFolderMsgs) != 1 || delFolderMsgs[0].GmailMsgID != "gmsg-del-1" {
		t.Errorf("DeleteMessagesByGmailMsgIDs = %+v, want [gmsg-del-1]", delFolderMsgs)
	}

	// GmailTagLabel CRUD.
	if err := db.UpsertGmailTagLabel("$cl_2", "Label_2", "undine/Important"); err != nil {
		t.Fatalf("UpsertGmailTagLabel($cl_2) failed: %v", err)
	}
	if err := db.UpsertGmailTagLabel("$cl_1", "Label_1", "undine/Review"); err != nil {
		t.Fatalf("UpsertGmailTagLabel($cl_1) failed: %v", err)
	}
	if err := db.UpsertGmailTagLabel("$cl_1", "Label_1b", "undine/Review-Updated"); err != nil {
		t.Fatalf("UpsertGmailTagLabel($cl_1 update) failed: %v", err)
	}
	labels, err := db.ListGmailTagLabels()
	if err != nil {
		t.Fatalf("ListGmailTagLabels failed: %v", err)
	}
	if len(labels) != 2 {
		t.Fatalf("len(ListGmailTagLabels) = %d, want 2", len(labels))
	}
	if labels[0].TagKey != "$cl_1" || labels[0].GmailLabelID != "Label_1b" || labels[0].GmailLabelName != "undine/Review-Updated" {
		t.Errorf("labels[0] = %+v, want updated $cl_1", labels[0])
	}
	if labels[1].TagKey != "$cl_2" || labels[1].GmailLabelID != "Label_2" {
		t.Errorf("labels[1] = %+v, want $cl_2", labels[1])
	}
}

func TestProviderIsolatedTagSyncQueues(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := NewDatabase(filepath.Join(tmpDir, "provider_queues.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	imapFolder, err := db.GetOrCreateProviderFolder("IMAP-INBOX", constants.SyncProviderIMAP, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(IMAP-INBOX) failed: %v", err)
	}
	gmailFolder, err := db.GetOrCreateProviderFolder("GMAIL-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(GMAIL-INBOX) failed: %v", err)
	}

	uid10 := uint32(10)
	imapMsgID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID: "imap-q@kernel.org",
		FolderID:  imapFolder.ID,
		IMAPUID:   &uid10,
		Subject:   "IMAP msg",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(IMAP) failed: %v", err)
	}
	gmailMsgDBID, err := db.UpsertHeaderSummary(MessageRecord{
		MessageID:     "gmail-q@kernel.org",
		FolderID:      gmailFolder.ID,
		GmailMsgID:    "gmail-msg-100",
		GmailThreadID: "gmail-thr-100",
		Subject:       "Gmail msg",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(Gmail) failed: %v", err)
	}

	// Enqueue one via EnqueueGmailTagSync and skip invalid inputs.
	if err := db.EnqueueGmailTagSync(gmailMsgDBID, gmailFolder.ID, constants.FolderDrafts, "gmail-msg-100", []string{"$cl_1"}, nil); err != nil {
		t.Fatalf("EnqueueGmailTagSync(local folder) failed: %v", err)
	}
	if err := db.EnqueueGmailTagSync(gmailMsgDBID, gmailFolder.ID, gmailFolder.Name, "", []string{"$cl_1"}, nil); err != nil {
		t.Fatalf("EnqueueGmailTagSync(empty gmail id) failed: %v", err)
	}
	if err := db.EnqueueGmailTagSync(gmailMsgDBID, gmailFolder.ID, gmailFolder.Name, "gmail-msg-100", []string{"$cl_1"}, nil); err != nil {
		t.Fatalf("EnqueueGmailTagSync(valid) failed: %v", err)
	}

	// Enqueue one IMAP and one Gmail via BatchUpdateEmailTags.
	queued, err := db.BatchUpdateEmailTags([]TagUpdateOp{
		{
			EmailID:         imapMsgID,
			FolderID:        imapFolder.ID,
			FolderName:      imapFolder.Name,
			IMAPUID:         10,
			NewFlags:        `\Seen $cl_2`,
			AfterTags:       []string{"$cl_2"},
			AddTags:         []string{"$cl_2"},
			EnqueueIMAPSync: true,
		},
		{
			EmailID:          gmailMsgDBID,
			FolderID:         gmailFolder.ID,
			FolderName:       gmailFolder.Name,
			GmailMsgID:       "gmail-msg-100",
			NewFlags:         `\Seen $cl_2`,
			AfterTags:        []string{"$cl_2"},
			AddTags:          []string{"$cl_2"},
			EnqueueGmailSync: true,
		},
	})
	if err != nil {
		t.Fatalf("BatchUpdateEmailTags failed: %v", err)
	}
	if queued != 2 {
		t.Fatalf("BatchUpdateEmailTags queued = %d, want 2", queued)
	}

	imapCount, err := db.CountPendingIMAPSyncQueue()
	if err != nil {
		t.Fatalf("CountPendingIMAPSyncQueue failed: %v", err)
	}
	if imapCount != 1 {
		t.Errorf("CountPendingIMAPSyncQueue = %d, want 1", imapCount)
	}

	gmailCount, err := db.CountPendingGmailSyncQueue()
	if err != nil {
		t.Fatalf("CountPendingGmailSyncQueue failed: %v", err)
	}
	if gmailCount != 2 {
		t.Errorf("CountPendingGmailSyncQueue = %d, want 2", gmailCount)
	}

	imapItems, err := db.ListPendingIMAPSyncQueue(10)
	if err != nil {
		t.Fatalf("ListPendingIMAPSyncQueue failed: %v", err)
	}
	if len(imapItems) != 1 || imapItems[0].IMAPUID != 10 || imapItems[0].GmailMsgID != "" {
		t.Errorf("ListPendingIMAPSyncQueue = %+v, want only IMAP UID 10 item", imapItems)
	}

	gmailItems, err := db.ListPendingGmailSyncQueue(10)
	if err != nil {
		t.Fatalf("ListPendingGmailSyncQueue failed: %v", err)
	}
	if len(gmailItems) != 2 {
		t.Fatalf("len(ListPendingGmailSyncQueue) = %d, want 2", len(gmailItems))
	}
	for _, item := range gmailItems {
		if item.GmailMsgID != "gmail-msg-100" || item.IMAPUID != 0 {
			t.Errorf("Gmail queue item = %+v, want GmailMsgID=gmail-msg-100 IMAPUID=0", item)
		}
		if err := db.MarkGmailSyncQueueDone(item.ID); err != nil {
			t.Fatalf("MarkGmailSyncQueueDone(%d) failed: %v", item.ID, err)
		}
	}

	// IMAP item must remain pending after draining Gmail queue.
	imapAfter, err := db.ListPendingIMAPSyncQueue(10)
	if err != nil || len(imapAfter) != 1 {
		t.Errorf("ListPendingIMAPSyncQueue after Gmail drain = (%+v, %v), want 1 item remaining", imapAfter, err)
	}
	gmailAfter, err := db.ListPendingGmailSyncQueue(10)
	if err != nil || gmailAfter == nil || len(gmailAfter) != 0 {
		t.Errorf("ListPendingGmailSyncQueue after drain = (%#v, %v), want non-nil empty slice", gmailAfter, err)
	}
}
