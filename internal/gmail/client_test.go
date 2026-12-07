package gmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"undined-go/internal/storage/parser"
)

func newTestGmailClient(t *testing.T, handler http.Handler) (*Client, *httptest.Server) {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	store := NewTokenStore(t.TempDir(), "test-client-id", "test-client-secret", Endpoints{}, nil)
	err := store.Save(&StoredToken{
		AccessToken:  "test-access-token",
		RefreshToken: "test-refresh-token",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "dev@example.com",
	})
	if err != nil {
		t.Fatalf("store.Save() error = %v", err)
	}

	client := NewClient(store, nil)
	client.SetBaseURL(srv.URL)
	client.baseDelay = 2 * time.Millisecond
	client.maxDelay = 10 * time.Millisecond
	return client, srv
}

func TestClientGetProfileAndListLabels(t *testing.T) {
	t.Parallel()

	client, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-access-token" {
			t.Errorf("Authorization = %q, want Bearer test-access-token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/me/profile":
			if err := json.NewEncoder(w).Encode(map[string]any{
				"emailAddress":  "dev@example.com",
				"historyId":     "987654",
				"messagesTotal": 420,
			}); err != nil {
				t.Errorf("Encode(profile) error = %v", err)
			}
		case "/users/me/labels":
			if err := json.NewEncoder(w).Encode(map[string]any{
				"labels": []map[string]any{
					{"id": "INBOX", "name": "INBOX", "type": "system"},
					{
						"id":   "Label_1",
						"name": "undine/Red",
						"type": "user",
						"color": map[string]string{
							"backgroundColor": "#cc3a21",
							"textColor":       "#ffffff",
						},
					},
				},
			}); err != nil {
				t.Errorf("Encode(labels) error = %v", err)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	ctx := context.Background()
	prof, err := client.GetProfile(ctx)
	if err != nil {
		t.Fatalf("GetProfile() error = %v", err)
	}
	if prof.EmailAddress != "dev@example.com" || prof.HistoryID != "987654" || prof.MessagesTotal != 420 {
		t.Fatalf("GetProfile() = %+v, want email=dev@example.com historyId=987654 messagesTotal=420", prof)
	}

	labels, err := client.ListLabels(ctx)
	if err != nil {
		t.Fatalf("ListLabels() error = %v", err)
	}
	if len(labels) != 2 {
		t.Fatalf("len(ListLabels()) = %d, want 2", len(labels))
	}
	if labels[1].ID != "Label_1" || labels[1].Color == nil || labels[1].Color.BackgroundColor != "#cc3a21" {
		t.Fatalf("labels[1] = %+v, want Label_1 with #cc3a21", labels[1])
	}
}

func TestClientCreateLabelColorPaletteMapping(t *testing.T) {
	t.Parallel()

	var captured struct {
		Name  string      `json:"name"`
		Color *LabelColor `json:"color"`
	}

	client, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/users/me/labels" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		captured = struct {
			Name  string      `json:"name"`
			Color *LabelColor `json:"color"`
		}{}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Errorf("Decode(create label) error = %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(Label{
			ID:    "Label_created",
			Name:  captured.Name,
			Type:  "user",
			Color: captured.Color,
		}); err != nil {
			t.Errorf("Encode(create label) error = %v", err)
		}
	}))

	ctx := context.Background()
	created, err := client.CreateLabel(ctx, "undine/Red", "#CC0000")
	if err != nil {
		t.Fatalf("CreateLabel(Red) error = %v", err)
	}
	if created.ID != "Label_created" || created.Name != "undine/Red" {
		t.Fatalf("created = %+v, want ID=Label_created Name=undine/Red", created)
	}
	if created.Color == nil || created.Color.BackgroundColor != "#ac2b16" || created.Color.TextColor != "#ffffff" {
		t.Fatalf("created.Color = %+v, want {#ffffff #ac2b16}", created.Color)
	}

	// Exact palette hex matches itself.
	exactRed := MapToLabelColor("#CC3A21")
	if exactRed == nil || exactRed.BackgroundColor != "#cc3a21" || exactRed.TextColor != "#ffffff" {
		t.Fatalf("MapToLabelColor(#CC3A21) = %+v, want #cc3a21/#ffffff", exactRed)
	}

	// Verify bright yellow maps to a light background with black text for contrast.
	yellow := MapToLabelColor("#FFFF00")
	if yellow == nil || yellow.BackgroundColor != "#fad165" || yellow.TextColor != "#000000" {
		t.Fatalf("MapToLabelColor(#FFFF00) = %+v, want #fad165/#000000", yellow)
	}

	// Verify empty/invalid color omits Color on CreateLabel.
	createdNoColor, err := client.CreateLabel(ctx, "undine/Plain", "")
	if err != nil {
		t.Fatalf("CreateLabel(Plain) error = %v", err)
	}
	if createdNoColor.Color != nil {
		t.Fatalf("createdNoColor.Color = %+v, want nil", createdNoColor.Color)
	}

	// Sanity check all palette entries are valid 7-char hex colors with readable #000000/#ffffff text.
	for _, entry := range gmailLabelColorPalette {
		if _, ok := parseHexRGB(entry.BackgroundColor); !ok {
			t.Errorf("invalid palette backgroundColor %q", entry.BackgroundColor)
		}
		if entry.TextColor != "#000000" && entry.TextColor != "#ffffff" {
			t.Errorf("palette entry %q has unexpected textColor %q", entry.BackgroundColor, entry.TextColor)
		}
	}
}

