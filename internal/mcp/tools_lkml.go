package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"undined-go/internal/service"
	"undined-go/internal/storage/database"
)

func (s *Server) toolImportPatchSeriesB4(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	msgIDOrURL := getString(args, "message_id_or_url")

	if s.B4 == nil {
		durMs := time.Since(t0).Seconds() * 1000.0
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: import_patch_series_b4(%q) -> ERROR: b4 runner not initialized (%.1fms)", msgIDOrURL, durMs))
		return map[string]interface{}{
			"success":    false,
			"message_id": msgIDOrURL,
			"error":      "b4 runner not initialized",
		}, nil
	}

	ids, err := s.B4.ImportThread(msgIDOrURL)
	durMs := time.Since(t0).Seconds() * 1000.0
	if err != nil {
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: import_patch_series_b4(%q) -> ERROR: %v (%.1fms)", msgIDOrURL, err, durMs))
		return map[string]interface{}{
			"success":    false,
			"message_id": msgIDOrURL,
			"error":      err.Error(),
		}, nil
	}

	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: import_patch_series_b4(%q) -> SUCCESS (imported %d messages) (%.1fms)", msgIDOrURL, len(ids), durMs))
	return map[string]interface{}{
		"success":        true,
		"message_id":     msgIDOrURL,
		"imported_count": len(ids),
		"indexed_ids":    ids,
	}, nil
}

func (s *Server) toolGetPatchworkPatchInfo(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	msgID := getString(args, "message_id")

	if s.Patchwork == nil {
		return map[string]interface{}{"error": "Patchwork client not configured"}, nil
	}

	res, err := s.Patchwork.GetPatchInfo(msgID, "")
	durMs := time.Since(t0).Seconds() * 1000.0
	if err != nil {
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: get_patchwork_patch_info(message_id=%q) -> ERROR: %v (%.1fms)", msgID, err, durMs))
		return map[string]interface{}{"error": err.Error()}, nil
	}

	if res == nil {
		res = map[string]interface{}{
			"found": false,
			"msgid": msgID,
		}
	}

	state, _ := res["state"].(string)
	delegated, _ := res["is_delegated_to_me"].(bool)
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: get_patchwork_patch_info(message_id=%q) -> state=%q, delegated=%v (%.1fms)",
		msgID, state, delegated, durMs))

	return res, nil
}

func (s *Server) toolListMyDelegatedPatches(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	state := getStringPtr(args, "state")
	project := getStringPtr(args, "project")
	limit := getInt(args, "limit", 20)
	fallbackEmail := ""
	if s.Config != nil {
		fallbackEmail = s.Config.SMTP.FromEmail
	}

	if s.Patchwork == nil {
		return []map[string]interface{}{}, nil
	}

	var states []string
	if state != nil && *state != "" {
		for _, st := range strings.Split(*state, ",") {
			if clean := strings.TrimSpace(st); clean != "" {
				states = append(states, clean)
			}
		}
	}
	proj := ""
	if project != nil {
		proj = *project
	}

	res, err := s.Patchwork.ListMyPatches(states, proj, limit, fallbackEmail)
	durMs := time.Since(t0).Seconds() * 1000.0
	if err != nil {
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: list_my_delegated_patches() -> ERROR: %v (%.1fms)", err, durMs))
		return []map[string]interface{}{}, nil
	}

	stateDisp := "None"
	if state != nil {
		stateDisp = fmt.Sprintf("%q", *state)
	}
	projDisp := "None"
	if project != nil {
		projDisp = fmt.Sprintf("%q", *project)
	}
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: list_my_delegated_patches(state=%s, project=%s, limit=%d) -> %d patches (%.1fms)",
		stateDisp, projDisp, limit, len(res), durMs))

	return res, nil
}

