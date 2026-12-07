package gmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

type capturedGmailSend struct {
	Raw      string `json:"raw"`
	ThreadID string `json:"threadId"`
}

func newSenderTestEnv(t *testing.T, apiHandler http.Handler, oauthHandler http.Handler) (*config.Config, *database.Database, *maildir.MaildirStore, *TokenStore, *Client, *Sender) {
	t.Helper()
	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("database.NewDatabase() error = %v", err)
	}
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("db.Close() error = %v", closeErr)
		}
	})

	md := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tmpDir
	cfg.General.MaildirPath = filepath.Join(tmpDir, "maildir")
	cfg.General.DBPath = filepath.Join(tmpDir, "test.db")
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@kernel.org"
	cfg.Gmail.Enabled = true
	cfg.Gmail.UseForSend = true
	cfg.Gmail.Email = "dev@kernel.org"
	cfg.Gmail.ClientID = "test-client-id"
	cfg.Gmail.ClientSecret = "test-client-secret"

	var ep Endpoints
	if oauthHandler != nil {
		oauthSrv := httptest.NewServer(oauthHandler)
		t.Cleanup(oauthSrv.Close)
		ep = Endpoints{
			AuthURL:  oauthSrv.URL + "/auth",
			TokenURL: oauthSrv.URL + "/token",
		}
	}

	ts := NewTokenStore(tmpDir, "test-client-id", "test-client-secret", ep, nil)
	if err := ts.Save(&StoredToken{
		AccessToken:  "valid-access-token",
		RefreshToken: "valid-refresh-token",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "dev@kernel.org",
	}); err != nil {
		t.Fatalf("ts.Save() error = %v", err)
	}

	srv := httptest.NewServer(apiHandler)
	t.Cleanup(srv.Close)

	client := NewClient(ts, nil)
	client.SetBaseURL(srv.URL)
	client.baseDelay = 2 * time.Millisecond
	client.maxDelay = 10 * time.Millisecond

	sender := NewSender(cfg, md, db, client)
	return cfg, db, md, ts, client, sender
}

func TestSenderConstructorsAndGuards(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("database.NewDatabase() error = %v", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("db.Close() error = %v", closeErr)
		}
	}()
	md := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))

	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tmpDir
	cfg.Gmail.Enabled = true
	cfg.Gmail.ClientID = "cid-sender"
	cfg.Gmail.ClientSecret = "csec-sender"

	sender, err := NewSenderFromConfig(cfg, md, db)
	if err != nil {
		t.Fatalf("NewSenderFromConfig() error = %v", err)
	}
	if sender.Client == nil || sender.tokenStore == nil {
		t.Fatalf("NewSenderFromConfig() left nil client=%v tokenStore=%v", sender.Client, sender.tokenStore)
	}

	badCfg := config.NewDefaultConfig()
	badCfg.General.DataDir = tmpDir
	badCfg.Gmail.Enabled = true
	badCfg.Gmail.ClientID = ""
	badCfg.Gmail.CredentialsFile = filepath.Join(tmpDir, "missing_creds.json")
	if _, err := NewSenderFromConfig(badCfg, md, db); err == nil {
		t.Fatal("NewSenderFromConfig(missing creds) error = nil, want error")
	}

	badSender := NewSender(badCfg, md, db, nil)
	if _, err := badSender.SendRawMessageVerified("Subject: x\n\nbody\n", nil, false); err == nil {
		t.Fatal("badSender.SendRawMessageVerified() error = nil, want initErr")
	}
	if _, _, err := badSender.SendMessage("to@example.com", "subj", "body", "", "", ""); err == nil {
		t.Fatal("badSender.SendMessage() error = nil, want initErr")
	}

	var nilSender *Sender
	if _, err := nilSender.SendRawMessageVerified("Subject: x\n\nbody\n", nil, false); err == nil {
		t.Fatal("nilSender.SendRawMessageVerified() error = nil, want error")
	}
	if _, _, err := nilSender.SendMessage("to@example.com", "subj", "body", "", "", ""); err == nil {
		t.Fatal("nilSender.SendMessage() error = nil, want error")
	}

	if _, err := sender.SendRawMessageVerified("   \r\n", nil, false); err == nil {
		t.Fatal("SendRawMessageVerified(empty) error = nil, want error")
	}
}

