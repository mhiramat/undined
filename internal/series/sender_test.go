package series

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/events"
	"undined-go/internal/service"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

type capturedSMTPMsg struct {
	Recipients []string
	Data       string
}

type mockSMTPServer struct {
	ln           net.Listener
	mu           sync.Mutex
	messages     []capturedSMTPMsg
	failOnNumber int // 1-based message count to fail with 550; 0 disables failure
	attemptCount int
}

func newMockSMTPServer(t *testing.T) *mockSMTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen for mock SMTP: %v", err)
	}
	s := &mockSMTPServer{ln: ln}
	go s.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *mockSMTPServer) addr() (string, int) {
	a := s.ln.Addr().(*net.TCPAddr)
	return a.IP.String(), a.Port
}

func (s *mockSMTPServer) setFailOnNumber(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failOnNumber = n
}

func (s *mockSMTPServer) getMessages() []capturedSMTPMsg {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]capturedSMTPMsg, len(s.messages))
	copy(out, s.messages)
	return out
}

func (s *mockSMTPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *mockSMTPServer) handleConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	writeLine := func(line string) {
		_, _ = w.WriteString(line + "\r\n")
		_ = w.Flush()
	}

	writeLine("220 mock-smtp.local ESMTP")
	var rcpts []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(trimmed)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			writeLine("250-mock-smtp.local")
			writeLine("250 8BITMIME")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			writeLine("250 OK")
		case strings.HasPrefix(upper, "RCPT TO:"):
			rcpts = append(rcpts, strings.TrimSpace(trimmed[len("RCPT TO:"):]))
			writeLine("250 OK")
		case upper == "DATA":
			s.mu.Lock()
			s.attemptCount++
			shouldFail := s.failOnNumber > 0 && s.attemptCount == s.failOnNumber
			s.mu.Unlock()
			if shouldFail {
				writeLine("550 Simulated SMTP failure")
				continue
			}
			writeLine("354 End data with <CR><LF>.<CR><LF>")
			var body strings.Builder
			for {
				dataLine, dErr := r.ReadString('\n')
				if dErr != nil {
					return
				}
				if strings.TrimRight(dataLine, "\r\n") == "." {
					break
				}
				body.WriteString(dataLine)
			}
			s.mu.Lock()
			s.messages = append(s.messages, capturedSMTPMsg{
				Recipients: append([]string(nil), rcpts...),
				Data:       body.String(),
			})
			s.mu.Unlock()
			writeLine("250 OK")
		case upper == "QUIT":
			writeLine("221 Bye")
			return
		default:
			writeLine("250 OK")
		}
	}
}

func stageSampleSeriesForTest(t *testing.T, mgr *Manager, count int) string {
	t.Helper()
	draftFolder, err := mgr.DB.GetOrCreateFolder(constants.FolderDrafts, false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder failed: %v", err)
	}
	seriesID := "ser_send_test"
	now := time.Now().UTC()
	items := make([]*database.PatchSeriesItem, 0, count)
	rootMsgID := smtp.GenerateGitSendEmailMessageID(now, 12345, 1, "dev@kernel.org")

	for i := 0; i < count; i++ {
		msgID := smtp.GenerateGitSendEmailMessageID(now, 12345, i+1, "dev@kernel.org")
		subj := fmt.Sprintf("[PATCH %d/%d] fprobe: step %d", i, count-1, i)
		body := fmt.Sprintf("Body for patch %d.\n\nSigned-off-by: Kernel Developer <dev@kernel.org>\n---\n kernel/trace/fprobe.c | 2 +-\n\ndiff --git a/kernel/trace/fprobe.c b/kernel/trace/fprobe.c\n--- a/kernel/trace/fprobe.c\n+++ b/kernel/trace/fprobe.c\n@@ -1,1 +1,1 @@\n-\told_%d();\n+\tnew_%d();\n", i, i, i)
		if i == 0 {
			body = "Cover letter overview.\n"
		}
		inReply := ""
		refs := ""
		if i > 0 {
			inReply = rootMsgID
			refs = rootMsgID
		}
		raw, _ := smtp.BuildPlainTextMessage(mgr.Config, smtp.PlainTextMessageOptions{
			To:         "linux-kernel@vger.kernel.org",
			Cc:         "linux-trace-kernel@vger.kernel.org",
			Subject:    subj,
			Body:       body,
			InReplyTo:  inReply,
			References: refs,
			MessageID:  msgID,
			ExtraHeaders: []smtp.HeaderField{
				{Name: "X-Undine-Series-ID", Value: seriesID},
				{Name: "X-Undine-Series-Index", Value: strconv.Itoa(i)},
				{Name: "X-Undine-Series-Total", Value: strconv.Itoa(count)},
			},
		})
		savedPath, err := mgr.Maildir.AddMessage(constants.FolderDrafts, []byte(raw), constants.FlagDraft)
		if err != nil {
			t.Fatalf("AddMessage failed: %v", err)
		}
		dbID, err := mailstore.New(mgr.DB, mgr.Maildir).IndexEmailFile(draftFolder.ID, savedPath)
		if err != nil {
			t.Fatalf("IndexEmailFile failed: %v", err)
		}
		items = append(items, &database.PatchSeriesItem{
			SeriesID:      seriesID,
			SeqIndex:      i,
			IsCoverLetter: i == 0,
			DraftMsgID:    strconv.FormatInt(dbID, 10),
			RFCMessageID:  msgID,
			Subject:       subj,
			Status:        database.SeriesItemStatusDraft,
		})
	}

	series := &database.PatchSeriesDraft{
		SeriesID:     seriesID,
		SeriesKey:    "topic/test-send:v1",
		Branch:       "topic/test-send",
		Version:      1,
		ToAddrs:      []string{"linux-kernel@vger.kernel.org"},
		CcAddrs:      []string{"linux-trace-kernel@vger.kernel.org"},
		Status:       database.SeriesStatusDraft,
		SendDelaySec: 1,
	}
	if err := mgr.DB.CreatePatchSeriesDraft(series, items); err != nil {
		t.Fatalf("CreatePatchSeriesDraft failed: %v", err)
	}
	return seriesID
}