func TestClientListMessagesAndGetMessageMetadata(t *testing.T) {
	t.Parallel()

	client, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/me/messages":
			q := r.URL.Query()
			if got := q.Get("includeSpamTrash"); got != "false" {
				t.Errorf("includeSpamTrash = %q, want false", got)
			}
			if got := q["labelIds"]; len(got) != 2 || got[0] != "INBOX" || got[1] != "Label_1" {
				t.Errorf("labelIds = %v, want [INBOX Label_1]", got)
			}
			if got := q.Get("pageToken"); got != "page-2" {
				t.Errorf("pageToken = %q, want page-2", got)
			}
			if got := q.Get("maxResults"); got != "50" {
				t.Errorf("maxResults = %q, want 50", got)
			}
			if err := json.NewEncoder(w).Encode(ListMessagesResponse{
				Messages:           []MessageRef{{ID: "m1", ThreadID: "t1"}},
				NextPageToken:      "page-3",
				ResultSizeEstimate: 120,
			}); err != nil {
				t.Errorf("Encode(messages) error = %v", err)
			}
		case "/users/me/messages/m1":
			q := r.URL.Query()
			if got := q.Get("format"); got != "metadata" {
				t.Errorf("format = %q, want metadata", got)
			}
			if got := q["metadataHeaders"]; len(got) != 3 || got[0] != "Message-ID" || got[1] != "Subject" || got[2] != "From" {
				t.Errorf("metadataHeaders = %v, want [Message-ID Subject From]", got)
			}
			if err := json.NewEncoder(w).Encode(MessageResource{
				ID:           "m1",
				ThreadID:     "t1",
				LabelIDs:     []string{"INBOX", "UNREAD"},
				HistoryID:    "555",
				InternalDate: "1700000000000",
				Payload: MessagePayload{
					Headers: []MessageHeader{
						{Name: "Message-ID", Value: "<patch-1@example.com>"},
						{Name: "From", Value: "Kernel Developer <dev@example.com>"},
						{Name: "Subject", Value: "[PATCH] gmail:\r\n injected\n line"},
						{Name: "Date", Value: "Mon, 01 Jan 2024 12:00:00 +0000"},
					},
				},
			}); err != nil {
				t.Errorf("Encode(metadata) error = %v", err)
			}
		case "/users/me/messages/missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Requested entity was not found."}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	ctx := context.Background()
	listResp, err := client.ListMessages(ctx, []string{"INBOX", "Label_1"}, "page-2", 50)
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	if len(listResp.Messages) != 1 || listResp.NextPageToken != "page-3" || listResp.ResultSizeEstimate != 120 {
		t.Fatalf("ListMessages() = %+v, unexpected result", listResp)
	}

	meta, err := client.GetMessageMetadata(ctx, "m1", []string{"Message-ID", "Subject", "From"})
	if err != nil {
		t.Fatalf("GetMessageMetadata(m1) error = %v", err)
	}
	hdrBytes := ExtractHeaderBytes(meta.Payload.Headers)
	if bytes.Contains(hdrBytes, []byte("\ninjected")) || bytes.Contains(hdrBytes, []byte("\nline")) {
		t.Fatalf("ExtractHeaderBytes failed to unfold/sanitize newlines: %q", string(hdrBytes))
	}
	parsed, err := parser.ParseEmail(hdrBytes)
	if err != nil {
		t.Fatalf("parser.ParseEmail(ExtractHeaderBytes) error = %v", err)
	}
	if parsed.MessageID != "patch-1@example.com" || parsed.FromAddr != "dev@example.com" {
		t.Fatalf("parsed = %+v, want MessageID=patch-1@example.com FromAddr=dev@example.com", parsed)
	}
	if parsed.Subject != "[PATCH] gmail:  injected  line" && !strings.Contains(parsed.Subject, "[PATCH] gmail:") {
		t.Fatalf("parsed.Subject = %q, unexpected", parsed.Subject)
	}

	if _, err := client.GetMessageMetadata(ctx, "missing", nil); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("GetMessageMetadata(missing) error = %v, want ErrMessageNotFound", err)
	}
}