func TestSenderThreadLookupPatchPreservationAndVerifiedMsgID(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var captured []capturedGmailSend
	metaMessageID := "<gmail-rewritten-101@mail.gmail.com>"
	metaStatus := http.StatusOK

	mux := http.NewServeMux()
	mux.HandleFunc("/users/me/messages/send", func(w http.ResponseWriter, r *http.Request) {
		var body capturedGmailSend
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		captured = append(captured, body)
		idx := len(captured)
		mu.Unlock()

		writeJSONResponse(t, w, http.StatusOK, map[string]any{
			"id":       fmt.Sprintf("gm-sent-%d", idx),
			"threadId": "gt-resolved",
			"labelIds": []string{"SENT"},
		})
	})
	mux.HandleFunc("/users/me/messages/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st := metaStatus
		mid := metaMessageID
		mu.Unlock()
		if st != http.StatusOK {
			writeJSONResponse(t, w, st, map[string]any{
				"error": map[string]any{
					"code":    st,
					"message": "metadata unavailable",
				},
			})
			return
		}
		writeJSONResponse(t, w, http.StatusOK, map[string]any{
			"id":       "gm-sent-1",
			"threadId": "gt-resolved",
			"payload": map[string]any{
				"headers": []map[string]string{
					{"name": "message-id", "value": mid},
				},
			},
		})
	})

	_, db, md, _, _, sender := newSenderTestEnv(t, mux, nil)

	gmailFolder, err := db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	ms := mailstore.New(db, md)
	if _, err := ms.InsertGmailHeaderSummary(gmailFolder.ID, "gm-root", "gt-root",
		[]byte("Message-ID: <root-msg@kernel.org>\r\nSubject: Root\r\nFrom: Kernel Developer <dev@kernel.org>\r\n\r\n"),
		true, `\Seen`,
	); err != nil {
		t.Fatalf("InsertGmailHeaderSummary(root) error = %v", err)
	}
	if _, err := ms.InsertGmailHeaderSummary(gmailFolder.ID, "gm-mid", "gt-mid",
		[]byte("Message-ID: <mid-msg@kernel.org>\r\nSubject: Mid\r\nFrom: Kernel Developer <dev@kernel.org>\r\n\r\n"),
		true, `\Seen`,
	); err != nil {
		t.Fatalf("InsertGmailHeaderSummary(mid) error = %v", err)
	}
	if _, err := ms.InsertGmailHeaderSummary(gmailFolder.ID, "gm-direct", "gt-direct",
		[]byte("Message-ID: <direct-parent@kernel.org>\r\nSubject: Direct\r\nFrom: Kernel Developer <dev@kernel.org>\r\n\r\n"),
		true, `\Seen`,
	); err != nil {
		t.Fatalf("InsertGmailHeaderSummary(direct) error = %v", err)
	}

	// 1. In-Reply-To takes precedence over References; literal tabs and UTF-8 patch content must survive intact.
	rawPatch := "From: Kernel Developer <dev@kernel.org>\n" +
		"To: linux-kernel@vger.kernel.org\n" +
		"Subject: [PATCH] tracing: UTF-8 café\n" +
		"Message-ID: <local-orig-1@kernel.org>\n" +
		"In-Reply-To: <direct-parent@kernel.org>\n" +
		"References: <root-msg@kernel.org> <mid-msg@kernel.org>\n" +
		"MIME-Version: 1.0\n" +
		"Content-Type: text/plain; charset=utf-8\n" +
		"Content-Transfer-Encoding: 8bit\n\n" +
		"Fix UTF-8 comment — café.\n" +
		"---\n" +
		"diff --git a/a.c b/a.c\n" +
		"--- a/a.c\n" +
		"+++ b/a.c\n" +
		"@@ -1,1 +1,1 @@\n" +
		"-\told_call();\n" +
		"+\tnew_call(); /* café */\n"

	verifiedID, err := sender.SendRawMessageVerified(rawPatch, []string{"linux-kernel@vger.kernel.org"}, true)
	if err != nil {
		t.Fatalf("SendRawMessageVerified(1) error = %v", err)
	}
	if verifiedID != "<gmail-rewritten-101@mail.gmail.com>" {
		t.Errorf("verifiedID = %q, want <gmail-rewritten-101@mail.gmail.com>", verifiedID)
	}

	mu.Lock()
	if len(captured) != 1 {
		mu.Unlock()
		t.Fatalf("captured send count = %d, want 1", len(captured))
	}
	req1 := captured[0]
	mu.Unlock()

	if req1.ThreadID != "gt-direct" {
		t.Errorf("req1.ThreadID = %q, want gt-direct", req1.ThreadID)
	}
	decoded1, err := base64.RawURLEncoding.DecodeString(req1.Raw)
	if err != nil {
		t.Fatalf("base64.RawURLEncoding.DecodeString(req1.Raw) error = %v", err)
	}
	decodedStr := string(decoded1)
	if !strings.Contains(decodedStr, "\r\n\r\n") {
		t.Errorf("wire payload missing CRLF header/body separator")
	}
	if !strings.Contains(decodedStr, "+\tnew_call(); /* café */\r\n") {
		t.Errorf("wire payload did not preserve literal tab and UTF-8 patch line verbatim:\n%s", decodedStr)
	}

	// Verify Sent copy was indexed with Gmail's rewritten Message-ID while keeping patch diff intact.
	sentFolder, err := db.GetFolderByName(constants.FolderSent)
	if err != nil || sentFolder == nil {
		t.Fatalf("GetFolderByName(Sent) = (%v, %v), want non-nil", sentFolder, err)
	}
	sentMsgs, err := db.ListMessages(&sentFolder.ID, 10, 0)
	if err != nil || len(sentMsgs) != 1 {
		t.Fatalf("ListMessages(Sent) = (%d, %v), want 1", len(sentMsgs), err)
	}
	if sentMsgs[0].MessageID != "gmail-rewritten-101@mail.gmail.com" {
		t.Errorf("Sent message_id = %q, want gmail-rewritten-101@mail.gmail.com", sentMsgs[0].MessageID)
	}
	sentDiskBytes, err := os.ReadFile(sentMsgs[0].FilePath)
	if err != nil {
		t.Fatalf("ReadFile(Sent) error = %v", err)
	}
	if !strings.Contains(string(sentDiskBytes), "Message-ID: <gmail-rewritten-101@mail.gmail.com>\r\n") {
		t.Errorf("Sent file missing updated Message-ID header:\n%s", string(sentDiskBytes))
	}
	if !strings.Contains(string(sentDiskBytes), "+\tnew_call(); /* café */\r\n") {
		t.Errorf("Sent file corrupted patch body:\n%s", string(sentDiskBytes))
	}

	// 2. When In-Reply-To is absent/unmatched, References must be searched in reverse order (mid-msg wins over root-msg).
	// Also test saveToSent=false skipping Sent and best-effort metadata failure fallback.
	mu.Lock()
	metaStatus = http.StatusNotFound
	mu.Unlock()

	rawFallback := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"To: linux-kernel@vger.kernel.org\r\n" +
		"Subject: [TEST] fallback check\r\n" +
		"Message-ID: <local-test-2@kernel.org>\r\n" +
		"In-Reply-To: <unknown-parent@kernel.org>\r\n" +
		"References: <root-msg@kernel.org> <mid-msg@kernel.org> <unknown-parent@kernel.org>\r\n\r\n" +
		"Body\r\n"

	verifiedFallback, err := sender.SendRawMessageVerified(rawFallback, nil, false)
	if err != nil {
		t.Fatalf("SendRawMessageVerified(fallback, saveToSent=false) error = %v", err)
	}
	if verifiedFallback != "<local-test-2@kernel.org>" {
		t.Errorf("verifiedFallback = %q, want original <local-test-2@kernel.org> on metadata failure", verifiedFallback)
	}

	mu.Lock()
	if len(captured) != 2 {
		mu.Unlock()
		t.Fatalf("captured send count = %d, want 2", len(captured))
	}
	req2 := captured[1]
	mu.Unlock()
	if req2.ThreadID != "gt-mid" {
		t.Errorf("req2.ThreadID = %q, want gt-mid (reverse References lookup)", req2.ThreadID)
	}

	// SendRawMessageNoSave must also skip Sent.
	ok, _, err := sender.SendRawMessageNoSave(rawFallback, nil)
	if err != nil || !ok {
		t.Fatalf("SendRawMessageNoSave() = (%v, %v), want (true, nil)", ok, err)
	}
	sentMsgsAfter, err := db.ListMessages(&sentFolder.ID, 10, 0)
	if err != nil {
		t.Fatalf("ListMessages(Sent) error = %v", err)
	}
	if len(sentMsgsAfter) != 1 {
		t.Errorf("Sent count after saveToSent=false calls = %d, want 1", len(sentMsgsAfter))
	}
}