func TestSequentialSendFailureAndDuplicateFreeResume(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	mockSMTP := newMockSMTPServer(t)
	host, port := mockSMTP.addr()

	cfg := config.NewDefaultConfig()
	cfg.SMTP.Host = host
	cfg.SMTP.Port = port
	cfg.SMTP.UseSSL = false
	cfg.SMTP.UseSTARTTLS = false
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@kernel.org"

	smtpClient := smtp.NewClient(cfg, store, db)
	hub := events.NewHub()
	mgr := NewManager(cfg, db, store, smtpClient, hub)
	fastDelay := 10 * time.Millisecond
	mgr.delayOverride = &fastDelay

	seriesID := stageSampleSeriesForTest(t, mgr, 4) // 0/3, 1/3, 2/3, 3/3

	// Inject SMTP failure on the 3rd transmission (item seq_index 2).
	mockSMTP.setFailOnNumber(3)
	if err := mgr.StartSend(seriesID); err != nil {
		t.Fatalf("StartSend failed: %v", err)
	}
	mgr.Wait()

	afterFail, err := db.GetPatchSeriesDraft(seriesID)
	if err != nil || afterFail == nil {
		t.Fatalf("GetPatchSeriesDraft after fail: %v", err)
	}
	if afterFail.Status != database.SeriesStatusFailed {
		t.Errorf("series status = %q, want %q", afterFail.Status, database.SeriesStatusFailed)
	}
	wantStatuses := []string{
		database.SeriesItemStatusSent,
		database.SeriesItemStatusSent,
		database.SeriesItemStatusFailed,
		database.SeriesItemStatusDraft,
	}
	for i, want := range wantStatuses {
		if afterFail.Items[i].Status != want {
			t.Errorf("item[%d].Status = %q, want %q", i, afterFail.Items[i].Status, want)
		}
	}
	if len(mockSMTP.getMessages()) != 2 {
		t.Fatalf("sent count after failure = %d, want 2", len(mockSMTP.getMessages()))
	}

	// While partially sent/failed, LoadDetail must still load bodies of already-sent items from Sent.
	partialDetail, err := mgr.LoadDetail(seriesID)
	if err != nil || partialDetail == nil {
		t.Fatalf("LoadDetail(%q) = (%+v, %v), want non-nil detail and nil error", seriesID, partialDetail, err)
	}
	if len(partialDetail.Items) < 2 {
		t.Fatalf("len(LoadDetail(%q).Items) = %d, want >= 2", seriesID, len(partialDetail.Items))
	}
	if strings.TrimSpace(partialDetail.Items[0].Body) == "" || strings.TrimSpace(partialDetail.Items[1].Body) == "" {
		t.Errorf("LoadDetail(%q) sent item bodies = (%q, %q), want non-empty", seriesID, partialDetail.Items[0].Body, partialDetail.Items[1].Body)
	}

	// Resume with mock SMTP healthy: only items 2 and 3 must be transmitted (total 4, zero duplicates).
	mockSMTP.setFailOnNumber(0)
	if err := mgr.StartSend(seriesID); err != nil {
		t.Fatalf("Resume StartSend failed: %v", err)
	}
	mgr.Wait()

	// Once all items are sent, the completed series draft must be removed from Drafts.
	finalSeries, err := db.GetPatchSeriesDraft(seriesID)
	if err != nil {
		t.Fatalf("GetPatchSeriesDraft(%q) failed: %v", seriesID, err)
	}
	if finalSeries != nil {
		t.Errorf("GetPatchSeriesDraft(%q) = %+v, want nil", seriesID, finalSeries)
	}
	remainingSeries, err := db.ListPatchSeriesDrafts()
	if err != nil {
		t.Fatalf("ListPatchSeriesDrafts after resume failed: %v", err)
	}
	if len(remainingSeries) != 0 {
		t.Errorf("remaining series drafts = %d, want 0", len(remainingSeries))
	}
	draftFolder, err := db.GetOrCreateFolder(constants.FolderDrafts, false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(Drafts) failed: %v", err)
	}
	draftMsgs, err := db.ListMessages(&draftFolder.ID, 100, 0)
	if err != nil {
		t.Fatalf("ListMessages(Drafts) failed: %v", err)
	}
	if len(draftMsgs) != 0 {
		t.Errorf("remaining Drafts messages = %d, want 0", len(draftMsgs))
	}
	sentFolder, err := db.GetOrCreateFolder(constants.FolderSent, false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(Sent) failed: %v", err)
	}
	sentFolderMsgs, err := db.ListMessages(&sentFolder.ID, 100, 0)
	if err != nil {
		t.Fatalf("ListMessages(Sent) failed: %v", err)
	}
	if len(sentFolderMsgs) != 4 {
		t.Errorf("Sent folder messages = %d, want 4", len(sentFolderMsgs))
	}

	sentMsgs := mockSMTP.getMessages()
	if len(sentMsgs) != 4 {
		t.Fatalf("total SMTP transmissions = %d, want 4 (zero duplicates)", len(sentMsgs))
	}
	for i, sm := range sentMsgs {
		wantSubj := fmt.Sprintf("Subject: [PATCH %d/3]", i)
		if !strings.Contains(sm.Data, wantSubj) {
			t.Errorf("sent message %d missing %q", i, wantSubj)
		}
		if strings.Contains(sm.Data, "X-Undine-Series-") {
			t.Errorf("sent message %d leaked internal X-Undine-Series-* header", i)
		}
		if i > 0 && !strings.Contains(sm.Data, "\tnew_") {
			t.Errorf("sent message %d lost raw tab indentation", i)
		}
	}
}

func TestValidatePatchDiffWarnings(t *testing.T) {
	broken := "No signoff here.\n---\ndiff --git a/kernel/foo.c b/kernel/foo.c\n--- a/kernel/foo.c\n+++ b/kernel/foo.c\n@@ -1,2 +1,5 @@\n-old();\n+        new();\n"
	warnings := ValidatePatchDiff(1, broken)
	byCode := make(map[string]ValidationWarning)
	for _, w := range warnings {
		byCode[w.Code] = w
	}
	for _, want := range []string{"missing_signed_off_by", "diff_hunk_mismatch", "spaces_instead_of_tabs"} {
		if _, ok := byCode[want]; !ok {
			t.Errorf("missing expected warning code %q in %+v", want, warnings)
		}
	}
	if w := byCode["missing_signed_off_by"]; !w.Blocking {
		t.Errorf("missing_signed_off_by: got Blocking=%v (%+v), want true", w.Blocking, w)
	}
	if w := byCode["diff_hunk_mismatch"]; w.Blocking {
		t.Errorf("diff_hunk_mismatch: got Blocking=%v (%+v), want false", w.Blocking, w)
	}
	if w := byCode["spaces_instead_of_tabs"]; w.Blocking {
		t.Errorf("spaces_instead_of_tabs: got Blocking=%v (%+v), want false", w.Blocking, w)
	}
}

