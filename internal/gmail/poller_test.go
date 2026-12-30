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
	"sync/atomic"
	"testing"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/events"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

type pollerTestEnv struct {
	cfg      *config.Config
	db       *database.Database
	md       *maildir.MaildirStore
	store    *TokenStore
	client   *Client
	labels   *LabelRegistry
	poller   *Poller
	hub      *events.Hub
	srv      *httptest.Server
	oauthSrv *httptest.Server
}

func newPollerTestEnv(t *testing.T, syncLabels []string, apiHandler http.Handler, oauthHandler http.Handler) *pollerTestEnv {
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
	cfg.Gmail.Enabled = true
	cfg.Gmail.Email = "dev@example.com"
	cfg.Gmail.ClientID = "test-client-id"
	cfg.Gmail.ClientSecret = "test-client-secret"
	cfg.Gmail.SyncLabels = syncLabels
	cfg.Gmail.TagLabelPrefix = "undine/"

	var oauthSrv *httptest.Server
	var ep Endpoints
	if oauthHandler != nil {
		oauthSrv = httptest.NewServer(oauthHandler)
		t.Cleanup(oauthSrv.Close)
		ep = Endpoints{
			AuthURL:  oauthSrv.URL + "/auth",
			TokenURL: oauthSrv.URL + "/token",
		}
	}

	store := NewTokenStore(tmpDir, "test-client-id", "test-client-secret", ep, nil)
	if err := store.Save(&StoredToken{
		AccessToken:  "test-access-token",
		RefreshToken: "test-refresh-token",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("store.Save() error = %v", err)
	}

	srv := httptest.NewServer(apiHandler)
	t.Cleanup(srv.Close)

	client := NewClient(store, nil)
	client.SetBaseURL(srv.URL)
	client.baseDelay = 2 * time.Millisecond
	client.maxDelay = 10 * time.Millisecond

	reg, err := NewLabelRegistry(client, db, cfg)
	if err != nil {
		t.Fatalf("NewLabelRegistry() error = %v", err)
	}

	hub := events.NewHub()
	poller := NewPoller(cfg, md, db, client, reg)
	poller.SetEvents(hub)

	return &pollerTestEnv{
		cfg:      cfg,
		db:       db,
		md:       md,
		store:    store,
		client:   client,
		labels:   reg,
		poller:   poller,
		hub:      hub,
		srv:      srv,
		oauthSrv: oauthSrv,
	}
}

func writeJSONResponse(t *testing.T, w http.ResponseWriter, status int, payload any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Errorf("json.Encode() error = %v", err)
	}
}

func makeRawMessageJSON(id, threadID string, labelIDs []string, rawRFC5322 []byte) map[string]any {
	return map[string]any{
		"id":       id,
		"threadId": threadID,
		"labelIds": labelIDs,
		"raw":      base64.RawURLEncoding.EncodeToString(rawRFC5322),
	}
}

func TestNewPollerFromConfigAndIdleStatus(t *testing.T) {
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
	cfg.Gmail.ClientID = "cid-1"
	cfg.Gmail.ClientSecret = "csec-1"
	cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX"}

	p, err := NewPollerFromConfig(cfg, md, db)
	if err != nil {
		t.Fatalf("NewPollerFromConfig() error = %v", err)
	}
	if p.Client == nil || p.Labels == nil || p.tokenStore == nil {
		t.Fatalf("NewPollerFromConfig() left nil dependencies: client=%v labels=%v tokenStore=%v", p.Client, p.Labels, p.tokenStore)
	}
	if p.TokenStore() != p.tokenStore {
		t.Errorf("p.TokenStore() = %v, want %v", p.TokenStore(), p.tokenStore)
	}
	var nilPoller *Poller
	if nilPoller.TokenStore() != nil {
		t.Errorf("(*Poller)(nil).TokenStore() != nil")
	}

	p2 := NewPoller(cfg, md, db, nil, nil)
	if p2.Client == nil || p2.Labels == nil || p2.tokenStore == nil {
		t.Fatalf("NewPoller(nil, nil) left nil dependencies")
	}

	if got := p.IsFolderSyncing(99); got {
		t.Errorf("IsFolderSyncing(99) = %v, want false", got)
	}
	st := p.GetSyncStatus(99)
	if st.Status != "idle" || st.IsSyncing {
		t.Errorf("GetSyncStatus(99) = %+v, want status=idle is_syncing=false", st)
	}
	if got := p.CancelFolderSync(99); got {
		t.Errorf("CancelFolderSync(99) = %v, want false", got)
	}

	// Enabled Gmail config without credentials must fail initialization cleanly.
	missingCredCfg := config.NewDefaultConfig()
	missingCredCfg.General.DataDir = tmpDir
	missingCredCfg.Gmail.Enabled = true
	missingCredCfg.Gmail.ClientID = ""
	missingCredCfg.Gmail.CredentialsFile = filepath.Join(tmpDir, "nonexistent_credentials.json")
	if _, err := NewPollerFromConfig(missingCredCfg, md, db); err == nil {
		t.Errorf("NewPollerFromConfig(missing creds) = nil, want error")
	}
}

