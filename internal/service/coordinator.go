package service

import (
	"context"
	"errors"
	"strings"
	"sync"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/events"
	"undined-go/internal/imap"
	"undined-go/internal/storage/database"
)

// MultiProviderCoordinator routes folder synchronization, on-demand hydration,
// flag/tag propagation, and remote message trashing across IMAP and Gmail backends.
type MultiProviderCoordinator struct {
	cfg   *config.Config
	db    *database.Database
	imap  *imap.Poller
	gmail GmailSyncBackend
}

// NewMultiProviderCoordinator creates a coordinator delegating IMAP and Gmail
// sync operations to the provided backends. Either backend may be nil.
func NewMultiProviderCoordinator(
	cfg *config.Config,
	db *database.Database,
	imapPoller *imap.Poller,
	gmailBackend GmailSyncBackend,
) *MultiProviderCoordinator {
	if isNilInterfaceValue(gmailBackend) {
		gmailBackend = nil
	}
	return &MultiProviderCoordinator{
		cfg:   cfg,
		db:    db,
		imap:  imapPoller,
		gmail: gmailBackend,
	}
}

// HasAnyBackend reports whether at least one remote sync backend (IMAP or Gmail) is wired.
func (c *MultiProviderCoordinator) HasAnyBackend() bool {
	return c != nil && (c.imap != nil || c.gmail != nil)
}

// Start runs all configured sync backends concurrently until ctx is cancelled.
func (c *MultiProviderCoordinator) Start(ctx context.Context) {
	if c == nil {
		return
	}
	var wg sync.WaitGroup
	if c.imap != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.imap.Start(ctx)
		}()
	}
	if c.gmail != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.gmail.Start(ctx)
		}()
	}
	wg.Wait()
}

// SetEvents attaches hub to all configured sync backends.
func (c *MultiProviderCoordinator) SetEvents(hub *events.Hub) {
	if c == nil {
		return
	}
	if c.imap != nil {
		c.imap.SetEvents(hub)
	}
	if c.gmail != nil {
		c.gmail.SetEvents(hub)
	}
}

func (c *MultiProviderCoordinator) resolveFolderProvider(folderID int64, folderName string) string {
	var dbName string
	var dbProvider string
	if c != nil && c.db != nil && c.db.DB != nil && folderID > 0 {
		if folder, err := c.db.GetFolderByID(folderID); err == nil && folder != nil {
			dbName = folder.Name
			dbProvider = folder.SyncProvider
		}
	}

	name := strings.TrimSpace(dbName)
	if name == "" {
		name = strings.TrimSpace(folderName)
	}
	if c != nil && c.cfg != nil && name != "" {
		if c.cfg.Gmail.Enabled && len(c.cfg.Gmail.SyncLabels) > 0 {
			if mappings, err := config.ParseGmailSyncLabels(c.cfg.Gmail.SyncLabels); err == nil {
				for _, m := range mappings {
					if strings.EqualFold(m.LocalFolder, name) {
						return constants.SyncProviderGmail
					}
				}
			}
		}
		if c.cfg.IMAP.Enabled {
			for _, f := range c.cfg.IMAP.SyncFolders {
				if strings.EqualFold(strings.TrimSpace(f), name) {
					return constants.SyncProviderIMAP
				}
			}
		}
	}
	if dbProvider == constants.SyncProviderGmail || dbProvider == constants.SyncProviderIMAP {
		return dbProvider
	}
	return ""
}

func (c *MultiProviderCoordinator) syncerForFolder(folderID int64, folderName string) (FolderSynchronizer, string) {
	if c == nil {
		return nil, ""
	}
	provider := c.resolveFolderProvider(folderID, folderName)
	switch provider {
	case constants.SyncProviderGmail:
		if c.gmail != nil {
			return c.gmail, constants.SyncProviderGmail
		}
		return nil, constants.SyncProviderGmail
	case constants.SyncProviderIMAP:
		if c.imap != nil {
			return c.imap, constants.SyncProviderIMAP
		}
		return nil, constants.SyncProviderIMAP
	default:
		if c.imap != nil {
			return c.imap, constants.SyncProviderIMAP
		}
		if c.gmail != nil {
			return c.gmail, constants.SyncProviderGmail
		}
		return nil, ""
	}
}

// IsFolderSyncing reports whether the backend owning folderID has an active sync.
func (c *MultiProviderCoordinator) IsFolderSyncing(folderID int64) bool {
	syncer, _ := c.syncerForFolder(folderID, "")
	if syncer == nil {
		return false
	}
	return syncer.IsFolderSyncing(folderID)
}

