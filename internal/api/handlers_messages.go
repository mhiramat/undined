package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"undined-go/internal/constants"
	"undined-go/internal/lkml/patch"
	"undined-go/internal/service"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/parser"
)

func (s *Server) commentService() *service.CommentService {
	if s.Comments != nil {
		return s.Comments
	}
	return service.NewCommentService(s.DB, service.NewEventPublisher(s.Events))
}

func (s *Server) messageService() *service.MessageService {
	if s.Messages != nil {
		return s.Messages
	}
	return service.NewMessageService(s.Config, s.DB, s.Maildir, s.IMAP, service.NewLiveIMAPSyncer(s.IMAP), service.NewEventPublisher(s.Events))
}

func (s *Server) resolveMessage(idOrMsgID string) (*database.Message, error) {
	return s.messageService().ResolveMessageURLOrID(idOrMsgID)
}

func (s *Server) ensureMessageHydrated(msg *database.Message) *database.Message {
	return s.messageService().EnsureHydrated(msg)
}

func (s *Server) attachTagInfo(m *database.Message) {
	s.messageService().AttachTagInfo(m)
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	if msgID := r.URL.Query().Get("msgid"); msgID != "" {
		msg, err := s.resolveMessage(msgID)
		if err != nil || msg == nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]*database.Message{})
			return
		}
		s.attachTagInfo(msg)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]*database.Message{msg})
		return
	}

	var folderID *int64
	if fStr := r.URL.Query().Get("folder_id"); fStr != "" {
		if id, err := strconv.ParseInt(fStr, 10, 64); err == nil {
			folderID = &id
		}
	}

	limit := 0
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if l, err := strconv.Atoi(lStr); err == nil && l > 0 {
			limit = l
		}
	}

	offset := 0
	if oStr := r.URL.Query().Get("offset"); oStr != "" {
		if o, err := strconv.Atoi(oStr); err == nil && o >= 0 {
			offset = o
		}
	}

	threaded := true
	if r.URL.Query().Get("threaded") == "false" {
		threaded = false
	}

	sortBy := r.URL.Query().Get("sort_by")
	if sortBy == "" {
		sortBy = "date"
	}

	sortOrder := r.URL.Query().Get("sort_order")
	if sortOrder == "" {
		sortOrder = "desc"
	}

	msgs, err := s.messageService().ListMessages(folderID, limit, offset, sortBy, sortOrder, threaded)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(msgs)
}

