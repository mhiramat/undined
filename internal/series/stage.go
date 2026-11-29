package series

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"undined-go/internal/constants"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/mailstore"
)

// StageValidationError indicates caller-supplied patch series staging parameters
// failed validation or conflict checks.
type StageValidationError struct {
	Reason  string
	Message string
}

// Error implements the error interface.
func (e *StageValidationError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// StageMessageInput represents one patch or cover-letter message to stage in a series.
type StageMessageInput struct {
	Index         int
	IsCoverLetter bool
	Subject       string
	Body          string
	CommitSHA     string
	ExtraTo       []string
	ExtraCc       []string
}

// StageSeriesRequest specifies parameters for staging a linked patch series into Drafts.
type StageSeriesRequest struct {
	SeriesKey       string
	Branch          string
	Version         int
	To              []string
	Cc              []string
	InReplyTo       string
	BaseCommit      string
	ReplaceExisting bool
	Messages        []StageMessageInput
}

// StagedItemResult describes one staged draft item within a staged series.
type StagedItemResult struct {
	Index     int    `json:"index"`
	DraftID   string `json:"draft_id"`
	MessageID string `json:"message_id"`
	Status    string `json:"status"`
}

// StageSeriesResult summarizes a newly staged patch series draft queue.
type StageSeriesResult struct {
	SeriesID      string
	SeriesKey     string
	MessageCount  int
	RootMessageID string
	Items         []StagedItemResult
}

func generateSeriesID() string {
	b := make([]byte, 8)
	// crypto/rand.Read never returns an error on supported platforms (Go 1.24+).
	_, _ = rand.Read(b)
	return fmt.Sprintf("ser_%x%s", time.Now().UTC().UnixMilli(), hex.EncodeToString(b))
}

func (m *Manager) fromEmailAddress() string {
	if m != nil && m.Config != nil && strings.TrimSpace(m.Config.SMTP.FromEmail) != "" {
		return strings.TrimSpace(m.Config.SMTP.FromEmail)
	}
	return constants.DefaultFromEmail
}

func normalizeStageMessages(raw []StageMessageInput) ([]StageMessageInput, error) {
	if len(raw) == 0 {
		msg := "messages is required and must contain at least one message"
		return nil, &StageValidationError{Reason: msg, Message: msg}
	}

	parsed := make([]StageMessageInput, 0, len(raw))
	seenIdx := make(map[int]struct{}, len(raw))
	for i, item := range raw {
		if item.Index < 0 {
			msg := fmt.Sprintf("messages[%d].index must be a non-negative integer", i)
			return nil, &StageValidationError{Reason: msg, Message: msg}
		}
		if _, dup := seenIdx[item.Index]; dup {
			msg := fmt.Sprintf("duplicate message index %d", item.Index)
			return nil, &StageValidationError{Reason: msg, Message: msg}
		}
		seenIdx[item.Index] = struct{}{}

		if item.IsCoverLetter && item.Index != 0 {
			msg := fmt.Sprintf("messages[%d]: is_cover_letter may only be true when index is 0", i)
			return nil, &StageValidationError{Reason: msg, Message: msg}
		}

		subj := strings.TrimSpace(item.Subject)
		if subj == "" {
			msg := fmt.Sprintf("messages[%d].subject is required", i)
			return nil, &StageValidationError{Reason: msg, Message: msg}
		}
		if strings.TrimSpace(item.Body) == "" {
			msg := fmt.Sprintf("messages[%d].body is required", i)
			return nil, &StageValidationError{Reason: msg, Message: msg}
		}

		parsed = append(parsed, StageMessageInput{
			Index:         item.Index,
			IsCoverLetter: item.IsCoverLetter,
			Subject:       subj,
			Body:          item.Body,
			CommitSHA:     strings.TrimSpace(item.CommitSHA),
			ExtraTo:       mergeUniqueAddrs(item.ExtraTo),
			ExtraCc:       mergeUniqueAddrs(item.ExtraCc),
		})
	}

	sort.Slice(parsed, func(i, j int) bool {
		return parsed[i].Index < parsed[j].Index
	})
	return parsed, nil
}

// StageSeries validates, constructs, stores in Maildir Drafts, and indexes in SQLite
// a linked patch series draft queue ready for human review and sequential sending.
// It never initiates SMTP transport.
func (m *Manager) StageSeries(req StageSeriesRequest) (*StageSeriesResult, error) {
	if m == nil || m.DB == nil || m.DB.DB == nil || m.Maildir == nil {
		return nil, fmt.Errorf("storage not initialized")
	}

	seriesKey := strings.TrimSpace(req.SeriesKey)
	if seriesKey == "" {
		msg := "series_key is required"
		return nil, &StageValidationError{Reason: msg, Message: msg}
	}

	toAddrs := mergeUniqueAddrs(req.To)
	if len(toAddrs) == 0 {
		msg := "to is required and must contain at least one recipient"
		return nil, &StageValidationError{Reason: msg, Message: msg}
	}
	ccAddrs := mergeUniqueAddrs(req.Cc)

	version := req.Version
	if version <= 0 {
		version = 1
	}

	parsedMsgs, err := normalizeStageMessages(req.Messages)
	if err != nil {
		return nil, err
	}

	// Serialize concurrent StageSeries calls targeting the same seriesKey.
	if err := m.acquireStagingKey(seriesKey); err != nil {
		return nil, err
	}
	defer m.releaseStagingKey(seriesKey)

	existing, err := m.DB.GetPatchSeriesDraftByKey(seriesKey)
	if err != nil {
		return nil, fmt.Errorf("lookup existing series %q: %w", seriesKey, err)
	}
	if existing != nil {
		if !req.ReplaceExisting {
			msg := fmt.Sprintf("unsent series draft with series_key %q already exists (set replace_existing=true to replace)", seriesKey)
			return nil, &StageValidationError{Reason: "duplicate series_key", Message: msg}
		}
		if err := m.acquireMutation(existing.SeriesID); err != nil {
			return nil, err
		}
		defer m.releaseMutation(existing.SeriesID)

		// Re-fetch under mutation lock so status/items are never stale against concurrent edits/sends.
		fresh, getErr := m.DB.GetPatchSeriesDraft(existing.SeriesID)
		if getErr != nil {
			return nil, fmt.Errorf("reload existing series %q: %w", seriesKey, getErr)
		}
		if fresh != nil {
			hasSent, err := m.DB.HasAnySentItem(fresh.SeriesID)
			if err != nil {
				return nil, fmt.Errorf("check sent status for series %q: %w", seriesKey, err)
			}
			if hasSent || fresh.Status == database.SeriesStatusSent || fresh.Status == database.SeriesStatusSending {
				msg := fmt.Sprintf("cannot replace series %q: one or more messages have already been sent", seriesKey)
				return nil, &StageValidationError{Reason: "already sent", Message: msg}
			}
			if err := m.deleteSeriesDraftItemsAndRecord(fresh); err != nil {
				return nil, fmt.Errorf("replace existing series %q: %w", seriesKey, err)
			}
		}
	}

	if err := m.Maildir.EnsureFolder(constants.FolderDrafts); err != nil {
		return nil, fmt.Errorf("ensure Drafts folder: %w", err)
	}
	draftFolder, err := m.DB.GetOrCreateFolder(constants.FolderDrafts, false)
	if err != nil {
		return nil, fmt.Errorf("get Drafts folder: %w", err)
	}

	seriesID := generateSeriesID()
	now := time.Now().UTC()
	token := smtp.RandomSeriesToken()
	fromEmail := m.fromEmailAddress()
	totalCount := len(parsedMsgs)
	inReplyTo := strings.TrimSpace(req.InReplyTo)
	ms := mailstore.New(m.DB, m.Maildir)

	seriesRecord := &database.PatchSeriesDraft{
		SeriesID:     seriesID,
		SeriesKey:    seriesKey,
		Branch:       strings.TrimSpace(req.Branch),
		Version:      version,
		BaseCommit:   strings.TrimSpace(req.BaseCommit),
		ToAddrs:      toAddrs,
		CcAddrs:      ccAddrs,
		InReplyTo:    inReplyTo,
		Status:       database.SeriesStatusDraft,
		SendDelaySec: database.DefaultSeriesSendDelaySec,
		CreatedAt:    now.Format(time.RFC3339),
		UpdatedAt:    now.Format(time.RFC3339),
	}

	type stagedFile struct {
		dbID int64
		path string
	}
	stagedFiles := make([]stagedFile, 0, totalCount)
	cleanupStaged := func() {
		for _, sf := range stagedFiles {
			// Best-effort rollback cleanup on partial staging failure.
			_ = os.Remove(sf.path)
			_ = m.DB.DeleteMessage(sf.dbID)
		}
	}

	dbItems := make([]*database.PatchSeriesItem, 0, totalCount)
	respItems := make([]StagedItemResult, 0, totalCount)
	rootMsgID := ""

	for i, msgInput := range parsedMsgs {
		rfcMsgID := smtp.GenerateGitSendEmailMessageID(now, token, i+1, fromEmail)
		item := &database.PatchSeriesItem{
			SeriesID:      seriesID,
			SeqIndex:      msgInput.Index,
			IsCoverLetter: msgInput.IsCoverLetter,
			RFCMessageID:  rfcMsgID,
			Subject:       msgInput.Subject,
			CommitSHA:     msgInput.CommitSHA,
			ExtraTo:       msgInput.ExtraTo,
			ExtraCc:       msgInput.ExtraCc,
			Status:        database.SeriesItemStatusDraft,
		}
		if i == 0 {
			rootMsgID = rfcMsgID
		}

		rawMsg, builtMsgID := m.buildItemRawEmailWithMeta(
			seriesRecord,
			item,
			rootMsgID,
			totalCount,
			msgInput.Body,
			true,
			now.Add(time.Duration(i)*time.Second),
		)
		if i == 0 {
			rootMsgID = builtMsgID
		}
		item.RFCMessageID = builtMsgID

		savedPath, err := m.Maildir.AddMessage(constants.FolderDrafts, []byte(rawMsg), constants.FlagDraft)
		if err != nil {
			cleanupStaged()
			return nil, fmt.Errorf("write series item %d to Maildir: %w", msgInput.Index, err)
		}

		dbID, err := ms.IndexEmailFile(draftFolder.ID, savedPath)
		if err != nil {
			// Best-effort cleanup of Maildir file when DB indexing fails.
			_ = os.Remove(savedPath)
			cleanupStaged()
			return nil, fmt.Errorf("index series item %d: %w", msgInput.Index, err)
		}
		stagedFiles = append(stagedFiles, stagedFile{dbID: dbID, path: savedPath})

		draftID := strconv.FormatInt(dbID, 10)
		item.DraftMsgID = draftID
		dbItems = append(dbItems, item)
		respItems = append(respItems, StagedItemResult{
			Index:     msgInput.Index,
			DraftID:   draftID,
			MessageID: builtMsgID,
			Status:    database.SeriesItemStatusDraft,
		})
	}

	if err := m.DB.CreatePatchSeriesDraft(seriesRecord, dbItems); err != nil {
		cleanupStaged()
		return nil, fmt.Errorf("save series draft metadata: %w", err)
	}

	m.publishEvent("series_draft_updated", map[string]any{
		"series_id":       seriesID,
		"series_key":      seriesKey,
		"message_count":   len(dbItems),
		"root_message_id": rootMsgID,
		"status":          database.SeriesStatusDraft,
	})

	return &StageSeriesResult{
		SeriesID:      seriesID,
		SeriesKey:     seriesKey,
		MessageCount:  len(dbItems),
		RootMessageID: rootMsgID,
		Items:         respItems,
	}, nil
}
