package service

import (
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
)

// MailStore coordinates Maildir file storage, RFC 5322 email parsing, and SQLite indexing.
type MailStore = mailstore.Store

// NewMailStore returns a MailStore coordinating db and md.
func NewMailStore(db *database.Database, md *maildir.MaildirStore) *MailStore {
	return mailstore.New(db, md)
}
