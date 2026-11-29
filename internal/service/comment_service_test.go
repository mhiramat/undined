package service

import (
	"errors"
	"path/filepath"
	"testing"

	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

type publishedEvent struct {
	eventType string
	payload   map[string]any
}

type recordingEventPublisher struct {
	events []publishedEvent
}

func (r *recordingEventPublisher) Publish(eventType string, payload any) {
	m, _ := payload.(map[string]any)
	r.events = append(r.events, publishedEvent{
		eventType: eventType,
		payload:   m,
	})
}

func setupCommentServiceTestEnv(t *testing.T) (*database.Database, *mailstore.Store, *recordingEventPublisher) {
	t.Helper()
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	md := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	ms := mailstore.New(db, md)
	pub := &recordingEventPublisher{}
	return db, ms, pub
}

func seedTestPatchMessage(t *testing.T, ms *mailstore.Store, rawEmail string) *database.Message {
	t.Helper()
	dbID, _, err := ms.StoreAndIndex("b4-imports", false, []byte(rawEmail), "S")
	if err != nil {
		t.Fatalf("StoreAndIndex failed: %v", err)
	}
	msg, err := ms.DB.GetMessageByID(dbID)
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByID(%d) = (%v, %v), want non-nil message", dbID, msg, err)
	}
	return msg
}

func TestCommentServicePostReviewCommentSidePriorityAndFallback(t *testing.T) {
	db, ms, pub := setupCommentServiceTestEnv(t)
	svc := NewCommentService(db, pub)

	// Hunk 1 adds new line 20 only (old lines stop at 11);
	// Hunk 2 deletes old line 20 only (new lines start at 30).
	// Requesting side "old" for line 20 must search all hunks on old side first
	// and select Hunk 2's "old" side rather than matching Hunk 1's "new" line 20.
	rawPatch := "From: Kernel Developer <dev@kernel.org>\n" +
		"Subject: [PATCH] kernel/trace: sample change\n" +
		"Message-ID: <patch-side@kernel.org>\n" +
		"Date: Mon, 1 Jan 2026 00:00:00 +0000\n\n" +
		"First description line\n" +
		"Second description line\n" +
		"---\n" +
		"diff --git a/kernel/trace/ftrace.c b/kernel/trace/ftrace.c\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/kernel/trace/ftrace.c\n" +
		"+++ b/kernel/trace/ftrace.c\n" +
		"@@ -10,1 +18,3 @@ void func_a(void)\n" +
		" ctx_top();\n" +
		"+added_line_19();\n" +
		"+added_line_20();\n" +
		"@@ -20,2 +30,1 @@ void func_b(void)\n" +
		"-deleted_line_20();\n" +
		" keep();\n" +
		"@@ -40,1 +49,2 @@ void func_c(void)\n" +
		" keep_c();\n" +
		"+added_only_50();\n" +
		"-- \n2.43.0\n"

	orig := seedTestPatchMessage(t, ms, rawPatch)

	// 1. Line 20 exists on new in hunk 1 and old in hunk 2: requesting "old" preserves "old".
	resOld, err := svc.PostReviewComment(orig, PostReviewCommentInput{
		RequestedMessageID: orig.MessageID,
		Target:             "b/kernel/trace/ftrace.c:20",
		Comment:            "check deleted line 20 in hunk 2",
		Side:               "old",
	})
	if err != nil {
		t.Fatalf("PostReviewComment(old) error = %v, want nil", err)
	}
	if !resOld.Mapped || resOld.Side != "old" || resOld.File != "kernel/trace/ftrace.c" {
		t.Fatalf("PostReviewComment(old) = %+v, want Mapped=true Side=old File=kernel/trace/ftrace.c", resOld)
	}

	// 2. Added-only line 50 exists only on new side: requesting "old" falls back to "new".
	resFallback, err := svc.PostReviewComment(orig, PostReviewCommentInput{
		RequestedMessageID: orig.MessageID,
		Target:             "kernel/trace/ftrace.c:50",
		Comment:            "added line comment",
		Side:               "old",
	})
	if err != nil {
		t.Fatalf("PostReviewComment(fallback) error = %v, want nil", err)
	}
	if !resFallback.Mapped || resFallback.Side != "new" {
		t.Fatalf("PostReviewComment(fallback) = %+v, want Mapped=true Side=new", resFallback)
	}

	// 3. DESCRIPTION target normalization & line check.
	resDesc, err := svc.PostReviewComment(orig, PostReviewCommentInput{
		RequestedMessageID: orig.MessageID,
		Target:             "description:2",
		Comment:            "clarify commit log",
	})
	if err != nil {
		t.Fatalf("PostReviewComment(description) error = %v, want nil", err)
	}
	if !resDesc.Mapped || resDesc.File != "DESCRIPTION" || resDesc.Side != "new" {
		t.Fatalf("PostReviewComment(description) = %+v, want Mapped=true File=DESCRIPTION Side=new", resDesc)
	}

	// 4. Unmapped line still persists comment with Mapped=false.
	resUnmapped, err := svc.PostReviewComment(orig, PostReviewCommentInput{
		RequestedMessageID: orig.MessageID,
		Target:             "kernel/trace/ftrace.c:999",
		Comment:            "out of range",
		Side:               "new",
	})
	if err != nil {
		t.Fatalf("PostReviewComment(unmapped) error = %v, want nil", err)
	}
	if resUnmapped.Mapped {
		t.Fatalf("resUnmapped.Mapped = %v, want false", resUnmapped.Mapped)
	}

	if len(pub.events) != 4 {
		t.Fatalf("len(pub.events) = %d, want 4", len(pub.events))
	}
	for i, ev := range pub.events {
		if ev.eventType != "review.comment_added" {
			t.Errorf("events[%d].eventType = %q, want %q", i, ev.eventType, "review.comment_added")
		}
	}

	updatedOrig, err := db.GetMessageByID(orig.ID)
	if err != nil || updatedOrig == nil || !updatedOrig.HasNotes {
		t.Fatalf("GetMessageByID(%d) = (%+v, %v), want HasNotes=true", orig.ID, updatedOrig, err)
	}
}