func TestPollerSyncFullFolderAndPurge(t *testing.T) {
	t.Parallel()

	var metadataFail atomic.Bool
	var blockOnMsg atomic.Bool
	blockedEntered := make(chan struct{}, 1)
	releaseBlock := make(chan struct{})

	var mu sync.Mutex
	serverMsgs := map[string]MessageResource{
		"gm-1": {
			ID:       "gm-1",
			ThreadID: "gt-1",
			LabelIDs: []string{"INBOX", "UNREAD", "Label_Red"},
			Payload: MessagePayload{Headers: []MessageHeader{
				{Name: "Message-ID", Value: "<full-1@kernel.org>"},
				{Name: "From", Value: "Kernel Developer <dev@kernel.org>"},
				{Name: "Subject", Value: "[PATCH 1/2] first"},
				{Name: "Date", Value: "Mon, 2 Jan 2026 10:00:00 +0000"},
			}},
		},
		"gm-2": {
			ID:       "gm-2",
			ThreadID: "gt-2",
			LabelIDs: []string{"INBOX"},
			Payload: MessagePayload{Headers: []MessageHeader{
				{Name: "Message-ID", Value: "<full-2@kernel.org>"},
				{Name: "From", Value: "Kernel Developer <dev@kernel.org>"},
				{Name: "Subject", Value: "[PATCH 2/2] second"},
				{Name: "Date", Value: "Mon, 2 Jan 2026 11:00:00 +0000"},
			}},
		},
	}
	profileHist := "500"

	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{
					{ID: "INBOX", Name: "INBOX", Type: "system"},
					{ID: "Label_Red", Name: "undine/Red", Type: "user"},
				},
			})
		case r.URL.Path == "/users/me/profile":
			mu.Lock()
			hist := profileHist
			mu.Unlock()
			writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: hist})
		case r.URL.Path == "/users/me/messages":
			mu.Lock()
			refs := make([]MessageRef, 0, len(serverMsgs))
			for id, m := range serverMsgs {
				refs = append(refs, MessageRef{ID: id, ThreadID: m.ThreadID})
			}
			mu.Unlock()
			writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{Messages: refs})
		case strings.HasPrefix(r.URL.Path, "/users/me/messages/"):
			id := strings.TrimPrefix(r.URL.Path, "/users/me/messages/")
			if blockOnMsg.Load() {
				select {
				case blockedEntered <- struct{}{}:
				default:
				}
				select {
				case <-releaseBlock:
				case <-r.Context().Done():
					return
				}
			}
			if metadataFail.Load() && id == "gm-2" {
				writeJSONResponse(t, w, http.StatusInternalServerError, map[string]any{
					"error": map[string]any{"code": 500, "message": "backend failure"},
				})
				return
			}
			mu.Lock()
			m, ok := serverMsgs[id]
			mu.Unlock()
			if !ok {
				writeJSONResponse(t, w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404}})
				return
			}
			writeJSONResponse(t, w, http.StatusOK, m)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	folder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}

	// Pre-populate a stale remote message and an orphan message without remote ref.
	stalePath, err := env.md.AddMessage("Gmail-INBOX", []byte("Message-ID: <stale@kernel.org>\r\n\r\nstale\n"), "")
	if err != nil {
		t.Fatalf("AddMessage(stale) error = %v", err)
	}
	if _, err := env.db.UpsertMessage(database.MessageRecord{
		MessageID:  "stale@kernel.org",
		FolderID:   folder.ID,
		GmailMsgID: "gm-stale",
		FilePath:   stalePath,
		Subject:    "Stale",
	}); err != nil {
		t.Fatalf("UpsertMessage(stale) error = %v", err)
	}
	orphanPath, err := env.md.AddMessage("Gmail-INBOX", []byte("Message-ID: <orphan@kernel.org>\r\n\r\norphan\n"), "")
	if err != nil {
		t.Fatalf("AddMessage(orphan) error = %v", err)
	}
	if _, err := env.db.UpsertMessage(database.MessageRecord{
		MessageID: "orphan@kernel.org",
		FolderID:  folder.ID,
		FilePath:  orphanPath,
		Subject:   "Orphan",
	}); err != nil {
		t.Fatalf("UpsertMessage(orphan) error = %v", err)
	}

	// 1. Metadata error must preserve gmail_history_id (Rule 9).
	metadataFail.Store(true)
	if _, err := env.poller.SyncFullFolder(folder.ID, folder.Name); err == nil {
		t.Fatal("SyncFullFolder(metadata error) = nil, want error")
	}
	stErr := env.poller.GetSyncStatus(folder.ID)
	if stErr.Status != "error" || stErr.IsSyncing {
		t.Fatalf("GetSyncStatus(error) = %+v, want status=error is_syncing=false", stErr)
	}
	dbFolderAfterErr, err := env.db.GetFolderByID(folder.ID)
	if err != nil {
		t.Fatalf("GetFolderByID() error = %v", err)
	}
	if dbFolderAfterErr.GmailHistoryID != "" {
		t.Fatalf("GmailHistoryID after failed sync = %q, want empty", dbFolderAfterErr.GmailHistoryID)
	}
	// Stale/orphan cleanup already ran before fetching missing summaries; clean up gm-1 so next sync fetches both.
	if _, err := env.db.DeleteMessagesByGmailMsgIDs(folder.ID, []string{"gm-1"}); err != nil {
		t.Fatalf("DeleteMessagesByGmailMsgIDs() error = %v", err)
	}

	// 2. Successful full sync populates missing summaries, deletes stale/orphan, sets historyId, emits SSE.
	metadataFail.Store(false)
	// Re-insert one stale row to verify removed_count on the clean run too.
	stalePath2, err := env.md.AddMessage("Gmail-INBOX", []byte("Message-ID: <stale2@kernel.org>\r\n\r\nstale2\n"), "")
	if err != nil {
		t.Fatalf("AddMessage(stale2) error = %v", err)
	}
	if _, err := env.db.UpsertMessage(database.MessageRecord{
		MessageID:  "stale2@kernel.org",
		FolderID:   folder.ID,
		GmailMsgID: "gm-stale-2",
		FilePath:   stalePath2,
	}); err != nil {
		t.Fatalf("UpsertMessage(stale2) error = %v", err)
	}

	synced, err := env.poller.SyncFullFolder(folder.ID, folder.Name)
	if err != nil {
		t.Fatalf("SyncFullFolder() error = %v", err)
	}
	if synced != 2 {
		t.Fatalf("SyncFullFolder() synced = %d, want 2", synced)
	}
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Errorf("stale maildir file still exists: %v", err)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Errorf("orphan maildir file still exists: %v", err)
	}
	if _, err := os.Stat(stalePath2); !os.IsNotExist(err) {
		t.Errorf("stale2 maildir file still exists: %v", err)
	}

	dbFolder, err := env.db.GetFolderByID(folder.ID)
	if err != nil {
		t.Fatalf("GetFolderByID() error = %v", err)
	}
	if dbFolder.GmailLabelID != "INBOX" || dbFolder.GmailHistoryID != "500" {
		t.Fatalf("folder metadata = (label=%q history=%q), want (INBOX, 500)", dbFolder.GmailLabelID, dbFolder.GmailHistoryID)
	}

	m1, err := env.db.GetMessageByFolderAndMsgID(folder.ID, "full-1@kernel.org")
	if err != nil {
		t.Fatalf("GetMessageByFolderAndMsgID(full-1) error = %v", err)
	}
	if m1.IsRead || !strings.Contains(m1.Flags, "$cl_1") {
		t.Errorf("m1 = (is_read=%v flags=%q), want is_read=false and $cl_1", m1.IsRead, m1.Flags)
	}
	m2, err := env.db.GetMessageByFolderAndMsgID(folder.ID, "full-2@kernel.org")
	if err != nil {
		t.Fatalf("GetMessageByFolderAndMsgID(full-2) error = %v", err)
	}
	if !m2.IsRead {
		t.Errorf("m2.IsRead = false, want true")
	}

	// Verify mail.sync_completed SSE emitted with new_count=2 and removed_count=1.
	evs := env.hub.EventsSince(0)
	foundSyncEv := false
	for _, ev := range evs {
		if ev.Type == "mail.sync_completed" {
			payload, ok := ev.Payload.(map[string]any)
			if ok && payload["folder"] == "Gmail-INBOX" && payload["new_count"] == 2 && payload["removed_count"] == 1 {
				foundSyncEv = true
			}
		}
	}
	if !foundSyncEv {
		t.Fatalf("mail.sync_completed SSE event not found in %+v, want folder=Gmail-INBOX new_count=2 removed_count=1", evs)
	}

	// 3. Cancellation test: add gm-3, block on metadata fetch, cancel via CancelFolderSync.
	mu.Lock()
	serverMsgs["gm-3"] = MessageResource{ID: "gm-3", ThreadID: "gt-3", LabelIDs: []string{"INBOX"}}
	profileHist = "600"
	mu.Unlock()
	blockOnMsg.Store(true)

	syncDone := make(chan struct {
		n   int
		err error
	}, 1)
	go func() {
		n, sErr := env.poller.SyncFullFolder(folder.ID, folder.Name)
		syncDone <- struct {
			n   int
			err error
		}{n: n, err: sErr}
	}()

	select {
	case <-blockedEntered:
	case <-time.After(2 * time.Second):
		close(releaseBlock)
		t.Fatal("timed out waiting for SyncFullFolder metadata fetch")
	}

	if !env.poller.CancelFolderSync(folder.ID) {
		close(releaseBlock)
		t.Fatal("CancelFolderSync() = false, want true")
	}
	close(releaseBlock)

	res := <-syncDone
	if res.err != nil {
		t.Fatalf("SyncFullFolder(cancelled) err = %v, want nil", res.err)
	}
	stCancel := env.poller.GetSyncStatus(folder.ID)
	if stCancel.Status != "cancelled" || stCancel.IsSyncing {
		t.Fatalf("status after cancel = %+v, want cancelled", stCancel)
	}
	dbFolderCancel, err := env.db.GetFolderByID(folder.ID)
	if err != nil {
		t.Fatalf("GetFolderByID() error = %v", err)
	}
	if dbFolderCancel.GmailHistoryID != "500" {
		t.Errorf("GmailHistoryID changed to %q on cancel, want 500", dbFolderCancel.GmailHistoryID)
	}
}