func TestClientGetMessageRawPreservesExactBytes(t *testing.T) {
	t.Parallel()

	// Exact patch RFC 5322 bytes containing tabs and non-ASCII NBSP (\u00a0) in diff context.
	rawPayload := []byte("From: Kernel Developer <dev@example.com>\r\n" +
		"Message-ID: <raw-patch@example.com>\r\n" +
		"Subject: [PATCH] preserve raw bytes\r\n" +
		"\r\n" +
		"diff --git a/foo.c b/foo.c\n" +
		"---\ta/foo.c\n" +
		"+++\tb/foo.c\n" +
		"@@ -1,2 +1,2 @@\n" +
		"-\tint\told = 1;\n" +
		"+\tint\tnbsp\u00a0= 2;\n")

	client, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query().Get("format"); q != "raw" {
			t.Errorf("format = %q, want raw", q)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/me/messages/raw-unpadded":
			if err := json.NewEncoder(w).Encode(map[string]any{
				"id":        "raw-unpadded",
				"threadId":  "th-1",
				"labelIds":  []string{"INBOX"},
				"historyId": "777",
				"raw":       base64.RawURLEncoding.EncodeToString(rawPayload),
			}); err != nil {
				t.Errorf("Encode(raw-unpadded) error = %v", err)
			}
		case "/users/me/messages/raw-padded":
			if err := json.NewEncoder(w).Encode(map[string]any{
				"id":       "raw-padded",
				"threadId": "th-2",
				"raw":      base64.URLEncoding.EncodeToString(rawPayload),
			}); err != nil {
				t.Errorf("Encode(raw-padded) error = %v", err)
			}
		case "/users/me/messages/gone":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	ctx := context.Background()
	for _, id := range []string{"raw-unpadded", "raw-padded"} {
		got, err := client.GetMessageRaw(ctx, id)
		if err != nil {
			t.Fatalf("GetMessageRaw(%q) error = %v", id, err)
		}
		if !bytes.Equal(got.RawBytes, rawPayload) {
			t.Fatalf("GetMessageRaw(%q).RawBytes altered payload:\ngot:  %q\nwant: %q", id, got.RawBytes, rawPayload)
		}
	}

	if _, err := client.GetMessageRaw(ctx, "gone"); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("GetMessageRaw(gone) error = %v, want ErrMessageNotFound", err)
	}
}