func TestStartSendBlockedByMissingSignedOffBy(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	mockSMTP := newMockSMTPServer(t)
	host, port := mockSMTP.addr()

	cfg := config.NewDefaultConfig()
	cfg.SMTP.Host = host
	cfg.SMTP.Port = port
	cfg.SMTP.UseSSL = false
	cfg.SMTP.UseSTARTTLS = false
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@kernel.org"

	smtpClient := smtp.NewClient(cfg, store, db)
	hub := events.NewHub()
	mgr := NewManager(cfg, db, store, smtpClient, hub)
	fastDelay := 10 * time.Millisecond
	mgr.delayOverride = &fastDelay

	staged, err := mgr.StageSeries(StageSeriesRequest{
		SeriesKey: "topic/missing-sob:v1",
		Branch:    "topic/missing-sob",
		Version:   1,
		To:        []string{"dev@kernel.org"},
		Messages: []StageMessageInput{
			{
				Index:         0,
				IsCoverLetter: true,
				Subject:       "[PATCH 0/2] Cover letter",
				Body:          "Cover letter does not require Signed-off-by.\n",
			},
			{
				Index:   1,
				Subject: "[PATCH 1/2] First patch",
				Body:    "First patch.\n\nSigned-off-by: Kernel Developer <dev@kernel.org>\n---\ndiff --git a/a.c b/a.c\n--- a/a.c\n+++ b/a.c\n@@ -1,1 +1,1 @@\n-\told();\n+\tnew();\n",
			},
			{
				Index:   2,
				Subject: "[PATCH 2/2] Second patch missing SOB",
				Body:    "Second patch without signoff.\n---\ndiff --git a/b.c b/b.c\n--- a/b.c\n+++ b/b.c\n@@ -1,1 +1,1 @@\n-\told();\n+\tnew();\n",
			},
		},
	})
	if err != nil {
		t.Fatalf("StageSeries failed: %v", err)
	}

	detail, err := mgr.LoadDetail(staged.SeriesID)
	if err != nil {
		t.Fatalf("LoadDetail failed: %v", err)
	}
	foundBlocker := false
	for _, w := range detail.Warnings {
		if w.SeqIndex == 2 && w.Code == "missing_signed_off_by" && w.Blocking {
			foundBlocker = true
		}
	}
	if !foundBlocker {
		t.Fatalf("LoadDetail warnings = %+v, want blocking missing_signed_off_by for patch 2", detail.Warnings)
	}

	if err := mgr.StartSend(staged.SeriesID); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("StartSend error = %v, want ErrInvalidInput", err)
	}
	if got := len(mockSMTP.getMessages()); got != 0 {
		t.Fatalf("SMTP messages when blocked: got %d, want 0", got)
	}

	// Fix patch 2 by adding Signed-off-by: and verify sending succeeds.
	fixedBody := "Second patch with signoff.\n\nSigned-off-by: Kernel Developer <dev@kernel.org>\n---\ndiff --git a/b.c b/b.c\n--- a/b.c\n+++ b/b.c\n@@ -1,1 +1,1 @@\n-\told();\n+\tnew();\n"
	_, warnings, err := mgr.UpdateItem(staged.SeriesID, 2, "[PATCH 2/2] Second patch fixed", fixedBody, nil, nil)
	if err != nil {
		t.Fatalf("UpdateItem failed: %v", err)
	}
	for _, w := range warnings {
		if w.Blocking {
			t.Fatalf("UpdateItem warnings = %+v, want no blocking warnings after fix", warnings)
		}
	}

	if err := mgr.StartSend(staged.SeriesID); err != nil {
		t.Fatalf("StartSend after fixing Signed-off-by failed: %v", err)
	}
	mgr.Wait()

	if got := len(mockSMTP.getMessages()); got != 3 {
		t.Fatalf("SMTP messages after fix: got %d, want 3", got)
	}
}

func TestValidatePatchDiffTrailingSignatureAndHunkBoundaries(t *testing.T) {
	baseHeader := "Fix probe cleanup.\n\nSigned-off-by: Kernel Developer <dev@example.com>\n---\ndiff --git a/kernel/foo.c b/kernel/foo.c\n--- a/kernel/foo.c\n+++ b/kernel/foo.c\n@@ -1,2 +1,2 @@\n context();\n-\told();\n+\tnew();\n"

	validCases := []struct {
		name string
		body string
	}{
		{
			name: "standard_git_format_patch_signature",
			body: baseHeader + "-- \n2.47.0\n",
		},
		{
			name: "blank_line_and_plus_indented_signature",
			body: baseHeader + "\n-- \nKernel Developer\n+81-00-0000\n+        spaces in sig\n",
		},
		{
			name: "inline_signature_directly_after_hunk",
			body: baseHeader + "-- Kernel Developer <dev@example.com>\n",
		},
		{
			name: "inline_signature_after_blank_line",
			body: baseHeader + "\n-- Kernel Developer <dev@example.com>\n-- line in sig\n",
		},
		{
			name: "base_commit_before_signature",
			body: baseHeader + "\nbase-commit: 6628e7d4c6b25c8d18f1345e3a20d21829aae7e4\n-- \n2.47.0\n",
		},
		{
			name: "no_signature_ending_with_newline",
			body: baseHeader,
		},
		{
			name: "inline_signature_without_trailing_space",
			body: baseHeader + "--\nKernel Developer\n",
		},
		{
			name: "deleted_markdown_list_item_inside_hunk_before_signature",
			body: "Update doc.\n\nSigned-off-by: Kernel Developer <dev@example.com>\n---\ndiff --git a/README.md b/README.md\n--- a/README.md\n+++ b/README.md\n@@ -1,3 +1,1 @@\n Title\n-- item\n-- \n-- \n2.47.0\n",
		},
		{
			name: "deleted_sql_comment_and_added_plus_pair_inside_active_hunk",
			body: "Update SQL comment.\n\nSigned-off-by: Kernel Developer <dev@example.com>\n---\ndiff --git a/query.sql b/query.sql\n--- a/query.sql\n+++ b/query.sql\n@@ -1,1 +1,1 @@\n--- old comment\n+++ new note\n\n-- \nKernel Developer\n",
		},
		{
			name: "unified_diff_without_diff_git_header",
			body: "Doc update.\n\nSigned-off-by: Kernel Developer <dev@example.com>\n---\n--- a/notes.txt\n+++ b/notes.txt\n@@ -1,1 +1,1 @@\n-old\n+new\n\n-- \nKernel Developer\n",
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			warnings := ValidatePatchDiff(1, tc.body)
			if len(warnings) != 0 {
				t.Errorf("ValidatePatchDiff(1, body) = %+v, want 0 warnings", warnings)
			}
		})
	}

	brokenCases := []struct {
		name string
		body string
	}{
		{
			name: "extra_added_line_before_trailing_signature",
			body: baseHeader + "+\textra_added();\n\n-- \nKernel Developer\n",
		},
		{
			name: "extra_deleted_line_before_trailing_signature",
			body: baseHeader + "-\textra_deleted();\n\n-- \nKernel Developer\n",
		},
		{
			name: "spurious_dash_dash_line_between_two_hunks",
			body: "Fix two hunks.\n\nSigned-off-by: Kernel Developer <dev@example.com>\n---\ndiff --git a/kernel/foo.c b/kernel/foo.c\n--- a/kernel/foo.c\n+++ b/kernel/foo.c\n@@ -1,2 +1,2 @@\n context();\n-\told();\n+\tnew();\n-- extra\n@@ -10,1 +10,1 @@\n-\told2();\n+\tnew2();\n",
		},
	}

	for _, tc := range brokenCases {
		t.Run(tc.name, func(t *testing.T) {
			warnings := ValidatePatchDiff(1, tc.body)
			hasMismatch := false
			for _, w := range warnings {
				if w.Code == "diff_hunk_mismatch" {
					hasMismatch = true
					break
				}
			}
			if !hasMismatch {
				t.Errorf("ValidatePatchDiff(1, body) = %+v, want diff_hunk_mismatch", warnings)
			}
		})
	}
}

