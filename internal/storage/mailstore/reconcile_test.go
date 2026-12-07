package mailstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"undined-go/internal/constants"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
)

func TestStartupSanitizeLocalFolderMessages(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sanitize_test.db")

	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to create db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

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
	stalePath := filepath.Join(tmpDir, "TODO", "cur", "deleted.localhost:2,S")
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

	if err := db.Close(); err != nil {
		t.Fatalf("db.Close() failed: %v", err)
	}

	// Re-open database and run startup reconciliation
	db2, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("failed to reopen db: %v", err)
	}
	defer func() {
		if err := db2.Close(); err != nil {
			t.Errorf("db2.Close() failed: %v", err)
		}
	}()
	if err := New(db2, store).ReconcileOnStartup(); err != nil {
		t.Fatalf("ReconcileOnStartup() failed: %v", err)
	}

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
	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase() failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := maildir.NewMaildirStore(tmpDir)
	ms := New(db, store)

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
	b4FilePath := filepath.Join(b4CurDir, "1700000100.1.localhost:2,S")
	rawParent := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"Subject: [PATCH] tracing: fix buffer\r\n" +
		"Message-ID: <replied-parent@kernel.org>\r\n\r\n" +
		"Patch body\r\n"
	if err := os.WriteFile(b4FilePath, []byte(rawParent), 0600); err != nil {
		t.Fatalf("os.WriteFile(b4FilePath) failed: %v", err)
	}

	// Insert parent message into INBOX and b4-imports with is_replied = 0
	inboxID, err := ms.InsertHeaderSummary(inboxFolder.ID, 10, []byte(rawParent), true, `\Seen`)
	if err != nil {
		t.Fatalf("InsertHeaderSummary(INBOX) failed: %v", err)
	}
	b4ID, err := ms.IndexEmailFile(b4Folder.ID, b4FilePath)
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

	if err := db.Close(); err != nil {
		t.Fatalf("db.Close() failed: %v", err)
	}

	// Re-open database and trigger startup reconcileSentReplies + sanitizeLocalFolderMessages
	db2, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase(reopen) failed: %v", err)
	}
	defer func() {
		if err := db2.Close(); err != nil {
			t.Errorf("db2.Close() failed: %v", err)
		}
	}()
	ms2 := New(db2, store)
	if err := ms2.ReconcileOnStartup(); err != nil {
		t.Fatalf("ReconcileOnStartup() failed: %v", err)
	}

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
	if _, err := ms2.InsertHeaderSummary(inboxFolder.ID, 10, []byte(rawParent), true, `\Seen`); err != nil {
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
	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close failed: %v", err)
		}
	})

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
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close() failed: %v", err)
	}

	db2, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase(reopen) failed: %v", err)
	}
	defer func() {
		if err := db2.Close(); err != nil {
			t.Errorf("db2.Close() failed: %v", err)
		}
	}()
	if err := New(db2, nil).ReconcileOnStartup(); err != nil {
		t.Fatalf("ReconcileOnStartup() failed: %v", err)
	}

	reconciled, err := db2.GetMessageByID(msgID)
	if err != nil {
		t.Fatalf("GetMessageByID failed: %v", err)
	}
	if !reconciled.IsPatch {
		t.Errorf("reconciled.IsPatch = false, want true after reconcileBaseCommitPatches")
	}
}

