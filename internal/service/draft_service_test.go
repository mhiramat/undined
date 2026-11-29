package service

import (
	"bufio"
	"database/sql"
	"encoding/base64"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"undined-go/internal/config"
	"undined-go/internal/lkml/quote"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

func setupDraftServiceTestEnv(t *testing.T) (*config.Config, *database.Database, *maildir.MaildirStore, *mailstore.Store, *recordingEventPublisher) {
	t.Helper()
	tmpDir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@kernel.org"
	sigPath := filepath.Join(tmpDir, "signature.txt")
	if err := os.WriteFile(sigPath, []byte("Best regards,\nKernel Developer\n"), 0600); err != nil {
		t.Fatalf("WriteFile signature failed: %v", err)
	}
	cfg.SMTP.SignatureFile = sigPath

	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	md := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	ms := NewMailStore(db, md)
	return cfg, db, md, ms, &recordingEventPublisher{}
}

func startDraftTestMockSMTP(t *testing.T) (int, *sync.Mutex, *[]string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var received []string
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				w := func(line string) { _, _ = c.Write([]byte(line + "\r\n")) }
				w("220 localhost ESMTP test")
				inData := false
				var dataBuf strings.Builder
				for {
					line, readErr := r.ReadString('\n')
					if readErr != nil {
						return
					}
					trimmed := strings.TrimRight(line, "\r\n")
					if inData {
						if trimmed == "." {
							inData = false
							mu.Lock()
							received = append(received, dataBuf.String())
							mu.Unlock()
							dataBuf.Reset()
							w("250 OK queued")
							continue
						}
						dataBuf.WriteString(line)
						continue
					}
					upper := strings.ToUpper(trimmed)
					switch {
					case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
						w("250-localhost")
						w("250 OK")
					case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
						w("250 OK")
					case upper == "DATA":
						inData = true
						w("354 End data with <CR><LF>.<CR><LF>")
					case upper == "QUIT":
						w("221 Bye")
						return
					default:
						w("250 OK")
					}
				}
			}(conn)
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, &mu, &received
}