func TestClientListHistoryAndExpired(t *testing.T) {
	t.Parallel()

	client, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/me/history" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		if got := q.Get("labelId"); got != "" {
			t.Errorf("labelId = %q, want empty (account-wide history)", got)
		}
		switch q.Get("startHistoryId") {
		case "100":
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(ListHistoryResponse{
				History: []HistoryRecord{
					{
						ID:            "101",
						MessagesAdded: []HistoryMessageEvent{{Message: MessageResource{ID: "m1", ThreadID: "t1", LabelIDs: []string{"INBOX", "UNREAD"}}}},
					},
					{
						ID:              "102",
						MessagesDeleted: []HistoryMessageEvent{{Message: MessageResource{ID: "m2", ThreadID: "t2"}}},
						LabelsAdded:     []HistoryLabelEvent{{Message: MessageResource{ID: "m3", ThreadID: "t3"}, LabelIDs: []string{"Label_1"}}},
						LabelsRemoved:   []HistoryLabelEvent{{Message: MessageResource{ID: "m4", ThreadID: "t4"}, LabelIDs: []string{"UNREAD"}}},
					},
				},
				NextPageToken: "hist-p2",
				HistoryID:     "105",
			}); err != nil {
				t.Errorf("Encode(history) error = %v", err)
			}
		case "1":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Start history id too old"}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))

	ctx := context.Background()
	resp, err := client.ListHistory(ctx, "100", "tok-1")
	if err != nil {
		t.Fatalf("ListHistory(100) error = %v", err)
	}
	if len(resp.History) != 2 || resp.HistoryID != "105" || resp.NextPageToken != "hist-p2" {
		t.Fatalf("ListHistory(100) = %+v, unexpected response", resp)
	}
	if len(resp.History[0].MessagesAdded) != 1 || resp.History[0].MessagesAdded[0].Message.ID != "m1" {
		t.Fatalf("History[0] = %+v, want m1 added", resp.History[0])
	}
	if len(resp.History[1].LabelsRemoved) != 1 || resp.History[1].LabelsRemoved[0].LabelIDs[0] != "UNREAD" {
		t.Fatalf("History[1] = %+v, want UNREAD removed", resp.History[1])
	}

	if _, err := client.ListHistory(ctx, "1", ""); !errors.Is(err, ErrHistoryExpired) {
		t.Fatalf("ListHistory(1) error = %v, want ErrHistoryExpired", err)
	}
}

