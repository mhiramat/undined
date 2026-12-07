package gmail

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/storage/database"
)

func newTestLabelRegistryEnv(t *testing.T, cfg *config.Config, handler http.Handler) (*LabelRegistry, *database.Database, *Client) {
	t.Helper()

	db, err := database.NewDatabase(filepath.Join(t.TempDir(), "undined_test.db"))
	if err != nil {
		t.Fatalf("database.NewDatabase() error = %v", err)
	}
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("db.Close() error = %v", closeErr)
		}
	})

	client, _ := newTestGmailClient(t, handler)
	reg, err := NewLabelRegistry(client, db, cfg)
	if err != nil {
		t.Fatalf("NewLabelRegistry() error = %v", err)
	}
	return reg, db, client
}

func TestLabelRegistrySyncMailboxMappings(t *testing.T) {
	t.Parallel()

	cfg := config.NewDefaultConfig()
	cfg.Gmail.Enabled = true
	cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=inbox", "SentMail=SENT", "lkml/trace", "missing/label"}

	reg, db, _ := newTestLabelRegistryEnv(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/me/labels" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"labels": []Label{
				{ID: "INBOX", Name: "INBOX", Type: "system"},
				{ID: "SENT", Name: "SENT", Type: "system"},
				{ID: "Label_42", Name: "lkml/trace", Type: "user"},
			},
		}); err != nil {
			t.Errorf("Encode(labels) error = %v", err)
		}
	}))

	// Pre-create Gmail-INBOX without gmail_label_id to verify UpdateFolderGmailMeta backfills it.
	preFolder, err := db.GetOrCreateProviderFolder("Gmail-INBOX", constants.SyncProviderGmail, true)
	if err != nil {
		t.Fatalf("GetOrCreateProviderFolder(Gmail-INBOX) error = %v", err)
	}
	if preFolder.GmailLabelID != "" {
		t.Fatalf("preFolder.GmailLabelID = %q, want empty", preFolder.GmailLabelID)
	}

	if err := reg.SyncMailboxMappings(context.Background()); err != nil {
		t.Fatalf("SyncMailboxMappings() error = %v", err)
	}

	gotInbox, ok := reg.MailboxByLocalFolder("Gmail-INBOX")
	if !ok || gotInbox.GmailLabelID != "INBOX" || gotInbox.GmailLabel != "INBOX" {
		t.Fatalf("MailboxByLocalFolder(Gmail-INBOX) = %+v, ok=%v; want ID=INBOX", gotInbox, ok)
	}
	gotSent, ok := reg.MailboxByLabelID("SENT")
	if !ok || gotSent.LocalFolder != "SentMail" {
		t.Fatalf("MailboxByLabelID(SENT) = %+v, ok=%v; want LocalFolder=SentMail", gotSent, ok)
	}
	gotTrace, ok := reg.MailboxByLocalFolder("lkml/trace")
	if !ok || gotTrace.GmailLabelID != "Label_42" {
		t.Fatalf("MailboxByLocalFolder(lkml/trace) = %+v, ok=%v; want ID=Label_42", gotTrace, ok)
	}
	gotMissing, ok := reg.MailboxByLocalFolder("missing/label")
	if !ok || gotMissing.GmailLabelID != "" {
		t.Fatalf("MailboxByLocalFolder(missing/label) = %+v, ok=%v; want empty GmailLabelID", gotMissing, ok)
	}

	dbInbox, err := db.GetFolderByName("Gmail-INBOX")
	if err != nil {
		t.Fatalf("GetFolderByName(Gmail-INBOX) error = %v", err)
	}
	if dbInbox.GmailLabelID != "INBOX" {
		t.Fatalf("dbInbox.GmailLabelID = %q, want INBOX", dbInbox.GmailLabelID)
	}
	dbTrace, err := db.GetFolderByName("lkml/trace")
	if err != nil {
		t.Fatalf("GetFolderByName(lkml/trace) error = %v", err)
	}
	if dbTrace.GmailLabelID != "Label_42" {
		t.Fatalf("dbTrace.GmailLabelID = %q, want Label_42", dbTrace.GmailLabelID)
	}
}