// SyncFullFolder triggers a synchronous full-folder reconciliation on the owning backend.
func (c *MultiProviderCoordinator) SyncFullFolder(folderID int64, folderName string) (int, error) {
	syncer, provider := c.syncerForFolder(folderID, folderName)
	if syncer == nil {
		switch provider {
		case constants.SyncProviderGmail:
			return 0, errors.New("gmail synchronizer not configured")
		case constants.SyncProviderIMAP:
			return 0, errors.New("IMAP synchronizer not configured")
		default:
			return 0, errors.New("mail synchronizer not configured")
		}
	}
	return syncer.SyncFullFolder(folderID, folderName)
}

// GetSyncStatus returns the current sync status for folderID from its owning backend.
func (c *MultiProviderCoordinator) GetSyncStatus(folderID int64) imap.SyncStatus {
	syncer, _ := c.syncerForFolder(folderID, "")
	if syncer == nil {
		return imap.SyncStatus{
			FolderID: folderID,
			Status:   "idle",
		}
	}
	return syncer.GetSyncStatus(folderID)
}

// CancelFolderSync requests cancellation of an active sync for folderID on its owning backend.
func (c *MultiProviderCoordinator) CancelFolderSync(folderID int64) bool {
	syncer, _ := c.syncerForFolder(folderID, "")
	if syncer == nil {
		return false
	}
	return syncer.CancelFolderSync(folderID)
}

