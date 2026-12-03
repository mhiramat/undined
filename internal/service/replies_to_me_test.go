package service

import (
	"testing"

	"undined-go/internal/constants"
	"undined-go/internal/mailid"
	"undined-go/internal/storage/database"
)

func mustCreateTestFolder(t *testing.T, db *database.Database, name string, syncEnabled bool) *database.Folder {
	t.Helper()
	f, err := db.GetOrCreateFolder(name, syncEnabled)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(%q) failed: %v", name, err)
	}
	return f
}

func mustInsertTestMsg(t *testing.T, db *database.Database, rec database.MessageRecord) int64 {
	t.Helper()
	rec.MessageID = mailid.CleanMsgID(rec.MessageID)
	id, err := db.UpsertMessage(rec)
	if err != nil {
		t.Fatalf("UpsertMessage(%q) failed: %v", rec.MessageID, err)
	}
	return id
}

func newTestMessageService(t *testing.T) (*MessageService, *database.Database) {
	t.Helper()
	cfg, db, md, _, pub := setupMessageServiceTestEnv(t)
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@kernel.org"
	cfg.SMTP.Aliases = []string{"dev@example.com"}
	cfg.IMAP.Username = "dev@kernel.org"
	return NewMessageService(cfg, db, md, nil, &recordingIMAPSyncer{}, pub), db
}

func TestComputeRepliesToMe_EmptyDatabase(t *testing.T) {
	svc, _ := newTestMessageService(t)

	res, err := svc.ComputeRepliesToMe()
	if err != nil {
		t.Fatalf("ComputeRepliesToMe failed: %v", err)
	}
	if res.Messages == nil || len(res.Messages) != 0 {
		t.Fatalf("expected non-nil empty Messages, got %#v", res.Messages)
	}
	if res.Subtrees == nil || len(res.Subtrees) != 0 {
		t.Fatalf("expected non-nil empty Subtrees, got %#v", res.Subtrees)
	}
	if res.UnreadCount != 0 || res.TotalCount != 0 {
		t.Fatalf("expected counts (0, 0), got (%d, %d)", res.UnreadCount, res.TotalCount)
	}

	vID := constants.VirtualFolderIDRepliesToMe
	msgs, err := svc.ListMessages(&vID, 0, 0, "date", "desc", true)
	if err != nil {
		t.Fatalf("ListMessages virtual failed: %v", err)
	}
	if msgs == nil || len(msgs) != 0 {
		t.Fatalf("expected non-nil empty slice from ListMessages, got %#v", msgs)
	}
}