func TestLabelRegistrySyncExistingTagLabelsAndReload(t *testing.T) {
	t.Parallel()

	cfg := config.NewDefaultConfig()
	cfg.Gmail.Enabled = true
	cfg.Gmail.TagLabelPrefix = "undine/"

	reg, db, client := newTestLabelRegistryEnv(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/me/labels" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"labels": []Label{
				{ID: "INBOX", Name: "INBOX", Type: "system"},
				{ID: "Label_10", Name: "undine/Red", Type: "user"},
				{ID: "Label_20", Name: "undine/blue", Type: "user"},
				{ID: "Label_99", Name: "Work", Type: "user"},
			},
		}); err != nil {
			t.Errorf("Encode(labels) error = %v", err)
		}
	}))

	if err := reg.SyncLabels(context.Background()); err != nil {
		t.Fatalf("SyncLabels() error = %v", err)
	}

	if gotID, ok := reg.TagLabelID("$cl_1"); !ok || gotID != "Label_10" {
		t.Fatalf("TagLabelID($cl_1) = (%q, %v), want (Label_10, true)", gotID, ok)
	}
	if gotID, ok := reg.TagLabelID("$cl_2"); !ok || gotID != "Label_20" {
		t.Fatalf("TagLabelID($cl_2) = (%q, %v), want (Label_20, true)", gotID, ok)
	}

	persisted, err := db.ListGmailTagLabels()
	if err != nil {
		t.Fatalf("ListGmailTagLabels() error = %v", err)
	}
	if len(persisted) != 2 {
		t.Fatalf("len(ListGmailTagLabels()) = %d, want 2", len(persisted))
	}

	// Verify a fresh LabelRegistry loads persisted mappings from SQLite without HTTP calls.
	reloaded, err := NewLabelRegistry(client, db, cfg)
	if err != nil {
		t.Fatalf("NewLabelRegistry(reloaded) error = %v", err)
	}
	if gotID, ok := reloaded.TagLabelID("Red"); !ok || gotID != "Label_10" {
		t.Fatalf("reloaded.TagLabelID(Red) = (%q, %v), want (Label_10, true)", gotID, ok)
	}
	isRead, tags := reloaded.LabelsToState([]string{"INBOX", "Label_20", "Label_10"})
	if !isRead {
		t.Fatalf("LabelsToState() isRead = false, want true")
	}
	if len(tags) != 2 || tags[0] != "$cl_1" || tags[1] != "$cl_2" {
		t.Fatalf("LabelsToState() tags = %v, want [$cl_1 $cl_2]", tags)
	}
}