func TestClientModifyBatchModifyTrashAndSendRaw(t *testing.T) {
	t.Parallel()

	var batchChunkSizes []int
	var modifyCalls int
	var trashed bool
	var sentRaw string
	var sentThreadID string

	client, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/me/messages/m1/modify":
			modifyCalls++
			var body struct {
				AddLabelIDs    []string `json:"addLabelIds"`
				RemoveLabelIDs []string `json:"removeLabelIds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("Decode(modify) error = %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if len(body.AddLabelIDs) != 1 || body.AddLabelIDs[0] != "Label_1" || len(body.RemoveLabelIDs) != 1 || body.RemoveLabelIDs[0] != "UNREAD" {
				t.Errorf("modify body = %+v, unexpected", body)
			}
			_, _ = w.Write([]byte(`{"id":"m1"}`))
		case "/users/me/messages/missing/modify":
			w.WriteHeader(http.StatusNotFound)
		case "/users/me/messages/batchModify":
			var body struct {
				IDs            []string `json:"ids"`
				AddLabelIDs    []string `json:"addLabelIds"`
				RemoveLabelIDs []string `json:"removeLabelIds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("Decode(batchModify) error = %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			batchChunkSizes = append(batchChunkSizes, len(body.IDs))
			w.WriteHeader(http.StatusNoContent)
		case "/users/me/messages/m1/trash":
			trashed = true
			_, _ = w.Write([]byte(`{"id":"m1","labelIds":["TRASH"]}`))
		case "/users/me/messages/missing/trash":
			w.WriteHeader(http.StatusNotFound)
		case "/users/me/messages/send":
			var body struct {
				Raw      string `json:"raw"`
				ThreadID string `json:"threadId"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("Decode(send) error = %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			sentRaw = body.Raw
			sentThreadID = body.ThreadID
			_, _ = w.Write([]byte(`{"id":"sent-1","threadId":"th-99","labelIds":["SENT"]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	ctx := context.Background()

	// Empty modify should be a no-op.
	if err := client.ModifyMessageLabels(ctx, "m1", nil, nil); err != nil {
		t.Fatalf("ModifyMessageLabels(noop) error = %v", err)
	}
	if modifyCalls != 0 {
		t.Fatalf("modifyCalls after noop = %d, want 0", modifyCalls)
	}

	if err := client.ModifyMessageLabels(ctx, "m1", []string{"Label_1"}, []string{"UNREAD"}); err != nil {
		t.Fatalf("ModifyMessageLabels(m1) error = %v", err)
	}
	if modifyCalls != 1 {
		t.Fatalf("modifyCalls = %d, want 1", modifyCalls)
	}
	if err := client.ModifyMessageLabels(ctx, "missing", []string{"Label_1"}, nil); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("ModifyMessageLabels(missing) error = %v, want ErrMessageNotFound", err)
	}

	// Verify batchModify chunking at 1000 IDs per request.
	ids := make([]string, 2505)
	for i := range ids {
		ids[i] = "msg-id"
	}
	if err := client.BatchModifyMessageLabels(ctx, ids, []string{"Label_1"}, nil); err != nil {
		t.Fatalf("BatchModifyMessageLabels() error = %v", err)
	}
	wantChunks := []int{1000, 1000, 505}
	if len(batchChunkSizes) != len(wantChunks) {
		t.Fatalf("batchChunkSizes = %v, want %v", batchChunkSizes, wantChunks)
	}
	for i, want := range wantChunks {
		if batchChunkSizes[i] != want {
			t.Errorf("batchChunkSizes[%d] = %d, want %d", i, batchChunkSizes[i], want)
		}
	}

	if err := client.TrashMessage(ctx, "m1"); err != nil {
		t.Fatalf("TrashMessage(m1) error = %v", err)
	}
	if !trashed {
		t.Fatalf("TrashMessage(m1) did not hit /trash endpoint")
	}
	if err := client.TrashMessage(ctx, "missing"); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("TrashMessage(missing) error = %v, want ErrMessageNotFound", err)
	}

	rawEmail := []byte("From: Kernel Developer <dev@example.com>\r\nSubject: Re: patch\r\n\r\nAcked-by: Kernel Developer <dev@example.com>\r\n")
	sent, err := client.SendRawMessage(ctx, rawEmail, "th-99")
	if err != nil {
		t.Fatalf("SendRawMessage() error = %v", err)
	}
	if sent.ID != "sent-1" || sent.ThreadID != "th-99" || sentThreadID != "th-99" {
		t.Fatalf("sent = %+v (captured threadId=%q), unexpected", sent, sentThreadID)
	}
	decodedSent, err := base64.RawURLEncoding.DecodeString(sentRaw)
	if err != nil {
		t.Fatalf("base64.RawURLEncoding.DecodeString(sentRaw) error = %v", err)
	}
	if !bytes.Equal(decodedSent, rawEmail) {
		t.Fatalf("decodedSent != rawEmail")
	}
}

func TestClientRetryBackoffAndContextCancellation(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	client, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Too many requests"}}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"Backend unavailable"}}`))
		case 3:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"User-rate limit exceeded","errors":[{"reason":"userRateLimitExceeded"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"emailAddress":"dev@example.com","historyId":"999"}`))
		}
	}))

	prof, err := client.GetProfile(context.Background())
	if err != nil {
		t.Fatalf("GetProfile() after transient retries error = %v", err)
	}
	if prof.HistoryID != "999" || attempts.Load() != 4 {
		t.Fatalf("prof=%+v attempts=%d, want historyId=999 attempts=4", prof, attempts.Load())
	}

	// Exhausted 429 retries must return ErrRateLimited.
	var exhaustedAttempts atomic.Int32
	exhaustedClient, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exhaustedAttempts.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Rate limited"}}`))
	}))
	exhaustedClient.maxRetries = 2
	if _, err := exhaustedClient.GetProfile(context.Background()); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("exhausted GetProfile() error = %v, want ErrRateLimited", err)
	}
	if got := exhaustedAttempts.Load(); got != 3 {
		t.Fatalf("exhaustedAttempts = %d, want 3 (1 initial + 2 retries)", got)
	}

	// Non-rate-limit 403 must NOT retry.
	var permAttempts atomic.Int32
	permClient, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		permAttempts.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Insufficient Permission","errors":[{"reason":"insufficientPermissions"}]}}`))
	}))
	if _, err := permClient.GetProfile(context.Background()); err == nil || errors.Is(err, ErrRateLimited) {
		t.Fatalf("non-ratelimit 403 error = %v, want non-rate-limit API error", err)
	}
	if got := permAttempts.Load(); got != 1 {
		t.Fatalf("permAttempts = %d, want 1 (no retry)", got)
	}

	// Context cancellation during retry backoff must abort promptly.
	cancelClient, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	cancelClient.baseDelay = 2 * time.Second
	cancelClient.maxDelay = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := cancelClient.GetProfile(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled GetProfile() error = %v, want context.DeadlineExceeded", err)
	}
}

