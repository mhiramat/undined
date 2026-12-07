// Package mailstore coordinates Maildir file operations, RFC 5322 parsing, and
// SQLite persistence so storage/database remains decoupled from maildir and parser.
package mailstore

import (
	"fmt"
	"log"
	"os"
	"strings"

	"undined-go/internal/constants"
	"undined-go/internal/mailid"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/parser"
)

func hasRepliedFlagToken(flags string) bool {
	for _, tok := range strings.Fields(flags) {
		if tok == `\Answered` || tok == "Answered" {
			return true
		}
		if !strings.EqualFold(tok, "recent") && database.IsStandardSystemFlagToken(tok) && strings.Contains(tok, "R") {
			return true
		}
	}
	return false
}

func ensureRepliedFlagToken(flags string, isRemote bool) string {
	if hasRepliedFlagToken(flags) {
		return flags
	}
	tokens := strings.Fields(flags)
	if isRemote {
		tokens = append(tokens, `\Answered`)
	} else {
		tokens = append(tokens, constants.FlagReplied)
	}
	return strings.Join(tokens, " ")
}

func isMaildirFilePath(filePath string) bool {
	return strings.Contains(filePath, ":2,") ||
		strings.Contains(filePath, "/cur/") ||
		strings.Contains(filePath, "/new/")
}

// Store coordinates Maildir storage, email parsing, and SQLite indexing.
type Store struct {
	DB      *database.Database
	Maildir *maildir.MaildirStore
}

// New creates a new Store coordinating db and md.
func New(db *database.Database, md *maildir.MaildirStore) *Store {
	return &Store{
		DB:      db,
		Maildir: md,
	}
}

type remoteRef struct {
	imapUID       *uint32
	gmailMsgID    string
	gmailThreadID string
}

func (r remoteRef) isRemote() bool {
	return (r.imapUID != nil && *r.imapUID > 0) || r.gmailMsgID != ""
}

func (s *Store) indexEmailFile(folderID int64, filePath string, imapUID ...uint32) (int64, string, error) {
	var uidVal *uint32
	if len(imapUID) > 0 && imapUID[0] > 0 {
		uidVal = &imapUID[0]
	}
	return s.indexEmailFileWithRemote(folderID, filePath, remoteRef{imapUID: uidVal})
}

func (s *Store) indexEmailFileWithRemote(folderID int64, filePath string, ref remoteRef) (int64, string, error) {
	if s == nil || s.DB == nil || s.DB.DB == nil {
		return 0, filePath, fmt.Errorf("mailstore database is not initialized")
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return 0, filePath, fmt.Errorf("failed to read email file %s: %w", filePath, err)
	}

	parsed, err := parser.ParseEmail(data)
	if err != nil {
		return 0, filePath, fmt.Errorf("failed to parse email file %s: %w", filePath, err)
	}

	flags := maildir.ExtractFlags(filePath)
	isRead := maildir.IsRead(filePath)
	isReplied := maildir.IsReplied(filePath)

	msgID := mailid.CleanMsgID(parsed.MessageID)
	if msgID == "" {
		// Fallback for draft or synthesized emails without Message-ID.
		if ref.gmailMsgID != "" {
			msgID = fmt.Sprintf("gen-gmail-%d-%s", folderID, ref.gmailMsgID)
		} else {
			msgID = fmt.Sprintf("undine-%d-%d@local", folderID, parsed.EpochTimestamp)
		}
	}
	if !isReplied && s.DB.HasRepliedEvidence(msgID) {
		isReplied = true
		if isMaildirFilePath(filePath) {
			mdStore := s.Maildir
			if mdStore == nil {
				mdStore = maildir.NewMaildirStore("")
			}
			updatedPath, flagErr := mdStore.AddFlag(filePath, constants.FlagReplied)
			if flagErr != nil {
				log.Printf("[mailstore] warning: failed to add R flag to %s: %v", filePath, flagErr)
			} else if updatedPath != "" {
				filePath = updatedPath
				flags = maildir.ExtractFlags(filePath)
			}
		}
	}
	flags = s.DB.InheritCustomTags(msgID, flags)

	id, err := s.DB.UpsertMessage(database.MessageRecord{
		MessageID:        msgID,
		FolderID:         folderID,
		IMAPUID:          ref.imapUID,
		GmailMsgID:       ref.gmailMsgID,
		GmailThreadID:    ref.gmailThreadID,
		FilePath:         filePath,
		Subject:          parsed.Subject,
		FromName:         parsed.FromName,
		FromAddr:         parsed.FromAddr,
		ToAddr:           parsed.ToAddr,
		CcAddr:           parsed.CcAddr,
		Date:             parsed.Date,
		EpochTimestamp:   parsed.EpochTimestamp,
		InReplyTo:        parsed.InReplyTo,
		ReferencesHeader: parsed.ReferencesHeader,
		BodyPlain:        parsed.BodyPlain,
		IsPatch:          parsed.IsPatch,
		IsRead:           isRead,
		IsReplied:        isReplied,
		HasNotes:         false,
		Flags:            flags,
	})
	return id, filePath, err
}

// IndexEmailFile reads a raw .eml file from disk, parses it, synchronizes replied
// and custom tag metadata across folders, and persists it into the database.
func (s *Store) IndexEmailFile(folderID int64, filePath string, imapUID ...uint32) (int64, error) {
	id, _, err := s.indexEmailFile(folderID, filePath, imapUID...)
	return id, err
}