func TestComputeRepliesToMe_PatchSeriesSubtreeIsolation(t *testing.T) {
	svc, db := newTestMessageService(t)
	inbox := mustCreateTestFolder(t, db, "INBOX", true)
	sent := mustCreateTestFolder(t, db, constants.FolderSent, false)

	// 5-part series from user: 0/5 -> 1/5..5/5
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "series-0@kernel.org", FolderID: sent.ID,
		Subject: "[PATCH 0/5] tracing cleanup", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		Date: "Tue, 01 Dec 2026 10:00:00 +0000", EpochTimestamp: 1000, IsRead: true,
	})
	for i := 1; i <= 5; i++ {
		uid := uint32(10 + i)
		mustInsertTestMsg(t, db, database.MessageRecord{
			MessageID: "series-" + string(rune('0'+i)) + "@kernel.org", FolderID: inbox.ID, IMAPUID: &uid,
			Subject: "[PATCH " + string(rune('0'+i)) + "/5] patch item", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
			InReplyTo: "<series-0@kernel.org>", ReferencesHeader: "<series-0@kernel.org>",
			Date: "Tue, 01 Dec 2026 10:01:00 +0000", EpochTimestamp: 1000 + int64(i), IsPatch: true, IsRead: true,
		})
	}

	// Unread reply to 3/5 + self follow-up + read second reply from reviewer
	uidR3 := uint32(20)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "reply-to-3@example.com", FolderID: inbox.ID, IMAPUID: &uidR3,
		Subject: "Re: [PATCH 3/5] patch item", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<series-3@kernel.org>", ReferencesHeader: "<series-0@kernel.org> <series-3@kernel.org>",
		EpochTimestamp: 2000, IsRead: false,
	})
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "followup-3@kernel.org", FolderID: sent.ID,
		Subject: "Re: [PATCH 3/5] patch item", FromName: "Kernel Developer", FromAddr: "dev@example.com",
		InReplyTo: "<reply-to-3@example.com>", ReferencesHeader: "<series-0@kernel.org> <series-3@kernel.org> <reply-to-3@example.com>",
		EpochTimestamp: 2100, IsRead: true,
	})
	uidR3b := uint32(21)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "reply-to-3b@example.com", FolderID: inbox.ID, IMAPUID: &uidR3b,
		Subject: "Re: [PATCH 3/5] patch item", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<followup-3@kernel.org>", ReferencesHeader: "<series-0@kernel.org> <series-3@kernel.org> <reply-to-3@example.com> <followup-3@kernel.org>",
		EpochTimestamp: 2200, IsRead: true,
	})

	// Case A: only 3/5 received replies -> 0/5, 1/5, 2/5, 4/5, 5/5 must remain hidden.
	res, err := svc.ComputeRepliesToMe()
	if err != nil {
		t.Fatalf("ComputeRepliesToMe failed: %v", err)
	}
	if res.TotalCount != 4 || res.UnreadCount != 1 {
		t.Fatalf("got TotalCount=%d UnreadCount=%d, want 4 and 1", res.TotalCount, res.UnreadCount)
	}
	if len(res.Subtrees) != 1 || res.Subtrees[0].RootCleanMsgID != "series-3@kernel.org" {
		t.Fatalf("unexpected subtrees: %#v", res.Subtrees)
	}
	vID := constants.VirtualFolderIDRepliesToMe
	threaded, err := svc.ListMessages(&vID, 0, 0, "date", "desc", true)
	if err != nil {
		t.Fatalf("ListMessages failed: %v", err)
	}
	if len(threaded) != 4 {
		t.Fatalf("expected 4 threaded messages, got %d", len(threaded))
	}
	if threaded[0].MessageID != "series-3@kernel.org" || threaded[0].ThreadDepth != 0 || !threaded[0].IsFromMe {
		t.Fatalf("unexpected root message in thread: %+v", threaded[0])
	}
	if threaded[1].MessageID != "reply-to-3@example.com" || threaded[1].ThreadDepth != 1 || threaded[1].IsFromMe {
		t.Fatalf("unexpected first reply: %+v", threaded[1])
	}
	if threaded[2].MessageID != "followup-3@kernel.org" || threaded[2].ThreadDepth != 2 || !threaded[2].IsFromMe {
		t.Fatalf("unexpected follow-up: %+v", threaded[2])
	}

	// Case B: cover letter 0/5 ALSO gets a reply -> unreplied 1/5, 2/5, 4/5, 5/5 MUST still stay excluded,
	// and verifying multi-replied patch series without follow-ups keeps HasMyFollowUp=false!
	uidR0 := uint32(22)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "reply-to-0@example.com", FolderID: inbox.ID, IMAPUID: &uidR0,
		Subject: "Re: [PATCH 0/5] tracing cleanup", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<series-0@kernel.org>", ReferencesHeader: "<series-0@kernel.org>",
		EpochTimestamp: 2300, IsRead: true,
	})
	res2, err := svc.ComputeRepliesToMe()
	if err != nil {
		t.Fatalf("ComputeRepliesToMe case B failed: %v", err)
	}
	if res2.TotalCount != 6 || res2.UnreadCount != 1 {
		t.Fatalf("case B: got TotalCount=%d UnreadCount=%d, want 6 and 1", res2.TotalCount, res2.UnreadCount)
	}
	for _, m := range res2.Messages {
		if m.MessageID == "series-1@kernel.org" || m.MessageID == "series-2@kernel.org" ||
			m.MessageID == "series-4@kernel.org" || m.MessageID == "series-5@kernel.org" {
			t.Errorf("unreplied sibling patch %s leaked into Replies to Me", m.MessageID)
		}
	}

	// Verify multi-replied standalone series (0/2 and 2/2 both replied, no follow-up) does not falsely set HasMyFollowUp=true.
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "no-followup-0@kernel.org", FolderID: sent.ID,
		Subject: "[PATCH 0/2] standalone", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		EpochTimestamp: 3000, IsRead: true,
	})
	uidNF2, uidNFR0, uidNFR2 := uint32(31), uint32(32), uint32(33)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "no-followup-2@kernel.org", FolderID: inbox.ID, IMAPUID: &uidNF2,
		Subject: "[PATCH 2/2] standalone", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		InReplyTo: "<no-followup-0@kernel.org>", EpochTimestamp: 3001, IsPatch: true, IsRead: true,
	})
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "nf-reply-0@example.com", FolderID: inbox.ID, IMAPUID: &uidNFR0,
		Subject: "Re: [PATCH 0/2] standalone", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<no-followup-0@kernel.org>", EpochTimestamp: 3010, IsRead: true,
	})
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "nf-reply-2@example.com", FolderID: inbox.ID, IMAPUID: &uidNFR2,
		Subject: "Re: [PATCH 2/2] standalone", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<no-followup-2@kernel.org>", EpochTimestamp: 3020, IsRead: true,
	})
	resNF, err := svc.ComputeRepliesToMe()
	if err != nil {
		t.Fatalf("ComputeRepliesToMe no-followup failed: %v", err)
	}
	for _, sub := range resNF.Subtrees {
		if sub.RootCleanMsgID == "no-followup-0@kernel.org" && sub.HasMyFollowUp {
			t.Errorf("multi-replied patch series with no user replies got HasMyFollowUp=true, want false")
		}
	}
}