func TestClientBodySizeLimitsAndRedirectHardening(t *testing.T) {
	t.Parallel()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	client, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/me/profile":
			// Exceed 64 KiB error cap.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.CopyN(w, zeroReader('x'), maxGmailErrorBodyBytes+10)
		case "/users/me/labels":
			// Exceed 8 MiB JSON metadata cap.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"labels":[{"id":"1","name":"`))
			_, _ = io.CopyN(w, zeroReader('a'), maxGmailJSONBodyBytes+10)
			_, _ = w.Write([]byte(`"}]}`))
		case "/users/me/messages/oversized":
			// Exceed configured raw cap.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"oversized","raw":"`))
			_, _ = io.CopyN(w, zeroReader('A'), 2048)
			_, _ = w.Write([]byte(`"}`))
		case "/users/me/messages/redirect/modify":
			http.Redirect(w, r, target.URL+"/evil", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	client.rawCap = 1024

	ctx := context.Background()
	if _, err := client.GetProfile(ctx); err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("oversized error response = %v, want byte limit error", err)
	}
	if _, err := client.ListLabels(ctx); err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("oversized metadata JSON = %v, want byte limit error", err)
	}
	if _, err := client.GetMessageRaw(ctx, "oversized"); err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("oversized raw message = %v, want byte limit error", err)
	}
	if err := client.ModifyMessageLabels(ctx, "redirect", []string{"INBOX"}, nil); err == nil {
		t.Fatalf("cross-origin redirect unexpectedly succeeded")
	}
}

func TestClientRejectsInvalidIDs(t *testing.T) {
	t.Parallel()

	client, _ := newTestGmailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP call for invalid ID: %s", r.URL.Path)
		http.Error(w, "unexpected call", http.StatusBadRequest)
	}))

	ctx := context.Background()
	badIDs := []string{"", "   ", "../etc/passwd", "a/b", "id?foo=bar", "id#frag"}
	for _, bad := range badIDs {
		if _, err := client.GetMessageMetadata(ctx, bad, nil); err == nil {
			t.Errorf("GetMessageMetadata(%q) = nil error, want validation failure", bad)
		}
		if _, err := client.GetMessageRaw(ctx, bad); err == nil {
			t.Errorf("GetMessageRaw(%q) = nil error, want validation failure", bad)
		}
		if err := client.ModifyMessageLabels(ctx, bad, []string{"INBOX"}, nil); err == nil {
			t.Errorf("ModifyMessageLabels(%q) = nil error, want validation failure", bad)
		}
		if err := client.TrashMessage(ctx, bad); err == nil {
			t.Errorf("TrashMessage(%q) = nil error, want validation failure", bad)
		}
	}
}

type zeroReader byte

func (z zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(z)
	}
	return len(p), nil
}

