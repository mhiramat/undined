package mcp

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"undined-go/internal/series"
)

func parseStageMessageInputs(raw []interface{}) ([]series.StageMessageInput, error) {
	if raw == nil {
		return nil, nil
	}
	parsed := make([]series.StageMessageInput, 0, len(raw))
	for i, item := range raw {
		m, ok := item.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("messages[%d] must be an object", i)
		}
		parsed = append(parsed, series.StageMessageInput{
			Index:         getInt(m, "index", -1),
			IsCoverLetter: getBool(m, "is_cover_letter", false),
			Subject:       getString(m, "subject"),
			Body:          getString(m, "body"),
			CommitSHA:     getString(m, "commit_sha"),
			ExtraTo:       getStringSlice(m, "extra_to"),
			ExtraCc:       getStringSlice(m, "extra_cc"),
		})
	}
	return parsed, nil
}

func (s *Server) toolStagePatchSeries(args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	if s.DB == nil || s.Maildir == nil {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: stage_patch_series() -> REJECTED (Storage not initialized) (%.1fms)", durMs))
		return nil, fmt.Errorf("storage not initialized")
	}

	seriesKey := strings.TrimSpace(getString(args, "series_key"))
	branch := strings.TrimSpace(getString(args, "branch"))
	version := getInt(args, "version", 1)
	toAddrs := getStringSlice(args, "to")
	ccAddrs := getStringSlice(args, "cc")
	inReplyTo := strings.TrimSpace(getString(args, "in_reply_to"))
	baseCommit := strings.TrimSpace(getString(args, "base_commit"))
	replaceExisting := getBool(args, "replace_existing", false)
	rawMessages := getSlice(args, "messages")

	parsedMsgs, err := parseStageMessageInputs(rawMessages)
	if err != nil {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: stage_patch_series(series_key=%q) -> REJECTED (%v) (%.1fms)", seriesKey, err, durMs))
		return nil, err
	}

	res, err := s.seriesManager().StageSeries(series.StageSeriesRequest{
		SeriesKey:       seriesKey,
		Branch:          branch,
		Version:         version,
		To:              toAddrs,
		Cc:              ccAddrs,
		InReplyTo:       inReplyTo,
		BaseCommit:      baseCommit,
		ReplaceExisting: replaceExisting,
		Messages:        parsedMsgs,
	})
	if err != nil {
		var valErr *series.StageValidationError
		if errors.As(err, &valErr) {
			durMs := time.Since(t0).Seconds() * 1000.0
			s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: stage_patch_series(series_key=%q) -> REJECTED (%s) (%.1fms)", seriesKey, valErr.Reason, durMs))
			return nil, errors.New(valErr.Message)
		}
		return nil, err
	}

	respItems := make([]map[string]interface{}, 0, len(res.Items))
	for _, it := range res.Items {
		respItems = append(respItems, map[string]interface{}{
			"index":      it.Index,
			"draft_id":   it.DraftID,
			"message_id": it.MessageID,
			"status":     it.Status,
		})
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: stage_patch_series(series_key=%q, count=%d) -> SUCCESS (series_id=%s, root=%q) (%.1fms)",
		res.SeriesKey, res.MessageCount, res.SeriesID, res.RootMessageID, durMs))

	return map[string]interface{}{
		"series_id":       res.SeriesID,
		"series_key":      res.SeriesKey,
		"message_count":   res.MessageCount,
		"root_message_id": res.RootMessageID,
		"items":           respItems,
		"web_url":         s.buildWebURL("/#series/" + res.SeriesID),
	}, nil
}