func TestComputeRepliesToMe_OutOfOrderTimestampsDescendantTraversal(t *testing.T) {
	svc, db := newTestMessageService(t)
	inbox := mustCreateTestFolder(t, db, "INBOX", true)
	sent := mustCreateTestFolder(t, db, constants.FolderSent, false)

	// S1 -> R1 (Epoch 2000, later clock) -> S2 (self, Epoch 1400) -> R2 (other, Epoch 1500) + S3 (self addendum, Epoch 1600)
	// R2 runs earlier in orderedKeys than R1 and marks included[S2]=true; R1 must still walk descendants of S2 to reach S3!
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "ooo-s1@kernel.org", FolderID: sent.ID,
		Subject: "Re: out of order", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		EpochTimestamp: 1000, IsRead: true,
	})
	uidR1, uidR2 := uint32(1), uint32(2)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "ooo-r1@example.com", FolderID: inbox.ID, IMAPUID: &uidR1,
		Subject: "Re: out of order", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<ooo-s1@kernel.org>", EpochTimestamp: 2000, IsRead: false,
	})
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "ooo-s2@kernel.org", FolderID: sent.ID,
		Subject: "Re: out of order", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		InReplyTo: "<ooo-r1@example.com>", EpochTimestamp: 1400, IsRead: true,
	})
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "ooo-r2@example.com", FolderID: inbox.ID, IMAPUID: &uidR2,
		Subject: "Re: out of order", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<ooo-s2@kernel.org>", EpochTimestamp: 1500, IsRead: true,
	})
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "ooo-s3@kernel.org", FolderID: sent.ID,
		Subject: "Re: out of order addendum", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		InReplyTo: "<ooo-s2@kernel.org>", EpochTimestamp: 1600, IsRead: true,
	})

	res, err := svc.ComputeRepliesToMe()
	if err != nil {
		t.Fatalf("ComputeRepliesToMe out-of-order failed: %v", err)
	}
	if res.TotalCount != 5 {
		t.Fatalf("got TotalCount=%d, want 5 (S1, R1, S2, R2, S3)", res.TotalCount)
	}
}