func TestReplaceDateHeader(t *testing.T) {
	ts := time.Date(2026, 12, 1, 12, 34, 56, 0, time.UTC)
	wantDate := "Date: " + ts.Format("Mon, 02 Jan 2006 15:04:05 -0700")

	t.Run("single_line", func(t *testing.T) {
		raw := "From: Kernel Developer <dev@kernel.org>\r\nDate: Mon, 01 Jan 2024 00:00:00 +0000\r\nSubject: Test\r\n\r\n\tindented\nline2\n"
		got := replaceDateHeader(raw, ts)
		if !strings.Contains(got, wantDate+"\r\n") {
			t.Errorf("replaceDateHeader() =\n%s\nwant substring %q", got, wantDate)
		}
		if strings.Contains(got, "2024") {
			t.Errorf("replaceDateHeader() = %q, want old Date removed", got)
		}
		if wantSuffix := "\r\n\r\n\tindented\nline2\n"; !strings.HasSuffix(got, wantSuffix) {
			t.Errorf("replaceDateHeader() = %q, want suffix %q", got, wantSuffix)
		}
	})

	t.Run("folded_continuation", func(t *testing.T) {
		raw := "From: Kernel Developer <dev@kernel.org>\r\nDate: Mon, 01 Jan 2024\r\n 00:00:00 +0000\r\nSubject: Folded\r\n\r\nbody\n"
		got := replaceDateHeader(raw, ts)
		if strings.Contains(got, "00:00:00 +0000") || strings.Contains(got, "2024") {
			t.Errorf("replaceDateHeader() = %q, want folded Date lines removed", got)
		}
		if wantSub := wantDate + "\r\nSubject: Folded\r\n"; !strings.Contains(got, wantSub) {
			t.Errorf("replaceDateHeader() =\n%s\nwant substring %q", got, wantSub)
		}
	})

	t.Run("missing_header", func(t *testing.T) {
		raw := "From: Kernel Developer <dev@kernel.org>\r\nSubject: NoDate\r\n\r\nbody\n"
		got := replaceDateHeader(raw, ts)
		if wantSub := "Subject: NoDate\r\n" + wantDate + "\r\n\r\nbody\n"; !strings.Contains(got, wantSub) {
			t.Errorf("replaceDateHeader() = %q, want substring %q", got, wantSub)
		}
	})
}

