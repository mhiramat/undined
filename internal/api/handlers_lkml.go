package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"undined-go/internal/bridge"
	"undined-go/internal/lkml/quote"
	"undined-go/internal/service"
)

func (s *Server) draftService() *service.DraftService {
	if s.Drafts != nil {
		return s.Drafts
	}
	return service.NewDraftService(
		s.Config,
		s.DB,
		s.Maildir,
		nil,
		s.SMTP,
		s.messageService(),
		s.commentService(),
		service.NewEventPublisher(s.Events),
	)
}

func (s *Server) handleB4Import(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MessageID string `json:"message_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MessageID == "" {
		http.Error(w, "message_id is required", http.StatusBadRequest)
		return
	}

	if s.B4 == nil {
		http.Error(w, "b4 runner not configured", http.StatusInternalServerError)
		return
	}

	res, err := s.B4.ImportThread(body.MessageID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if s.Events != nil && len(res) > 0 {
		s.Events.Publish("thread.hydrated", map[string]any{
			"root_message_id": body.MessageID,
			"imported_count":  len(res),
			"timestamp":       time.Now().Unix(),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":        true,
		"message_id":     body.MessageID,
		"imported_count": len(res),
		"indexed_ids":    res,
	})
}

func (s *Server) handleB4Apply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MessageID     string `json:"message_id"`
		TargetGitRepo string `json:"target_git_repo"`
		BranchName    string `json:"branch_name"`
		BaseCommit    string `json:"base_commit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MessageID == "" {
		http.Error(w, "message_id is required", http.StatusBadRequest)
		return
	}

	if s.B4 == nil {
		http.Error(w, "b4 runner not configured", http.StatusInternalServerError)
		return
	}

	res, err := s.B4.ApplyPatch(body.MessageID, body.TargetGitRepo, body.BranchName, body.BaseCommit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if s.Events != nil && res != nil {
		s.Events.Publish("patch.applied", map[string]any{
			"message_id":  body.MessageID,
			"target_repo": body.TargetGitRepo,
			"branch":      body.BranchName,
			"success":     res.Success,
			"error":       res.Stderr,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Server) handleB4Abort(w http.ResponseWriter, r *http.Request) {
	if s.B4 == nil {
		http.Error(w, "b4 runner not configured", http.StatusInternalServerError)
		return
	}

	var body struct {
		TargetGitRepo  string `json:"target_git_repo"`
		BranchName     string `json:"branch_name"`
		BaseCommit     string `json:"base_commit"`
		OriginalBranch string `json:"original_branch"`
		HeadBefore     string `json:"head_before"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	res, err := s.B4.AbortApply(body.TargetGitRepo, body.BranchName, body.BaseCommit, body.OriginalBranch, body.HeadBefore)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if s.Events != nil && res != nil {
		s.Events.Publish("patch.applied", map[string]any{
			"message_id":  "",
			"target_repo": body.TargetGitRepo,
			"branch":      body.BranchName,
			"success":     false,
			"action":      "aborted",
			"error":       res.Error,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Server) handleReviewTrigger(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MessageID string `json:"message_id"`
		CommitID  string `json:"commit_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MessageID == "" {
		http.Error(w, "message_id is required", http.StatusBadRequest)
		return
	}

	if s.Review == nil {
		http.Error(w, "review runner not configured", http.StatusInternalServerError)
		return
	}

	res, err := s.Review.TriggerReview(body.MessageID, body.CommitID)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"detail": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Server) handleReviewStatus(w http.ResponseWriter, r *http.Request) {
	if s.Review == nil {
		http.Error(w, "review runner not configured", http.StatusInternalServerError)
		return
	}

	st := s.Review.GetStatus()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(st)
}

func (s *Server) handleReviewCancel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MessageID string `json:"message_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	targetID := body.MessageID
	if targetID == "" {
		targetID = r.URL.Query().Get("message_id")
	}

	if s.Review == nil {
		http.Error(w, "review runner not configured", http.StatusInternalServerError)
		return
	}

	cancelled := s.Review.CancelReview(targetID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":    true,
		"status":     "ok",
		"cancelled":  cancelled,
		"message_id": targetID,
	})
}

func (s *Server) handlePreviewQuote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MessageID      string             `json:"message_id"`
		GeneralComment string             `json:"general_comment"`
		Notes          []quote.InlineNote `json:"notes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	quoteText, err := s.draftService().PreviewQuote(service.PreviewQuoteRequest{
		MessageID:      body.MessageID,
		GeneralComment: body.GeneralComment,
		Notes:          body.Notes,
	})
	if err != nil {
		if errors.Is(err, service.ErrMessageNotFound) || errors.Is(err, service.ErrEmptyMessageID) {
			http.Error(w, "Message not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"quote_text": quoteText,
		"body":       quoteText,
		"quote":      quoteText,
	})
}

func (s *Server) handleOpenEditor(w http.ResponseWriter, r *http.Request) {
	var req bridge.OpenEditorRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request payload", http.StatusBadRequest)
		return
	}

	if s.Launcher == nil {
		http.Error(w, "Editor launcher not configured", http.StatusInternalServerError)
		return
	}

	res, err := s.Launcher.Launch(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// maxComposerRequestBodyBytes caps JSON composer payloads (~25 MiB attachments with base64 overhead + body).
const maxComposerRequestBodyBytes = 40 << 20

func writeComposerDetailError(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": false,
		"detail":  detail,
	})
}

