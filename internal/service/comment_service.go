package service

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"undined-go/internal/lkml/patch"
	"undined-go/internal/mailid"
	"undined-go/internal/storage/database"
)

// ErrDatabaseNotInitialized is returned when a service operation requires SQLite
// storage but no initialized Database was provided.
var ErrDatabaseNotInitialized = errors.New("database not initialized")

// CommentValidationError indicates that a caller-supplied review comment target
// or lookup parameter failed validation.
type CommentValidationError struct {
	Reason  string
	Message string
}

// Error implements the error interface using lowercase Go conventions.
func (e *CommentValidationError) Error() string {
	if e == nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(e.Reason)+": "+e.Message, ".")
}

// PostReviewCommentInput holds caller parameters for posting an inline review comment.
type PostReviewCommentInput struct {
	RequestedMessageID string
	Target             string
	Comment            string
	Side               string
	State              string
}

// PostReviewCommentResult contains the persisted inline review comment along
// with its canonical file path, resolved diff side, and mapping status.
type PostReviewCommentResult struct {
	Comment   *database.PatchComment
	MessageID string
	File      string
	LineNo    int
	Side      string
	Text      string
	Mapped    bool
}

// CommentService coordinates inline patch review comment target resolution,
// persistence, draft discarding, and SSE notification publishing.
type CommentService struct {
	db     *database.Database
	mu     sync.RWMutex
	events EventPublisher
}

// NewCommentService creates a CommentService backed by db and publisher.
func NewCommentService(db *database.Database, publisher EventPublisher) *CommentService {
	return &CommentService{
		db:     db,
		events: SafeEventPublisher(publisher),
	}
}

// SetEvents updates the SSE EventPublisher used when comments are created or removed.
func (s *CommentService) SetEvents(publisher EventPublisher) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = SafeEventPublisher(publisher)
}

func (s *CommentService) publisher() EventPublisher {
	if s == nil {
		return NoOpEventPublisher{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return SafeEventPublisher(s.events)
}

func (s *CommentService) hasDB() bool {
	return s != nil && s.db != nil && s.db.DB != nil
}

// ListComments retrieves review comments for messageID, optionally filtered by state.
// Returned slices are guaranteed to be non-nil for safe JSON serialization.
func (s *CommentService) ListComments(messageID, state string) ([]*database.PatchComment, error) {
	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}
	var comments []*database.PatchComment
	var err error
	if strings.TrimSpace(state) != "" {
		comments, err = s.db.GetMessageComments(messageID, state)
	} else {
		comments, err = s.db.GetMessageComments(messageID)
	}
	if err != nil {
		return nil, err
	}
	if comments == nil {
		comments = make([]*database.PatchComment, 0)
	}
	return comments, nil
}

func (s *CommentService) saveComment(comment *database.PatchComment, eventMsgID string) (*database.PatchComment, error) {
	saved, err := s.db.SavePatchComment(comment)
	if err != nil {
		return nil, err
	}
	if saved != nil {
		if eventMsgID == "" {
			eventMsgID = saved.MessageID
		}
		s.publisher().Publish("review.comment_added", map[string]any{
			"message_id": eventMsgID,
			"comment_id": saved.ID,
			"file":       saved.FilePath,
			"line_no":    saved.LineNo,
			"author":     saved.Author,
		})
	}
	return saved, nil
}

// SaveComment persists a single inline review comment and publishes an SSE update.
func (s *CommentService) SaveComment(comment *database.PatchComment) (*database.PatchComment, error) {
	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}
	if comment == nil {
		return nil, errors.New("comment cannot be nil")
	}
	if strings.EqualFold(comment.FilePath, "DESCRIPTION") {
		comment.FilePath = "DESCRIPTION"
	}
	return s.saveComment(comment, "")
}

// DiscardDraftComments removes all draft comments for messageID and publishes an SSE update.
func (s *CommentService) DiscardDraftComments(messageID string) (int64, error) {
	if !s.hasDB() {
		return 0, ErrDatabaseNotInitialized
	}
	discarded, err := s.db.DiscardDraftComments(messageID)
	if err != nil {
		return 0, err
	}
	cleanMsgID := mailid.CleanMsgID(messageID)
	if cleanMsgID == "" {
		cleanMsgID = messageID
	}
	s.publisher().Publish("review.comment_added", map[string]any{
		"message_id":      cleanMsgID,
		"action":          "discarded",
		"discarded_count": discarded,
	})
	return discarded, nil
}

// DeleteComment deletes a single review comment by ID and publishes an SSE update.
func (s *CommentService) DeleteComment(commentID int64) error {
	if !s.hasDB() {
		return ErrDatabaseNotInitialized
	}
	if err := s.db.DeleteComment(commentID); err != nil {
		return err
	}
	s.publisher().Publish("review.comment_added", map[string]any{
		"comment_id": commentID,
		"action":     "deleted",
	})
	return nil
}