func TestTestSendSelfIsolatesMessageIDsAndThread(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	mockSMTP := newMockSMTPServer(t)
	host, port := mockSMTP.addr()

	cfg := config.NewDefaultConfig()
	cfg.SMTP.Host = host
	cfg.SMTP.Port = port
	cfg.SMTP.UseSSL = false
	cfg.SMTP.UseSTARTTLS = false
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@kernel.org"

	smtpClient := smtp.NewClient(cfg, store, db)
	mgr := NewManager(cfg, db, store, smtpClient, events.NewHub())
	fastDelay := 10 * time.Millisecond
	mgr.delayOverride = &fastDelay

	stageRes, err := mgr.StageSeries(StageSeriesRequest{
		SeriesKey: "topic/test-isolation:v1",
		Branch:    "topic/test-isolation",
		Version:   1,
		To:        []string{"maintainer@kernel.org"},
		Cc:        []string{"linux-kernel@vger.kernel.org"},
		InReplyTo: "<external-parent@kernel.org>",
		Messages: []StageMessageInput{
			{
				Index:         0,
				IsCoverLetter: true,
				Subject:       "[PATCH 0/2] tracing: wprobe test",
				Body:          "Cover letter overview.\n",
			},
			{
				Index:   1,
				Subject: "[PATCH 1/2] tracing: part one",
				Body:    "First patch.\n\nSigned-off-by: Kernel Developer <dev@kernel.org>\n---\ndiff --git a/a.c b/a.c\n--- a/a.c\n+++ b/a.c\n@@ -1,1 +1,1 @@\n-\told_1();\n+\tnew_1();\n",
			},
			{
				Index:   2,
				Subject: "[PATCH 2/2] tracing: part two",
				Body:    "Second patch.\n\nSigned-off-by: Kernel Developer <dev@kernel.org>\n---\ndiff --git a/b.c b/b.c\n--- a/b.c\n+++ b/b.c\n@@ -1,1 +1,1 @@\n-\told_2();\n+\tnew_2();\n",
			},
		},
	})
	if err != nil {
		t.Fatalf("StageSeries failed: %v", err)
	}
	if len(stageRes.Items) != 3 {
		t.Fatalf("staged items = %d, want 3", len(stageRes.Items))
	}

	// Simulate an older staged series by backdating Drafts files on disk by 48 hours.
	stagedIDs := make([]string, 3)
	stagedIDSet := make(map[string]bool, 3)
	stagedDraftPaths := make([]string, 3)
	staleTime := time.Now().Add(-48 * time.Hour)
	for i, si := range stageRes.Items {
		stagedIDs[i] = si.MessageID
		stagedIDSet[si.MessageID] = true
		dbID, parseErr := strconv.ParseInt(si.DraftID, 10, 64)
		if parseErr != nil {
			t.Fatalf("parse draft id %q: %v", si.DraftID, parseErr)
		}
		m, getErr := db.GetMessageByID(dbID)
		if getErr != nil || m == nil {
			t.Fatalf("GetMessageByID(%d): %v", dbID, getErr)
		}
		stagedDraftPaths[i] = m.FilePath
		rawDisk, readErr := os.ReadFile(m.FilePath)
		if readErr != nil {
			t.Fatalf("read draft file %s: %v", m.FilePath, readErr)
		}
		backdated := replaceDateHeader(string(rawDisk), staleTime.Add(time.Duration(i)*time.Second))
		if writeErr := os.WriteFile(m.FilePath, []byte(backdated), 0600); writeErr != nil {
			t.Fatalf("rewrite backdated draft file %s: %v", m.FilePath, writeErr)
		}
	}

	// 1. First TestSendSelf run.
	sentCount, err := mgr.TestSendSelf(stageRes.SeriesID)
	if err != nil || sentCount != 3 {
		t.Fatalf("TestSendSelf run 1 = (%d, %v), want (3, nil)", sentCount, err)
	}

	msgs := mockSMTP.getMessages()
	if len(msgs) != 3 {
		t.Fatalf("SMTP count after run 1 = %d, want 3", len(msgs))
	}

	run1IDs := make([]string, 3)
	run1IDSet := make(map[string]bool, 3)
	var prevRun1Date time.Time
	for i, sm := range msgs {
		if strings.Contains(sm.Data, "X-Undine-Series-") {
			t.Fatalf("test message %d leaked internal tracking headers", i)
		}
		parsed, parseErr := mail.ReadMessage(strings.NewReader(sm.Data))
		if parseErr != nil {
			t.Fatalf("mail.ReadMessage(run1[%d]) failed: %v", i, parseErr)
		}
		mid := parsed.Header.Get("Message-ID")
		if !strings.Contains(mid, ".test.") {
			t.Errorf("run1[%d] Message-ID = %q, want .test. marker", i, mid)
		}
		if stagedIDSet[mid] {
			t.Errorf("run1[%d] Message-ID %q collided with staged production Message-ID", i, mid)
		}
		run1IDs[i] = mid
		run1IDSet[mid] = true

		if gotSubj := parsed.Header.Get("Subject"); !strings.HasPrefix(gotSubj, "[TEST] ") {
			t.Errorf("run1[%d] Subject = %q, want [TEST] prefix", i, gotSubj)
		}
		if gotTo := parsed.Header.Get("To"); !strings.Contains(gotTo, cfg.SMTP.FromEmail) || strings.Contains(gotTo, "maintainer@kernel.org") {
			t.Errorf("run1[%d] To = %q, want only %q", i, gotTo, cfg.SMTP.FromEmail)
		}
		if gotCc := parsed.Header.Get("Cc"); gotCc != "" {
			t.Errorf("run1[%d] Cc = %q, want empty", i, gotCc)
		}

		inReply := parsed.Header.Get("In-Reply-To")
		refs := parsed.Header.Get("References")
		if i == 0 {
			if inReply != "" || refs != "" {
				t.Errorf("run1[0] attached to external thread: In-Reply-To=%q References=%q", inReply, refs)
			}
		} else {
			if inReply != run1IDs[0] || refs != run1IDs[0] {
				t.Errorf("run1[%d] In-Reply-To=%q References=%q, want both %q", i, inReply, refs, run1IDs[0])
			}
		}

		d, dErr := parsed.Header.Date()
		if dErr != nil {
			t.Fatalf("run1[%d] invalid Date header: %v", i, dErr)
		}
		if i > 0 && !d.After(prevRun1Date) {
			t.Errorf("run1[%d] Date = %v, want strictly after %v", i, d, prevRun1Date)
		}
		prevRun1Date = d
	}

	// 2. Second TestSendSelf run must use fresh IDs distinct from both run1 and staged drafts.
	sentCount2, err := mgr.TestSendSelf(stageRes.SeriesID)
	if err != nil || sentCount2 != 3 {
		t.Fatalf("TestSendSelf run 2 = (%d, %v), want (3, nil)", sentCount2, err)
	}
	msgsAfterRun2 := mockSMTP.getMessages()
	if len(msgsAfterRun2) != 6 {
		t.Fatalf("SMTP count after run 2 = %d, want 6", len(msgsAfterRun2))
	}
	run2IDSet := make(map[string]bool, 3)
	for i, sm := range msgsAfterRun2[3:] {
		parsed, parseErr := mail.ReadMessage(strings.NewReader(sm.Data))
		if parseErr != nil {
			t.Fatalf("mail.ReadMessage(run2[%d]) failed: %v", i, parseErr)
		}
		mid := parsed.Header.Get("Message-ID")
		if stagedIDSet[mid] || run1IDSet[mid] {
			t.Errorf("run2[%d] Message-ID %q collided with prior run or staged draft", i, mid)
		}
		run2IDSet[mid] = true
	}

	// Test sends must not populate Sent or alter staged Drafts files.
	sentFolder, err := db.GetFolderByName(constants.FolderSent)
	if err != nil {
		t.Fatalf("GetFolderByName(Sent) failed: %v", err)
	}
	if sentFolder != nil {
		sentMsgs, err := db.ListMessages(&sentFolder.ID, 20, 0)
		if err != nil {
			t.Fatalf("ListMessages(Sent) failed: %v", err)
		}
		if len(sentMsgs) != 0 {
			t.Errorf("Sent folder has %d messages after TestSendSelf, want 0", len(sentMsgs))
		}
	}
	for i, p := range stagedDraftPaths {
		if _, statErr := os.Stat(p); statErr != nil {
			t.Errorf("staged draft[%d] missing after TestSendSelf: %v", i, statErr)
		}
	}

	// 3. Production send must transmit original staged Message-IDs cleanly with refreshed monotonic Dates.
	beforeProd := time.Now().Truncate(time.Second)
	if err := mgr.StartSend(stageRes.SeriesID); err != nil {
		t.Fatalf("StartSend failed: %v", err)
	}
	mgr.Wait()

	allMsgs := mockSMTP.getMessages()
	if len(allMsgs) != 9 {
		t.Fatalf("total SMTP messages = %d, want 9", len(allMsgs))
	}
	prodMsgs := allMsgs[6:]
	var prevProdDate time.Time
	for i, sm := range prodMsgs {
		if strings.Contains(sm.Data, "X-Undine-Series-") {
			t.Errorf("prod[%d] leaked internal tracking header", i)
		}
		if i > 0 && !strings.Contains(sm.Data, fmt.Sprintf("\tnew_%d()", i)) {
			t.Errorf("prod[%d] lost tab indentation in patch diff", i)
		}
		parsed, parseErr := mail.ReadMessage(strings.NewReader(sm.Data))
		if parseErr != nil {
			t.Fatalf("mail.ReadMessage(prod[%d]) failed: %v", i, parseErr)
		}
		mid := parsed.Header.Get("Message-ID")
		if mid != stagedIDs[i] {
			t.Errorf("prod[%d] Message-ID = %q, want staged %q", i, mid, stagedIDs[i])
		}
		if run1IDSet[mid] || run2IDSet[mid] {
			t.Errorf("prod[%d] Message-ID %q collided with a test-send ID", i, mid)
		}
		if subj := parsed.Header.Get("Subject"); strings.HasPrefix(subj, "[TEST]") {
			t.Errorf("prod[%d] Subject = %q unexpectedly has [TEST] prefix", i, subj)
		}
		inReply := parsed.Header.Get("In-Reply-To")
		refs := parsed.Header.Get("References")
		if i == 0 {
			if inReply != "<external-parent@kernel.org>" || refs != "<external-parent@kernel.org>" {
				t.Errorf("prod[0] In-Reply-To=%q References=%q, want <external-parent@kernel.org>", inReply, refs)
			}
		} else {
			wantRefs := "<external-parent@kernel.org> " + stagedIDs[0]
			if inReply != stagedIDs[0] || refs != wantRefs {
				t.Errorf("prod[%d] In-Reply-To=%q References=%q, want %q / %q", i, inReply, refs, stagedIDs[0], wantRefs)
			}
		}

		d, dErr := parsed.Header.Date()
		if dErr != nil {
			t.Fatalf("prod[%d] invalid Date header: %v", i, dErr)
		}
		if d.Before(beforeProd) {
			t.Errorf("prod[%d] Date = %v, want refreshed >= %v (not stale 48h old timestamp)", i, d, beforeProd)
		}
		if i > 0 && !d.After(prevProdDate) {
			t.Errorf("prod[%d] Date = %v, want strictly after %v", i, d, prevProdDate)
		}
		prevProdDate = d
	}

	// Sent folder must contain only the 3 production messages.
	sentFolder, err = db.GetFolderByName(constants.FolderSent)
	if err != nil || sentFolder == nil {
		t.Fatalf("GetFolderByName(Sent) after prod send: %v", err)
	}
	sentMsgs, err := db.ListMessages(&sentFolder.ID, 20, 0)
	if err != nil {
		t.Fatalf("ListMessages(Sent) after prod send: %v", err)
	}
	if len(sentMsgs) != 3 {
		t.Fatalf("Sent folder count = %d, want 3", len(sentMsgs))
	}
	for _, sm := range sentMsgs {
		if strings.HasPrefix(sm.Subject, "[TEST]") {
			t.Errorf("Sent folder contains unexpected [TEST] message: %q", sm.Subject)
		}
	}
}

