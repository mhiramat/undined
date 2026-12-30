package service

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"undined-go/internal/constants"
	"undined-go/internal/lkml/patch"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/parser"
)

var (
	// ErrMessageFileMissing indicates a resolved message has no Maildir backing file on disk.
	ErrMessageFileMissing = errors.New("message file not available on disk")
	// ErrAttachmentOutOfBounds indicates the requested MIME attachment index exceeds available parts.
	ErrAttachmentOutOfBounds = errors.New("attachment index out of bounds")
)

// ActiveReviewRef describes a currently active or queued AI review job for matching in-flight reviews.
type ActiveReviewRef struct {
	MessageID  string
	CommitID   string
	ReviewDBID *int64
}

// MessageDetail holds full hydrated message metadata, parsed diff, comments, thread parent,
// review links, and attachment descriptors for API/viewer presentation.
type MessageDetail struct {
	Message         *database.Message         `json:"message"`
	Attachments     []*parser.Attachment      `json:"attachments"`
	Patch           *patch.ParsedEmailDiff    `json:"patch"`
	ParsedDiff      *patch.ParsedEmailDiff    `json:"parsed_diff"`
	BaseCommit      string                    `json:"base_commit"`
	Comments        []*database.PatchComment  `json:"comments"`
	ReviewCommitID  string                    `json:"review_commit_id"`
	MissingParent   bool                      `json:"missing_parent"`
	ParentMsgID     string                    `json:"parent_msgid"`
	ParentInfo      *database.ParentInfo      `json:"parent_info"`
	PrimaryParentID string                    `json:"primary_parent_id"`
	ReviewedMessage *database.ReviewedMessage `json:"reviewed_message"`
	AIReviewMessage *database.ReviewedMessage `json:"ai_review_message"`
	HasAIReview     bool                      `json:"has_ai_review"`
	LoreURL         string                    `json:"lore_url"`
	HydrationError  string                    `json:"hydration_error,omitempty"`
}

// AttachmentResult represents a sanitized downloadable MIME attachment payload.
type AttachmentResult struct {
	FileName    string
	ContentType string
	Payload     []byte
}

// RawHeadersResult represents extracted or synthesized RFC 5322 headers for a message.
type RawHeadersResult struct {
	MessageID  string `json:"message_id"`
	RawHeaders string `json:"raw_headers"`
}

// LookupLocalMessageID resolves an RFC Message-ID to its local numeric DB ID if indexed.
func (s *MessageService) LookupLocalMessageID(msgID string) (int64, bool) {
	if !s.hasDB() || strings.TrimSpace(msgID) == "" {
		return 0, false
	}
	localMsg, err := s.db.GetMessageByMsgID(msgID)
	if err != nil || localMsg == nil {
		return 0, false
	}
	return localMsg.ID, true
}

func (s *MessageService) resolveMessageOrNotFound(idOrMsgID string) (*database.Message, error) {
	msg, err := s.ResolveMessageURLOrID(idOrMsgID)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, ErrMessageNotFound
	}
	return msg, nil
}

func (s *MessageService) findActiveAIReview(msg *database.Message, revCommit string, activeRefs []ActiveReviewRef) *database.ReviewedMessage {
	if !s.hasDB() || len(activeRefs) == 0 {
		return nil
	}
	cleanMid := parser.CleanMsgID(msg.MessageID)
	for _, ref := range activeRefs {
		cMid := parser.CleanMsgID(ref.MessageID)
		if (cleanMid == "" || cMid != cleanMid) && (revCommit == "" || ref.CommitID != revCommit) {
			continue
		}
		if ref.ReviewDBID == nil || *ref.ReviewDBID <= 0 {
			continue
		}
		revM, err := s.db.GetMessageByID(*ref.ReviewDBID)
		if err != nil || revM == nil {
			continue
		}
		return &database.ReviewedMessage{
			ID:         revM.ID,
			MessageID:  revM.MessageID,
			FolderID:   revM.FolderID,
			FolderName: constants.FolderAIReviews,
			Subject:    revM.Subject,
			CommitID:   ref.CommitID,
		}
	}
	return nil
}