// ParseCommentTarget parses and validates an inline review target string ("FILE:LINE" or "DESCRIPTION:LINE").
func ParseCommentTarget(target string) (filePart string, lineNo int, isDesc bool, err error) {
	if !strings.Contains(target, ":") {
		return "", 0, false, &CommentValidationError{
			Reason:  "Invalid target format",
			Message: fmt.Sprintf("Invalid target format '%s'. Expected 'FILE:LINE'.", target),
		}
	}

	parts := strings.Split(target, ":")
	filePart = strings.TrimSpace(strings.Join(parts[:len(parts)-1], ":"))
	linePart := strings.TrimSpace(parts[len(parts)-1])

	if filePart == "" {
		return "", 0, false, &CommentValidationError{
			Reason:  "Missing file part",
			Message: fmt.Sprintf("Missing file part in target '%s'.", target),
		}
	}

	parsedLine, convErr := strconv.Atoi(linePart)
	if convErr != nil {
		return "", 0, false, &CommentValidationError{
			Reason:  "Invalid line number",
			Message: fmt.Sprintf("Invalid line number in target '%s'.", target),
		}
	}
	if parsedLine <= 0 {
		return "", 0, false, &CommentValidationError{
			Reason:  "Non-positive line number",
			Message: fmt.Sprintf("Line number must be positive in target '%s'.", target),
		}
	}

	if strings.EqualFold(filePart, "DESCRIPTION") {
		return "DESCRIPTION", parsedLine, true, nil
	}
	return patch.NormalizePath(filePart), parsedLine, false, nil
}

func hasLineInHunks(hunks []*patch.Hunk, lineNo int, useLeft bool) bool {
	for _, hunk := range hunks {
		for _, row := range hunk.PairedRows {
			cell := row.Right
			if useLeft {
				cell = row.Left
			}
			if cell.LineNo != nil && *cell.LineNo == lineNo {
				return true
			}
		}
	}
	return false
}

func resolveCommentLineAndSide(bodyPlain, filePart string, isDesc bool, lineNo int, requestedSide string) (canonicalFile, resolvedSide string, mapped bool) {
	chosenSide := strings.ToLower(strings.TrimSpace(requestedSide))
	preferOld := chosenSide == "old" || chosenSide == "left"
	otherSide := "old"
	if preferOld {
		chosenSide = "old"
		otherSide = "new"
	} else {
		chosenSide = "new"
	}

	parsed := patch.Parse(bodyPlain)
	if isDesc {
		descText := bodyPlain
		if parsed.IsPatch && parsed.Preamble != "" {
			descText = parsed.Preamble
		}
		descLines := strings.Split(descText, "\n")
		return "DESCRIPTION", chosenSide, lineNo >= 1 && lineNo <= len(descLines)
	}

	canonicalFile = filePart
	var matchedFile *patch.DiffFile
	for _, f := range parsed.Files {
		if patch.FileMatches(filePart, f.NewPath) || patch.FileMatches(filePart, f.OldPath) {
			matchedFile = f
			break
		}
	}
	if matchedFile == nil {
		return canonicalFile, chosenSide, false
	}

	if matchedFile.NewPath != "" {
		canonicalFile = patch.NormalizePath(matchedFile.NewPath)
	} else if matchedFile.OldPath != "" {
		canonicalFile = patch.NormalizePath(matchedFile.OldPath)
	}

	// Search all hunks for the caller's requested side first before falling back.
	if hasLineInHunks(matchedFile.Hunks, lineNo, preferOld) {
		return canonicalFile, chosenSide, true
	}
	if hasLineInHunks(matchedFile.Hunks, lineNo, !preferOld) {
		return canonicalFile, otherSide, true
	}
	return canonicalFile, chosenSide, false
}

// PostReviewComment validates target coordinates against orig, persists a patch
// review comment, sets has_notes on orig, and emits review.comment_added.
func (s *CommentService) PostReviewComment(orig *database.Message, input PostReviewCommentInput) (*PostReviewCommentResult, error) {
	filePart, lineNo, isDesc, err := ParseCommentTarget(input.Target)
	if err != nil {
		return nil, err
	}
	if !s.hasDB() {
		return nil, ErrDatabaseNotInitialized
	}
	if orig == nil {
		return nil, &CommentValidationError{
			Reason:  "Message not found",
			Message: fmt.Sprintf("Message not found: %s", input.RequestedMessageID),
		}
	}

	canonicalFile, chosenSide, lineMapped := resolveCommentLineAndSide(orig.BodyPlain, filePart, isDesc, lineNo, input.Side)

	cleanID := mailid.CleanMsgID(orig.MessageID)
	commentState := "draft"
	if strings.TrimSpace(input.State) != "" {
		commentState = input.State
	}
	trimmedText := strings.TrimSpace(input.Comment)

	saved, err := s.saveComment(&database.PatchComment{
		MessageID: cleanID,
		FilePath:  canonicalFile,
		LineNo:    lineNo,
		Side:      chosenSide,
		State:     commentState,
		Author:    "agent",
		Text:      trimmedText,
	}, orig.MessageID)
	if err != nil {
		return nil, err
	}
	// SavePatchComment already updates has_notes by message_id; SetMessageNotes is a fallback by row ID.
	_ = s.db.SetMessageNotes(orig.ID, true)

	return &PostReviewCommentResult{
		Comment:   saved,
		MessageID: orig.MessageID,
		File:      canonicalFile,
		LineNo:    lineNo,
		Side:      chosenSide,
		Text:      trimmedText,
		Mapped:    lineMapped,
	}, nil
}