func TestLabelRegistryTagChangesAndAutoCreate(t *testing.T) {
	t.Parallel()

	cfg := config.NewDefaultConfig()
	cfg.Gmail.Enabled = true

	var listCalls atomic.Int32
	var createCalls atomic.Int32
	var mu sync.Mutex
	remoteLabels := []Label{
		{ID: "INBOX", Name: "INBOX", Type: "system"},
	}

	reg, db, _ := newTestLabelRegistryEnv(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/labels":
			listCalls.Add(1)
			mu.Lock()
			snapshot := append([]Label(nil), remoteLabels...)
			mu.Unlock()
			if err := json.NewEncoder(w).Encode(map[string]any{"labels": snapshot}); err != nil {
				t.Errorf("Encode(labels) error = %v", err)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/users/me/labels":
			createCalls.Add(1)
			var req struct {
				Name  string      `json:"name"`
				Color *LabelColor `json:"color"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("Decode(create label) error = %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			var id string
			switch req.Name {
			case "undine/Red":
				id = "Label_red"
			case "undine/Blue":
				id = "Label_blue"
			default:
				id = "Label_other"
			}
			created := Label{
				ID:    id,
				Name:  req.Name,
				Type:  "user",
				Color: req.Color,
			}
			mu.Lock()
			remoteLabels = append(remoteLabels, created)
			mu.Unlock()
			if err := json.NewEncoder(w).Encode(created); err != nil {
				t.Errorf("Encode(created label) error = %v", err)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	ctx := context.Background()
	addIDs, remIDs, err := reg.TagChangesToLabelIDs(ctx, []string{"$cl_1", "Blue"}, []string{"$cl_3", "Green"})
	if err != nil {
		t.Fatalf("TagChangesToLabelIDs() error = %v", err)
	}
	if len(addIDs) != 2 || addIDs[0] != "Label_red" || addIDs[1] != "Label_blue" {
		t.Fatalf("addIDs = %v, want [Label_red Label_blue]", addIDs)
	}
	if len(remIDs) != 0 {
		t.Fatalf("remIDs = %v, want empty (uncreated labels ignored on remove)", remIDs)
	}
	if got := createCalls.Load(); got != 2 {
		t.Fatalf("createCalls = %d, want 2", got)
	}

	// Second call for cached tags must make zero extra HTTP calls.
	prevLists := listCalls.Load()
	addIDs2, remIDs2, err := reg.TagChangesToLabelIDs(ctx, []string{"Red"}, []string{"$cl_2"})
	if err != nil {
		t.Fatalf("TagChangesToLabelIDs(cached) error = %v", err)
	}
	if len(addIDs2) != 1 || addIDs2[0] != "Label_red" {
		t.Fatalf("addIDs2 = %v, want [Label_red]", addIDs2)
	}
	if len(remIDs2) != 1 || remIDs2[0] != "Label_blue" {
		t.Fatalf("remIDs2 = %v, want [Label_blue]", remIDs2)
	}
	if createCalls.Load() != 2 || listCalls.Load() != prevLists {
		t.Fatalf("expected cached hit without HTTP calls; listCalls=%d->%d createCalls=%d", prevLists, listCalls.Load(), createCalls.Load())
	}

	// Unknown tag in addTags must fail clearly without creating a bogus label.
	if _, _, err := reg.TagChangesToLabelIDs(ctx, []string{"NonExistentTag"}, nil); err == nil {
		t.Fatalf("TagChangesToLabelIDs(unknown add) = nil error, want error")
	}

	persisted, err := db.ListGmailTagLabels()
	if err != nil {
		t.Fatalf("ListGmailTagLabels() error = %v", err)
	}
	if len(persisted) != 2 {
		t.Fatalf("len(persisted) = %d, want 2", len(persisted))
	}
}

func TestLabelRegistryLabelsToStatePriorityOrder(t *testing.T) {
	t.Parallel()

	cfg := config.NewDefaultConfig()
	reg, _, _ := newTestLabelRegistryEnv(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"labels":[
			{"id":"Label_L1","name":"undine/Important","type":"user"},
			{"id":"Label_C10","name":"undine/Yellow","type":"user"},
			{"id":"Label_C1","name":"undine/Red","type":"user"}
		]}`))
	}))

	if err := reg.SyncLabels(context.Background()); err != nil {
		t.Fatalf("SyncLabels() error = %v", err)
	}

	isRead, tags := reg.LabelsToState([]string{"INBOX", "UNREAD", "Label_L1", "Label_C10", "Label_C1", "Label_C1"})
	if isRead {
		t.Fatalf("LabelsToState(with UNREAD) isRead = true, want false")
	}
	wantTags := []string{"$cl_1", "$cl_10", "$label1"}
	if len(tags) != len(wantTags) {
		t.Fatalf("tags = %v, want %v", tags, wantTags)
	}
	for i := range wantTags {
		if tags[i] != wantTags[i] {
			t.Errorf("tags[%d] = %q, want %q", i, tags[i], wantTags[i])
		}
	}

	isRead2, tags2 := reg.LabelsToState([]string{"INBOX", "Label_C1"})
	if !isRead2 || len(tags2) != 1 || tags2[0] != "$cl_1" {
		t.Fatalf("LabelsToState(read) = (%v, %v), want (true, [$cl_1])", isRead2, tags2)
	}
}

func TestLabelRegistry409ConflictRecoveryAndConcurrency(t *testing.T) {
	t.Parallel()

	cfg := config.NewDefaultConfig()
	var labelCreated atomic.Bool
	var createAttempts atomic.Int32

	reg, _, _ := newTestLabelRegistryEnv(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/labels":
			if labelCreated.Load() {
				_, _ = w.Write([]byte(`{"labels":[{"id":"Label_concurrent","name":"undine/Red","type":"user"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"labels":[{"id":"INBOX","name":"INBOX","type":"system"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/users/me/labels":
			createAttempts.Add(1)
			// Simulate another client racing to create undine/Red before us.
			labelCreated.Store(true)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":409,"message":"Label name exists or conflicts"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	ctx := context.Background()
	const workers = 8
	var wg sync.WaitGroup
	results := make([]string, workers)
	errs := make([]error, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = reg.EnsureLabelIDForTag(ctx, "$cl_1")
		}(i)
	}
	wg.Wait()

	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d EnsureLabelIDForTag() error = %v", i, errs[i])
		}
		if results[i] != "Label_concurrent" {
			t.Fatalf("worker %d EnsureLabelIDForTag() = %q, want Label_concurrent", i, results[i])
		}
	}
	if got := createAttempts.Load(); got != 1 {
		t.Fatalf("createAttempts = %d, want 1 (serialized via opMu + double-checked cache)", got)
	}
}