func TestPollerPollOnceBootstrapCap100AndCheckpoint(t *testing.T) {
	t.Parallel()

	const totalMessages = 115
	var fetchedCount atomic.Int32
	var failMu sync.Mutex
	var failID string
	setFailID := func(id string) {
		failMu.Lock()
		failID = id
		failMu.Unlock()
	}
	getFailID := func() string {
		failMu.Lock()
		id := failID
		failMu.Unlock()
		return id
	}

	env := newPollerTestEnv(t, []string{"lkml/trace"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{
					{ID: "Label_Trace", Name: "lkml/trace", Type: "user"},
				},
			})
		case r.URL.Path == "/users/me/profile":
			writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: "1200"})
		case r.URL.Path == "/users/me/messages":
			refs := make([]MessageRef, 0, totalMessages)
			for i := 1; i <= totalMessages; i++ {
				refs = append(refs, MessageRef{
					ID:       fmt.Sprintf("gm-%03d", i),
					ThreadID: fmt.Sprintf("gt-%03d", i),
				})
			}
			writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{Messages: refs[:100], NextPageToken: ""})
		case strings.HasPrefix(r.URL.Path, "/users/me/messages/"):
			id := strings.TrimPrefix(r.URL.Path, "/users/me/messages/")
			if curFailID := getFailID(); curFailID != "" && id == curFailID {
				writeJSONResponse(t, w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": 500}})
				return
			}
			fetchedCount.Add(1)
			writeJSONResponse(t, w, http.StatusOK, MessageResource{
				ID:       id,
				ThreadID: "gt-" + id,
				LabelIDs: []string{"Label_Trace"},
				Payload: MessagePayload{Headers: []MessageHeader{
					{Name: "Message-ID", Value: fmt.Sprintf("<%s@kernel.org>", id)},
					{Name: "Subject", Value: "[PATCH] " + id},
					{Name: "From", Value: "Kernel Developer <dev@kernel.org>"},
					{Name: "Date", Value: "Mon, 2 Jan 2026 12:00:00 +0000"},
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	// Rule 9: error during bootstrap must not advance gmail_history_id.
	setFailID("gm-005")
	if err := env.poller.PollOnce(); err == nil {
		t.Fatal("PollOnce(bootstrap error) = nil, want error")
	}
	fErr, err := env.db.GetFolderByName("lkml/trace")
	if err != nil {
		t.Fatalf("GetFolderByName(lkml/trace) error = %v", err)
	}
	if fErr.GmailHistoryID != "" {
		t.Fatalf("GmailHistoryID after failed bootstrap = %q, want empty", fErr.GmailHistoryID)
	}

	// Clean bootstrap caps at latest 100 and records baseline historyId.
	setFailID("")
	fetchedCount.Store(0)
	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(bootstrap) error = %v", err)
	}

	fOK, err := env.db.GetFolderByName("lkml/trace")
	if err != nil {
		t.Fatalf("GetFolderByName(lkml/trace) error = %v", err)
	}
	if fOK.GmailLabelID != "Label_Trace" || fOK.GmailHistoryID != "1200" {
		t.Fatalf("folder meta = (%q, %q), want (Label_Trace, 1200)", fOK.GmailLabelID, fOK.GmailHistoryID)
	}
	ids, err := env.db.GetFolderGmailMsgIDs(fOK.ID)
	if err != nil {
		t.Fatalf("GetFolderGmailMsgIDs() error = %v", err)
	}
	if len(ids) != 100 {
		t.Fatalf("len(local ids) = %d, want 100", len(ids))
	}
}

func TestPollerPollOnceIncrementalHistoryAndZeroNoOpSSE(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var historyHandler func(w http.ResponseWriter, r *http.Request)
	var modifyCalls atomic.Int32
	var listHistoryQuery string

	metaByID := map[string]MessageResource{
		"gm-new": {
			ID:       "gm-new",
			ThreadID: "gt-new",
			LabelIDs: []string{"INBOX", "UNREAD"},
			Payload: MessagePayload{Headers: []MessageHeader{
				{Name: "Message-ID", Value: "<hist-new@kernel.org>"},
				{Name: "From", Value: "Kernel Developer <dev@kernel.org>"},
				{Name: "Subject", Value: "[PATCH] history added"},
				{Name: "Date", Value: "Tue, 3 Jan 2026 09:00:00 +0000"},
			}},
		},
	}

	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX", "lkml/trace"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{
					{ID: "INBOX", Name: "INBOX", Type: "system"},
					{ID: "Label_Trace", Name: "lkml/trace", Type: "user"},
					{ID: "Label_Red", Name: "undine/Red", Type: "user"},
				},
			})
		case r.URL.Path == "/users/me/history":
			mu.Lock()
			listHistoryQuery = r.URL.RawQuery
			h := historyHandler
			mu.Unlock()
			if h != nil {
				h(w, r)
				return
			}
			writeJSONResponse(t, w, http.StatusOK, ListHistoryResponse{History: []HistoryRecord{}, HistoryID: "100"})
		case strings.HasSuffix(r.URL.Path, "/modify"):
			modifyCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{})
		case strings.HasPrefix(r.URL.Path, "/users/me/messages/"):
			id := strings.TrimPrefix(r.URL.Path, "/users/me/messages/")
			mu.Lock()
			m, ok := metaByID[id]
			mu.Unlock()
			if !ok {
				writeJSONResponse(t, w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404}})
				return
			}
			writeJSONResponse(t, w, http.StatusOK, m)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	inboxFolder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(Gmail-INBOX) error = %v", err)
	}
	if err := env.db.UpdateFolderGmailMeta(inboxFolder.ID, "INBOX", "100"); err != nil {
		t.Fatalf("UpdateFolderGmailMeta(Gmail-INBOX) error = %v", err)
	}
	traceFolder, err := env.db.GetOrCreateProviderFolder("lkml/trace", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(lkml/trace) error = %v", err)
	}
	if err := env.db.UpdateFolderGmailMeta(traceFolder.ID, "Label_Trace", "200"); err != nil {
		t.Fatalf("UpdateFolderGmailMeta(lkml/trace) error = %v", err)
	}
	todoFolder, err := env.db.GetOrCreateFolder(constants.FolderTODO, false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(TODO) error = %v", err)
	}

	// Seed an existing unread message in Gmail-INBOX (hydrated in Maildir new/) + matching Message-ID copy in TODO,
	// plus another message in Gmail-INBOX to test archiving/labelsRemoved.
	existingPath, err := env.md.AddMessage("Gmail-INBOX", []byte("Message-ID: <existing@kernel.org>\r\n\r\nbody\n"), "")
	if err != nil {
		t.Fatalf("AddMessage(existing) error = %v", err)
	}
	existingID, err := env.db.UpsertMessage(database.MessageRecord{
		MessageID:  "existing@kernel.org",
		FolderID:   inboxFolder.ID,
		GmailMsgID: "gm-existing",
		FilePath:   existingPath,
		IsRead:     false,
	})
	if err != nil {
		t.Fatalf("UpsertMessage(existing) error = %v", err)
	}
	todoCopyID, err := env.db.UpsertMessage(database.MessageRecord{
		MessageID: "existing@kernel.org",
		FolderID:  todoFolder.ID,
		FilePath:  "",
		IsRead:    false,
	})
	if err != nil {
		t.Fatalf("UpsertMessage(todoCopy) error = %v", err)
	}

	archivedPath, err := env.md.AddMessage("Gmail-INBOX", []byte("Message-ID: <archived@kernel.org>\r\n\r\narchived\n"), "")
	if err != nil {
		t.Fatalf("AddMessage(archived) error = %v", err)
	}
	if _, err := env.db.UpsertMessage(database.MessageRecord{
		MessageID:  "archived@kernel.org",
		FolderID:   inboxFolder.ID,
		GmailMsgID: "gm-archived",
		FilePath:   archivedPath,
		IsRead:     true,
	}); err != nil {
		t.Fatalf("UpsertMessage(archived) error = %v", err)
	}
	if _, err := env.db.UpsertMessage(database.MessageRecord{
		MessageID:  "archived@kernel.org",
		FolderID:   todoFolder.ID,
		GmailMsgID: "gm-archived",
	}); err != nil {
		t.Fatalf("UpsertMessage(archived TODO) error = %v", err)
	}

	mu.Lock()
	historyHandler = func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(t, w, http.StatusOK, ListHistoryResponse{
			HistoryID: "250",
			History: []HistoryRecord{
				{
					// Record 150 <= traceFolder(200), so traceFolder skips it; inboxFolder(100) applies it.
					ID: "150",
					MessagesAdded: []HistoryMessageEvent{
						{Message: MessageResource{ID: "gm-new", ThreadID: "gt-new", LabelIDs: []string{"INBOX", "UNREAD"}}},
					},
				},
				{
					ID: "210",
					LabelsRemoved: []HistoryLabelEvent{
						{Message: MessageResource{ID: "gm-archived"}, LabelIDs: []string{"INBOX"}},
						{Message: MessageResource{ID: "gm-existing"}, LabelIDs: []string{"UNREAD"}},
					},
					LabelsAdded: []HistoryLabelEvent{
						{Message: MessageResource{ID: "gm-existing"}, LabelIDs: []string{"Label_Red"}},
					},
				},
			},
		})
	}
	mu.Unlock()

	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(incremental) error = %v", err)
	}

	// Verify ListHistory used minHistoryID=100 without labelId parameter.
	mu.Lock()
	gotQuery := listHistoryQuery
	mu.Unlock()
	if !strings.Contains(gotQuery, "startHistoryId=100") || strings.Contains(gotQuery, "labelId") {
		t.Errorf("ListHistory query = %q, want startHistoryId=100 without labelId", gotQuery)
	}

	// Verify gm-new was inserted.
	newMsg, err := env.db.GetMessageByFolderAndMsgID(inboxFolder.ID, "hist-new@kernel.org")
	if err != nil {
		t.Fatalf("GetMessageByFolderAndMsgID(hist-new) error = %v", err)
	}
	if newMsg.GmailMsgID != "gm-new" || newMsg.IsRead {
		t.Errorf("newMsg = (gmail=%q is_read=%v), want (gm-new, false)", newMsg.GmailMsgID, newMsg.IsRead)
	}

	// Verify gm-archived was deleted from Gmail-INBOX + Maildir, while TODO copy survived.
	if _, err := env.db.GetMessageByFolderAndMsgID(inboxFolder.ID, "archived@kernel.org"); err == nil {
		t.Errorf("archived message still present in Gmail-INBOX")
	}
	if _, err := os.Stat(archivedPath); !os.IsNotExist(err) {
		t.Errorf("archived Maildir file still exists: %v", err)
	}
	if _, err := env.db.GetMessageByFolderAndMsgID(todoFolder.ID, "archived@kernel.org"); err != nil {
		t.Errorf("TODO copy of archived message was deleted: %v", err)
	}

	// Verify gm-existing became read + Maildir :2,S + $cl_1 in flags/email_tags, propagated to TODO copy.
	updatedExisting, err := env.db.GetMessageByID(existingID)
	if err != nil {
		t.Fatalf("GetMessageByID(existing) error = %v", err)
	}
	if !updatedExisting.IsRead || !strings.Contains(updatedExisting.Flags, "$cl_1") || !strings.Contains(updatedExisting.Flags, `\Seen`) {
		t.Errorf("updatedExisting = (is_read=%v flags=%q), want is_read=true with \\Seen and $cl_1", updatedExisting.IsRead, updatedExisting.Flags)
	}
	if !maildir.IsRead(updatedExisting.FilePath) {
		t.Errorf("Maildir file %q missing :2,S flag", updatedExisting.FilePath)
	}
	updatedTodoCopy, err := env.db.GetMessageByID(todoCopyID)
	if err != nil {
		t.Fatalf("GetMessageByID(todoCopy) error = %v", err)
	}
	if !strings.Contains(updatedTodoCopy.Flags, "$cl_1") {
		t.Errorf("TODO copy flags = %q, want $cl_1 propagated", updatedTodoCopy.Flags)
	}

	// Verify email_tags table updated and zero outbound ModifyMessageLabels or imap_sync_queue echo.
	counts, err := env.db.GetTagCounts("")
	if err != nil {
		t.Fatalf("GetTagCounts() error = %v", err)
	}
	if counts["$cl_1"] != 2 {
		t.Errorf("email_tags count[$cl_1] = %d, want 2", counts["$cl_1"])
	}
	if modifyCalls.Load() != 0 {
		t.Errorf("modifyCalls = %d, want 0 (no echo back to Gmail)", modifyCalls.Load())
	}
	pendingQ, err := env.db.CountPendingGmailSyncQueue()
	if err != nil || pendingQ != 0 {
		t.Errorf("CountPendingGmailSyncQueue = (%d, %v), want (0, nil)", pendingQ, err)
	}

	// Check SSE events emitted.
	evs1 := env.hub.EventsSince(0)
	var sawSyncCompleted, sawReadUpdated, sawTagUpdated bool
	var lastEvID uint64
	for _, ev := range evs1 {
		lastEvID = ev.ID
		switch ev.Type {
		case "mail.sync_completed":
			if m, ok := ev.Payload.(map[string]any); ok && m["folder"] == "Gmail-INBOX" {
				sawSyncCompleted = true
			}
		case "message.updated":
			if m, ok := ev.Payload.(map[string]any); ok {
				if _, hasRead := m["is_read"]; hasRead && m["message_db_id"] == existingID {
					sawReadUpdated = true
				}
				if m["tag"] == "$cl_1" && m["message_db_id"] == todoCopyID {
					sawTagUpdated = true
				}
			}
		}
	}
	if !sawSyncCompleted || !sawReadUpdated || !sawTagUpdated {
		t.Fatalf("missing expected SSE events: sync=%v read=%v tag=%v; events=%+v", sawSyncCompleted, sawReadUpdated, sawTagUpdated, evs1)
	}

	// Remove undine/Red inbound on Gmail and verify removal propagates cleanly.
	mu.Lock()
	historyHandler = func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(t, w, http.StatusOK, ListHistoryResponse{
			HistoryID: "260",
			History: []HistoryRecord{
				{
					ID: "255",
					LabelsRemoved: []HistoryLabelEvent{
						{Message: MessageResource{ID: "gm-existing"}, LabelIDs: []string{"Label_Red"}},
					},
				},
			},
		})
	}
	mu.Unlock()

	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(remove label) error = %v", err)
	}
	afterRemove, err := env.db.GetMessageByID(existingID)
	if err != nil {
		t.Fatalf("GetMessageByID(afterRemove) error = %v", err)
	}
	if strings.Contains(afterRemove.Flags, "$cl_1") {
		t.Errorf("afterRemove.Flags = %q, want $cl_1 removed", afterRemove.Flags)
	}
	afterTodoRemove, err := env.db.GetMessageByID(todoCopyID)
	if err != nil {
		t.Fatalf("GetMessageByID(afterTodoRemove) error = %v", err)
	}
	if strings.Contains(afterTodoRemove.Flags, "$cl_1") {
		t.Errorf("afterTodoRemove.Flags = %q, want $cl_1 removed", afterTodoRemove.Flags)
	}

	// Advance lastEvID before no-op poll.
	for _, ev := range env.hub.EventsSince(lastEvID) {
		lastEvID = ev.ID
	}

	// No-op poll must advance historyId and emit ZERO SSE events (Rule 14).
	mu.Lock()
	historyHandler = func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(t, w, http.StatusOK, ListHistoryResponse{
			HistoryID: "300",
			History:   []HistoryRecord{},
		})
	}
	mu.Unlock()
	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(no-op) error = %v", err)
	}
	if noopEvs := env.hub.EventsSince(lastEvID); len(noopEvs) != 0 {
		t.Fatalf("no-op PollOnce emitted %d SSE events, want 0: %+v", len(noopEvs), noopEvs)
	}
	inboxAfter, err := env.db.GetFolderByID(inboxFolder.ID)
	if err != nil {
		t.Fatalf("GetFolderByID() error = %v", err)
	}
	if inboxAfter.GmailHistoryID != "300" {
		t.Errorf("inboxAfter.GmailHistoryID = %q, want 300", inboxAfter.GmailHistoryID)
	}
}