func TestSenderSendMessageWithAttachmentsPropagatesReplied(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var captured []capturedGmailSend

	mux := http.NewServeMux()
	mux.HandleFunc("/users/me/messages/send", func(w http.ResponseWriter, r *http.Request) {
		var body capturedGmailSend
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		captured = append(captured, body)
		mu.Unlock()
		writeJSONResponse(t, w, http.StatusOK, map[string]any{
			"id":       "gm-reply-sent",
			"threadId": "gt-orig",
		})
	})
	mux.HandleFunc("/users/me/messages/", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(t, w, http.StatusOK, map[string]any{
			"id": "gm-reply-sent",
			"payload": map[string]any{
				"headers": []map[string]string{
					{"name": "Message-ID", "value": "<gmail-reply-id@mail.gmail.com>"},
				},
			},
		})
	})

	cfg, db, md, _, _, sender := newSenderTestEnv(t, mux, nil)
	cfg.SMTP.FromEmail = ""
	cfg.Gmail.Email = "dev@kernel.org"

	ms := mailstore.New(db, md)
	// Store local copy in TODO, Gmail copy in Gmail-INBOX, and a Draft copy in Drafts.
	todoID, _, err := ms.StoreAndIndex(constants.FolderTODO, false, []byte(
		"From: Maintainer <maintainer@kernel.org>\r\n"+
			"Subject: [PATCH] target\r\n"+
			"Message-ID: <target-patch@kernel.org>\r\n"+
			"Date: Mon, 1 Jan 2026 00:00:00 +0000\r\n\r\nBody\r\n",
	), constants.FlagSeen)
	if err != nil {
		t.Fatalf("StoreAndIndex(TODO) error = %v", err)
	}
	gmailFolder, err := db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	gmailID, err := ms.InsertGmailHeaderSummary(gmailFolder.ID, "gm-target", "gt-orig",
		[]byte("From: Maintainer <maintainer@kernel.org>\r\nSubject: [PATCH] target\r\nMessage-ID: <target-patch@kernel.org>\r\n\r\n"),
		true, `\Seen`,
	)
	if err != nil {
		t.Fatalf("InsertGmailHeaderSummary() error = %v", err)
	}
	draftID, _, err := ms.StoreAndIndex(constants.FolderDrafts, false, []byte(
		"From: Kernel Developer <dev@kernel.org>\r\n"+
			"Subject: [PATCH] target\r\n"+
			"Message-ID: <target-patch@kernel.org>\r\n"+
			"Date: Mon, 1 Jan 2026 00:00:00 +0000\r\n\r\nDraft\r\n",
	), constants.FlagDraft)
	if err != nil {
		t.Fatalf("StoreAndIndex(Drafts) error = %v", err)
	}

	ok, msg, err := sender.SendMessageWithAttachments(
		"Maintainer <maintainer@kernel.org>",
		"Re: [PATCH] target",
		"Looks good to me.\n",
		"linux-kernel@vger.kernel.org",
		"<target-patch@kernel.org>",
		"<target-patch@kernel.org>",
		[]smtp.Attachment{
			{FileName: "fix.patch", ContentType: "text/x-patch", Data: []byte("--- a/x\n+++ b/x\n")},
		},
	)
	if err != nil || !ok || msg == "" {
		t.Fatalf("SendMessageWithAttachments() = (%v, %q, %v), want (true, non-empty, nil)", ok, msg, err)
	}

	mu.Lock()
	if len(captured) != 1 {
		mu.Unlock()
		t.Fatalf("captured send count = %d, want 1", len(captured))
	}
	sentReq := captured[0]
	mu.Unlock()
	if sentReq.ThreadID != "gt-orig" {
		t.Errorf("sentReq.ThreadID = %q, want gt-orig", sentReq.ThreadID)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(sentReq.Raw)
	if err != nil {
		t.Fatalf("decode raw error = %v", err)
	}
	if !strings.Contains(string(decoded), "fix.patch") {
		t.Errorf("raw MIME missing attachment filename")
	}

	todoAfter, err := db.GetMessageByID(todoID)
	if err != nil || !todoAfter.IsReplied || !strings.Contains(todoAfter.Flags, constants.FlagReplied) {
		t.Errorf("TODO copy after reply = %+v (err=%v), want is_replied=true and R flag", todoAfter, err)
	}
	gmailAfter, err := db.GetMessageByID(gmailID)
	if err != nil || !gmailAfter.IsReplied || !strings.Contains(gmailAfter.Flags, `\Answered`) {
		t.Errorf("Gmail copy after reply = %+v (err=%v), want is_replied=true and \\Answered flag", gmailAfter, err)
	}
	draftAfter, err := db.GetMessageByID(draftID)
	if err != nil || draftAfter.IsReplied {
		t.Errorf("Draft copy after reply = %+v (err=%v), want is_replied=false", draftAfter, err)
	}
}