func (s *Server) handleGetMessageDetail(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	msg, err := s.resolveMessage(idParam)
	if err != nil || msg == nil {
		http.Error(w, "Message not found", http.StatusNotFound)
		return
	}

	// Auto-hydrate if file is missing but IMAP UID is known
	msg = s.ensureMessageHydrated(msg)

	s.attachTagInfo(msg)

	isAIReview := msg.IsAIReview || msg.FolderName == constants.FolderAIReviews || msg.FromName == "AI review"
	var reviewedMsg *database.ReviewedMessage

	// Parse diff if message is a patch or contains inline diff and not an AI review
	var parsedDiff *patch.ParsedEmailDiff
	if !isAIReview && msg.BodyPlain != "" && (msg.IsPatch || strings.Contains(msg.BodyPlain, "diff --git") || strings.Contains(msg.BodyPlain, "--- a/")) {
		parsedDiff = patch.Parse(msg.BodyPlain)
		if parsedDiff != nil && !parsedDiff.IsPatch && msg.IsPatch {
			msg.IsPatch = false
			_ = s.DB.SetMessageIsPatch(msg.ID, false)
		} else if parsedDiff != nil && parsedDiff.IsPatch && !msg.IsPatch {
			msg.IsPatch = true
			_ = s.DB.SetMessageIsPatch(msg.ID, true)
		}
	}

	// Fetch inline comments; gracefully fall back to an empty slice on DB read error so message detail still renders.
	var comments []*database.PatchComment
	if !isAIReview && msg.MessageID != "" {
		comments, _ = s.commentService().ListComments(msg.MessageID, "")
	}
	if comments == nil {
		comments = make([]*database.PatchComment, 0)
	}

	// Fetch review commit ID
	revCommit := msg.ReviewCommitID
	if revCommit == "" && msg.MessageID != "" {
		revCommit, _ = s.DB.GetReviewCommit(msg.MessageID)
	}

	// Fetch parent info
	var missingParent bool
	var primaryParentID string
	var parentInfo *database.ParentInfo
	var aiReviewMsg *database.ReviewedMessage
	var baseCommit string
	if parsedDiff != nil && parsedDiff.BaseCommit != "" {
		baseCommit = parsedDiff.BaseCommit
	} else if !isAIReview && msg.BodyPlain != "" {
		baseCommit = patch.ExtractBaseCommit(msg.BodyPlain)
	}
	if !isAIReview {
		missingParent, primaryParentID, parentInfo = s.DB.FindParentInfo(msg.InReplyTo, msg.ReferencesHeader, &msg.FolderID, msg.MessageID)
		if baseCommit == "" && primaryParentID != "" {
			if parentMsg, err := s.DB.GetMessageByMsgID(primaryParentID); err == nil && parentMsg != nil && parentMsg.BodyPlain != "" {
				baseCommit = patch.ExtractBaseCommit(parentMsg.BodyPlain)
			}
		}
		if parsedDiff != nil && parsedDiff.BaseCommit == "" && baseCommit != "" {
			parsedDiff.BaseCommit = baseCommit
		}
		if aiRev, err := s.DB.FindAIReviewMessage(msg); err == nil && aiRev != nil {
			aiReviewMsg = aiRev
			msg.AIReviewMessage = aiRev
			msg.HasAIReview = true
		}
		// If DB doesn't have it yet, check if review runner has active/queued job with ReviewDBID
		if aiReviewMsg == nil && s.Review != nil {
			st := s.Review.GetStatus()
			cleanMid := parser.CleanMsgID(msg.MessageID)
			matches := func(jMsgID, jCommitID string, revDBID *int64) *database.ReviewedMessage {
				cMid := parser.CleanMsgID(jMsgID)
				if (cleanMid != "" && cMid == cleanMid) || (revCommit != "" && jCommitID == revCommit) {
					if revDBID != nil && *revDBID > 0 {
						if revM, _ := s.DB.GetMessageByID(*revDBID); revM != nil {
							return &database.ReviewedMessage{
								ID:         revM.ID,
								MessageID:  revM.MessageID,
								FolderID:   revM.FolderID,
								FolderName: constants.FolderAIReviews,
								Subject:    revM.Subject,
								CommitID:   jCommitID,
							}
						}
					}
				}
				return nil
			}
			if st.ActiveMessageID != "" || st.ActiveCommitID != "" {
				aiReviewMsg = matches(st.ActiveMessageID, st.ActiveCommitID, st.ActiveReviewDBID)
			}
			if aiReviewMsg == nil {
				for _, qj := range st.Queue {
					if m := matches(qj.MessageID, qj.CommitID, qj.ReviewDBID); m != nil {
						aiReviewMsg = m
						break
					}
				}
			}
			if aiReviewMsg != nil {
				msg.AIReviewMessage = aiReviewMsg
				msg.HasAIReview = true
			}
		}
	} else {
		msg.IsAIReview = true
		msg.MessageID = ""
		msg.IsPatch = false
		if rev, err := s.DB.FindReviewedMessage(msg); err == nil && rev != nil {
			reviewedMsg = rev
			msg.ReviewedMessage = rev
		}
	}

	loreURL := ""
	if !isAIReview && msg.MessageID != "" {
		cleaned := parser.CleanMsgID(msg.MessageID)
		if cleaned != "" {
			loreURL = fmt.Sprintf("https://lore.kernel.org/r/%s", cleaned)
		}
	}

	// Extract attachments if message has a backing file
	attachments := []*parser.Attachment{}
	if msg.FilePath != "" {
		if rawBytes, err := os.ReadFile(msg.FilePath); err == nil {
			if atts, err := parser.ExtractAttachments(rawBytes); err == nil && len(atts) > 0 {
				attachments = atts
			}
		}
	}
	msg.Attachments = attachments

	res := map[string]any{
		"message":           msg,
		"attachments":       attachments,
		"patch":             parsedDiff,
		"parsed_diff":       parsedDiff,
		"base_commit":       baseCommit,
		"comments":          comments,
		"review_commit_id":  revCommit,
		"missing_parent":    missingParent,
		"parent_msgid":      primaryParentID,
		"parent_info":       parentInfo,
		"primary_parent_id": primaryParentID,
		"reviewed_message":  reviewedMsg,
		"ai_review_message": aiReviewMsg,
		"has_ai_review":     aiReviewMsg != nil,
		"lore_url":          loreURL,
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Server) handleGetAttachment(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	indexParam := chi.URLParam(r, "index")

	index, err := strconv.Atoi(indexParam)
	if err != nil || index < 0 {
		http.Error(w, "Invalid attachment index", http.StatusBadRequest)
		return
	}

	msg, err := s.resolveMessage(idParam)
	if err != nil || msg == nil {
		http.Error(w, "Message not found", http.StatusNotFound)
		return
	}

	// Auto-hydrate if file is missing but IMAP UID is known
	msg = s.ensureMessageHydrated(msg)

	if msg.FilePath == "" {
		http.Error(w, "Message file not available on disk", http.StatusNotFound)
		return
	}

	data, err := os.ReadFile(msg.FilePath)
	if err != nil {
		http.Error(w, "Failed to read message file from disk", http.StatusInternalServerError)
		return
	}

	attachments, err := parser.ExtractAttachments(data)
	if err != nil {
		http.Error(w, "Failed to parse message MIME structure", http.StatusInternalServerError)
		return
	}

	if index >= len(attachments) {
		http.Error(w, "Attachment index out of bounds", http.StatusNotFound)
		return
	}

	att := attachments[index]

	// Format safe Content-Disposition with RFC 5987 / RFC 6266 filename*
	filename := parser.SanitizeAttachmentFileName(att.FileName, att.Index, att.ContentType)
	encodedFilename := url.PathEscape(filename)
	disposition := fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, filename, encodedFilename)

	contentType := att.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("Content-Length", strconv.Itoa(len(att.Payload)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(att.Payload)
}

func (s *Server) handleGetMessageRawHeader(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	msg, err := s.resolveMessage(idParam)
	if err != nil || msg == nil {
		http.Error(w, "Message not found", http.StatusNotFound)
		return
	}

	var rawHeaders string
	if msg.FilePath != "" {
		if content, err := os.ReadFile(msg.FilePath); err == nil {
			if idx := bytes.Index(content, []byte("\r\n\r\n")); idx != -1 {
				rawHeaders = string(content[:idx])
			} else if idx := bytes.Index(content, []byte("\n\n")); idx != -1 {
				rawHeaders = string(content[:idx])
			} else {
				rawHeaders = string(content)
			}
		}
	}

	if rawHeaders == "" {
		// Fallback synthesized headers
		msgID := msg.MessageID
		if msgID != "" && !strings.HasPrefix(msgID, "<") && !strings.HasSuffix(msgID, ">") {
			msgID = fmt.Sprintf("<%s>", msgID)
		}
		rawHeaders = fmt.Sprintf("From: %s <%s>\nTo: %s\nSubject: %s\nDate: %s\nMessage-ID: %s\n",
			msg.FromName, msg.FromAddr, msg.ToAddr, msg.Subject, msg.Date, msgID)
	}

	// Client explicitly requested plain text
	if r.Header.Get("Accept") == "text/plain" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(rawHeaders))
		return
	}

	msgID := msg.MessageID
	if msgID != "" && !strings.HasPrefix(msgID, "<") && !strings.HasSuffix(msgID, ">") {
		msgID = fmt.Sprintf("<%s>", msgID)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"message_id":  msgID,
		"raw_headers": rawHeaders,
	})
}