func TestManagerTypedNilMailSenderAndGmailHostDisplay(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	cfg := config.NewDefaultConfig()
	cfg.SMTP.Host = "smtp.example.com"
	cfg.Gmail.Enabled = true
	cfg.Gmail.UseForSend = true

	var nilSMTP *smtp.Client
	mgr := NewManager(cfg, db, store, nilSMTP, nil)
	if mgr.SMTP != nil {
		t.Fatalf("mgr.SMTP = %#v, want nil after NormalizeMailSender(typed-nil)", mgr.SMTP)
	}
	if _, err := mgr.TestSendSelf("missing"); err == nil {
		t.Errorf("TestSendSelf(typed-nil) succeeded, want error")
	}
	if err := mgr.StartSend("missing"); err == nil {
		t.Errorf("StartSend(typed-nil) succeeded, want error")
	}

	seriesID := stageSampleSeriesForTest(t, mgr, 2)
	detail, err := mgr.LoadDetail(seriesID)
	if err != nil {
		t.Fatalf("LoadDetail failed: %v", err)
	}
	if detail.SMTPHost != "Gmail REST API (HTTPS)" {
		t.Errorf("detail.SMTPHost = %q, want %q", detail.SMTPHost, "Gmail REST API (HTTPS)")
	}
}

type mockVerifiedSendCall struct {
	raw        string
	recipients []string
	saveToSent bool
	viaMethod  string
}

type mockVerifiedSender struct {
	mu          sync.Mutex
	calls       []mockVerifiedSendCall
	verifiedIDs []string
	failOnCall  int // 1-based call index to fail; 0 disables failure
	lastCtx     context.Context
}

func (m *mockVerifiedSender) SendRawMessageVerifiedContext(ctx context.Context, rawEmail string, recipients []string, saveToSent bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastCtx = ctx
	idx := len(m.calls)
	if m.failOnCall > 0 && idx+1 == m.failOnCall {
		return "", errors.New("simulated verified send failure")
	}
	m.calls = append(m.calls, mockVerifiedSendCall{
		raw:        rawEmail,
		recipients: append([]string(nil), recipients...),
		saveToSent: saveToSent,
		viaMethod:  "SendRawMessageVerified",
	})
	if idx < len(m.verifiedIDs) {
		return m.verifiedIDs[idx], nil
	}
	return "", nil
}

func (m *mockVerifiedSender) SendRawMessageVerified(rawEmail string, recipients []string, saveToSent bool) (string, error) {
	return m.SendRawMessageVerifiedContext(context.Background(), rawEmail, recipients, saveToSent)
}

func (m *mockVerifiedSender) SendRawMessage(rawEmail string, recipients []string) (bool, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := len(m.calls)
	if m.failOnCall > 0 && idx+1 == m.failOnCall {
		return false, "", errors.New("simulated raw send failure")
	}
	m.calls = append(m.calls, mockVerifiedSendCall{
		raw:        rawEmail,
		recipients: append([]string(nil), recipients...),
		saveToSent: true,
		viaMethod:  "SendRawMessage",
	})
	return true, "Email sent successfully", nil
}

func (m *mockVerifiedSender) SendRawMessageNoSave(rawEmail string, recipients []string) (bool, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, mockVerifiedSendCall{
		raw:        rawEmail,
		recipients: append([]string(nil), recipients...),
		saveToSent: false,
		viaMethod:  "SendRawMessageNoSave",
	})
	return true, "Email sent successfully", nil
}

func (m *mockVerifiedSender) SendMessage(string, string, string, string, string, string) (bool, string, error) {
	return true, "Email sent successfully", nil
}

func (m *mockVerifiedSender) SendMessageWithAttachments(string, string, string, string, string, string, []smtp.Attachment) (bool, string, error) {
	return true, "Email sent successfully", nil
}

var (
	_ service.MailSender              = (*mockVerifiedSender)(nil)
	_ service.VerifiedMessageIDSender = (*mockVerifiedSender)(nil)
)

