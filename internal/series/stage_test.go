package series

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/events"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
)

func setupStageTestManager(t *testing.T) (*Manager, *database.Database, *maildir.MaildirStore, *events.Hub) {
	t.Helper()
	tmpDir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@kernel.org"

	db, err := database.NewDatabase(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	// Best-effort cleanup of per-test SQLite handle when temporary directory expires.
	t.Cleanup(func() { _ = db.Close() })

	store := maildir.NewMaildirStore(filepath.Join(tmpDir, "maildir"))
	hub := events.NewHub()
	mgr := NewManager(cfg, db, store, nil, hub)
	return mgr, db, store, hub
}

func TestStageSeriesThreadingReplaceAndSentGuard(t *testing.T) {
	mgr, db, store, hub := setupStageTestManager(t)

	req := StageSeriesRequest{
		SeriesKey:  "topic/fprobe-stage:v1",
		Branch:     "topic/fprobe-stage",
		Version:    1,
		To:         []string{"  linux-kernel@vger.kernel.org  "},
		Cc:         []string{" trace@kernel.org "},
		InReplyTo:  "<parent-thread@kernel.org>",
		BaseCommit: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		Messages: []StageMessageInput{
			{
				Index:   1,
				Subject: "[PATCH 1/1] fprobe: sample",
				Body:    "First patch body\n",
				ExtraCc: []string{"subsys@example.com"},
			},
			{
				Index:         0,
				IsCoverLetter: true,
				Subject:       "[PATCH 0/1] fprobe: cover",
				Body:          "Cover description\n",
			},
		},
	}

	res, err := mgr.StageSeries(req)
	if err != nil {
		t.Fatalf("StageSeries error = %v, want nil", err)
	}
	if res.MessageCount != 2 || len(res.Items) != 2 {
		t.Fatalf("StageSeries counts = (%d, len %d), want 2", res.MessageCount, len(res.Items))
	}
	if evs := hub.EventsSince(0); len(evs) != 1 || evs[0].Type != "series_draft_updated" {
		t.Errorf("SSE events = %+v, want 1 series_draft_updated", evs)
	}

	stored, err := db.GetPatchSeriesDraft(res.SeriesID)
	if err != nil || stored == nil || len(stored.Items) != 2 {
		t.Fatalf("GetPatchSeriesDraft = (%+v, %v), want 2 items", stored, err)
	}
	if len(stored.ToAddrs) != 1 || stored.ToAddrs[0] != "linux-kernel@vger.kernel.org" {
		t.Errorf("stored.ToAddrs = %v, want trimmed linux-kernel@vger.kernel.org", stored.ToAddrs)
	}

	id0, err := strconv.ParseInt(stored.Items[0].DraftMsgID, 10, 64)
	if err != nil {
		t.Fatalf("strconv.ParseInt(item 0 DraftMsgID %q) failed: %v", stored.Items[0].DraftMsgID, err)
	}
	msg0, err := db.GetMessageByID(id0)
	if err != nil || msg0 == nil {
		t.Fatalf("GetMessageByID(%d) = (%v, %v), want cover letter", id0, msg0, err)
	}
	id1, err := strconv.ParseInt(stored.Items[1].DraftMsgID, 10, 64)
	if err != nil {
		t.Fatalf("strconv.ParseInt(item 1 DraftMsgID %q) failed: %v", stored.Items[1].DraftMsgID, err)
	}
	msg1, err := db.GetMessageByID(id1)
	if err != nil || msg1 == nil {
		t.Fatalf("GetMessageByID(%d) = (%v, %v), want patch 1", id1, msg1, err)
	}
	raw1, err := os.ReadFile(msg1.FilePath)
	if err != nil {
		t.Fatalf("ReadFile(%s) failed: %v", msg1.FilePath, err)
	}
	if !strings.Contains(string(raw1), "In-Reply-To: "+res.RootMessageID) {
		t.Errorf("patch 1 raw missing In-Reply-To root %s", res.RootMessageID)
	}
	if !strings.Contains(string(raw1), "subsys@example.com") {
		t.Errorf("patch 1 raw missing extra_cc recipient")
	}

	// Replace via struct literal Manager exercises lazy map initialization in acquireStagingKey/acquireMutation.
	literalMgr := &Manager{Config: mgr.Config, DB: db, Maildir: store, Events: hub}
	req.ReplaceExisting = true
	res2, err := literalMgr.StageSeries(req)
	if err != nil {
		t.Fatalf("literalMgr.StageSeries(replace) error = %v, want nil", err)
	}
	if res2.SeriesID == res.SeriesID {
		t.Errorf("res2.SeriesID == res.SeriesID (%q), want new ID", res2.SeriesID)
	}
	if _, statErr := os.Stat(msg0.FilePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("os.Stat(%q) = %v, want ErrNotExist after replace", msg0.FilePath, statErr)
	}

	// Mark item 0 sent -> replace_existing must be rejected with Reason "already sent"
	now := time.Now().UTC()
	if err := db.UpdatePatchSeriesItemStatus(res2.SeriesID, 0, database.SeriesItemStatusSent, "", &now); err != nil {
		t.Fatalf("UpdatePatchSeriesItemStatus failed: %v", err)
	}
	_, err = mgr.StageSeries(req)
	var valErr *StageValidationError
	if !errors.As(err, &valErr) || valErr.Reason != "already sent" {
		t.Errorf("StageSeries(replace already-sent) err = %v, want StageValidationError(already sent)", err)
	}
}

func TestStageSeriesValidationAndUninitializedGuards(t *testing.T) {
	mgr, _, _, _ := setupStageTestManager(t)

	invalidCases := []struct {
		name string
		req  StageSeriesRequest
	}{
		{
			name: "missing_series_key",
			req:  StageSeriesRequest{To: []string{"dev@kernel.org"}, Messages: []StageMessageInput{{Index: 0, Subject: "s", Body: "b"}}},
		},
		{
			name: "missing_recipients",
			req:  StageSeriesRequest{SeriesKey: "k", Messages: []StageMessageInput{{Index: 0, Subject: "s", Body: "b"}}},
		},
		{
			name: "whitespace_recipients",
			req:  StageSeriesRequest{SeriesKey: "k", To: []string{"  ", ""}, Messages: []StageMessageInput{{Index: 0, Subject: "s", Body: "b"}}},
		},
		{
			name: "empty_messages",
			req:  StageSeriesRequest{SeriesKey: "k", To: []string{"dev@kernel.org"}},
		},
		{
			name: "duplicate_index",
			req: StageSeriesRequest{
				SeriesKey: "k",
				To:        []string{"dev@kernel.org"},
				Messages: []StageMessageInput{
					{Index: 0, Subject: "s1", Body: "b1"},
					{Index: 0, Subject: "s2", Body: "b2"},
				},
			},
		},
		{
			name: "cover_letter_nonzero_index",
			req: StageSeriesRequest{
				SeriesKey: "k",
				To:        []string{"dev@kernel.org"},
				Messages: []StageMessageInput{
					{Index: 1, IsCoverLetter: true, Subject: "s1", Body: "b1"},
				},
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := mgr.StageSeries(tc.req)
			var valErr *StageValidationError
			if !errors.As(err, &valErr) {
				t.Errorf("StageSeries(%s) err = %T (%v), want *StageValidationError", tc.name, err, err)
			}
		})
	}

	var nilMgr *Manager
	if _, err := nilMgr.StageSeries(StageSeriesRequest{SeriesKey: "k", To: []string{"dev@kernel.org"}}); err == nil {
		t.Error("(*Manager)(nil).StageSeries error = nil, want storage error")
	}
	uninit := NewManager(config.NewDefaultConfig(), &database.Database{}, nil, nil, nil)
	if _, err := uninit.StageSeries(StageSeriesRequest{SeriesKey: "k", To: []string{"dev@kernel.org"}}); err == nil {
		t.Error("uninit.StageSeries error = nil, want storage error")
	}
}