func (s *Server) handleGetMessageMboxPath(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	msg, err := s.resolveMessage(idParam)
	if err != nil || msg == nil {
		http.Error(w, "Message not found", http.StatusNotFound)
		return
	}
	msg = s.ensureMessageHydrated(msg)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"mbox_path": msg.FilePath,
		"file_path": msg.FilePath,
	})
}

func (s *Server) handleDeleteMessage(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	msg, err := s.messageService().DeleteMessage(idParam)
	if err != nil {
		if errors.Is(err, service.ErrMessageNotFound) || errors.Is(err, service.ErrEmptyMessageID) {
			http.Error(w, "Message not found", http.StatusNotFound)
			return
		}
		http.Error(w, fmt.Sprintf("Failed to delete message: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":    true,
		"status":     "ok",
		"id":         msg.ID,
		"deleted_id": msg.ID,
		"message_id": msg.MessageID,
		"message":    "Message deleted successfully",
	})
}

func (s *Server) handleSetMessageRead(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")

	var raw map[string]any
	_ = json.NewDecoder(r.Body).Decode(&raw)

	isRead := true
	if v, ok := raw["is_read"]; ok {
		if b, ok := v.(bool); ok {
			isRead = b
		}
	} else if v, ok := raw["read"]; ok {
		if b, ok := v.(bool); ok {
			isRead = b
		}
	}

	res, err := s.messageService().SetRead(idParam, isRead)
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
		"success":       true,
		"status":        "ok",
		"message_db_id": res.MessageDBID,
		"is_read":       res.IsRead,
		"file_path":     res.FilePath,
	})
}