// GetMessageDetail resolves, hydrates, parses diff/attachments, and enriches full detail for idOrMsgID.
func (s *MessageService) GetMessageDetail(idOrMsgID string, commentsSvc *CommentService, activeRefs []ActiveReviewRef) (*MessageDetail, error) {
	msg, err := s.resolveMessageOrNotFound(idOrMsgID)
	if err != nil {
		return nil, err
	}

	msg, hydrationErr := s.ensureHydratedWithError(msg)
	var hydrationErrStr string
	if hydrationErr != nil {
		hydrationErrStr = hydrationErr.Error()
	}
	s.AttachTagInfo(msg)

	isAIReview := msg.IsAIReview || msg.FolderName == constants.FolderAIReviews || msg.FromName == "AI review"
	var reviewedMsg *database.ReviewedMessage

	var parsedDiff *patch.ParsedEmailDiff
	if !isAIReview && msg.BodyPlain != "" && (msg.IsPatch || strings.Contains(msg.BodyPlain, "diff --git") || strings.Contains(msg.BodyPlain, "--- a/")) {
		parsedDiff = patch.Parse(msg.BodyPlain)
		if parsedDiff != nil && parsedDiff.IsPatch != msg.IsPatch {
			msg.IsPatch = parsedDiff.IsPatch
			if s.hasDB() {
				// Best-effort patch flag reconciliation; response continues using parsed result.
				_ = s.db.SetMessageIsPatch(msg.ID, parsedDiff.IsPatch)
			}
		}
	}

	comments := make([]*database.PatchComment, 0)
	if !isAIReview && msg.MessageID != "" {
		if commentsSvc == nil {
			commentsSvc = NewCommentService(s.db, s.publisher())
		}
		if fetched, cmtErr := commentsSvc.ListComments(msg.MessageID, ""); cmtErr == nil && fetched != nil {
			comments = fetched
		}
	}

	revCommit := msg.ReviewCommitID
	if revCommit == "" && msg.MessageID != "" && s.hasDB() {
		// Best-effort lookup; optional review commit metadata may not exist for normal emails.
		revCommit, _ = s.db.GetReviewCommit(msg.MessageID)
	}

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

	if !isAIReview && s.hasDB() {
		missingParent, primaryParentID, parentInfo = s.db.FindParentInfo(msg.InReplyTo, msg.ReferencesHeader, &msg.FolderID, msg.MessageID)
		if baseCommit == "" && primaryParentID != "" {
			if parentMsg, err := s.db.GetMessageByMsgID(primaryParentID); err == nil && parentMsg != nil && parentMsg.BodyPlain != "" {
				baseCommit = patch.ExtractBaseCommit(parentMsg.BodyPlain)
			}
		}
		if parsedDiff != nil && parsedDiff.BaseCommit == "" && baseCommit != "" {
			parsedDiff.BaseCommit = baseCommit
		}
		if aiRev, err := s.db.FindAIReviewMessage(msg); err == nil && aiRev != nil {
			aiReviewMsg = aiRev
		} else {
			aiReviewMsg = s.findActiveAIReview(msg, revCommit, activeRefs)
		}
		if aiReviewMsg != nil {
			msg.AIReviewMessage = aiReviewMsg
			msg.HasAIReview = true
		}
	} else if isAIReview {
		msg.IsAIReview = true
		msg.MessageID = ""
		msg.IsPatch = false
		if s.hasDB() {
			if rev, err := s.db.FindReviewedMessage(msg); err == nil && rev != nil {
				reviewedMsg = rev
				msg.ReviewedMessage = rev
			}
		}
	}

	loreURL := ""
	if !isAIReview && msg.MessageID != "" {
		if cleaned := parser.CleanMsgID(msg.MessageID); cleaned != "" {
			loreURL = fmt.Sprintf("https://lore.kernel.org/r/%s", cleaned)
		}
	}

	attachments := make([]*parser.Attachment, 0)
	if msg.FilePath != "" {
		if rawBytes, err := os.ReadFile(msg.FilePath); err == nil {
			if atts, err := parser.ExtractAttachments(rawBytes); err == nil && len(atts) > 0 {
				attachments = atts
			}
		}
	}
	msg.Attachments = attachments

	return &MessageDetail{
		Message:         msg,
		Attachments:     attachments,
		Patch:           parsedDiff,
		ParsedDiff:      parsedDiff,
		BaseCommit:      baseCommit,
		Comments:        comments,
		ReviewCommitID:  revCommit,
		MissingParent:   missingParent,
		ParentMsgID:     primaryParentID,
		ParentInfo:      parentInfo,
		PrimaryParentID: primaryParentID,
		ReviewedMessage: reviewedMsg,
		AIReviewMessage: aiReviewMsg,
		HasAIReview:     aiReviewMsg != nil,
		LoreURL:         loreURL,
		HydrationError:  hydrationErrStr,
	}, nil
}

// GetAttachment resolves and hydrates idOrMsgID and returns the sanitized attachment at index.
func (s *MessageService) GetAttachment(idOrMsgID string, index int) (*AttachmentResult, error) {
	msg, err := s.resolveMessageOrNotFound(idOrMsgID)
	if err != nil {
		return nil, err
	}

	msg = s.EnsureHydrated(msg)
	if msg.FilePath == "" {
		return nil, ErrMessageFileMissing
	}

	data, err := os.ReadFile(msg.FilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read message file from disk: %w", err)
	}

	attachments, err := parser.ExtractAttachments(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse message MIME structure: %w", err)
	}
	if index < 0 || index >= len(attachments) {
		return nil, ErrAttachmentOutOfBounds
	}

	att := attachments[index]
	contentType := att.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	filename := parser.SanitizeAttachmentFileName(att.FileName, att.Index, contentType)

	return &AttachmentResult{
		FileName:    filename,
		ContentType: contentType,
		Payload:     att.Payload,
	}, nil
}

// GetRawHeaders reads the RFC 5322 header section from disk or synthesizes headers when absent.
func (s *MessageService) GetRawHeaders(idOrMsgID string) (*RawHeadersResult, error) {
	msg, err := s.resolveMessageOrNotFound(idOrMsgID)
	if err != nil {
		return nil, err
	}

	msgID := msg.MessageID
	if msgID != "" && !strings.HasPrefix(msgID, "<") && !strings.HasSuffix(msgID, ">") {
		msgID = fmt.Sprintf("<%s>", msgID)
	}

	var rawHeaders string
	if msg.FilePath != "" {
		if content, readErr := os.ReadFile(msg.FilePath); readErr == nil {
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
		rawHeaders = fmt.Sprintf("From: %s <%s>\nTo: %s\nSubject: %s\nDate: %s\nMessage-ID: %s\n",
			msg.FromName, msg.FromAddr, msg.ToAddr, msg.Subject, msg.Date, msgID)
	}

	return &RawHeadersResult{
		MessageID:  msgID,
		RawHeaders: rawHeaders,
	}, nil
}
