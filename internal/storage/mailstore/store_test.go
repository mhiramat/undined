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

func setupTestMailStore(t *testing.T) (*Store, *database.Database) {
	t.Helper()
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close failed: %v", err)
		}
	})

	md := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	return New(db, md), db
}

func TestStoreAndIndexAndHeaderSummary(t *testing.T) {
	ms, db := setupTestMailStore(t)

	inboxFolder, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(INBOX) failed: %v", err)
	}

	hdrBytes := []byte("Message-ID: <patch-ms-1@kernel.org>\r\n" +
		"From: Kernel Developer <dev@example.com>\r\n" +
		"To: linux-trace-kernel@vger.kernel.org\r\n" +
		"Subject: [PATCH] tracing: mailstore test\r\n" +
		"Date: Mon, 12 Oct 2026 10:00:00 +0000\r\n\r\n")

	hdrID, err := ms.InsertHeaderSummary(inboxFolder.ID, 101, hdrBytes, true, `\Seen $cl_1`)
	if err != nil {
		t.Fatalf("InsertHeaderSummary failed: %v", err)
	}
	if hdrID <= 0 {
		t.Fatalf("InsertHeaderSummary id = %d, want > 0", hdrID)
	}

	// Simulate a Sent reply so cross-folder import inherits replied state + custom tag.
	sentRaw := []byte("Message-ID: <reply-ms-1@example.com>\r\n" +
		"From: Reviewer <rev@example.com>\r\n" +
		"To: Kernel Developer <dev@example.com>\r\n" +
		"In-Reply-To: <patch-ms-1@kernel.org>\r\n" +
		"Subject: Re: [PATCH] tracing: mailstore test\r\n\r\nLooks good.\n")
	if _, _, err := ms.StoreAndIndex(constants.FolderSent, false, sentRaw, constants.FlagSeen); err != nil {
		t.Fatalf("StoreAndIndex(Sent) failed: %v", err)
	}

	b4Raw := []byte("Message-ID: <patch-ms-1@kernel.org>\r\n" +
		"From: Kernel Developer <dev@example.com>\r\n" +
		"To: linux-trace-kernel@vger.kernel.org\r\n" +
		"Subject: [PATCH] tracing: mailstore test\r\n\r\nBody text.\n")
	b4ID, b4Path, err := ms.StoreAndIndex(constants.FolderB4Imports, false, b4Raw, constants.FlagSeen)
	if err != nil {
		t.Fatalf("StoreAndIndex(b4-imports) failed: %v", err)
	}

	b4Msg, err := db.GetMessageByID(b4ID)
	if err != nil {
		t.Fatalf("GetMessageByID(%d) failed: %v", b4ID, err)
	}
	if b4Path != b4Msg.FilePath {
		t.Errorf("StoreAndIndex returned path %q, want DB FilePath %q", b4Path, b4Msg.FilePath)
	}
	if _, err := os.Stat(b4Path); err != nil {
		t.Errorf("os.Stat(%q) failed: %v", b4Path, err)
	}
	if !b4Msg.IsReplied {
		t.Errorf("b4Msg.IsReplied = false, want true via Sent reply evidence")
	}
	if !maildir.IsReplied(b4Msg.FilePath) {
		t.Errorf("b4Msg.FilePath = %q, want Maildir R flag on disk", b4Msg.FilePath)
	}
	if !strings.Contains(b4Msg.Flags, "$cl_1") {
		t.Errorf("b4Msg.Flags = %q, want inherited $cl_1 tag", b4Msg.Flags)
	}

	// Re-inserting an unhydrated header summary without \Answered must also preserve/inherit replied evidence.
	reSyncID, err := ms.InsertHeaderSummary(inboxFolder.ID, 101, hdrBytes, true, `\Seen`)
	if err != nil {
		t.Fatalf("InsertHeaderSummary(re-sync) failed: %v", err)
	}
	reSyncMsg, err := db.GetMessageByID(reSyncID)
	if err != nil {
		t.Fatalf("GetMessageByID(%d) failed: %v", reSyncID, err)
	}
	if !reSyncMsg.IsReplied || !strings.Contains(reSyncMsg.Flags, `\Answered`) {
		t.Errorf("reSyncMsg = {IsReplied:%v Flags:%q}, want IsReplied=true and \\Answered", reSyncMsg.IsReplied, reSyncMsg.Flags)
	}

	// Fallback Message-ID generation when header lacks Message-ID.
	noMidID, err := ms.InsertHeaderSummary(inboxFolder.ID, 202, []byte("Subject: No Mid\r\n\r\n"), false, "")
	if err != nil {
		t.Fatalf("InsertHeaderSummary(no Message-ID) failed: %v", err)
	}
	noMidMsg, err := db.GetMessageByID(noMidID)
	if err != nil {
		t.Fatalf("GetMessageByID(%d) failed: %v", noMidID, err)
	}
	if !strings.HasPrefix(noMidMsg.MessageID, "gen-imap-") {
		t.Errorf("noMidMsg.MessageID = %q, want gen-imap- prefix", noMidMsg.MessageID)
	}
}

func TestMailStoreNilAndUninitializedGuards(t *testing.T) {
	var nilStore *Store
	if _, err := nilStore.IndexEmailFile(1, "missing.eml"); err == nil {
		t.Error("(*Store)(nil).IndexEmailFile() = nil error, want error")
	}
	if _, err := nilStore.InsertHeaderSummary(1, 1, nil, false, ""); err == nil {
		t.Error("(*Store)(nil).InsertHeaderSummary() = nil error, want error")
	}
	if _, _, err := nilStore.StoreAndIndex("INBOX", true, []byte("raw"), ""); err == nil {
		t.Error("(*Store)(nil).StoreAndIndex() = nil error, want error")
	}
	if err := nilStore.ReconcileOnStartup(); err != nil {
		t.Errorf("(*Store)(nil).ReconcileOnStartup() = %v, want nil", err)
	}

	uninit := New(&database.Database{}, maildir.NewMaildirStore(t.TempDir()))
	if _, err := uninit.IndexEmailFile(1, "missing.eml"); err == nil {
		t.Error("uninit.IndexEmailFile() = nil error, want error")
	}
	if _, err := uninit.InsertHeaderSummary(1, 1, nil, false, ""); err == nil {
		t.Error("uninit.InsertHeaderSummary() = nil error, want error")
	}
	if _, _, err := uninit.StoreAndIndex("INBOX", true, []byte("raw"), ""); err == nil {
		t.Error("uninit.StoreAndIndex() = nil error, want error")
	}
	if err := uninit.ReconcileOnStartup(); err != nil {
		t.Errorf("uninit.ReconcileOnStartup() = %v, want nil", err)
	}
	if hasRepliedFlagToken("Reviewed") {
		t.Error("hasRepliedFlagToken(\"Reviewed\") = true, want false for non-system tag")
	}
}