func TestRootMessageIDRewritePropagationAndGmailEmailFallback(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	cfg := config.NewDefaultConfig()
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.Gmail.Enabled = true
	cfg.Gmail.UseForSend = true
	cfg.Gmail.Email = "gmail-dev@kernel.org"

	mockSender := &mockVerifiedSender{
		verifiedIDs: []string{
			"<gmail-preview-root@mail.gmail.com>",
			"<gmail-prod-root@mail.gmail.com>",
		},
	}
	mgr := NewManager(cfg, db, store, mockSender, events.NewHub())
	fastDelay := 5 * time.Millisecond
	mgr.delayOverride = &fastDelay

	stageRes, err := mgr.StageSeries(StageSeriesRequest{
		SeriesKey: "topic/gmail-rewrite:v1",
		Branch:    "topic/gmail-rewrite",
		Version:   1,
		To:        []string{"linux-kernel@vger.kernel.org"},
		Cc:        []string{"maintainer@kernel.org"},
		InReplyTo: "<external-parent@kernel.org>",
		Messages: []StageMessageInput{
			{
				Index:         0,
				IsCoverLetter: true,
				Subject:       "[PATCH 0/2] tracing: cover",
				Body:          "Cover letter.\n",
			},
			{
				Index:   1,
				Subject: "[PATCH 1/2] tracing: disk draft",
				Body:    "First patch — café.\n\nSigned-off-by: Kernel Developer <gmail-dev@kernel.org>\n---\ndiff --git a/a.c b/a.c\n--- a/a.c\n+++ b/a.c\n@@ -1,1 +1,1 @@\n-\told_1();\n+\tnew_1(); /* café */\n",
			},
			{
				Index:   2,
				Subject: "[PATCH 2/2] tracing: fallback built path",
				Body:    "Second patch.\n\nSigned-off-by: Kernel Developer <gmail-dev@kernel.org>\n---\ndiff --git a/b.c b/b.c\n--- a/b.c\n+++ b/b.c\n@@ -1,1 +1,1 @@\n-\told_2();\n+\tnew_2();\n",
			},
		},
	})
	if err != nil {
		t.Fatalf("StageSeries failed: %v", err)
	}

	// 1. TestSendSelf with blank smtp.from_email must fall back to [gmail].email and propagate rewritten root Message-ID.
	sentCount, err := mgr.TestSendSelf(stageRes.SeriesID)
	if err != nil || sentCount != 3 {
		t.Fatalf("TestSendSelf() = (%d, %v), want (3, nil)", sentCount, err)
	}

	mockSender.mu.Lock()
	previewCalls := append([]mockVerifiedSendCall(nil), mockSender.calls...)
	mockSender.mu.Unlock()
	if len(previewCalls) != 3 {
		t.Fatalf("previewCalls = %d, want 3", len(previewCalls))
	}
	if previewCalls[0].viaMethod != "SendRawMessageVerified" || previewCalls[0].saveToSent {
		t.Errorf("previewCalls[0] = (%s, saveToSent=%v), want (SendRawMessageVerified, false)", previewCalls[0].viaMethod, previewCalls[0].saveToSent)
	}
	for i, c := range previewCalls {
		if len(c.recipients) != 1 || c.recipients[0] != "gmail-dev@kernel.org" {
			t.Errorf("previewCalls[%d].recipients = %v, want [gmail-dev@kernel.org]", i, c.recipients)
		}
		parsed, parseErr := mail.ReadMessage(strings.NewReader(c.raw))
		if parseErr != nil {
			t.Fatalf("mail.ReadMessage(preview[%d]) failed: %v", i, parseErr)
		}
		if gotFrom := parsed.Header.Get("From"); !strings.Contains(gotFrom, "gmail-dev@kernel.org") {
			t.Errorf("preview[%d] From = %q, want gmail-dev@kernel.org", i, gotFrom)
		}
		if i > 0 {
			if got := parsed.Header.Get("In-Reply-To"); got != "<gmail-preview-root@mail.gmail.com>" {
				t.Errorf("preview[%d] In-Reply-To = %q, want <gmail-preview-root@mail.gmail.com>", i, got)
			}
			if got := parsed.Header.Get("References"); got != "<gmail-preview-root@mail.gmail.com>" {
				t.Errorf("preview[%d] References = %q, want <gmail-preview-root@mail.gmail.com>", i, got)
			}
		}
	}

	// 2. Production runSequentialSend: fold item 1's disk References header and remove item 2's disk file
	// so both the Drafts-disk path and buildItemRawEmailWithMeta fallback path are exercised.
	seriesDraft, err := db.GetPatchSeriesDraft(stageRes.SeriesID)
	if err != nil || seriesDraft == nil {
		t.Fatalf("GetPatchSeriesDraft failed: %v", err)
	}
	id1, err := strconv.ParseInt(seriesDraft.Items[1].DraftMsgID, 10, 64)
	if err != nil {
		t.Fatalf("strconv.ParseInt(item 1 DraftMsgID %q) failed: %v", seriesDraft.Items[1].DraftMsgID, err)
	}
	msg1, err := db.GetMessageByID(id1)
	if err != nil || msg1 == nil {
		t.Fatalf("GetMessageByID(%d) failed: %v", id1, err)
	}
	diskBytes1, err := os.ReadFile(msg1.FilePath)
	if err != nil {
		t.Fatalf("ReadFile(%s) failed: %v", msg1.FilePath, err)
	}
	foldedRaw1 := strings.Replace(
		string(diskBytes1),
		"References: <external-parent@kernel.org> "+stageRes.RootMessageID,
		"References: <external-parent@kernel.org>\r\n "+stageRes.RootMessageID,
		1,
	)
	if err := os.WriteFile(msg1.FilePath, []byte(foldedRaw1), 0600); err != nil {
		t.Fatalf("WriteFile(%s) failed: %v", msg1.FilePath, err)
	}

	id2, err := strconv.ParseInt(seriesDraft.Items[2].DraftMsgID, 10, 64)
	if err != nil {
		t.Fatalf("strconv.ParseInt(item 2 DraftMsgID %q) failed: %v", seriesDraft.Items[2].DraftMsgID, err)
	}
	msg2, err := db.GetMessageByID(id2)
	if err != nil || msg2 == nil {
		t.Fatalf("GetMessageByID(%d) failed: %v", id2, err)
	}
	if err := os.Remove(msg2.FilePath); err != nil {
		t.Fatalf("os.Remove(%s) failed: %v", msg2.FilePath, err)
	}
	if err := db.SetMessageFilePath(msg2.ID, ""); err != nil {
		t.Fatalf("SetMessageFilePath failed: %v", err)
	}

	// Reset mockSender so index 0 uses <gmail-prod-root@mail.gmail.com>.
	mockSender.mu.Lock()
	mockSender.calls = nil
	mockSender.verifiedIDs = []string{"<gmail-prod-root@mail.gmail.com>"}
	mockSender.mu.Unlock()

	if err := mgr.StartSend(stageRes.SeriesID); err != nil {
		t.Fatalf("StartSend failed: %v", err)
	}
	mgr.Wait()

	mockSender.mu.Lock()
	prodCalls := append([]mockVerifiedSendCall(nil), mockSender.calls...)
	mockSender.mu.Unlock()
	if len(prodCalls) != 3 {
		t.Fatalf("prodCalls = %d, want 3", len(prodCalls))
	}
	if prodCalls[0].viaMethod != "SendRawMessageVerified" || !prodCalls[0].saveToSent {
		t.Errorf("prodCalls[0] = (%s, saveToSent=%v), want (SendRawMessageVerified, true)", prodCalls[0].viaMethod, prodCalls[0].saveToSent)
	}
	for i := 1; i < 3; i++ {
		if prodCalls[i].viaMethod != "SendRawMessage" {
			t.Errorf("prodCalls[%d].viaMethod = %q, want SendRawMessage", i, prodCalls[i].viaMethod)
		}
		if strings.Contains(prodCalls[i].raw, "X-Undine-Series-") {
			t.Errorf("prodCalls[%d] leaked X-Undine-Series-* header", i)
		}
		parsed, parseErr := mail.ReadMessage(strings.NewReader(prodCalls[i].raw))
		if parseErr != nil {
			t.Fatalf("mail.ReadMessage(prod[%d]) failed: %v", i, parseErr)
		}
		if got := parsed.Header.Get("In-Reply-To"); got != "<gmail-prod-root@mail.gmail.com>" {
			t.Errorf("prod[%d] In-Reply-To = %q, want <gmail-prod-root@mail.gmail.com>", i, got)
		}
		wantRefs := "<external-parent@kernel.org> <gmail-prod-root@mail.gmail.com>"
		if got := parsed.Header.Get("References"); got != wantRefs {
			t.Errorf("prod[%d] References = %q, want %q", i, got, wantRefs)
		}
	}
	if !strings.Contains(prodCalls[1].raw, "+\tnew_1(); /* café */") {
		t.Errorf("prod[1] (disk-draft path) altered tab/UTF-8 diff content:\n%s", prodCalls[1].raw)
	}
	if !strings.Contains(prodCalls[2].raw, "+\tnew_2();") {
		t.Errorf("prod[2] (built-in path) altered tab diff content:\n%s", prodCalls[2].raw)
	}
}