func (s *Server) markMessageAndCopiesReplied(target *database.Message, isReplied bool) string {
	return s.messageService().MarkMessageAndCopiesReplied(target, isReplied)
}

func (s *Server) handleSetMessageReplied(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")

	var raw map[string]any
	_ = json.NewDecoder(r.Body).Decode(&raw)

	isReplied := true
	if v, ok := raw["is_replied"]; ok {
		if b, ok := v.(bool); ok {
			isReplied = b
		}
	} else if v, ok := raw["replied"]; ok {
		if b, ok := v.(bool); ok {
			isReplied = b
		}
	}

	res, err := s.messageService().SetReplied(idParam, isReplied)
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
		"success":       true,
		"status":        "ok",
		"message_db_id": res.MessageDBID,
		"is_replied":    res.IsReplied,
		"file_path":     res.FilePath,
	})
}

func (s *Server) handleSetMessageTag(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")

	var body struct {
		Tag    *string `json:"tag"`
		Action string  `json:"action"` // optional legacy fallback
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	res, err := s.messageService().SetTag(idParam, body.Tag, body.Action)
	if err != nil {
		if errors.Is(err, service.ErrMessageNotFound) || errors.Is(err, service.ErrEmptyMessageID) {
			http.Error(w, "Message not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var tagKey, tagName, tagColor any
	if res.TagKey != nil {
		tagKey = *res.TagKey
	}
	if res.TagName != nil {
		tagName = *res.TagName
	}
	if res.TagColor != nil {
		tagColor = *res.TagColor
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":    true,
		"status":     "ok",
		"message_id": res.MessageDBID,
		"flags":      res.Flags,
		"tag_key":    tagKey,
		"tag_name":   tagName,
		"tag_color":  tagColor,
		"tags":       res.Tags,
	})
}

func (s *Server) handleGetComments(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	msg, err := s.resolveMessage(idParam)
	if err != nil || msg == nil {
		http.Error(w, "Message not found", http.StatusNotFound)
		return
	}

	state := r.URL.Query().Get("state")
	comments, err := s.commentService().ListComments(msg.MessageID, state)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"message_id": msg.MessageID,
		"comments":   comments,
	})
}

func (s *Server) handleSaveComment(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	msg, err := s.resolveMessage(idParam)
	if err != nil || msg == nil {
		http.Error(w, "Message not found", http.StatusNotFound)
		return
	}

	var body struct {
		ID        int64  `json:"id"`
		CommentID int64  `json:"comment_id"`
		File      string `json:"file"`
		FilePath  string `json:"file_path"`
		LineNo    int    `json:"line_no"`
		LineNoAlt *int   `json:"lineNo"`
		Side      string `json:"side"`
		Text      string `json:"text"`
		State     string `json:"state"`
		Author    string `json:"author"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid comment payload", http.StatusBadRequest)
		return
	}

	commentID := body.ID
	if commentID <= 0 && body.CommentID > 0 {
		commentID = body.CommentID
	}

	filePath := body.FilePath
	if filePath == "" && body.File != "" {
		filePath = body.File
	}

	lineNo := body.LineNo
	if lineNo == 0 && body.LineNoAlt != nil {
		lineNo = *body.LineNoAlt
	}

	req := database.PatchComment{
		ID:        commentID,
		MessageID: msg.MessageID,
		FilePath:  filePath,
		LineNo:    lineNo,
		Side:      body.Side,
		Text:      body.Text,
		State:     body.State,
		Author:    body.Author,
	}

	saved, err := s.commentService().SaveComment(&req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"comment": saved,
	})
}

func (s *Server) handleDiscardComments(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	msg, err := s.resolveMessage(idParam)
	if err != nil || msg == nil {
		http.Error(w, "Message not found", http.StatusNotFound)
		return
	}

	discarded, err := s.commentService().DiscardDraftComments(msg.MessageID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":         true,
		"discarded_count": discarded,
	})
}

func (s *Server) handleDeleteComment(w http.ResponseWriter, r *http.Request) {
	commentIDStr := chi.URLParam(r, "commentID")
	cID, err := strconv.ParseInt(commentIDStr, 10, 64)
	if err != nil {
		http.Error(w, "Invalid comment ID", http.StatusBadRequest)
		return
	}

	if err := s.commentService().DeleteComment(cID); err != nil {
		http.Error(w, fmt.Sprintf("Failed to delete comment: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	limit := 20
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if l, err := strconv.Atoi(lStr); err == nil && l > 0 {
			limit = l
		}
	}

	results, err := s.messageService().Search(q, limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(results)
}