func TestComputeRepliesToMe_MidThreadAndSentSupplementation(t *testing.T) {
	svc, db := newTestMessageService(t)
	inbox := mustCreateTestFolder(t, db, "INBOX", true)
	b4 := mustCreateTestFolder(t, db, constants.FolderB4Imports, false)
	sent := mustCreateTestFolder(t, db, constants.FolderSent, false)

	// External thread root (Alice) and sibling branch (Bob) should NOT be included
	uidA := uint32(1)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "alice-root@example.com", FolderID: inbox.ID, IMAPUID: &uidA,
		Subject: "[RFC] fprobe rework", FromName: "Alice", FromAddr: "alice@example.com",
		EpochTimestamp: 1000, IsRead: false,
	})
	uidB := uint32(2)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "bob-sibling@example.com", FolderID: inbox.ID, IMAPUID: &uidB,
		Subject: "Re: [RFC] fprobe rework", FromName: "Bob", FromAddr: "bob@example.com",
		InReplyTo: "<alice-root@example.com>", EpochTimestamp: 1100, IsRead: false,
	})

	// User's mid-thread comment exists ONLY in Sent (and intentionally marked unread to verify
	// self-authored messages do NOT count toward UnreadCount).
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "my-mid@kernel.org", FolderID: sent.ID,
		Subject: "Re: [RFC] fprobe rework", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		InReplyTo: "<alice-root@example.com>", ReferencesHeader: "<alice-root@example.com>",
		EpochTimestamp: 1200, IsRead: false,
	})

	// Carol replies to user's mid-thread comment (unread in b4-imports)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "carol-reply@example.com", FolderID: b4.ID,
		Subject: "Re: [RFC] fprobe rework", FromName: "Carol", FromAddr: "carol@example.com",
		InReplyTo: "<my-mid@kernel.org>", ReferencesHeader: "<alice-root@example.com> <my-mid@kernel.org>",
		EpochTimestamp: 1300, IsRead: false,
	})

	// Also verify missing intermediate non-self parent recovered via References
	uidC2 := uint32(3)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "missing-hop-reply@example.com", FolderID: inbox.ID, IMAPUID: &uidC2,
		Subject: "Re: [RFC] fprobe rework", FromName: "Carol", FromAddr: "carol@example.com",
		InReplyTo:        "<missing-external@example.com>",
		ReferencesHeader: "<alice-root@example.com> <my-mid@kernel.org> <missing-external@example.com>",
		EpochTimestamp:   1400, IsRead: true,
	})

	res, err := svc.ComputeRepliesToMe()
	if err != nil {
		t.Fatalf("ComputeRepliesToMe failed: %v", err)
	}
	if res.TotalCount != 3 || res.UnreadCount != 1 {
		t.Fatalf("got TotalCount=%d UnreadCount=%d, want 3 and 1", res.TotalCount, res.UnreadCount)
	}

	folders, err := svc.ListFoldersWithVirtual()
	if err != nil {
		t.Fatalf("ListFoldersWithVirtual failed: %v", err)
	}
	if len(folders) == 0 || folders[0].ID != constants.VirtualFolderIDRepliesToMe || !folders[0].IsVirtual || folders[0].Name != constants.FolderRepliesToMe {
		t.Fatalf("expected virtual folder first, got %+v", folders)
	}
	if folders[0].UnreadCount != 1 || folders[0].TotalCount != 3 {
		t.Fatalf("unexpected virtual folder counts: %+v", folders[0])
	}

	vID := constants.VirtualFolderIDRepliesToMe
	threaded, err := svc.ListMessages(&vID, 0, 0, "date", "desc", true)
	if err != nil {
		t.Fatalf("ListMessages failed: %v", err)
	}
	if len(threaded) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(threaded))
	}
	if threaded[0].MessageID != "my-mid@kernel.org" || threaded[0].FolderName != constants.FolderSent || threaded[0].ThreadDepth != 0 {
		t.Fatalf("expected Sent root parent at depth 0, got %+v", threaded[0])
	}
}