func TestSenderPropagatesErrReauthRequired(t *testing.T) {
	t.Parallel()

	oauthMux := http.NewServeMux()
	oauthMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(t, w, http.StatusBadRequest, map[string]string{
			"error":             "invalid_grant",
			"error_description": "token revoked",
		})
	})

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/users/me/messages/send", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected API call when token refresh fails")
	})

	_, _, _, ts, _, sender := newSenderTestEnv(t, apiMux, oauthMux)
	if err := ts.Save(&StoredToken{
		AccessToken:  "expired-access",
		RefreshToken: "revoked-refresh",
		Expiry:       time.Now().Add(-time.Hour),
		Email:        "dev@kernel.org",
	}); err != nil {
		t.Fatalf("ts.Save(expired) error = %v", err)
	}

	_, err := sender.SendRawMessageVerified("Subject: test\r\nMessage-ID: <m1@kernel.org>\r\n\r\nbody\r\n", nil, true)
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("SendRawMessageVerified() error = %v, want ErrReauthRequired", err)
	}
}

func TestSenderSendRawMessageVerifiedContextCancellation(t *testing.T) {
	t.Parallel()

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/users/me/messages/send", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected API call on cancelled context")
	})

	_, _, _, _, _, sender := newSenderTestEnv(t, apiMux, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := sender.SendRawMessageVerifiedContext(ctx, "Subject: test\r\nMessage-ID: <m1@kernel.org>\r\n\r\nbody\r\n", nil, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SendRawMessageVerifiedContext(cancelled) error = %v, want context.Canceled", err)
	}
}