// IndexGmailEmailFile reads a raw .eml file downloaded from Gmail, parses it,
// synchronizes replied and custom tag metadata across folders, and persists it with Gmail IDs.
func (s *Store) IndexGmailEmailFile(folderID int64, filePath, gmailMsgID, gmailThreadID string) (int64, error) {
	id, _, err := s.indexEmailFileWithRemote(folderID, filePath, remoteRef{
		gmailMsgID:    gmailMsgID,
		gmailThreadID: gmailThreadID,
	})
	return id, err
}

func (s *Store) insertHeaderSummaryWithRemote(folderID int64, ref remoteRef, headersBytes []byte, isRead bool, flags string) (int64, error) {
	if s == nil || s.DB == nil || s.DB.DB == nil {
		return 0, fmt.Errorf("mailstore database is not initialized")
	}

	parsed, err := parser.ParseEmail(headersBytes)
	if err != nil {
		return 0, fmt.Errorf("failed to parse email headers: %w", err)
	}

	msgID := mailid.CleanMsgID(parsed.MessageID)
	if msgID == "" {
		if ref.imapUID != nil && *ref.imapUID > 0 {
			msgID = fmt.Sprintf("gen-imap-%d-%d", folderID, *ref.imapUID)
		} else if ref.gmailMsgID != "" {
			msgID = fmt.Sprintf("gen-gmail-%d-%s", folderID, ref.gmailMsgID)
		} else {
			msgID = fmt.Sprintf("gen-remote-%d-%d", folderID, parsed.EpochTimestamp)
		}
	}

	isReplied := hasRepliedFlagToken(flags)
	if !isReplied && s.DB.HasRepliedEvidence(msgID) {
		isReplied = true
		flags = ensureRepliedFlagToken(flags, ref.isRemote())
	}
	flags = s.DB.InheritCustomTags(msgID, flags)

	revCommit, err := s.DB.GetReviewCommit(msgID)
	if err != nil {
		return 0, fmt.Errorf("lookup review commit for %s: %w", msgID, err)
	}

	return s.DB.UpsertHeaderSummary(database.MessageRecord{
		MessageID:        msgID,
		FolderID:         folderID,
		IMAPUID:          ref.imapUID,
		GmailMsgID:       ref.gmailMsgID,
		GmailThreadID:    ref.gmailThreadID,
		Subject:          parsed.Subject,
		FromName:         parsed.FromName,
		FromAddr:         parsed.FromAddr,
		ToAddr:           parsed.ToAddr,
		CcAddr:           parsed.CcAddr,
		Date:             parsed.Date,
		EpochTimestamp:   parsed.EpochTimestamp,
		InReplyTo:        parsed.InReplyTo,
		ReferencesHeader: parsed.ReferencesHeader,
		IsRead:           isRead,
		IsReplied:        isReplied,
		Flags:            flags,
		ReviewCommitID:   revCommit,
	})
}

// InsertHeaderSummary parses lightweight IMAP header bytes and persists a
// header-only message summary without a backing body file.
func (s *Store) InsertHeaderSummary(folderID int64, imapUID uint32, headersBytes []byte, isRead bool, flags string) (int64, error) {
	return s.insertHeaderSummaryWithRemote(folderID, remoteRef{imapUID: &imapUID}, headersBytes, isRead, flags)
}

// InsertGmailHeaderSummary parses lightweight Gmail header bytes and persists a
// header-only message summary without a backing body file.
func (s *Store) InsertGmailHeaderSummary(folderID int64, gmailMsgID, gmailThreadID string, headersBytes []byte, isRead bool, flags string) (int64, error) {
	return s.insertHeaderSummaryWithRemote(folderID, remoteRef{
		gmailMsgID:    gmailMsgID,
		gmailThreadID: gmailThreadID,
	}, headersBytes, isRead, flags)
}

// StoreAndIndex writes raw RFC 5322 email bytes into Maildir under folderName
// and indexes the resulting file in SQLite, returning the DB ID and actual on-disk path.
func (s *Store) StoreAndIndex(folderName string, isIMAP bool, raw []byte, flags string, imapUID ...uint32) (int64, string, error) {
	if s == nil || s.DB == nil || s.DB.DB == nil || s.Maildir == nil {
		return 0, "", fmt.Errorf("mailstore database and maildir must be initialized")
	}
	if err := s.Maildir.EnsureFolder(folderName); err != nil {
		return 0, "", fmt.Errorf("ensure maildir folder %s: %w", folderName, err)
	}
	folder, err := s.DB.GetOrCreateFolder(folderName, isIMAP)
	if err != nil {
		return 0, "", fmt.Errorf("get/create db folder %s: %w", folderName, err)
	}
	savedPath, err := s.Maildir.AddMessage(folderName, raw, flags)
	if err != nil {
		return 0, "", fmt.Errorf("store maildir message in %s: %w", folderName, err)
	}
	dbID, indexedPath, err := s.indexEmailFile(folder.ID, savedPath, imapUID...)
	if err != nil {
		// Best-effort cleanup so Maildir and SQLite do not diverge on indexing failure.
		_ = s.Maildir.DeleteMessage(indexedPath)
		return 0, "", err
	}
	return dbID, indexedPath, nil
}