func TestCommentServiceValidationAndCRUDLifecycle(t *testing.T) {
	db, ms, pub := setupCommentServiceTestEnv(t)
	svc := NewCommentService(db, nil)
	svc.SetEvents(pub)

	orig := seedTestPatchMessage(t, ms,
		"From: Kernel Developer <dev@kernel.org>\nSubject: [PATCH] crud\nMessage-ID: <crud@kernel.org>\nDate: Mon, 1 Jan 2026 00:00:00 +0000\n\nBody line 1\n")

	invalidCases := []struct {
		target string
		want   string
	}{
		{"no_colon", "Invalid target format"},
		{":10", "Missing file part"},
		{"file.c:abc", "Invalid line number"},
		{"file.c:0", "Non-positive line number"},
		{"file.c:-5", "Non-positive line number"},
	}
	for _, tc := range invalidCases {
		_, err := svc.PostReviewComment(orig, PostReviewCommentInput{
			RequestedMessageID: orig.MessageID,
			Target:             tc.target,
			Comment:            "text",
			Side:               "new",
		})
		var valErr *CommentValidationError
		if !errors.As(err, &valErr) || valErr.Reason != tc.want {
			t.Errorf("PostReviewComment(target=%q) error = %v, want reason %q", tc.target, err, tc.want)
		}
	}

	_, err := svc.PostReviewComment(nil, PostReviewCommentInput{
		RequestedMessageID: "missing@kernel.org",
		Target:             "file.c:1",
		Comment:            "text",
		Side:               "new",
	})
	if err == nil {
		t.Fatal("PostReviewComment(nil) error = nil, want CommentValidationError")
	}
	var valErr *CommentValidationError
	if !errors.As(err, &valErr) || valErr.Reason != "Message not found" {
		t.Errorf("PostReviewComment(nil) error = %v, want reason %q", err, "Message not found")
	}

	// SaveComment(nil) returns error
	if _, err := svc.SaveComment(nil); err == nil {
		t.Error("SaveComment(nil) error = nil, want non-nil")
	}

	// SaveComment normalizes DESCRIPTION and emits event
	saved, err := svc.SaveComment(&database.PatchComment{
		MessageID: orig.MessageID,
		FilePath:  "description",
		LineNo:    1,
		Side:      "new",
		Text:      "saved comment",
		State:     "draft",
	})
	if err != nil || saved == nil || saved.FilePath != "DESCRIPTION" {
		t.Fatalf("SaveComment = (%+v, %v), want FilePath=DESCRIPTION", saved, err)
	}

	list, err := svc.ListComments(orig.MessageID, "")
	if err != nil || len(list) != 1 {
		t.Fatalf("ListComments = (len %d, %v), want len 1", len(list), err)
	}

	// Empty list returns non-nil slice
	emptyList, err := svc.ListComments("none@kernel.org", "submitted")
	if err != nil || emptyList == nil || len(emptyList) != 0 {
		t.Fatalf("ListComments(empty) = (%#v, %v), want non-nil empty slice", emptyList, err)
	}

	pub.events = nil
	discarded, err := svc.DiscardDraftComments(orig.MessageID)
	if err != nil || discarded != 1 {
		t.Fatalf("DiscardDraftComments = (%d, %v), want (1, nil)", discarded, err)
	}
	if len(pub.events) != 1 || pub.events[0].eventType != "review.comment_added" || pub.events[0].payload["action"] != "discarded" || pub.events[0].payload["discarded_count"] != int64(1) {
		t.Errorf("DiscardDraftComments events = %+v, want review.comment_added action=discarded discarded_count=1", pub.events)
	}

	// Save another and verify DeleteComment SSE payload
	saved2, err := svc.SaveComment(&database.PatchComment{
		MessageID: orig.MessageID,
		FilePath:  "a.c",
		LineNo:    2,
		Text:      "to delete",
		State:     "draft",
	})
	if err != nil {
		t.Fatalf("SaveComment 2 error = %v, want nil", err)
	}
	pub.events = nil
	if err := svc.DeleteComment(saved2.ID); err != nil {
		t.Fatalf("DeleteComment(%d) error = %v, want nil", saved2.ID, err)
	}
	if len(pub.events) != 1 || pub.events[0].eventType != "review.comment_added" || pub.events[0].payload["action"] != "deleted" || pub.events[0].payload["comment_id"] != saved2.ID {
		t.Errorf("DeleteComment events = %+v, want review.comment_added action=deleted comment_id=%d", pub.events, saved2.ID)
	}

	after, err := svc.ListComments(orig.MessageID, "")
	if err != nil || len(after) != 0 {
		t.Fatalf("ListComments(after delete) = (len %d, %v), want 0", len(after), err)
	}
}