func (s *Server) toolUpdatePatchworkPatch(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	patchID := getInt(args, "patch_id", 0)
	state := getStringPtr(args, "state")
	delegateToMe := getBool(args, "delegate_to_me", false)
	fallbackEmail := ""
	if s.Config != nil {
		fallbackEmail = s.Config.SMTP.FromEmail
	}

	if s.Patchwork == nil {
		return map[string]interface{}{"error": "Patchwork client not configured"}, nil
	}

	var res map[string]any
	var err error

	if delegateToMe {
		res, err = s.Patchwork.DelegateToMe(patchID, fallbackEmail)
	} else if state != nil {
		res, err = s.Patchwork.UpdatePatch(patchID, map[string]any{"state": *state})
	} else {
		res = map[string]any{"error": "Must specify either state or delegate_to_me=True"}
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	if err != nil {
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: update_patchwork_patch(patch_id=%d) -> ERROR: %v (%.1fms)", patchID, err, durMs))
		return map[string]interface{}{"error": err.Error()}, nil
	}

	stateDisp := "None"
	if state != nil {
		stateDisp = fmt.Sprintf("%q", *state)
	}
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: update_patchwork_patch(patch_id=%d, state=%s, delegate_to_me=%v) -> result=%v (%.1fms)",
		patchID, stateDisp, delegateToMe, res != nil, durMs))

	return res, nil
}

func (s *Server) toolPostReviewComment(toolName string, args map[string]interface{}) (interface{}, error) {
	t0 := time.Now()
	msgID := getString(args, "message_id")
	targetMsgID := getString(args, "target_message_id")
	target := getString(args, "target")
	comment := getString(args, "comment")
	side := getString(args, "side")
	statePtr := getStringPtr(args, "state")

	effectiveMsgID := strings.TrimSpace(msgID)
	if effectiveMsgID == "" {
		effectiveMsgID = strings.TrimSpace(targetMsgID)
	}

	if effectiveMsgID == "" {
		s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: %s() -> REJECTED (Message ID cannot be empty)", toolName))
		return map[string]interface{}{"success": false, "error": "Message ID cannot be empty"}, nil
	}

	state := ""
	if statePtr != nil {
		state = *statePtr
	}

	var orig *database.Message
	commentsSvc := s.commentService()
	if s.DB != nil {
		var resolveErr error
		orig, resolveErr = s.resolveMessage(effectiveMsgID)
		if resolveErr != nil && !errors.Is(resolveErr, service.ErrMessageNotFound) {
			return nil, resolveErr
		}
	}

	res, err := commentsSvc.PostReviewComment(orig, service.PostReviewCommentInput{
		RequestedMessageID: effectiveMsgID,
		Target:             target,
		Comment:            comment,
		Side:               side,
		State:              state,
	})
	if err != nil {
		var valErr *service.CommentValidationError
		if errors.As(err, &valErr) {
			durMs := time.Since(t0).Seconds() * 1000.0
			s.writeAccessLog("WARNING", fmt.Sprintf("MCP access: %s(%q, target=%q) -> REJECTED (%s) (%.1fms)",
				toolName, effectiveMsgID, target, valErr.Reason, durMs))
			return map[string]interface{}{"success": false, "error": valErr.Message}, nil
		}
		if errors.Is(err, service.ErrDatabaseNotInitialized) {
			return map[string]interface{}{"success": false, "error": "Database not initialized"}, nil
		}
		return nil, err
	}

	durMs := time.Since(t0).Seconds() * 1000.0
	s.writeAccessLog("INFO", fmt.Sprintf("MCP access: %s(%q, target=%s:%d, side=%q) -> SUCCESS (comment_id=%d, mapped=%v, state=%q) (%.1fms)",
		toolName, effectiveMsgID, res.File, res.LineNo, res.Side, res.Comment.ID, res.Mapped, res.Comment.State, durMs))

	return map[string]interface{}{
		"success":    true,
		"comment_id": res.Comment.ID,
		"message_id": res.MessageID,
		"file":       res.File,
		"line_no":    res.LineNo,
		"side":       res.Side,
		"comment":    res.Text,
		"mapped":     res.Mapped,
	}, nil
}
