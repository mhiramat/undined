package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	"undined-go/internal/service"
	"undined-go/internal/storage/database"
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
	svc := service.NewMessageService(s.Config, s.DB, s.Maildir, s.IMAP, service.NewLiveIMAPSyncer(s.IMAP), service.NewEventPublisher(s.Events))
	if syncer := s.syncer(); syncer != nil {
		if h, ok := syncer.(service.RemoteMessageHydrator); ok {
			svc.SetRemoteHydrator(h)
		}
		if rfs, ok := syncer.(service.RemoteFlagSyncer); ok {
			svc.SetRemoteFlagSyncer(rfs)
		}
		if tr, ok := syncer.(service.RemoteTrasher); ok {
			svc.SetRemoteTrasher(tr)
		}
	}
	return svc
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

func parseBoolField(r *http.Request, primary, fallback string, defVal bool) bool {
	var raw map[string]any
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		return defVal
	}
	for _, key := range []string{primary, fallback} {
		if key == "" {
			continue
		}
		if v, ok := raw[key]; ok {
			if b, ok := v.(bool); ok {
				return b
			}
		}
	}
	return defVal
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	if msgID := r.URL.Query().Get("msgid"); msgID != "" {
		msg, err := s.resolveMessage(msgID)
		if err != nil || msg == nil {
			writeJSON(w, http.StatusOK, []*database.Message{})
			return
		}
		s.attachTagInfo(msg)
		writeJSON(w, http.StatusOK, []*database.Message{msg})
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

	writeJSON(w, http.StatusOK, msgs)
}

func (s *Server) handleLocateMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if q == "" {
		q = r.URL.Query().Get("query")
	}
	res, err := s.messageService().LocateMessages(q)
	if err != nil {
		if errors.Is(err, service.ErrEmptyMessageID) {
			http.Error(w, "query parameter q is required", http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) activeReviewRefs() []service.ActiveReviewRef {
	if s.Review == nil {
		return nil
	}
	st := s.Review.GetStatus()
	refs := make([]service.ActiveReviewRef, 0, 1+len(st.Queue))
	if st.ActiveMessageID != "" || st.ActiveCommitID != "" {
		refs = append(refs, service.ActiveReviewRef{
			MessageID:  st.ActiveMessageID,
			CommitID:   st.ActiveCommitID,
			ReviewDBID: st.ActiveReviewDBID,
		})
	}
	for _, qj := range st.Queue {
		refs = append(refs, service.ActiveReviewRef{
			MessageID:  qj.MessageID,
			CommitID:   qj.CommitID,
			ReviewDBID: qj.ReviewDBID,
		})
	}
	return refs
}

func (s *Server) handleGetMessageDetail(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	detail, err := s.messageService().GetMessageDetail(idParam, s.commentService(), s.activeReviewRefs())
	if err != nil {
		if errors.Is(err, service.ErrMessageNotFound) || errors.Is(err, service.ErrEmptyMessageID) {
			http.Error(w, "Message not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleGetAttachment(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	indexParam := chi.URLParam(r, "index")

	index, err := strconv.Atoi(indexParam)
	if err != nil || index < 0 {
		http.Error(w, "Invalid attachment index", http.StatusBadRequest)
		return
	}

	att, err := s.messageService().GetAttachment(idParam, index)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrMessageNotFound) || errors.Is(err, service.ErrEmptyMessageID):
			http.Error(w, "Message not found", http.StatusNotFound)
		case errors.Is(err, service.ErrMessageFileMissing):
			http.Error(w, "Message file not available on disk", http.StatusNotFound)
		case errors.Is(err, service.ErrAttachmentOutOfBounds):
			http.Error(w, "Attachment index out of bounds", http.StatusNotFound)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	// Format safe Content-Disposition with RFC 5987 / RFC 6266 filename*
	encodedFilename := url.PathEscape(att.FileName)
	disposition := fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, att.FileName, encodedFilename)

	w.Header().Set("Content-Type", att.ContentType)
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("Content-Length", strconv.Itoa(len(att.Payload)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	w.WriteHeader(http.StatusOK)
	// Best-effort attachment stream write after headers are committed.
	_, _ = w.Write(att.Payload)
}

func (s *Server) handleGetMessageRawHeader(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	res, err := s.messageService().GetRawHeaders(idParam)
	if err != nil {
		if errors.Is(err, service.ErrMessageNotFound) || errors.Is(err, service.ErrEmptyMessageID) {
			http.Error(w, "Message not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Client explicitly requested plain text
	if r.Header.Get("Accept") == "text/plain" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		// Best-effort plain-text header write.
		_, _ = w.Write([]byte(res.RawHeaders))
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetMessageMboxPath(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	msg, err := s.resolveMessage(idParam)
	if err != nil || msg == nil {
		http.Error(w, "Message not found", http.StatusNotFound)
		return
	}
	msg = s.ensureMessageHydrated(msg)

	writeJSON(w, http.StatusOK, map[string]any{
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

	writeJSON(w, http.StatusOK, map[string]any{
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
	isRead := parseBoolField(r, "is_read", "read", true)

	res, err := s.messageService().SetRead(idParam, isRead)
	if err != nil {
		if errors.Is(err, service.ErrMessageNotFound) || errors.Is(err, service.ErrEmptyMessageID) {
			http.Error(w, "Message not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"status":        "ok",
		"message_db_id": res.MessageDBID,
		"is_read":       res.IsRead,
		"file_path":     res.FilePath,
	})
}

func (s *Server) handleSetMessageReplied(w http.ResponseWriter, r *http.Request) {
	idParam := chi.URLParam(r, "id")
	isReplied := parseBoolField(r, "is_replied", "replied", true)

	res, err := s.messageService().SetReplied(idParam, isReplied)
	if err != nil {
		if errors.Is(err, service.ErrMessageNotFound) || errors.Is(err, service.ErrEmptyMessageID) {
			http.Error(w, "Message not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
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
	// Body is optional for legacy action/clear requests; ignore decode error and let SetTag validate.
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

	writeJSON(w, http.StatusOK, map[string]any{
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

	writeJSON(w, http.StatusOK, map[string]any{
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

	filePath := coalesceStr(body.FilePath, body.File)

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

	writeJSON(w, http.StatusOK, map[string]any{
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

	writeJSON(w, http.StatusOK, map[string]any{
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

	writeJSON(w, http.StatusOK, map[string]any{"success": true})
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

	writeJSON(w, http.StatusOK, results)
}