func TestCommentServiceUninitializedDBGuards(t *testing.T) {
	candidates := []struct {
		name string
		svc  *CommentService
	}{
		{name: "nil service", svc: nil},
		{name: "nil database", svc: NewCommentService(nil, nil)},
		{name: "empty database handle", svc: NewCommentService(&database.Database{}, nil)},
	}

	for _, tc := range candidates {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.svc.ListComments("msg@kernel.org", ""); !errors.Is(err, ErrDatabaseNotInitialized) {
				t.Errorf("ListComments err = %v, want %v", err, ErrDatabaseNotInitialized)
			}
			if _, err := tc.svc.SaveComment(&database.PatchComment{MessageID: "msg@kernel.org", Text: "x"}); !errors.Is(err, ErrDatabaseNotInitialized) {
				t.Errorf("SaveComment err = %v, want %v", err, ErrDatabaseNotInitialized)
			}
			if _, err := tc.svc.DiscardDraftComments("msg@kernel.org"); !errors.Is(err, ErrDatabaseNotInitialized) {
				t.Errorf("DiscardDraftComments err = %v, want %v", err, ErrDatabaseNotInitialized)
			}
			if err := tc.svc.DeleteComment(1); !errors.Is(err, ErrDatabaseNotInitialized) {
				t.Errorf("DeleteComment err = %v, want %v", err, ErrDatabaseNotInitialized)
			}
			if _, err := tc.svc.PostReviewComment(nil, PostReviewCommentInput{
				RequestedMessageID: "msg@kernel.org",
				Target:             "file.c:1",
				Comment:            "x",
			}); !errors.Is(err, ErrDatabaseNotInitialized) {
				t.Errorf("PostReviewComment err = %v, want %v", err, ErrDatabaseNotInitialized)
			}
		})
	}
}