func TestStartupSanitizeGmailMetadataAndStalePaths(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "gmail_reconcile.db")
	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close failed: %v", err)
		}
	})

	todoFolder, err := db.GetFolderByName(constants.FolderTODO)
	if err != nil {
		t.Fatalf("GetFolderByName(TODO) failed: %v", err)
	}
	gmailFolder, err := db.GetOrCreateProviderFolder("INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(INBOX) failed: %v", err)
	}
	sentFolder, err := db.GetFolderByName(constants.FolderSent)
	if err != nil {
		t.Fatalf("GetFolderByName(Sent) failed: %v", err)
	}

	store := maildir.NewMaildirStore(tmpDir)
	rawTodo := []byte("Message-ID: <todo-gmail-stray@kernel.org>\r\nFrom: Dev <dev@example.com>\r\nSubject: [PATCH] stray gmail meta\r\n\r\nBody\r\n")
	todoPath, err := store.AddMessage(constants.FolderTODO, rawTodo, constants.FlagSeen)
	if err != nil {
		t.Fatalf("AddMessage(TODO) failed: %v", err)
	}

	// Local TODO message erroneously carrying stray gmail_msg_id and gmail_thread_id.
	resTodo, err := db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, gmail_msg_id, gmail_thread_id, file_path, subject, from_addr, body_plain, is_read, is_replied, flags)
		VALUES ('todo-gmail-stray@kernel.org', ?, 'gm-stray', 'gt-stray', ?, '[PATCH] stray gmail meta', 'dev@example.com', 'Body', 0, 1, '\Answered $cl_1');
	`, todoFolder.ID, todoPath)
	if err != nil {
		t.Fatalf("INSERT stray TODO message failed: %v", err)
	}
	todoID, err := resTodo.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId(todo) failed: %v", err)
	}

	// Gmail INBOX message with missing stale file_path and a Sent reply matching its Message-ID.
	missingGmailPath := filepath.Join(tmpDir, "INBOX", "cur", "missing.localhost:2,S")
	resGmail, err := db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, gmail_msg_id, gmail_thread_id, file_path, subject, from_addr, body_plain, is_read, is_replied, flags)
		VALUES ('gmail-stale-path@kernel.org', ?, 'gm-inbox-1', 'gt-inbox-1', ?, '[PATCH] gmail', 'dev@example.com', 'Body', 1, 0, '\Seen');
	`, gmailFolder.ID, missingGmailPath)
	if err != nil {
		t.Fatalf("INSERT Gmail message failed: %v", err)
	}
	gmailID, err := resGmail.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId(gmail) failed: %v", err)
	}

	if _, err := db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, file_path, in_reply_to, subject, from_addr, body_plain, is_read, flags)
		VALUES ('sent-reply-gmail@kernel.org', ?, '', '<gmail-stale-path@kernel.org>', 'Re: [PATCH] gmail', 'dev@example.com', 'Ack', 1, 'S');
	`, sentFolder.ID); err != nil {
		t.Fatalf("INSERT Sent reply failed: %v", err)
	}

	if err := New(db, store).ReconcileOnStartup(); err != nil {
		t.Fatalf("ReconcileOnStartup failed: %v", err)
	}

	todoAfter, err := db.GetMessageByID(todoID)
	if err != nil {
		t.Fatalf("GetMessageByID(todoID) failed: %v", err)
	}
	if todoAfter.GmailMsgID != "" || todoAfter.GmailThreadID != "" {
		t.Errorf("todoAfter Gmail IDs = (%q, %q), want empty on local folder", todoAfter.GmailMsgID, todoAfter.GmailThreadID)
	}
	if !todoAfter.IsRead || todoAfter.IsReplied || todoAfter.Flags != "S $cl_1" {
		t.Errorf("todoAfter = {IsRead:%v IsReplied:%v Flags:%q}, want true/false/\"S $cl_1\"",
			todoAfter.IsRead, todoAfter.IsReplied, todoAfter.Flags)
	}

	gmailAfter, err := db.GetMessageByID(gmailID)
	if err != nil {
		t.Fatalf("GetMessageByID(gmailID) failed: %v", err)
	}
	if gmailAfter.GmailMsgID != "gm-inbox-1" || gmailAfter.GmailThreadID != "gt-inbox-1" {
		t.Errorf("gmailAfter Gmail IDs = (%q, %q), want (gm-inbox-1, gt-inbox-1)", gmailAfter.GmailMsgID, gmailAfter.GmailThreadID)
	}
	if gmailAfter.FilePath != "" {
		t.Errorf("gmailAfter.FilePath = %q, want empty string for missing stale file", gmailAfter.FilePath)
	}
	if !gmailAfter.IsReplied || !strings.Contains(gmailAfter.Flags, `\Answered`) {
		t.Errorf("gmailAfter = {IsReplied:%v Flags:%q}, want IsReplied=true and \\Answered", gmailAfter.IsReplied, gmailAfter.Flags)
	}
}