func TestDraftServicePreviewQuoteSaveOverwriteAndSend(t *testing.T) {
	cfg, db, md, ms, pub := setupDraftServiceTestEnv(t)
	port, sentMu, sentData := startDraftTestMockSMTP(t)
	cfg.SMTP.Host = "127.0.0.1"
	cfg.SMTP.Port = port
	cfg.SMTP.UseSTARTTLS = false
	cfg.SMTP.UseSSL = false
	smtpClient := smtp.NewClient(cfg, md, db)

	msgSvc := NewMessageService(cfg, db, md, nil, nil, pub)
	cmtSvc := NewCommentService(db, pub)
	draftSvc := NewDraftService(cfg, db, md, ms, smtpClient, msgSvc, cmtSvc, pub)

	rawPatch := "From: Author <author@kernel.org>\n" +
		"To: list@kernel.org\n" +
		"Subject: [PATCH] trace: fix bug\n" +
		"Message-ID: <orig-patch@kernel.org>\n" +
		"Date: Mon, 1 Jan 2026 00:00:00 +0000\n\n" +
		"Patch description.\n" +
		"---\n" +
		"diff --git a/a.c b/a.c\n" +
		"--- a/a.c\n" +
		"+++ b/a.c\n" +
		"@@ -1,1 +1,1 @@\n" +
		"-old();\n+new();\n"

	origID, _, err := ms.StoreAndIndex("INBOX", true, []byte(rawPatch), `\Seen`, 10)
	if err != nil {
		t.Fatalf("StoreAndIndex failed: %v", err)
	}
	if _, err := cmtSvc.SaveComment(&database.PatchComment{
		MessageID: "orig-patch@kernel.org",
		FilePath:  "a.c",
		LineNo:    1,
		Side:      "new",
		State:     "draft",
		Author:    "agent",
		Text:      "Check null handling.",
	}); err != nil {
		t.Fatalf("SaveComment failed: %v", err)
	}

	// 1. PreviewQuote pulls saved DB comments when Notes is omitted
	quoteText, err := draftSvc.PreviewQuote(PreviewQuoteRequest{
		MessageID:      strconv.FormatInt(origID, 10),
		GeneralComment: "Please address inline notes.",
	})
	if err != nil {
		t.Fatalf("PreviewQuote error = %v, want nil", err)
	}
	if !strings.Contains(quoteText, "Check null handling.") || !strings.Contains(quoteText, "Please address inline notes.") {
		t.Errorf("PreviewQuote output missing comment/general text:\n%s", quoteText)
	}

	// 2. SaveDraft with base64 attachment, then overwrite cloning attachment from draft1
	pub.events = nil
	draft1, err := draftSvc.SaveDraft(SaveDraftRequest{
		To:        "author@kernel.org",
		Subject:   "Re: [PATCH] trace: fix bug",
		Body:      quoteText,
		InReplyTo: "<orig-patch@kernel.org>",
		Attachments: []ComposerAttachmentInput{
			{
				FileName:      "notes.txt",
				ContentType:   "text/plain",
				ContentBase64: base64.StdEncoding.EncodeToString([]byte("hello attachment")),
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveDraft 1 error = %v, want nil", err)
	}
	if draft1.DBID == 0 || len(draft1.Attachments) != 1 {
		t.Fatalf("draft1 = %+v, want DBID>0 and 1 attachment", draft1)
	}

	zeroIdx := 0
	draft2, err := draftSvc.SaveDraft(SaveDraftRequest{
		To:        "author@kernel.org",
		Subject:   "Re: [PATCH] trace: fix bug (v2)",
		Body:      "Updated review text",
		InReplyTo: "<orig-patch@kernel.org>",
		DraftID:   draft1.DBID,
		Attachments: []ComposerAttachmentInput{
			{
				SourceMessageID:       draft1.DBID,
				SourceAttachmentIndex: &zeroIdx,
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveDraft 2 (overwrite) error = %v, want nil", err)
	}
	if len(draft2.Attachments) != 1 || draft2.Attachments[0].FileName != "notes.txt" {
		t.Fatalf("draft2.Attachments = %+v, want cloned notes.txt", draft2.Attachments)
	}
	if prev, err := db.GetMessageByID(draft1.DBID); !errors.Is(err, sql.ErrNoRows) || prev != nil {
		t.Errorf("db.GetMessageByID(%d) = (%v, %v), want (nil, sql.ErrNoRows)", draft1.DBID, prev, err)
	}
	if _, statErr := os.Stat(draft1.FilePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("os.Stat(%q) = %v, want ErrNotExist", draft1.FilePath, statErr)
	}

	// 3. SendMessage sends email, deletes draft2, marks orig replied, discards draft comments
	sendRes, err := draftSvc.SendMessage(SendMessageRequest{
		To:        "author@kernel.org",
		Subject:   "Re: [PATCH] trace: fix bug (v2)",
		Body:      "Updated review text",
		InReplyTo: "<orig-patch@kernel.org>",
		OrigMsgID: strconv.FormatInt(origID, 10),
		DraftID:   draft2.DBID,
	})
	if err != nil || !sendRes.Success {
		t.Fatalf("SendMessage = (%+v, %v), want Success=true", sendRes, err)
	}
	sentMu.Lock()
	sentCount := len(*sentData)
	sentMu.Unlock()
	if sentCount != 1 {
		t.Errorf("sent count = %d, want 1", sentCount)
	}
	if remDraft, err := db.GetMessageByID(draft2.DBID); !errors.Is(err, sql.ErrNoRows) || remDraft != nil {
		t.Errorf("db.GetMessageByID(%d) = (%v, %v), want (nil, sql.ErrNoRows)", draft2.DBID, remDraft, err)
	}
	if _, statErr := os.Stat(draft2.FilePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("os.Stat(%q) = %v, want ErrNotExist", draft2.FilePath, statErr)
	}
	origAfter, err := db.GetMessageByID(origID)
	if err != nil || origAfter == nil || !origAfter.IsReplied {
		t.Errorf("origAfter = (%+v, %v), want IsReplied=true", origAfter, err)
	}
	remComments, err := cmtSvc.ListComments("orig-patch@kernel.org", "")
	if err != nil || len(remComments) != 0 {
		t.Errorf("remaining comments = (len %d, %v), want 0", len(remComments), err)
	}

	seenTypes := make(map[string]int)
	for _, ev := range pub.events {
		seenTypes[ev.eventType]++
	}
	for _, wantEv := range []string{"draft.created", "draft.updated", "message.updated", "review.comment_added", "mail.sync_completed"} {
		if seenTypes[wantEv] == 0 {
			t.Errorf("seenTypes[%q] = 0, want >= 1 (events=%+v)", wantEv, pub.events)
		}
	}
}

func TestDraftServiceWriteReplyDraftCreateMailDraftAndErrors(t *testing.T) {
	cfg, db, md, ms, pub := setupDraftServiceTestEnv(t)
	cfg.Tags["PR-Draft"] = config.TagDefinition{Tag: "PR-Draft", Color: "#00ff00"}
	draftSvc := NewDraftService(cfg, db, md, ms, nil, nil, nil, pub)

	rawEmail := "From: Alice <alice@example.com>\n" +
		"To: dev@kernel.org, bob@example.com\n" +
		"Subject: [RFC PATCH] sample\n" +
		"Message-ID: <reply-target@kernel.org>\n" +
		"Date: Mon, 1 Jan 2026 00:00:00 +0000\n\n" +
		"Line one\nLine two\n"
	if _, _, err := ms.StoreAndIndex("b4-imports", false, []byte(rawEmail), "S"); err != nil {
		t.Fatalf("StoreAndIndex failed: %v", err)
	}

	replyRes, err := draftSvc.WriteReplyDraft(WriteReplyDraftRequest{
		TargetMessageID: "reply-target@kernel.org",
		Body:            "Overall LGTM.",
		InlineNotes: []quote.InlineNote{
			{File: "DESCRIPTION", LineNo: 1, Text: "Nice line 1."},
		},
		AppendSignature: true,
	})
	if err != nil {
		t.Fatalf("WriteReplyDraft error = %v, want nil", err)
	}
	if replyRes.Subject != "Re: [RFC PATCH] sample" || replyRes.To == "" {
		t.Errorf("replyRes headers = (To:%q Subject:%q), want auto-populated", replyRes.To, replyRes.Subject)
	}
	replyMsg, err := db.GetMessageByID(replyRes.DraftID)
	if err != nil || replyMsg == nil || !strings.Contains(replyMsg.BodyPlain, "Nice line 1.") || !strings.Contains(replyMsg.BodyPlain, "Best regards,") {
		t.Errorf("replyMsg = (%+v, %v), want merged inline note and signature", replyMsg, err)
	}

	mailDraft, err := draftSvc.CreateMailDraft(CreateMailDraftRequest{
		To:         []string{"maint@kernel.org"},
		Subject:    "[GIT PULL] trace updates",
		Body:       "Please pull.",
		InReplyTo:  "<reply-target@kernel.org>",
		References: []string{"<root@kernel.org>"},
		Tags:       []string{"PR-Draft"},
	})
	if err != nil {
		t.Fatalf("CreateMailDraft error = %v, want nil", err)
	}
	if !strings.HasPrefix(mailDraft.MessageID, "<") || !strings.HasSuffix(mailDraft.MessageID, ">") {
		t.Errorf("mailDraft.MessageID = %q, want angle-bracketed RFC Message-ID", mailDraft.MessageID)
	}
	mailMsg, err := db.GetMessageByID(mailDraft.DraftID)
	if err != nil || mailMsg == nil || !strings.Contains(mailMsg.Flags, "PR-Draft") || mailMsg.MessageID == "" {
		t.Errorf("mailMsg = (%+v, %v), want PR-Draft tag and non-empty MessageID", mailMsg, err)
	}

	// SendMessage without SMTP client returns ErrSMTPNotConfigured
	if _, err := draftSvc.SendMessage(SendMessageRequest{To: "a@example.com", Subject: "s", Body: "b"}); !errors.Is(err, ErrSMTPNotConfigured) {
		t.Errorf("SendMessage(nil smtp) err = %v, want ErrSMTPNotConfigured", err)
	}

	// Invalid attachment returns *ComposerBadRequestError
	_, err = draftSvc.ResolveComposerAttachments([]ComposerAttachmentInput{
		{FileName: "bad.bin", ContentBase64: "%%%not-base64%%%"},
	})
	var badReq *ComposerBadRequestError
	if !errors.As(err, &badReq) {
		t.Errorf("ResolveComposerAttachments(invalid base64) err = %T (%v), want *ComposerBadRequestError", err, err)
	}

	// Uninitialized storage guard returns ErrStorageNotConfigured
	uninit := NewDraftService(cfg, &database.Database{}, md, nil, nil, nil, nil, nil)
	if _, err := uninit.SaveDraft(SaveDraftRequest{To: "a@example.com", Subject: "s", Body: "b"}); !errors.Is(err, ErrStorageNotConfigured) {
		t.Errorf("uninit.SaveDraft err = %v, want ErrStorageNotConfigured", err)
	}
}