func TestClientRetriesOnceWithForceRefreshOn401(t *testing.T) {
	t.Parallel()

	t.Run("success_after_single_refresh", func(t *testing.T) {
		t.Parallel()

		var tokenCalls atomic.Int32
		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"access_token": "refreshed-access-token",
				"expires_in":   3600,
			})
		}))
		defer oauthSrv.Close()

		var apiCalls atomic.Int32
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := apiCalls.Add(1)
			auth := r.Header.Get("Authorization")
			if n == 1 {
				if auth != "Bearer stale-access-token" {
					t.Errorf("first call Authorization = %q, want Bearer stale-access-token", auth)
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials"}}`))
				return
			}
			if auth != "Bearer refreshed-access-token" {
				t.Errorf("retry call Authorization = %q, want Bearer refreshed-access-token", auth)
			}
			writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: "777"})
		}))
		defer apiSrv.Close()

		store := NewTokenStore(t.TempDir(), "cid", "csec", Endpoints{TokenURL: oauthSrv.URL}, oauthSrv.Client())
		if err := store.Save(&StoredToken{
			AccessToken:  "stale-access-token",
			RefreshToken: "valid-refresh-token",
			Expiry:       time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatalf("store.Save() error = %v", err)
		}

		client := NewClient(store, apiSrv.Client())
		client.SetBaseURL(apiSrv.URL)
		prof, err := client.GetProfile(context.Background())
		if err != nil {
			t.Fatalf("GetProfile() error = %v", err)
		}
		if prof.HistoryID != "777" || apiCalls.Load() != 2 || tokenCalls.Load() != 1 {
			t.Fatalf("prof=%+v apiCalls=%d tokenCalls=%d", prof, apiCalls.Load(), tokenCalls.Load())
		}
	})

	t.Run("stops_after_one_401_retry", func(t *testing.T) {
		t.Parallel()

		var tokenCalls atomic.Int32
		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"access_token": "still-rejected-token",
				"expires_in":   3600,
			})
		}))
		defer oauthSrv.Close()

		var apiCalls atomic.Int32
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apiCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Unauthorized"}}`))
		}))
		defer apiSrv.Close()

		store := NewTokenStore(t.TempDir(), "cid", "csec", Endpoints{TokenURL: oauthSrv.URL}, oauthSrv.Client())
		if err := store.Save(&StoredToken{
			AccessToken:  "stale-access-token",
			RefreshToken: "valid-refresh-token",
			Expiry:       time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatalf("store.Save() error = %v", err)
		}

		client := NewClient(store, apiSrv.Client())
		client.SetBaseURL(apiSrv.URL)
		_, err := client.GetProfile(context.Background())
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GetProfile() error = %v, want 401 APIError", err)
		}
		if apiCalls.Load() != 2 || tokenCalls.Load() != 1 {
			t.Fatalf("apiCalls=%d tokenCalls=%d, want 2 and 1", apiCalls.Load(), tokenCalls.Load())
		}
	})

	t.Run("invalid_grant_on_force_refresh_returns_reauth", func(t *testing.T) {
		t.Parallel()

		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSONResponse(t, w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_grant",
				"error_description": "Token has been expired or revoked.",
			})
		}))
		defer oauthSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer apiSrv.Close()

		store := NewTokenStore(t.TempDir(), "cid", "csec", Endpoints{TokenURL: oauthSrv.URL}, oauthSrv.Client())
		if err := store.Save(&StoredToken{
			AccessToken:  "stale-access-token",
			RefreshToken: "revoked-refresh-token",
			Expiry:       time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatalf("store.Save() error = %v", err)
		}

		client := NewClient(store, apiSrv.Client())
		client.SetBaseURL(apiSrv.URL)
		if _, err := client.GetProfile(context.Background()); !errors.Is(err, ErrReauthRequired) {
			t.Fatalf("GetProfile() error = %v, want ErrReauthRequired", err)
		}
		if st := store.Status(); !st.NeedsReauth {
			t.Errorf("store.Status().NeedsReauth = false, want true")
		}
	})
}