func (s *Server) handleSaveDraft(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxComposerRequestBodyBytes)
	var body struct {
		ToAddr      string                            `json:"to_addr"`
		To          string                            `json:"to"`
		Subject     string                            `json:"subject"`
		BodyText    string                            `json:"body_text"`
		Body        string                            `json:"body"`
		CcAddr      string                            `json:"cc_addr"`
		Cc          string                            `json:"cc"`
		InReplyTo   string                            `json:"in_reply_to"`
		References  string                            `json:"references"`
		CustomFrom  string                            `json:"custom_from"`
		DraftID     int64                             `json:"draft_id"`
		Attachments []service.ComposerAttachmentInput `json:"attachments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid draft payload", http.StatusBadRequest)
		return
	}

	toAddr := body.ToAddr
	if toAddr == "" {
		toAddr = body.To
	}
	bodyText := body.BodyText
	if bodyText == "" {
		bodyText = body.Body
	}
	ccAddr := body.CcAddr
	if ccAddr == "" {
		ccAddr = body.Cc
	}

	res, err := s.draftService().SaveDraft(service.SaveDraftRequest{
		To:          toAddr,
		Subject:     body.Subject,
		Body:        bodyText,
		Cc:          ccAddr,
		InReplyTo:   body.InReplyTo,
		References:  body.References,
		CustomFrom:  body.CustomFrom,
		DraftID:     body.DraftID,
		Attachments: body.Attachments,
	})
	if err != nil {
		var badReq *service.ComposerBadRequestError
		if errors.As(err, &badReq) {
			writeComposerDetailError(w, http.StatusBadRequest, badReq.Message)
			return
		}
		if errors.Is(err, service.ErrStorageNotConfigured) {
			http.Error(w, "Storage not configured", http.StatusInternalServerError)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":     true,
		"status":      "ok",
		"message_id":  res.MessageID,
		"db_id":       res.DBID,
		"file_path":   res.FilePath,
		"attachments": res.Attachments,
	})
}

func (s *Server) handleSMTPSend(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxComposerRequestBodyBytes)
	var body struct {
		ToAddr      string                            `json:"to_addr"`
		To          string                            `json:"to"`
		CcAddr      string                            `json:"cc_addr"`
		Cc          string                            `json:"cc"`
		Subject     string                            `json:"subject"`
		BodyText    string                            `json:"body_text"`
		Body        string                            `json:"body"`
		InReplyTo   string                            `json:"in_reply_to"`
		References  string                            `json:"references"`
		OrigMsgID   any                               `json:"orig_msg_id"`
		DraftID     int64                             `json:"draft_id"`
		Attachments []service.ComposerAttachmentInput `json:"attachments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid send payload", http.StatusBadRequest)
		return
	}

	toAddr := body.ToAddr
	if toAddr == "" {
		toAddr = body.To
	}
	bodyText := body.BodyText
	if bodyText == "" {
		bodyText = body.Body
	}
	ccAddr := body.CcAddr
	if ccAddr == "" {
		ccAddr = body.Cc
	}

	var origRefStr string
	switch v := body.OrigMsgID.(type) {
	case string:
		origRefStr = strings.TrimSpace(v)
	case float64:
		if v > 0 {
			origRefStr = strconv.FormatFloat(v, 'f', 0, 64)
		}
	}

	res, err := s.draftService().SendMessage(service.SendMessageRequest{
		To:          toAddr,
		Cc:          ccAddr,
		Subject:     body.Subject,
		Body:        bodyText,
		InReplyTo:   body.InReplyTo,
		References:  body.References,
		OrigMsgID:   origRefStr,
		DraftID:     body.DraftID,
		Attachments: body.Attachments,
	})
	if err != nil {
		var badReq *service.ComposerBadRequestError
		if errors.As(err, &badReq) {
			writeComposerDetailError(w, http.StatusBadRequest, badReq.Message)
			return
		}
		if errors.Is(err, service.ErrSMTPNotConfigured) {
			http.Error(w, "SMTP client not configured", http.StatusInternalServerError)
			return
		}
		writeComposerDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": res.Success,
		"message": res.Message,
	})
}