func TestSenderRejectsHeaderInjectionInMessageID(t *testing.T) {
	t.Parallel()

	sampleRaw := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"To: linux-kernel@vger.kernel.org\r\n" +
		"Subject: [PATCH] injection guard\r\n" +
		"Message-ID: <local-orig@kernel.org>\r\n\r\n" +
		"Body\r\n"

	for _, badID := range []string{
		"<ok@mail.gmail.com>\r\nBcc: attacker@evil.com",
		"ok@mail.gmail.com\nCc: attacker@evil.com",
		"<bad\x00id@mail.gmail.com>",
		"<bad id@mail.gmail.com>",
		"<nested<id>@mail.gmail.com>",
	} {
		got := replaceRawMessageIDHeader(sampleRaw, badID)
		if got != sampleRaw {
			t.Errorf("replaceRawMessageIDHeader(%q) altered email:\n%s", badID, got)
		}
		if strings.Contains(got, "attacker@evil.com") || strings.ContainsRune(got, '\x00') {
			t.Errorf("replaceRawMessageIDHeader(%q) injected forbidden payload", badID)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/users/me/messages/send", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(t, w, http.StatusOK, map[string]any{
			"id":       "gm-sent-inj",
			"threadId": "gt-inj",
		})
	})
	mux.HandleFunc("/users/me/messages/", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(t, w, http.StatusOK, map[string]any{
			"id": "gm-sent-inj",
			"payload": map[string]any{
				"headers": []map[string]string{
					{"name": "Message-ID", "value": "<ok@mail.gmail.com>\r\nBcc: attacker@evil.com"},
				},
			},
		})
	})

	_, db, _, _, _, sender := newSenderTestEnv(t, mux, nil)
	verifiedID, err := sender.SendRawMessageVerified(sampleRaw, []string{"linux-kernel@vger.kernel.org"}, true)
	if err != nil {
		t.Fatalf("SendRawMessageVerified() error = %v", err)
	}
	if verifiedID != "<local-orig@kernel.org>" {
		t.Fatalf("verifiedID = %q, want fallback <local-orig@kernel.org>", verifiedID)
	}

	sentFolder, err := db.GetFolderByName(constants.FolderSent)
	if err != nil || sentFolder == nil {
		t.Fatalf("GetFolderByName(Sent) = (%v, %v)", sentFolder, err)
	}
	msgs, err := db.ListMessages(&sentFolder.ID, 10, 0)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("ListMessages(Sent) = (%d, %v), want 1", len(msgs), err)
	}
	sentBytes, err := os.ReadFile(msgs[0].FilePath)
	if err != nil {
		t.Fatalf("ReadFile(Sent) error = %v", err)
	}
	if strings.Contains(string(sentBytes), "attacker@evil.com") || !strings.Contains(string(sentBytes), "Message-ID: <local-orig@kernel.org>\r\n") {
		t.Errorf("Sent file compromised or wrong Message-ID:\n%s", string(sentBytes))
	}
}