func TestPollerHistoryExpired404Reconcile(t *testing.T) {
	t.Parallel()

	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{{ID: "INBOX", Name: "INBOX", Type: "system"}},
			})
		case r.URL.Path == "/users/me/history":
			writeJSONResponse(t, w, http.StatusNotFound, map[string]any{
				"error": map[string]any{"code": 404, "message": "Requested entity was not found."},
			})
		case r.URL.Path == "/users/me/profile":
			writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: "9000"})
		case r.URL.Path == "/users/me/messages":
			writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{
				Messages: []MessageRef{{ID: "gm-fresh", ThreadID: "gt-fresh"}},
			})
		case r.URL.Path == "/users/me/messages/gm-fresh":
			writeJSONResponse(t, w, http.StatusOK, MessageResource{
				ID:       "gm-fresh",
				ThreadID: "gt-fresh",
				LabelIDs: []string{"INBOX"},
				Payload: MessagePayload{Headers: []MessageHeader{
					{Name: "Message-ID", Value: "<fresh@kernel.org>"},
					{Name: "Subject", Value: "[PATCH] recovered"},
					{Name: "From", Value: "Kernel Developer <dev@kernel.org>"},
					{Name: "Date", Value: "Wed, 4 Jan 2026 09:00:00 +0000"},
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	folder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	if err := env.db.UpdateFolderGmailMeta(folder.ID, "INBOX", "10"); err != nil {
		t.Fatalf("UpdateFolderGmailMeta() error = %v", err)
	}

	purgedPath, err := env.md.AddMessage("Gmail-INBOX", []byte("Message-ID: <purged@kernel.org>\r\n\r\nold\n"), "")
	if err != nil {
		t.Fatalf("AddMessage(purged) error = %v", err)
	}
	if _, err := env.db.UpsertMessage(database.MessageRecord{
		MessageID:  "purged@kernel.org",
		FolderID:   folder.ID,
		GmailMsgID: "gm-purged",
		FilePath:   purgedPath,
	}); err != nil {
		t.Fatalf("UpsertMessage(purged) error = %v", err)
	}

	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(404 history) error = %v", err)
	}

	if _, err := env.db.GetMessageByFolderAndMsgID(folder.ID, "purged@kernel.org"); err == nil {
		t.Errorf("purged message still exists after 404 fallback")
	}
	if _, err := os.Stat(purgedPath); !os.IsNotExist(err) {
		t.Errorf("purged Maildir file still exists: %v", err)
	}
	if _, err := env.db.GetMessageByFolderAndMsgID(folder.ID, "fresh@kernel.org"); err != nil {
		t.Errorf("fresh message missing after 404 fallback: %v", err)
	}
	updatedFolder, err := env.db.GetFolderByID(folder.ID)
	if err != nil {
		t.Fatalf("GetFolderByID() error = %v", err)
	}
	if updatedFolder.GmailHistoryID != "9000" {
		t.Errorf("GmailHistoryID = %q, want 9000", updatedFolder.GmailHistoryID)
	}
}

func TestPollerHydrateMessageRawPreservesNBSPAndZeroSSE(t *testing.T) {
	t.Parallel()

	rawPatch := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"Subject: [PATCH] nbsp check\r\n" +
		"Message-ID: <hydrate-nbsp@kernel.org>\r\n" +
		"Date: Thu, 5 Jan 2026 09:00:00 +0000\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"--- a/foo.c\r\n+++ b/foo.c\r\n@@ -1 +1 @@\r\n-\u00a0bad\r\n+good\r\n"

	var modifyCalls atomic.Int32
	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/modify"):
			modifyCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{})
		case r.URL.Path == "/users/me/messages/gm-raw-1":
			if gotFmt := r.URL.Query().Get("format"); gotFmt != "raw" {
				t.Errorf("format query = %q, want raw", gotFmt)
			}
			writeJSONResponse(t, w, http.StatusOK, makeRawMessageJSON("gm-raw-1", "gt-raw-1", []string{"INBOX", "UNREAD"}, []byte(rawPatch)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	folder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	msgID, err := mailstore.New(env.db, env.md).InsertGmailHeaderSummary(
		folder.ID,
		"gm-raw-1",
		"gt-raw-1",
		[]byte("Message-ID: <hydrate-nbsp@kernel.org>\r\nSubject: [PATCH] nbsp check\r\n\r\n"),
		false,
		"",
	)
	if err != nil {
		t.Fatalf("InsertGmailHeaderSummary() error = %v", err)
	}

	hydrated, err := env.poller.HydrateMessage(folder.Name, folder.ID, "gm-raw-1", msgID)
	if err != nil {
		t.Fatalf("HydrateMessage() error = %v", err)
	}
	if hydrated.FilePath == "" || !hydrated.IsPatch {
		t.Fatalf("hydrated = %+v, want non-empty FilePath and IsPatch=true", hydrated)
	}
	if hydrated.IsRead {
		t.Errorf("hydrated.IsRead = true, want false (UNREAD untouched)")
	}
	if maildir.IsRead(hydrated.FilePath) {
		t.Errorf("Maildir file %q should not have Seen flag when UNREAD", hydrated.FilePath)
	}
	diskBytes, err := os.ReadFile(hydrated.FilePath)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", hydrated.FilePath, err)
	}
	if string(diskBytes) != rawPatch {
		t.Fatalf("Maildir bytes differed from raw Gmail payload (NBSP must remain verbatim)")
	}
	if !strings.Contains(hydrated.BodyPlain, "\u00a0bad") {
		t.Errorf("BodyPlain missing verbatim NBSP: %q", hydrated.BodyPlain)
	}
	if modifyCalls.Load() != 0 {
		t.Errorf("modifyCalls = %d, want 0 (HydrateMessage must leave UNREAD untouched)", modifyCalls.Load())
	}
	if evs := env.hub.EventsSince(0); len(evs) != 0 {
		t.Fatalf("HydrateMessage emitted %d SSE events, want 0", len(evs))
	}
}

func TestPollerProcessTagSyncQueueAndFailures(t *testing.T) {
	t.Parallel()

	var failModify atomic.Bool
	var createdNames []string
	var modifiedPayloads []struct {
		Add    []string `json:"addLabelIds"`
		Remove []string `json:"removeLabelIds"`
	}
	var mu sync.Mutex

	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{
					{ID: "INBOX", Name: "INBOX", Type: "system"},
					{ID: "Label_Blue", Name: "undine/Blue", Type: "user"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/users/me/labels":
			var req struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("Decode(create label) error = %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			createdNames = append(createdNames, req.Name)
			mu.Unlock()
			writeJSONResponse(t, w, http.StatusOK, Label{ID: "Label_Red_New", Name: req.Name, Type: "user"})
		case r.Method == http.MethodPost && r.URL.Path == "/users/me/messages/gm-q-1/modify":
			if failModify.Load() {
				writeJSONResponse(t, w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": 500, "message": "modify failed"}})
				return
			}
			var req struct {
				Add    []string `json:"addLabelIds"`
				Remove []string `json:"removeLabelIds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("Decode(modify) error = %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			modifiedPayloads = append(modifiedPayloads, req)
			mu.Unlock()
			writeJSONResponse(t, w, http.StatusOK, map[string]any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	folder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	msgID, err := env.db.UpsertMessage(database.MessageRecord{
		MessageID:  "queue-1@kernel.org",
		FolderID:   folder.ID,
		GmailMsgID: "gm-q-1",
		Flags:      "$cl_2",
	})
	if err != nil {
		t.Fatalf("UpsertMessage() error = %v", err)
	}

	if err := env.db.EnqueueGmailTagSync(msgID, folder.ID, folder.Name, "gm-q-1", []string{"$cl_1"}, []string{"$cl_2"}); err != nil {
		t.Fatalf("EnqueueGmailTagSync() error = %v", err)
	}

	// First attempt fails ModifyMessageLabels -> item stays pending with attempts=1.
	failModify.Store(true)
	nFail, err := env.poller.ProcessTagSyncQueue()
	if err != nil || nFail != 0 {
		t.Fatalf("ProcessTagSyncQueue(fail) = (%d, %v), want (0, nil)", nFail, err)
	}
	pending, err := env.db.ListPendingGmailSyncQueue(10)
	if err != nil || len(pending) != 1 || pending[0].Attempts != 1 {
		t.Fatalf("pending after fail = %+v (err=%v), want 1 item with attempts=1", pending, err)
	}

	// Second attempt succeeds -> creates undine/Red and applies modify.
	failModify.Store(false)
	nOK, err := env.poller.ProcessTagSyncQueue()
	if err != nil || nOK != 1 {
		t.Fatalf("ProcessTagSyncQueue(ok) = (%d, %v), want (1, nil)", nOK, err)
	}
	cnt, err := env.db.CountPendingGmailSyncQueue()
	if err != nil || cnt != 0 {
		t.Fatalf("CountPendingGmailSyncQueue() = (%d, %v), want (0, nil)", cnt, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(createdNames) != 1 || createdNames[0] != "undine/Red" {
		t.Errorf("createdNames = %v, want [undine/Red]", createdNames)
	}
	if len(modifiedPayloads) != 1 || len(modifiedPayloads[0].Add) != 1 || modifiedPayloads[0].Add[0] != "Label_Red_New" || len(modifiedPayloads[0].Remove) != 1 || modifiedPayloads[0].Remove[0] != "Label_Blue" {
		t.Errorf("modifiedPayloads = %+v, want add=[Label_Red_New] remove=[Label_Blue]", modifiedPayloads)
	}
}

func TestPollerTrashMessage(t *testing.T) {
	t.Parallel()

	env := newPollerTestEnv(t, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/users/me/messages/gm-ok/trash":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{"id": "gm-ok"})
		case "/users/me/messages/gm-404/trash":
			writeJSONResponse(t, w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "not found"}})
		case "/users/me/messages/gm-500/trash":
			writeJSONResponse(t, w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": 500, "message": "server err"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	if err := env.poller.TrashMessage("gm-ok"); err != nil {
		t.Errorf("TrashMessage(gm-ok) error = %v, want nil", err)
	}
	if err := env.poller.TrashMessage("gm-404"); err != nil {
		t.Errorf("TrashMessage(gm-404) error = %v, want nil", err)
	}
	if err := env.poller.TrashMessage("gm-500"); err == nil {
		t.Errorf("TrashMessage(gm-500) = nil, want error")
	}
}

func TestPollerReauthRequiredBackoffAndRecovery(t *testing.T) {
	t.Parallel()

	var tokenCalls atomic.Int32
	var apiCalls atomic.Int32
	var rejectRefresh atomic.Bool
	rejectRefresh.Store(true)

	env := newPollerTestEnv(
		t,
		[]string{"Gmail-INBOX=INBOX"},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apiCalls.Add(1)
			switch r.URL.Path {
			case "/users/me/labels":
				writeJSONResponse(t, w, http.StatusOK, map[string]any{
					"labels": []Label{{ID: "INBOX", Name: "INBOX", Type: "system"}},
				})
			case "/users/me/profile":
				writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: "777"})
			case "/users/me/messages":
				writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{Messages: []MessageRef{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalls.Add(1)
			if rejectRefresh.Load() {
				writeJSONResponse(t, w, http.StatusBadRequest, map[string]any{
					"error":             "invalid_grant",
					"error_description": "Token has been expired or revoked.",
				})
				return
			}
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"access_token": "fresh-access-token",
				"token_type":   "Bearer",
				"expires_in":   3600,
			})
		}),
	)

	// Force token refresh on first PollOnce.
	if err := env.store.Save(&StoredToken{
		AccessToken:  "expired-access",
		RefreshToken: "revoked-refresh",
		Expiry:       time.Now().Add(-time.Minute),
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("store.Save(expired) error = %v", err)
	}

	// 1. First PollOnce hits invalid_grant -> ErrReauthRequired + single auth.gmail_updated SSE.
	err := env.poller.PollOnce()
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("PollOnce(1) err = %v, want ErrReauthRequired", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls after PollOnce(1) = %d, want 1", tokenCalls.Load())
	}

	// 2. Second PollOnce during backoff must NOT hit token or API endpoints and must NOT emit another SSE.
	err = env.poller.PollOnce()
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("PollOnce(2 during backoff) err = %v, want ErrReauthRequired", err)
	}
	if tokenCalls.Load() != 1 || apiCalls.Load() != 0 {
		t.Fatalf("backoff bypassed: tokenCalls=%d apiCalls=%d, want (1, 0)", tokenCalls.Load(), apiCalls.Load())
	}

	authEvents := 0
	for _, ev := range env.hub.EventsSince(0) {
		if ev.Type == "auth.gmail_updated" {
			authEvents++
			payload, ok := ev.Payload.(map[string]any)
			if !ok || payload["needs_reauth"] != true {
				t.Errorf("auth.gmail_updated payload = %+v, want needs_reauth=true", ev.Payload)
			}
		}
	}
	if authEvents != 1 {
		t.Fatalf("auth.gmail_updated count = %d, want 1", authEvents)
	}

	// 3. Recovery via out-of-process CLI token file replacement on disk (without ClearReauthBackoff).
	rejectRefresh.Store(false)
	tokenPath := env.store.Path()
	cliTokenBytes, err := json.Marshal(&StoredToken{
		AccessToken:  "cli-new-access-token",
		RefreshToken: "cli-new-refresh-token",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "dev@example.com",
	})
	if err != nil {
		t.Fatalf("json.Marshal(cli token) error = %v", err)
	}
	// Ensure distinct timestamp/inode via atomic temp file + rename.
	tmpTokPath := tokenPath + ".cli.tmp"
	if err := os.WriteFile(tmpTokPath, cliTokenBytes, 0600); err != nil {
		t.Fatalf("WriteFile(cli token) error = %v", err)
	}
	if err := os.Rename(tmpTokPath, tokenPath); err != nil {
		t.Fatalf("Rename(cli token) error = %v", err)
	}

	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(after disk token reload) error = %v", err)
	}
	if got := apiCalls.Load(); got == 0 {
		t.Errorf("apiCalls after disk token recovery = %d, want > 0", got)
	}

	// 4. Verify ClearReauthBackoff also clears explicit backoff and recovers.
	rejectRefresh.Store(true)
	if err := env.store.Save(&StoredToken{
		AccessToken:  "expired-again",
		RefreshToken: "revoked-again",
		Expiry:       time.Now().Add(-time.Minute),
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("store.Save(expired-again) error = %v", err)
	}
	if err := env.poller.PollOnce(); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("PollOnce(second reauth failure) err = %v, want ErrReauthRequired", err)
	}

	rejectRefresh.Store(false)
	if err := env.store.Save(&StoredToken{
		AccessToken:  "reauthed-access",
		RefreshToken: "reauthed-refresh",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "dev@example.com",
	}); err != nil {
		t.Fatalf("store.Save(reauthed) error = %v", err)
	}
	env.poller.ClearReauthBackoff()
	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(after ClearReauthBackoff) error = %v", err)
	}
}

func TestPollerStartTriggerImmediateAndFlagSyncers(t *testing.T) {
	t.Parallel()

	var profileCalls atomic.Int32
	var includeCancelMsg atomic.Bool
	cancelEntered := make(chan struct{}, 1)
	releaseCancel := make(chan struct{})
	var modifyCalls []struct {
		Path   string
		Add    []string
		Remove []string
	}
	var mu sync.Mutex

	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{
					{ID: "INBOX", Name: "INBOX", Type: "system"},
					{ID: "Label_Red", Name: "undine/Red", Type: "user"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/profile":
			profileCalls.Add(1)
			writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: "100"})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/messages":
			if includeCancelMsg.Load() {
				writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{
					Messages: []MessageRef{{ID: "gm-cancel-live", ThreadID: "gt-cancel-live"}},
				})
				return
			}
			writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{Messages: []MessageRef{}})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/messages/gm-cancel-live":
			select {
			case cancelEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseCancel:
			case <-r.Context().Done():
				return
			}
			writeJSONResponse(t, w, http.StatusOK, MessageResource{ID: "gm-cancel-live", ThreadID: "gt-cancel-live", LabelIDs: []string{"INBOX"}})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/history":
			writeJSONResponse(t, w, http.StatusOK, ListHistoryResponse{History: []HistoryRecord{}, HistoryID: "101"})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/messages/gm-direct":
			raw := "From: Kernel Developer <dev@kernel.org>\r\n" +
				"Subject: Direct hydrate\r\n" +
				"Message-ID: <direct-hydrate@kernel.org>\r\n" +
				"Date: Fri, 6 Jan 2026 09:00:00 +0000\r\n\r\nHello\r\n"
			writeJSONResponse(t, w, http.StatusOK, makeRawMessageJSON("gm-direct", "gt-direct", []string{"INBOX"}, []byte(raw)))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/modify"):
			var req struct {
				Add    []string `json:"addLabelIds"`
				Remove []string `json:"removeLabelIds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("Decode(modify) error = %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			modifyCalls = append(modifyCalls, struct {
				Path   string
				Add    []string
				Remove []string
			}{Path: r.URL.Path, Add: req.Add, Remove: req.Remove})
			mu.Unlock()
			writeJSONResponse(t, w, http.StatusOK, map[string]any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		env.poller.Start(ctx)
		close(done)
	}()

	// Wait for initial poll to complete, then trigger an immediate out-of-band sync.
	deadline := time.Now().Add(2 * time.Second)
	for profileCalls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if profileCalls.Load() < 1 {
		close(releaseCancel)
		cancel()
		<-done
		t.Fatal("timed out waiting for initial Start poll")
	}

	env.poller.TriggerImmediateSync()
	time.Sleep(30 * time.Millisecond)

	// Exercise SyncFullFolder + CancelFolderSync while Start(ctx) is actively running (p.stopCh != nil)
	// to verify operationContext() cancel idempotency under -race.
	folder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		close(releaseCancel)
		cancel()
		<-done
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	includeCancelMsg.Store(true)
	liveSyncErr := make(chan error, 1)
	go func() {
		_, sErr := env.poller.SyncFullFolder(folder.ID, folder.Name)
		liveSyncErr <- sErr
	}()
	select {
	case <-cancelEntered:
	case <-time.After(2 * time.Second):
		close(releaseCancel)
		cancel()
		<-done
		t.Fatal("timed out waiting for live SyncFullFolder metadata fetch")
	}
	if !env.poller.CancelFolderSync(folder.ID) {
		close(releaseCancel)
		cancel()
		<-done
		t.Fatal("CancelFolderSync(live) = false, want true")
	}
	close(releaseCancel)
	if sErr := <-liveSyncErr; sErr != nil {
		cancel()
		<-done
		t.Fatalf("SyncFullFolder(live cancelled) error = %v, want nil", sErr)
	}
	if stLive := env.poller.GetSyncStatus(folder.ID); stLive.Status != "cancelled" {
		cancel()
		<-done
		t.Fatalf("GetSyncStatus(live cancelled) = %+v, want status=cancelled", stLive)
	}
	includeCancelMsg.Store(false)

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Start(ctx) shutdown")
	}

	// Verify HydrateMessage with messageDBID == 0 and folderID == 0 resolves folderID by name and indexes via IndexGmailEmailFile.
	directMsg, err := env.poller.HydrateMessage(folder.Name, 0, "gm-direct", 0)
	if err != nil {
		t.Fatalf("HydrateMessage(messageDBID=0, folderID=0) error = %v", err)
	}
	if directMsg.FolderID != folder.ID || directMsg.GmailMsgID != "gm-direct" || directMsg.MessageID != "direct-hydrate@kernel.org" || !directMsg.IsRead {
		t.Errorf("directMsg = %+v, want FolderID=%d gm-direct / direct-hydrate@kernel.org / IsRead=true", directMsg, folder.ID)
	}
	// Verify SyncFullFolder(0, folderName) resolves folderID before tracking progress under positive folder.ID.
	if _, err := env.poller.SyncFullFolder(0, folder.Name); err != nil {
		t.Fatalf("SyncFullFolder(0, %q) error = %v", folder.Name, err)
	}
	if st0 := env.poller.GetSyncStatus(0); st0.Status != "idle" {
		t.Errorf("GetSyncStatus(0) = %+v, want idle (must not key progress by 0)", st0)
	}
	if stResolved := env.poller.GetSyncStatus(folder.ID); stResolved.Status != "completed" {
		t.Errorf("GetSyncStatus(%d) = %+v, want completed", folder.ID, stResolved)
	}

	// Verify MarkMessageRead, MarkMessageReplied, and UpdateMessageCustomTags.
	if err := env.poller.MarkMessageRead("gm-direct", true); err != nil {
		t.Errorf("MarkMessageRead(true) error = %v", err)
	}
	if err := env.poller.MarkMessageRead("gm-direct", false); err != nil {
		t.Errorf("MarkMessageRead(false) error = %v", err)
	}
	if err := env.poller.MarkMessageReplied("gm-direct", true); err != nil {
		t.Errorf("MarkMessageReplied() error = %v", err)
	}
	if err := env.poller.UpdateMessageCustomTags("gm-direct", []string{"$cl_1"}, nil); err != nil {
		t.Errorf("UpdateMessageCustomTags() error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(modifyCalls) != 3 {
		t.Fatalf("modifyCalls = %+v, want 3 calls", modifyCalls)
	}
	if len(modifyCalls[0].Remove) != 1 || modifyCalls[0].Remove[0] != "UNREAD" {
		t.Errorf("modifyCalls[0] = %+v, want remove UNREAD", modifyCalls[0])
	}
	if len(modifyCalls[1].Add) != 1 || modifyCalls[1].Add[0] != "UNREAD" {
		t.Errorf("modifyCalls[1] = %+v, want add UNREAD", modifyCalls[1])
	}
	if len(modifyCalls[2].Add) != 1 || modifyCalls[2].Add[0] != "Label_Red" {
		t.Errorf("modifyCalls[2] = %+v, want add Label_Red", modifyCalls[2])
	}
}

func TestPollerHistoryExpired404ReconcileOver100Messages(t *testing.T) {
	t.Parallel()

	const totalMsgs = 125
	refs := make([]MessageRef, 0, totalMsgs)
	msgMap := make(map[string]MessageResource, totalMsgs)
	for i := 1; i <= totalMsgs; i++ {
		gid := fmt.Sprintf("gm-rec-%03d", i)
		tid := fmt.Sprintf("gt-rec-%03d", i)
		refs = append(refs, MessageRef{ID: gid, ThreadID: tid})
		msgMap[gid] = MessageResource{
			ID:       gid,
			ThreadID: tid,
			LabelIDs: []string{"INBOX"},
			Payload: MessagePayload{Headers: []MessageHeader{
				{Name: "Message-ID", Value: fmt.Sprintf("<rec-%03d@kernel.org>", i)},
				{Name: "Subject", Value: fmt.Sprintf("[PATCH] recovered %d", i)},
				{Name: "From", Value: "Kernel Developer <dev@kernel.org>"},
				{Name: "Date", Value: "Wed, 4 Jan 2026 09:00:00 +0000"},
			}},
		}
	}

	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{{ID: "INBOX", Name: "INBOX", Type: "system"}},
			})
		case r.URL.Path == "/users/me/history":
			writeJSONResponse(t, w, http.StatusNotFound, map[string]any{
				"error": map[string]any{"code": 404, "message": "Requested entity was not found."},
			})
		case r.URL.Path == "/users/me/profile":
			writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: "99999"})
		case r.URL.Path == "/users/me/messages":
			writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{Messages: refs})
		case strings.HasPrefix(r.URL.Path, "/users/me/messages/"):
			gid := strings.TrimPrefix(r.URL.Path, "/users/me/messages/")
			m, ok := msgMap[gid]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSONResponse(t, w, http.StatusOK, m)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	folder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	if err := env.db.UpdateFolderGmailMeta(folder.ID, "INBOX", "10"); err != nil {
		t.Fatalf("UpdateFolderGmailMeta() error = %v", err)
	}

	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(404 >100 msgs) error = %v", err)
	}

	gotIDs, err := env.db.GetFolderGmailMsgIDs(folder.ID)
	if err != nil {
		t.Fatalf("GetFolderGmailMsgIDs() error = %v", err)
	}
	if len(gotIDs) != totalMsgs {
		t.Fatalf("GetFolderGmailMsgIDs() count = %d, want %d", len(gotIDs), totalMsgs)
	}
	updatedFolder, err := env.db.GetFolderByID(folder.ID)
	if err != nil {
		t.Fatalf("GetFolderByID() error = %v", err)
	}
	if updatedFolder.GmailHistoryID != "99999" {
		t.Errorf("GmailHistoryID = %q, want 99999", updatedFolder.GmailHistoryID)
	}
}

func TestPollerConcurrentSyncFullFolderAndPollOnceUnderRace(t *testing.T) {
	t.Parallel()

	pollEntered := make(chan struct{}, 1)
	releasePoll := make(chan struct{})
	var blockHistory atomic.Bool
	blockHistory.Store(true)

	var inFlight atomic.Int32
	var maxConcurrent atomic.Int32

	recordEnter := func() {
		cur := inFlight.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
	}

	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{{ID: "INBOX", Name: "INBOX", Type: "system"}},
			})
		case r.URL.Path == "/users/me/history":
			recordEnter()
			defer inFlight.Add(-1)
			if blockHistory.Load() {
				select {
				case pollEntered <- struct{}{}:
				default:
				}
				select {
				case <-releasePoll:
				case <-r.Context().Done():
					return
				}
			}
			writeJSONResponse(t, w, http.StatusOK, ListHistoryResponse{HistoryID: "200"})
		case r.URL.Path == "/users/me/profile":
			recordEnter()
			defer inFlight.Add(-1)
			writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: "200"})
		case r.URL.Path == "/users/me/messages":
			writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{Messages: []MessageRef{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	folder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	if err := env.db.UpdateFolderGmailMeta(folder.ID, "INBOX", "100"); err != nil {
		t.Fatalf("UpdateFolderGmailMeta() error = %v", err)
	}

	// Start slow PollOnce holding the poll slot.
	pollDone := make(chan error, 1)
	go func() {
		pollDone <- env.poller.PollOnce()
	}()
	select {
	case <-pollEntered:
	case <-time.After(2 * time.Second):
		close(releasePoll)
		t.Fatal("timed out waiting for PollOnce to enter history")
	}

	// Start SyncFullFolder while PollOnce holds the slot -> must queue, and CancelFolderSync must unblock it immediately.
	syncDone := make(chan error, 1)
	go func() {
		_, sErr := env.poller.SyncFullFolder(folder.ID, folder.Name)
		syncDone <- sErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !env.poller.IsFolderSyncing(folder.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !env.poller.IsFolderSyncing(folder.ID) {
		close(releasePoll)
		t.Fatal("SyncFullFolder did not register syncing state before acquiring poll slot")
	}
	if !env.poller.CancelFolderSync(folder.ID) {
		close(releasePoll)
		t.Fatal("CancelFolderSync() = false while queued, want true")
	}
	select {
	case sErr := <-syncDone:
		if sErr != nil {
			close(releasePoll)
			t.Fatalf("queued cancelled SyncFullFolder error = %v, want nil", sErr)
		}
	case <-time.After(2 * time.Second):
		close(releasePoll)
		t.Fatal("CancelFolderSync deadlocked waiting on slow PollOnce")
	}
	if st := env.poller.GetSyncStatus(folder.ID); st.Status != "cancelled" {
		close(releasePoll)
		t.Fatalf("GetSyncStatus(queued cancelled) = %+v, want status=cancelled", st)
	}

	// Release PollOnce and run concurrent PollOnce + SyncFullFolder to verify mutual exclusion.
	blockHistory.Store(false)
	close(releasePoll)
	if pErr := <-pollDone; pErr != nil {
		t.Fatalf("PollOnce() error = %v", pErr)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := env.poller.PollOnce(); err != nil {
			t.Errorf("concurrent PollOnce() error = %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := env.poller.SyncFullFolder(folder.ID, folder.Name); err != nil {
			t.Errorf("concurrent SyncFullFolder() error = %v", err)
		}
	}()
	wg.Wait()

	if maxConcurrent.Load() > 1 {
		t.Errorf("maxConcurrent poll/sync operations = %d, want <= 1", maxConcurrent.Load())
	}
}

func TestPollerProcessTagSyncQueuePaginationAndTransientErrors(t *testing.T) {
	t.Parallel()

	t.Run("transient_failures_single_attempt_and_continues_past_100", func(t *testing.T) {
		t.Parallel()

		var modifyMu sync.Mutex
		modifiedIDs := make(map[string]int)

		env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/users/me/labels":
				writeJSONResponse(t, w, http.StatusOK, map[string]any{
					"labels": []Label{
						{ID: "INBOX", Name: "INBOX", Type: "system"},
						{ID: "Label_Red", Name: "undine/Red", Type: "user"},
					},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/modify"):
				id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/users/me/messages/"), "/modify")
				modifyMu.Lock()
				modifiedIDs[id]++
				modifyMu.Unlock()
				if strings.HasPrefix(id, "gm-fail-") {
					writeJSONResponse(t, w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": 500}})
					return
				}
				writeJSONResponse(t, w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}), nil)

		folder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
		if err != nil {
			t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
		}

		const failCount = 105
		const okCount = 20
		for i := 1; i <= failCount; i++ {
			gid := fmt.Sprintf("gm-fail-%03d", i)
			mid, err := env.db.UpsertMessage(database.MessageRecord{
				MessageID:  fmt.Sprintf("fail-%03d@kernel.org", i),
				FolderID:   folder.ID,
				GmailMsgID: gid,
			})
			if err != nil {
				t.Fatalf("UpsertMessage(%s) error = %v", gid, err)
			}
			if err := env.db.EnqueueGmailTagSync(mid, folder.ID, folder.Name, gid, []string{"$cl_1"}, nil); err != nil {
				t.Fatalf("EnqueueGmailTagSync(%s) error = %v", gid, err)
			}
		}
		for i := 1; i <= okCount; i++ {
			gid := fmt.Sprintf("gm-ok-%03d", i)
			mid, err := env.db.UpsertMessage(database.MessageRecord{
				MessageID:  fmt.Sprintf("ok-%03d@kernel.org", i),
				FolderID:   folder.ID,
				GmailMsgID: gid,
			})
			if err != nil {
				t.Fatalf("UpsertMessage(%s) error = %v", gid, err)
			}
			if err := env.db.EnqueueGmailTagSync(mid, folder.ID, folder.Name, gid, []string{"$cl_1"}, nil); err != nil {
				t.Fatalf("EnqueueGmailTagSync(%s) error = %v", gid, err)
			}
		}

		synced, err := env.poller.ProcessTagSyncQueue()
		if err != nil {
			t.Fatalf("ProcessTagSyncQueue() error = %v", err)
		}
		if synced != okCount {
			t.Fatalf("ProcessTagSyncQueue() synced = %d, want %d", synced, okCount)
		}

		pending, err := env.db.ListPendingGmailSyncQueueAfter(0, 200)
		if err != nil {
			t.Fatalf("ListPendingGmailSyncQueueAfter() error = %v", err)
		}
		if len(pending) != failCount {
			t.Fatalf("remaining pending = %d, want %d", len(pending), failCount)
		}
		for _, item := range pending {
			if item.Attempts != 1 {
				t.Fatalf("item %s attempts = %d, want 1 (must not re-attempt in same cycle)", item.GmailMsgID, item.Attempts)
			}
		}
		modifyMu.Lock()
		for i := 1; i <= failCount; i++ {
			gid := fmt.Sprintf("gm-fail-%03d", i)
			if modifiedIDs[gid] != 1 {
				t.Errorf("modify calls for %s = %d, want 1", gid, modifiedIDs[gid])
			}
		}
		modifyMu.Unlock()
	})

	t.Run("continues_past_100_noop_rows", func(t *testing.T) {
		t.Parallel()

		env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/users/me/labels":
				writeJSONResponse(t, w, http.StatusOK, map[string]any{
					"labels": []Label{
						{ID: "INBOX", Name: "INBOX", Type: "system"},
						{ID: "Label_Red", Name: "undine/Red", Type: "user"},
					},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/modify"):
				writeJSONResponse(t, w, http.StatusOK, map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}), nil)

		folder, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
		if err != nil {
			t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
		}

		noopMsgID, err := env.db.UpsertMessage(database.MessageRecord{
			MessageID:  "noop-seed@kernel.org",
			FolderID:   folder.ID,
			GmailMsgID: "gm-noop-seed",
		})
		if err != nil {
			t.Fatalf("UpsertMessage(noop-seed) error = %v", err)
		}

		const noopCount = 110
		for i := 1; i <= noopCount; i++ {
			if _, err := env.db.DB.Exec(`
				INSERT INTO imap_sync_queue (
					email_id, folder_id, folder_name, imap_uid, gmail_msg_id,
					add_tags, remove_tags, status, attempts, last_error, created_at, updated_at
				) VALUES (?, ?, ?, 0, ?, '', '', 'pending', 0, '', 1, 1);
			`, noopMsgID, folder.ID, folder.Name, fmt.Sprintf("gm-noop-%03d", i)); err != nil {
				t.Fatalf("insert noop row %d error = %v", i, err)
			}
		}

		const realCount = 5
		for i := 1; i <= realCount; i++ {
			gid := fmt.Sprintf("gm-real-%03d", i)
			mid, err := env.db.UpsertMessage(database.MessageRecord{
				MessageID:  fmt.Sprintf("real-%03d@kernel.org", i),
				FolderID:   folder.ID,
				GmailMsgID: gid,
			})
			if err != nil {
				t.Fatalf("UpsertMessage(%s) error = %v", gid, err)
			}
			if err := env.db.EnqueueGmailTagSync(mid, folder.ID, folder.Name, gid, []string{"$cl_1"}, nil); err != nil {
				t.Fatalf("EnqueueGmailTagSync(%s) error = %v", gid, err)
			}
		}

		synced, err := env.poller.ProcessTagSyncQueue()
		if err != nil {
			t.Fatalf("ProcessTagSyncQueue() error = %v", err)
		}
		if synced != realCount {
			t.Fatalf("ProcessTagSyncQueue() synced = %d, want %d", synced, realCount)
		}
		cnt, err := env.db.CountPendingGmailSyncQueue()
		if err != nil || cnt != 0 {
			t.Fatalf("CountPendingGmailSyncQueue() = (%d, %v), want (0, nil)", cnt, err)
		}
	})
}

func TestPollerLabelsRemovedTagAndMailboxSimultaneous(t *testing.T) {
	t.Parallel()

	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{
					{ID: "INBOX", Name: "INBOX", Type: "system"},
					{ID: "Label_Red", Name: "undine/Red", Type: "user"},
				},
			})
		case r.URL.Path == "/users/me/history":
			writeJSONResponse(t, w, http.StatusOK, ListHistoryResponse{
				HistoryID: "600",
				History: []HistoryRecord{
					{
						ID: "550",
						LabelsRemoved: []HistoryLabelEvent{
							{
								Message:  MessageResource{ID: "gm-arch-1", ThreadID: "gt-arch-1"},
								LabelIDs: []string{"INBOX", "Label_Red"},
							},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	inbox, err := env.db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder() error = %v", err)
	}
	if err := env.db.UpdateFolderGmailMeta(inbox.ID, "INBOX", "500"); err != nil {
		t.Fatalf("UpdateFolderGmailMeta() error = %v", err)
	}

	ms := mailstore.New(env.db, env.md)
	if _, err := ms.InsertGmailHeaderSummary(inbox.ID, "gm-arch-1", "gt-arch-1",
		[]byte("Message-ID: <arch-tag@kernel.org>\r\nSubject: [PATCH] arch\r\n\r\n"),
		true, `\Seen $cl_1`,
	); err != nil {
		t.Fatalf("InsertGmailHeaderSummary() error = %v", err)
	}

	todoID, _, err := ms.StoreAndIndex(constants.FolderTODO, false,
		[]byte("From: Dev <dev@kernel.org>\r\nSubject: [PATCH] arch\r\nMessage-ID: <arch-tag@kernel.org>\r\n\r\nBody\r\n"),
		constants.FlagSeen,
	)
	if err != nil {
		t.Fatalf("StoreAndIndex(TODO) error = %v", err)
	}
	if err := env.db.SetMessageFlags(todoID, `S $cl_1`); err != nil {
		t.Fatalf("SetMessageFlags(TODO) error = %v", err)
	}

	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce() error = %v", err)
	}

	if _, err := env.db.GetMessageByFolderAndMsgID(inbox.ID, "arch-tag@kernel.org"); err == nil {
		t.Errorf("Gmail-INBOX copy still exists after INBOX label removal")
	}
	todoAfter, err := env.db.GetMessageByID(todoID)
	if err != nil {
		t.Fatalf("GetMessageByID(TODO) error = %v", err)
	}
	if strings.Contains(todoAfter.Flags, "$cl_1") {
		t.Errorf("TODO copy flags = %q, want $cl_1 stripped when INBOX+Label_Red removed simultaneously", todoAfter.Flags)
	}
}

func TestPollerRejectsCyclicPaginationTokens(t *testing.T) {
	t.Parallel()

	env := newPollerTestEnv(t, []string{"Gmail-INBOX=INBOX"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{{ID: "INBOX", Name: "INBOX", Type: "system"}},
			})
		case r.URL.Path == "/users/me/history":
			writeJSONResponse(t, w, http.StatusOK, ListHistoryResponse{
				NextPageToken: "loop-token",
				HistoryID:     "500",
			})
		case r.URL.Path == "/users/me/profile":
			writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: "500"})
		case r.URL.Path == "/users/me/messages":
			writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{
				Messages:      []MessageRef{{ID: "gm-1", ThreadID: "gt-1"}},
				NextPageToken: "loop-msg-token",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	ctx := context.Background()
	if _, _, err := env.poller.fetchAllHistory(ctx, "100"); err == nil || !strings.Contains(err.Error(), "repeated pageToken") {
		t.Errorf("fetchAllHistory(cyclic) error = %v, want repeated pageToken error", err)
	}
	if _, _, err := env.poller.listAllLabelMessageIDs(ctx, "INBOX", nil); err == nil || !strings.Contains(err.Error(), "repeated pageToken") {
		t.Errorf("listAllLabelMessageIDs(cyclic) error = %v, want repeated pageToken error", err)
	}
	if _, err := env.poller.listLatestMissingIDs(ctx, "INBOX", map[string]bool{}, 100); err == nil || !strings.Contains(err.Error(), "repeated pageToken") {
		t.Errorf("listLatestMissingIDs(cyclic) error = %v, want repeated pageToken error", err)
	}
}

func TestPollerMigratesLegacyIMAPFolderToGmailAndHydratesByRFCMessageID(t *testing.T) {
	rawEmail := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"To: linux-kernel@vger.kernel.org\r\n" +
		"Subject: Migrated message\r\n" +
		"Message-ID: <migrated-101@kernel.org>\r\n" +
		"Date: Tue, 30 Dec 2026 12:00:00 +0000\r\n" +
		"\r\n" +
		"Full body fetched from Gmail after IMAP migration.\r\n"

	var listAllCalls int
	env := newPollerTestEnv(t, []string{"kernel.org/dev"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/labels":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"labels": []Label{
					{ID: "Label_Dev", Name: "kernel.org/dev", Type: "user"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/profile":
			writeJSONResponse(t, w, http.StatusOK, Profile{EmailAddress: "dev@example.com", HistoryID: "200"})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/messages":
			if q := r.URL.Query().Get("q"); strings.Contains(q, "rfc822msgid:<ondemand-103@kernel.org>") {
				writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{
					Messages: []MessageRef{{ID: "gm-103", ThreadID: "gt-103"}},
				})
				return
			}
			listAllCalls++
			writeJSONResponse(t, w, http.StatusOK, ListMessagesResponse{
				Messages: []MessageRef{{ID: "gm-101", ThreadID: "gt-101"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/messages/gm-101":
			if r.URL.Query().Get("format") == "raw" {
				writeJSONResponse(t, w, http.StatusOK, map[string]any{
					"id":       "gm-101",
					"threadId": "gt-101",
					"raw":      base64.RawURLEncoding.EncodeToString([]byte(rawEmail)),
				})
				return
			}
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"id":       "gm-101",
				"threadId": "gt-101",
				"labelIds": []string{"Label_Dev"},
				"payload": map[string]any{
					"headers": []MessageHeader{
						{Name: "Message-ID", Value: "<migrated-101@kernel.org>"},
						{Name: "Subject", Value: "Migrated message"},
						{Name: "From", Value: "Kernel Developer <dev@kernel.org>"},
						{Name: "Date", Value: "Tue, 30 Dec 2026 12:00:00 +0000"},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/messages/gm-103":
			writeJSONResponse(t, w, http.StatusOK, map[string]any{
				"id":       "gm-103",
				"threadId": "gt-103",
				"raw":      base64.RawURLEncoding.EncodeToString([]byte(strings.ReplaceAll(rawEmail, "migrated-101@kernel.org", "ondemand-103@kernel.org"))),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/history":
			writeJSONResponse(t, w, http.StatusOK, ListHistoryResponse{HistoryID: "200"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), nil)

	// Seed a legacy IMAP folder with an already-populated gmail_history_id (simulating post-bootstrap state)
	// plus two legacy IMAP-only rows (one present in Gmail, one absent from Gmail).
	folder, err := env.db.GetOrCreateProviderFolder("kernel.org/dev", constants.SyncProviderIMAP, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(imap) error = %v", err)
	}
	if err := env.db.UpdateFolderGmailMeta(folder.ID, "Label_Dev", "150"); err != nil {
		t.Fatalf("UpdateFolderGmailMeta() error = %v", err)
	}
	uid101, uid102, uid103 := uint32(101), uint32(102), uint32(103)
	id101, err := env.db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:  folder.ID,
		IMAPUID:   &uid101,
		MessageID: "migrated-101@kernel.org",
		FromName:  "Kernel Developer",
		FromAddr:  "dev@kernel.org",
		Subject:   "Migrated message",
		Date:      "Tue, 30 Dec 2026 12:00:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(101) error = %v", err)
	}
	id102, err := env.db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:  folder.ID,
		IMAPUID:   &uid102,
		MessageID: "gone-102@kernel.org",
		FromName:  "Kernel Developer",
		FromAddr:  "dev@kernel.org",
		Subject:   "Old IMAP-only message absent from Gmail",
		Date:      "Tue, 30 Dec 2026 11:00:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(102) error = %v", err)
	}

	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(migration) error = %v", err)
	}
	if listAllCalls != 1 {
		t.Errorf("listAllCalls after migration poll = %d, want 1", listAllCalls)
	}

	updatedFolder, err := env.db.GetFolderByID(folder.ID)
	if err != nil {
		t.Fatalf("GetFolderByID() error = %v", err)
	}
	if updatedFolder.SyncProvider != constants.SyncProviderGmail {
		t.Errorf("folder.SyncProvider = %q, want %q", updatedFolder.SyncProvider, constants.SyncProviderGmail)
	}

	msg101, err := env.db.GetMessageByID(id101)
	if err != nil {
		t.Fatalf("GetMessageByID(101) error = %v", err)
	}
	if msg101.GmailMsgID != "gm-101" || msg101.IMAPUID != nil {
		t.Errorf("msg101 = (gmail_msg_id=%q, imap_uid=%v), want (gm-101, nil)", msg101.GmailMsgID, msg101.IMAPUID)
	}
	msg102, err := env.db.GetMessageByID(id102)
	if err != nil {
		t.Fatalf("GetMessageByID(102) error = %v", err)
	}
	if msg102.IMAPUID != nil {
		t.Errorf("msg102.IMAPUID = %v, want nil after migration cleanup", msg102.IMAPUID)
	}

	// Second PollOnce must use incremental history (not re-run full migration backfill).
	if err := env.poller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(second) error = %v", err)
	}
	if listAllCalls != 1 {
		t.Errorf("listAllCalls after second poll = %d, want 1", listAllCalls)
	}

	// Verify on-demand rfc822msgid fallback resolves and hydrates a legacy IMAP-only row immediately.
	id103, err := env.db.UpsertHeaderSummary(database.MessageRecord{
		FolderID:  folder.ID,
		IMAPUID:   &uid103,
		MessageID: "ondemand-103@kernel.org",
		FromName:  "Kernel Developer",
		FromAddr:  "dev@kernel.org",
		Subject:   "On-demand fallback",
		Date:      "Tue, 30 Dec 2026 12:05:00 +0000",
	})
	if err != nil {
		t.Fatalf("UpsertHeaderSummary(103) error = %v", err)
	}
	hydrated103, err := env.poller.HydrateMessageByRFCMessageID(folder.Name, folder.ID, "ondemand-103@kernel.org", id103)
	if err != nil {
		t.Fatalf("HydrateMessageByRFCMessageID() error = %v", err)
	}
	if hydrated103.GmailMsgID != "gm-103" || hydrated103.IMAPUID != nil {
		t.Errorf("hydrated103 IDs = (gmail_msg_id=%q, imap_uid=%v), want (gm-103, nil)", hydrated103.GmailMsgID, hydrated103.IMAPUID)
	}
	if !strings.Contains(hydrated103.BodyPlain, "Full body fetched from Gmail after IMAP migration.") {
		t.Errorf("hydrated103.BodyPlain = %q, want migrated body text", hydrated103.BodyPlain)
	}
}