// ProcessTagSyncQueue flushes pending remote tag-sync queue items across all wired backends.
func (c *MultiProviderCoordinator) ProcessTagSyncQueue() (int, error) {
	if c == nil {
		return 0, nil
	}
	total := 0
	var errs []error
	if c.imap != nil {
		n, err := c.imap.ProcessTagSyncQueue()
		total += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	if c.gmail != nil {
		n, err := c.gmail.ProcessTagSyncQueue()
		total += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

func (c *MultiProviderCoordinator) resolveMessageFolderName(msg *database.Message) string {
	if msg == nil {
		return ""
	}
	if msg.FolderName != "" {
		return msg.FolderName
	}
	if c != nil && c.db != nil && c.db.DB != nil && msg.FolderID > 0 {
		if folder, err := c.db.GetFolderByID(msg.FolderID); err == nil && folder != nil {
			return folder.Name
		}
	}
	return ""
}

// HydrateRemoteMessage downloads and caches msg's full body on demand from Gmail or IMAP.
func (c *MultiProviderCoordinator) HydrateRemoteMessage(msg *database.Message) (*database.Message, error) {
	if c == nil || msg == nil {
		return msg, nil
	}
	folderName := c.resolveMessageFolderName(msg)
	if msg.GmailMsgID != "" {
		if c.gmail == nil {
			return nil, errors.New("gmail hydration is not configured")
		}
		return c.gmail.HydrateMessage(folderName, msg.FolderID, msg.GmailMsgID, msg.ID)
	}
	if msg.IMAPUID != nil && *msg.IMAPUID > 0 {
		folderProvider := c.resolveFolderProvider(msg.FolderID, folderName)
		if c.gmail != nil && msg.MessageID != "" && (c.imap == nil || folderProvider == constants.SyncProviderGmail) {
			return c.gmail.HydrateMessageByRFCMessageID(folderName, msg.FolderID, msg.MessageID, msg.ID)
		}
		if c.imap == nil {
			return nil, errors.New("IMAP hydration is not configured")
		}
		return c.imap.FetchAndHydrateMessage(folderName, msg.FolderID, *msg.IMAPUID, msg.ID)
	}
	if c.gmail != nil && msg.MessageID != "" && c.resolveFolderProvider(msg.FolderID, folderName) == constants.SyncProviderGmail {
		return c.gmail.HydrateMessageByRFCMessageID(folderName, msg.FolderID, msg.MessageID, msg.ID)
	}
	return msg, nil
}

// FetchAndHydrateMessage satisfies IMAPBodyFetcher by forwarding to the IMAP poller.
func (c *MultiProviderCoordinator) FetchAndHydrateMessage(folderName string, folderID int64, imapUID uint32, messageDBID int64) (*database.Message, error) {
	if c == nil || c.imap == nil {
		return nil, errors.New("IMAP hydration is not configured")
	}
	return c.imap.FetchAndHydrateMessage(folderName, folderID, imapUID, messageDBID)
}

// MarkMessageReadMsg updates remote read/unread state on Gmail or IMAP for msg.
func (c *MultiProviderCoordinator) MarkMessageReadMsg(msg *database.Message, isRead bool) error {
	if c == nil || msg == nil {
		return nil
	}
	if msg.GmailMsgID != "" {
		if c.gmail != nil {
			return c.gmail.MarkMessageRead(msg.GmailMsgID, isRead)
		}
		return nil
	}
	if msg.IMAPUID != nil && *msg.IMAPUID > 0 {
		folderName := c.resolveMessageFolderName(msg)
		if folderName != "" && c.imap != nil {
			return c.imap.MarkIMAPMessageRead(folderName, *msg.IMAPUID, isRead)
		}
	}
	return nil
}

// MarkMessageRepliedMsg updates remote replied state on Gmail or IMAP for msg.
func (c *MultiProviderCoordinator) MarkMessageRepliedMsg(msg *database.Message, isReplied bool) error {
	if c == nil || msg == nil {
		return nil
	}
	if msg.GmailMsgID != "" {
		if c.gmail != nil {
			return c.gmail.MarkMessageReplied(msg.GmailMsgID, isReplied)
		}
		return nil
	}
	if msg.IMAPUID != nil && *msg.IMAPUID > 0 {
		folderName := c.resolveMessageFolderName(msg)
		if folderName != "" && c.imap != nil {
			return c.imap.MarkIMAPMessageReplied(folderName, *msg.IMAPUID, isReplied)
		}
	}
	return nil
}

// UpdateMessageCustomTagsMsg updates custom tags/labels on Gmail or IMAP for msg.
func (c *MultiProviderCoordinator) UpdateMessageCustomTagsMsg(msg *database.Message, addTags, removeTags []string) error {
	if c == nil || msg == nil {
		return nil
	}
	if msg.GmailMsgID != "" {
		if c.gmail != nil {
			return c.gmail.UpdateMessageCustomTags(msg.GmailMsgID, addTags, removeTags)
		}
		return nil
	}
	if msg.IMAPUID != nil && *msg.IMAPUID > 0 {
		folderName := c.resolveMessageFolderName(msg)
		if folderName != "" && c.imap != nil {
			return c.imap.UpdateIMAPMessageCustomTags(folderName, *msg.IMAPUID, addTags, removeTags)
		}
	}
	return nil
}

// MarkMessageRead satisfies IMAPSyncer by updating \Seen via the IMAP backend.
func (c *MultiProviderCoordinator) MarkMessageRead(folderName string, imapUID uint32, isRead bool) error {
	if c == nil || c.imap == nil || folderName == "" || imapUID == 0 {
		return nil
	}
	return c.imap.MarkIMAPMessageRead(folderName, imapUID, isRead)
}

// MarkMessageReplied satisfies IMAPSyncer by updating \Answered via the IMAP backend.
func (c *MultiProviderCoordinator) MarkMessageReplied(folderName string, imapUID uint32, isReplied bool) error {
	if c == nil || c.imap == nil || folderName == "" || imapUID == 0 {
		return nil
	}
	return c.imap.MarkIMAPMessageReplied(folderName, imapUID, isReplied)
}

// UpdateMessageCustomTags satisfies IMAPSyncer by updating custom keywords via the IMAP backend.
func (c *MultiProviderCoordinator) UpdateMessageCustomTags(_ int64, _ int64, folderName string, imapUID uint32, addTags, removeTags []string) error {
	if c == nil || c.imap == nil || folderName == "" || imapUID == 0 {
		return nil
	}
	return c.imap.UpdateIMAPMessageCustomTags(folderName, imapUID, addTags, removeTags)
}

// TrashRemoteMessage moves msg to Trash on its remote Gmail backend when backed by Gmail.
func (c *MultiProviderCoordinator) TrashRemoteMessage(msg *database.Message) error {
	if c == nil || msg == nil || msg.GmailMsgID == "" || c.gmail == nil {
		return nil
	}
	return c.gmail.TrashMessage(msg.GmailMsgID)
}

var (
	_ FolderSynchronizer    = (*MultiProviderCoordinator)(nil)
	_ RemoteMessageHydrator = (*MultiProviderCoordinator)(nil)
	_ RemoteFlagSyncer      = (*MultiProviderCoordinator)(nil)
	_ IMAPSyncer            = (*MultiProviderCoordinator)(nil)
	_ RemoteTrasher         = (*MultiProviderCoordinator)(nil)
	_ IMAPBodyFetcher       = (*MultiProviderCoordinator)(nil)
)