func TestComputeRepliesToMe_DeduplicationExcludedFoldersAndCycles(t *testing.T) {
	svc, db := newTestMessageService(t)
	inbox := mustCreateTestFolder(t, db, "INBOX", true)
	b4 := mustCreateTestFolder(t, db, constants.FolderB4Imports, false)
	sent := mustCreateTestFolder(t, db, constants.FolderSent, false)
	drafts := mustCreateTestFolder(t, db, constants.FolderDrafts, false)
	trash := mustCreateTestFolder(t, db, constants.FolderTrash, false)
	ai := mustCreateTestFolder(t, db, constants.FolderAIReviews, false)

	// User email in both Sent (using alternate FromAddr) and INBOX -> deduplicated copy prefers INBOX AND remains IsFromMe
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "dup-self@example.org", FolderID: sent.ID,
		Subject: "Question on kprobes", FromName: "Kernel Developer", FromAddr: "alt-other@example.org",
		EpochTimestamp: 1000, IsRead: true,
	})
	uidSelfInbox := uint32(50)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "dup-self@example.org", FolderID: inbox.ID, IMAPUID: &uidSelfInbox,
		Subject: "Question on kprobes", FromName: "Kernel Developer", FromAddr: "alt-other@example.org",
		EpochTimestamp: 1000, IsRead: true,
	})

	// Reply exists in both b4-imports (unread) and INBOX (read) -> prefers IMAP copy in INBOX
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "dup-reply@example.com", FolderID: b4.ID,
		Subject: "Re: Question on kprobes", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<dup-self@example.org>", EpochTimestamp: 1100, IsRead: false,
	})
	uidReplyInbox := uint32(51)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "dup-reply@example.com", FolderID: inbox.ID, IMAPUID: &uidReplyInbox,
		Subject: "Re: Question on kprobes", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<dup-self@example.org>", EpochTimestamp: 1100, IsRead: true,
	})

	// Replies inside Drafts, Trash, AI-reviews must be ignored completely
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "draft-reply@example.com", FolderID: drafts.ID,
		Subject: "Re: Question on kprobes", FromName: "Draft Author", FromAddr: "other@example.com",
		InReplyTo: "<dup-self@example.org>", EpochTimestamp: 1200,
	})
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "trash-reply@example.com", FolderID: trash.ID,
		Subject: "Re: Question on kprobes", FromName: "Deleted", FromAddr: "other@example.com",
		InReplyTo: "<dup-self@example.org>", EpochTimestamp: 1201,
	})
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "ai-reply@example.com", FolderID: ai.ID,
		Subject: "AI review: Question on kprobes", FromName: "AI review", FromAddr: "ai@localhost",
		InReplyTo: "<dup-self@example.org>", EpochTimestamp: 1202,
	})

	// Cyclic headers on an external pair must not hang
	uidCyc1, uidCyc2 := uint32(60), uint32(61)
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "cyc-1@example.com", FolderID: inbox.ID, IMAPUID: &uidCyc1,
		Subject: "Cycle 1", FromAddr: "a@example.com", InReplyTo: "<cyc-2@example.com>", EpochTimestamp: 1300,
	})
	mustInsertTestMsg(t, db, database.MessageRecord{
		MessageID: "cyc-2@example.com", FolderID: inbox.ID, IMAPUID: &uidCyc2,
		Subject: "Cycle 2", FromAddr: "b@example.com", InReplyTo: "<cyc-1@example.com>", EpochTimestamp: 1301,
	})

	res, err := svc.ComputeRepliesToMe()
	if err != nil {
		t.Fatalf("ComputeRepliesToMe failed: %v", err)
	}
	if res.TotalCount != 2 {
		t.Fatalf("expected 2 deduplicated messages, got %d", res.TotalCount)
	}
	if res.UnreadCount != 0 {
		t.Fatalf("got UnreadCount=%d, want 0 (IMAP copy is read)", res.UnreadCount)
	}
	for _, m := range res.Messages {
		if m.FolderName != "INBOX" {
			t.Errorf("expected deduplicated representative from INBOX, got %q (%s)", m.FolderName, m.MessageID)
		}
		if m.MessageID == "dup-self@example.org" && !m.IsFromMe {
			t.Errorf("expected Sent-corroborated copy in INBOX to preserve IsFromMe=true")
		}
	}

	// Flat pagination & sorting check
	vID := constants.VirtualFolderIDRepliesToMe
	flat, err := svc.ListMessages(&vID, 1, 1, "date", "desc", false)
	if err != nil {
		t.Fatalf("ListMessages flat paginated failed: %v", err)
	}
	if len(flat) != 1 || flat[0].MessageID != "dup-self@example.org" {
		t.Fatalf("unexpected flat paginated result: %+v", flat)
	}
}