func TestPauseResumeVerifiedRootMessageIDContinuity(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	defer db.Close()

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	cfg := config.NewDefaultConfig()
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.Gmail.Enabled = true
	cfg.Gmail.UseForSend = true
	cfg.Gmail.Email = "gmail-dev@kernel.org"

	mockSender := &mockVerifiedSender{
		verifiedIDs: []string{"<gmail-paused-root@mail.gmail.com>"},
		failOnCall:  2, // Item 0 succeeds with rewritten root; item 1 fails before completion.
	}
	mgr1 := NewManager(cfg, db, store, mockSender, events.NewHub())
	fastDelay := 5 * time.Millisecond
	mgr1.delayOverride = &fastDelay

	stageRes, err := mgr1.StageSeries(StageSeriesRequest{
		SeriesKey: "topic/pause-resume-gmail:v1",
		Branch:    "topic/pause-resume-gmail",
		Version:   1,
		To:        []string{"linux-kernel@vger.kernel.org"},
		InReplyTo: "<external-parent@kernel.org>",
		Messages: []StageMessageInput{
			{
				Index:         0,
				IsCoverLetter: true,
				Subject:       "[PATCH 0/1] tracing: cover",
				Body:          "Cover letter.\n",
			},
			{
				Index:   1,
				Subject: "[PATCH 1/1] tracing: patch one",
				Body:    "Patch body.\n\nSigned-off-by: Kernel Developer <gmail-dev@kernel.org>\n---\ndiff --git a/a.c b/a.c\n--- a/a.c\n+++ b/a.c\n@@ -1,1 +1,1 @@\n-\told();\n+\tnew();\n",
			},
		},
	})
	if err != nil {
		t.Fatalf("StageSeries failed: %v", err)
	}

	if err := mgr1.StartSend(stageRes.SeriesID); err != nil {
		t.Fatalf("mgr1.StartSend failed: %v", err)
	}
	mgr1.Wait()

	afterPause, err := db.GetPatchSeriesDraft(stageRes.SeriesID)
	if err != nil || afterPause == nil {
		t.Fatalf("GetPatchSeriesDraft after pause failed: %v", err)
	}
	if afterPause.Items[0].Status != database.SeriesItemStatusSent {
		t.Fatalf("item[0].Status = %q, want sent", afterPause.Items[0].Status)
	}
	if afterPause.Items[0].RFCMessageID != "<gmail-paused-root@mail.gmail.com>" {
		t.Fatalf("persisted item[0].RFCMessageID = %q, want <gmail-paused-root@mail.gmail.com>", afterPause.Items[0].RFCMessageID)
	}
	if afterPause.Items[1].Status != database.SeriesItemStatusFailed {
		t.Fatalf("item[1].Status = %q, want failed", afterPause.Items[1].Status)
	}

	// Resume from a brand-new Manager instance; item 1 is loaded from its untouched Drafts .eml file
	// which still has In-Reply-To: <old-staged-root>, and must still be rewritten to <gmail-paused-root@mail.gmail.com>.
	mockSender.mu.Lock()
	mockSender.failOnCall = 0
	mockSender.calls = nil
	mockSender.mu.Unlock()

	mgr2 := NewManager(cfg, db, store, mockSender, events.NewHub())
	mgr2.delayOverride = &fastDelay
	if err := mgr2.StartSend(stageRes.SeriesID); err != nil {
		t.Fatalf("mgr2.StartSend failed: %v", err)
	}
	mgr2.Wait()

	mockSender.mu.Lock()
	resumedCalls := append([]mockVerifiedSendCall(nil), mockSender.calls...)
	mockSender.mu.Unlock()
	if len(resumedCalls) != 1 {
		t.Fatalf("resumedCalls = %d, want 1 (only item 1)", len(resumedCalls))
	}
	parsed, parseErr := mail.ReadMessage(strings.NewReader(resumedCalls[0].raw))
	if parseErr != nil {
		t.Fatalf("mail.ReadMessage(resumed item 1) failed: %v", parseErr)
	}
	if got := parsed.Header.Get("In-Reply-To"); got != "<gmail-paused-root@mail.gmail.com>" {
		t.Errorf("resumed item 1 In-Reply-To = %q, want <gmail-paused-root@mail.gmail.com>", got)
	}
	wantRefs := "<external-parent@kernel.org> <gmail-paused-root@mail.gmail.com>"
	if got := parsed.Header.Get("References"); got != wantRefs {
		t.Errorf("resumed item 1 References = %q, want %q", got, wantRefs)
	}
	if !strings.Contains(resumedCalls[0].raw, "+\tnew();") {
		t.Errorf("resumed item 1 altered tab diff content:\n%s", resumedCalls[0].raw)
	}
}

func TestReplaceRootThreadHeadersRejectsInjection(t *testing.T) {
	raw := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"Subject: [PATCH 1/1] test\r\n" +
		"In-Reply-To: <orig-root@kernel.org>\r\n" +
		"References: <ext@kernel.org> <orig-root@kernel.org>\r\n\r\n" +
		"Body\r\n"

	for _, badVerified := range []string{
		"<ok@mail.gmail.com>\r\nBcc: attacker@evil.com",
		"ok@mail.gmail.com\nCc: attacker@evil.com",
		"<bad\x00@mail.gmail.com>",
		"<bad space@mail.gmail.com>",
	} {
		got := replaceRootThreadHeaders(raw, "<orig-root@kernel.org>", badVerified)
		if got != raw {
			t.Errorf("replaceRootThreadHeaders(%q) modified email:\n%s", badVerified, got)
		}
		gotFollowup := rewriteFollowupRootHeaders(raw, true, "<orig-root@kernel.org>", badVerified)
		if gotFollowup != raw {
			t.Errorf("rewriteFollowupRootHeaders(%q) modified email:\n%s", badVerified, gotFollowup)
		}
	}

	injSender := &mockVerifiedSender{
		verifiedIDs: []string{"<ok@mail.gmail.com>\r\nBcc: attacker@evil.com"},
	}
	gotID, err := sendSeriesItemRaw(injSender, seriesSendOpts{
		ctx:           context.Background(),
		raw:           raw,
		recipients:    []string{"linux-kernel@vger.kernel.org"},
		saveToSent:    false,
		isRoot:        true,
		origRootMsgID: "<orig-root@kernel.org>",
	})
	if err != nil {
		t.Fatalf("sendSeriesItemRaw() error = %v", err)
	}
	if gotID != "" {
		t.Errorf("sendSeriesItemRaw(injected) returned %q, want empty", gotID)
	}
}
