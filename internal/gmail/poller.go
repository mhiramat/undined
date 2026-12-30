package gmail

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/events"
	"undined-go/internal/imap"
	"undined-go/internal/service"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
	"undined-go/internal/storage/parser"
)

const (
	gmailMetadataWorkers       = 5
	gmailBootstrapSummaryLimit = 100
	gmailListPageSize          = 500
	gmailTagSyncBatchLimit     = 100
	gmailTagSyncMaxAttempts    = 5
	maxGmailPaginationPages    = 1000
	defaultOperationTimeout    = 15 * time.Minute
	defaultReauthCooldown      = 5 * time.Minute
)

var gmailSummaryHeaders = []string{
	"Message-ID",
	"Date",
	"From",
	"To",
	"Cc",
	"Subject",
	"In-Reply-To",
	"References",
	"Review-Commit-ID",
}

// Poller manages incremental and full-folder Gmail API synchronization.
type Poller struct {
	Config  *config.Config
	Maildir *maildir.MaildirStore
	DB      *database.Database
	Client  *Client
	Labels  *LabelRegistry
	Events  *events.Hub

	tokenStore      *TokenStore
	initErr         error
	mu              sync.RWMutex
	tagSyncMu       sync.Mutex
	pollSlotInit    sync.Once
	pollSem         chan struct{}
	syncProgress    map[int64]*imap.SyncStatus
	cancelRequested map[int64]bool
	syncCancels     map[int64]context.CancelFunc
	stopCh          chan struct{}
	immediateSyncCh chan struct{}

	reauthBackoffActive bool
	reauthBackoffUntil  time.Time
	reauthEventSent     bool
	reauthCooldown      time.Duration
}

// NewPoller creates a Gmail Poller, initializing TokenStore, Client, and LabelRegistry from cfg when omitted.
func NewPoller(cfg *config.Config, store *maildir.MaildirStore, db *database.Database, client *Client, labels *LabelRegistry) *Poller {
	tokenStore, resolvedClient, resolvedLabels, initErr := initGmailDepsFromConfig(cfg, db, client, labels)
	if initErr != nil {
		log.Printf("Gmail poller initialization warning: %v", initErr)
	}
	return &Poller{
		Config:          cfg,
		Maildir:         store,
		DB:              db,
		Client:          resolvedClient,
		Labels:          resolvedLabels,
		tokenStore:      tokenStore,
		initErr:         initErr,
		syncProgress:    make(map[int64]*imap.SyncStatus),
		cancelRequested: make(map[int64]bool),
		syncCancels:     make(map[int64]context.CancelFunc),
		immediateSyncCh: make(chan struct{}, 1),
		reauthCooldown:  defaultReauthCooldown,
	}
}

// NewPollerFromConfig creates a Gmail Poller with TokenStore, Client, and LabelRegistry initialized from cfg.
func NewPollerFromConfig(cfg *config.Config, store *maildir.MaildirStore, db *database.Database) (*Poller, error) {
	tokenStore, client, labels, err := initGmailDepsFromConfig(cfg, db, nil, nil)
	if err != nil {
		return nil, err
	}
	return &Poller{
		Config:          cfg,
		Maildir:         store,
		DB:              db,
		Client:          client,
		Labels:          labels,
		tokenStore:      tokenStore,
		syncProgress:    make(map[int64]*imap.SyncStatus),
		cancelRequested: make(map[int64]bool),
		syncCancels:     make(map[int64]context.CancelFunc),
		immediateSyncCh: make(chan struct{}, 1),
		reauthCooldown:  defaultReauthCooldown,
	}, nil
}

// NewMCPPoller creates an inactive Gmail Poller for MCP/agentic on-demand hydration using
// dedicated MCP OAuth credentials and token file (never sharing the human-facing token).
// When MCP client credentials (mcp_credentials_file or mcp_client_id) are not configured,
// remote Gmail access via MCP is disabled even if a token file exists on disk.
func NewMCPPoller(cfg *config.Config, store *maildir.MaildirStore, db *database.Database) *Poller {
	basePoller := &Poller{
		Config:          cfg,
		Maildir:         store,
		DB:              db,
		syncProgress:    make(map[int64]*imap.SyncStatus),
		cancelRequested: make(map[int64]bool),
		syncCancels:     make(map[int64]context.CancelFunc),
		immediateSyncCh: make(chan struct{}, 1),
		reauthCooldown:  defaultReauthCooldown,
	}
	if cfg == nil {
		basePoller.initErr = errors.New("gmail MCP access is disabled: configuration is nil")
		return basePoller
	}
	clientID, clientSecret, credErr := cfg.Gmail.ResolveMCPClientCredentials()
	if credErr != nil {
		basePoller.initErr = fmt.Errorf("gmail MCP access is disabled: %w (configure [gmail].mcp_credentials_file or mcp_client_id and run 'undined auth gmail login --mcp')", credErr)
		return basePoller
	}
	dataDir := resolveGmailDataDir(cfg)
	tokenPath := cfg.Gmail.ResolveMCPTokenPath(dataDir)
	timeout := defaultHTTPTimeout
	if cfg.Gmail.TimeoutSeconds > 0 {
		timeout = time.Duration(cfg.Gmail.TimeoutSeconds * float64(time.Second))
	}
	httpClient := NewHardenedHTTPClient(timeout)
	tokenStore := NewTokenStoreAtPath(tokenPath, clientID, clientSecret, Endpoints{}, httpClient)
	basePoller.tokenStore = tokenStore
	basePoller.Client = NewClient(tokenStore, httpClient)
	return basePoller
}

func initClientFromConfig(cfg *config.Config, client *Client) (*TokenStore, *Client, error) {
	if client != nil {
		return client.tokenStore, client, nil
	}
	dataDir := resolveGmailDataDir(cfg)
	var clientID, clientSecret string
	timeout := defaultHTTPTimeout
	if cfg != nil {
		id, secret, credErr := cfg.Gmail.ResolveClientCredentials()
		if credErr != nil {
			if cfg.Gmail.Enabled {
				return nil, nil, fmt.Errorf("resolve gmail client credentials: %w", credErr)
			}
		} else {
			clientID = id
			clientSecret = secret
		}
		if cfg.Gmail.TimeoutSeconds > 0 {
			timeout = time.Duration(cfg.Gmail.TimeoutSeconds * float64(time.Second))
		}
	}
	httpClient := NewHardenedHTTPClient(timeout)
	tokenStore := NewTokenStore(dataDir, clientID, clientSecret, Endpoints{}, httpClient)
	client = NewClient(tokenStore, httpClient)
	return tokenStore, client, nil
}

func initGmailDepsFromConfig(cfg *config.Config, db *database.Database, client *Client, labels *LabelRegistry) (*TokenStore, *Client, *LabelRegistry, error) {
	tokenStore, resolvedClient, err := initClientFromConfig(cfg, client)
	if err != nil {
		return nil, nil, nil, err
	}

	if labels == nil {
		labels, err = NewLabelRegistry(resolvedClient, db, cfg)
		if err != nil {
			return tokenStore, resolvedClient, nil, err
		}
	}
	return tokenStore, resolvedClient, labels, nil
}

// TokenStore returns the Poller's OAuth2 TokenStore, or nil if uninitialized.
func (p *Poller) TokenStore() *TokenStore {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.tokenStore
}

func resolveGmailDataDir(cfg *config.Config) string {
	if cfg != nil {
		if trimmed := strings.TrimSpace(cfg.General.DataDir); trimmed != "" {
			return config.ExpandPath(trimmed)
		}
		if trimmedDB := strings.TrimSpace(cfg.General.DBPath); trimmedDB != "" {
			return filepath.Dir(config.ExpandPath(trimmedDB))
		}
	}
	return config.ExpandPath(constants.DefaultDataDir)
}

// SetEvents attaches an Event Hub to the Gmail Poller.
func (p *Poller) SetEvents(hub *events.Hub) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Events = hub
}

func (p *Poller) mailStore() *mailstore.Store {
	return mailstore.New(p.DB, p.Maildir)
}

func (p *Poller) getPollSem() chan struct{} {
	p.pollSlotInit.Do(func() {
		p.pollSem = make(chan struct{}, 1)
	})
	return p.pollSem
}

func (p *Poller) acquirePollSlot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sem := p.getPollSem()
	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-sem
			})
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *Poller) operationContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultOperationTimeout)
	if p == nil {
		return ctx, cancel
	}
	p.mu.RLock()
	stopCh := p.stopCh
	p.mu.RUnlock()
	if stopCh == nil {
		return ctx, cancel
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-done:
		}
	}()
	return ctx, sync.OnceFunc(func() {
		close(done)
		cancel()
	})
}

func (p *Poller) publishEvent(eventType string, payload any) {
	if p == nil {
		return
	}
	p.mu.RLock()
	hub := p.Events
	p.mu.RUnlock()
	if hub != nil {
		hub.Publish(eventType, payload)
	}
}

func (p *Poller) publishSyncCompleted(folderName string, newCount, removedCount int) {
	if newCount <= 0 && removedCount <= 0 {
		return
	}
	payload := map[string]any{
		"folder":    folderName,
		"new_count": newCount,
		"timestamp": time.Now().Unix(),
	}
	if removedCount > 0 {
		payload["removed_count"] = removedCount
	}
	p.publishEvent("mail.sync_completed", payload)
}

// TriggerImmediateSync requests an out-of-band PollOnce cycle from the running Start loop.
func (p *Poller) TriggerImmediateSync() {
	if p == nil || p.immediateSyncCh == nil {
		return
	}
	select {
	case p.immediateSyncCh <- struct{}{}:
	default:
	}
}

// ClearReauthBackoff resets any active re-authentication backoff and sticky TokenStore reauth state.
func (p *Poller) ClearReauthBackoff() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.reauthBackoffActive = false
	p.reauthBackoffUntil = time.Time{}
	p.reauthEventSent = false
	ts := p.tokenStore
	p.mu.Unlock()
	if ts != nil {
		ts.ClearReauth()
	}
}

func (p *Poller) checkReauthBackoff() error {
	p.mu.Lock()
	active := p.reauthBackoffActive
	until := p.reauthBackoffUntil
	ts := p.tokenStore
	p.mu.Unlock()

	if !active {
		return nil
	}

	if ts != nil {
		st := ts.Status()
		if st.HasToken && st.Authenticated && !st.NeedsReauth {
			p.ClearReauthBackoff()
			return nil
		}
	}

	if time.Now().Before(until) {
		return ErrReauthRequired
	}
	return nil
}

func (p *Poller) clearReauthOnSuccess() {
	p.mu.Lock()
	p.reauthBackoffActive = false
	p.reauthBackoffUntil = time.Time{}
	p.reauthEventSent = false
	p.mu.Unlock()
}

func (p *Poller) handleAuthError(err error) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrReauthRequired) {
		return err
	}

	p.mu.Lock()
	cooldown := p.reauthCooldown
	if cooldown <= 0 {
		cooldown = defaultReauthCooldown
	}
	p.reauthBackoffActive = true
	p.reauthBackoffUntil = time.Now().Add(cooldown)
	shouldPublish := !p.reauthEventSent
	p.reauthEventSent = true
	p.mu.Unlock()

	if shouldPublish {
		p.publishEvent("auth.gmail_updated", map[string]any{
			"provider":      constants.SyncProviderGmail,
			"needs_reauth":  true,
			"authenticated": false,
			"timestamp":     time.Now().Unix(),
		})
	}
	return err
}

// IsFolderSyncing reports whether a full-folder sync is actively running for folderID.
func (p *Poller) IsFolderSyncing(folderID int64) bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	st, exists := p.syncProgress[folderID]
	return exists && st.IsSyncing
}

// GetSyncStatus returns the synchronization progress snapshot for folderID.
func (p *Poller) GetSyncStatus(folderID int64) imap.SyncStatus {
	if p == nil {
		return imap.SyncStatus{FolderID: folderID, Status: "idle"}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if st, ok := p.syncProgress[folderID]; ok {
		return *st
	}
	return imap.SyncStatus{
		FolderID:  folderID,
		IsSyncing: false,
		Status:    "idle",
	}
}

// CancelFolderSync requests cancellation of an active folder sync.
func (p *Poller) CancelFolderSync(folderID int64) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	st, ok := p.syncProgress[folderID]
	if !ok || !st.IsSyncing {
		p.mu.Unlock()
		return false
	}
	p.cancelRequested[folderID] = true
	cancelFn := p.syncCancels[folderID]
	p.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	return true
}

func (p *Poller) isSyncCancelled(folderID int64) bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cancelRequested[folderID]
}

// Start runs the periodic Gmail polling loop until ctx is cancelled.
func (p *Poller) Start(ctx context.Context) {
	if p == nil {
		return
	}
	stopCh := make(chan struct{})
	p.mu.Lock()
	p.stopCh = stopCh
	p.mu.Unlock()
	defer func() {
		close(stopCh)
		p.mu.Lock()
		if p.stopCh == stopCh {
			p.stopCh = nil
		}
		p.mu.Unlock()
	}()

	pollSecs := constants.DefaultGmailPollIntervalSeconds
	if p.Config != nil && p.Config.Gmail.PollIntervalSeconds > 0 {
		pollSecs = p.Config.Gmail.PollIntervalSeconds
	}
	interval := time.Duration(pollSecs) * time.Second
	if interval < constants.MinIMAPPollIntervalSeconds*time.Second {
		interval = constants.MinIMAPPollIntervalSeconds * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	if err := p.pollOnce(ctx); err != nil {
		log.Printf("Initial Gmail poll failed: %v", err)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := p.pollOnce(ctx); err != nil {
				log.Printf("Periodic Gmail poll failed: %v", err)
			}
		case <-p.immediateSyncCh:
			if err := p.pollOnce(ctx); err != nil {
				log.Printf("Immediate Gmail poll failed: %v", err)
			}
		}
	}
}

// SyncFullFolder performs a full reconciliation of folderName against its mapped Gmail label.
func (p *Poller) SyncFullFolder(folderID int64, folderName string) (int, error) {
	if p == nil || p.DB == nil || p.Client == nil || p.Labels == nil {
		return 0, fmt.Errorf("gmail poller is not initialized")
	}
	if p.initErr != nil {
		return 0, p.initErr
	}
	if p.Config != nil && !p.Config.Gmail.Enabled {
		return 0, fmt.Errorf("gmail synchronization is disabled")
	}

	ctx, cancel := p.operationContext()

	var resolvedMM MailboxMapping
	labelsSynced := false
	if folderID <= 0 {
		if err := p.Labels.SyncLabels(ctx); err != nil {
			cancel()
			return 0, p.handleAuthError(fmt.Errorf("sync gmail labels: %w", err))
		}
		labelsSynced = true
		mm, ok := p.Labels.MailboxByLocalFolder(folderName)
		if !ok || mm.GmailLabelID == "" {
			cancel()
			return 0, fmt.Errorf("gmail label mapping not found for folder %q", folderName)
		}
		resolvedMM = mm
		folder, err := p.DB.GetOrCreateProviderFolder(mm.LocalFolder, constants.SyncProviderGmail, true)
		if err != nil {
			cancel()
			return 0, fmt.Errorf("get/create gmail folder %q: %w", mm.LocalFolder, err)
		}
		folderID = folder.ID
	}

	p.mu.Lock()
	if st, exists := p.syncProgress[folderID]; exists && st.IsSyncing {
		p.mu.Unlock()
		cancel()
		return 0, fmt.Errorf("summary sync already in progress for folder %s", folderName)
	}
	p.cancelRequested[folderID] = false
	p.syncCancels[folderID] = cancel
	p.syncProgress[folderID] = &imap.SyncStatus{
		FolderID:   folderID,
		FolderName: folderName,
		IsSyncing:  true,
		Status:     "connecting",
	}
	p.mu.Unlock()
	defer func() {
		cancel()
		p.mu.Lock()
		delete(p.syncCancels, folderID)
		p.mu.Unlock()
	}()

	setErrorStatus := func(err error) (int, error) {
		if p.isSyncCancelled(folderID) {
			p.mu.Lock()
			p.syncProgress[folderID].IsSyncing = false
			p.syncProgress[folderID].Status = "cancelled"
			p.mu.Unlock()
			return 0, nil
		}
		err = p.handleAuthError(err)
		p.mu.Lock()
		p.syncProgress[folderID].IsSyncing = false
		p.syncProgress[folderID].Status = "error"
		p.syncProgress[folderID].Error = err.Error()
		p.mu.Unlock()
		return 0, err
	}

	releasePoll, slotErr := p.acquirePollSlot(ctx)
	if slotErr != nil {
		return setErrorStatus(slotErr)
	}
	defer releasePoll()

	mm := resolvedMM
	if !labelsSynced {
		if err := p.Labels.SyncLabels(ctx); err != nil {
			return setErrorStatus(fmt.Errorf("sync gmail labels: %w", err))
		}
		var ok bool
		mm, ok = p.Labels.MailboxByLocalFolder(folderName)
		if !ok || mm.GmailLabelID == "" {
			return setErrorStatus(fmt.Errorf("gmail label mapping not found for folder %q", folderName))
		}
		if _, err := p.DB.GetOrCreateProviderFolder(mm.LocalFolder, constants.SyncProviderGmail, true); err != nil {
			return setErrorStatus(fmt.Errorf("ensure gmail folder %q: %w", mm.LocalFolder, err))
		}
	}

	// Capture profile historyId before listing messages so concurrent changes are never skipped.
	prof, err := p.Client.GetProfile(ctx)
	if err != nil {
		return setErrorStatus(fmt.Errorf("fetch gmail profile for %s: %w", folderName, err))
	}
	baselineHistoryID := strings.TrimSpace(prof.HistoryID)

	serverIDs, serverIDSet, err := p.listAllLabelMessageIDs(ctx, mm.GmailLabelID, func() bool {
		return p.isSyncCancelled(folderID)
	})
	if err != nil {
		return setErrorStatus(fmt.Errorf("list gmail messages in %s: %w", folderName, err))
	}
	if p.isSyncCancelled(folderID) {
		return setErrorStatus(context.Canceled)
	}

	localIDs, err := p.DB.GetFolderGmailMsgIDs(folderID)
	if err != nil {
		return setErrorStatus(fmt.Errorf("load local gmail message ids for %s: %w", folderName, err))
	}
	localIDSet := make(map[string]bool, len(localIDs))
	removedIDs := make([]string, 0)
	for _, gid := range localIDs {
		localIDSet[gid] = true
		if !serverIDSet[gid] {
			removedIDs = append(removedIDs, gid)
		}
	}

	removedCount := 0
	if len(removedIDs) > 0 {
		n, delErr := p.deleteFolderGmailMessages(folderID, removedIDs)
		if delErr != nil {
			return setErrorStatus(fmt.Errorf("delete removed messages in %s: %w", folderName, delErr))
		}
		removedCount += n
	}

	orphanMsgs, orphanErr := p.DB.DeleteMessagesWithoutRemoteRef(folderID)
	if orphanErr != nil {
		log.Printf("Failed to purge orphan messages in gmail folder %s: %v", folderName, orphanErr)
	} else {
		p.removeMaildirFiles(orphanMsgs)
		removedCount += len(orphanMsgs)
	}

	missingIDs := make([]string, 0)
	for _, gid := range serverIDs {
		if !localIDSet[gid] {
			missingIDs = append(missingIDs, gid)
		}
	}

	p.mu.Lock()
	p.syncProgress[folderID].Total = len(missingIDs)
	p.syncProgress[folderID].Removed = removedCount
	if len(missingIDs) == 0 {
		p.mu.Unlock()
		if err := p.DB.UpdateFolderGmailMeta(folderID, mm.GmailLabelID, baselineHistoryID); err != nil {
			return setErrorStatus(fmt.Errorf("update gmail metadata for %s: %w", folderName, err))
		}
		if _, clearErr := p.DB.ClearFolderIMAPUIDs(folderID); clearErr != nil {
			log.Printf("Warning: failed to clear legacy IMAP UIDs for Gmail folder %s: %v", folderName, clearErr)
		}
		p.clearReauthOnSuccess()
		p.mu.Lock()
		p.syncProgress[folderID].IsSyncing = false
		p.syncProgress[folderID].Status = "completed"
		p.mu.Unlock()
		p.publishSyncCompleted(mm.LocalFolder, 0, removedCount)
		return 0, nil
	}
	p.syncProgress[folderID].Status = "syncing"
	p.mu.Unlock()

	syncedCount, fetchErr := p.fetchAndInsertSummaries(ctx, folderID, missingIDs, func(synced int) {
		p.mu.Lock()
		if st, exists := p.syncProgress[folderID]; exists {
			st.Synced = synced
		}
		p.mu.Unlock()
	})

	if p.isSyncCancelled(folderID) {
		p.mu.Lock()
		p.syncProgress[folderID].IsSyncing = false
		p.syncProgress[folderID].Synced = syncedCount
		p.syncProgress[folderID].Status = "cancelled"
		p.mu.Unlock()
		return syncedCount, nil
	}

	if fetchErr == nil && syncedCount < len(missingIDs) {
		fetchErr = fmt.Errorf("incomplete full sync for %s: synced %d of %d messages", folderName, syncedCount, len(missingIDs))
	}

	if fetchErr != nil {
		fetchErr = p.handleAuthError(fetchErr)
		p.mu.Lock()
		p.syncProgress[folderID].IsSyncing = false
		p.syncProgress[folderID].Synced = syncedCount
		p.syncProgress[folderID].Status = "error"
		p.syncProgress[folderID].Error = fetchErr.Error()
		p.mu.Unlock()
		return syncedCount, fetchErr
	}

	if err := p.DB.UpdateFolderGmailMeta(folderID, mm.GmailLabelID, baselineHistoryID); err != nil {
		p.mu.Lock()
		p.syncProgress[folderID].IsSyncing = false
		p.syncProgress[folderID].Synced = syncedCount
		p.syncProgress[folderID].Status = "error"
		p.syncProgress[folderID].Error = err.Error()
		p.mu.Unlock()
		return syncedCount, fmt.Errorf("update gmail checkpoint for %s: %w", folderName, err)
	}

	p.clearReauthOnSuccess()
	p.mu.Lock()
	p.syncProgress[folderID].IsSyncing = false
	p.syncProgress[folderID].Synced = syncedCount
	p.syncProgress[folderID].Status = "completed"
	p.mu.Unlock()

	p.publishSyncCompleted(mm.LocalFolder, syncedCount, removedCount)
	return syncedCount, nil
}

// PollOnce flushes pending Gmail tag sync items and performs incremental history synchronization.
func (p *Poller) PollOnce() error {
	ctx, cancel := p.operationContext()
	defer cancel()
	return p.pollOnce(ctx)
}

func (p *Poller) pollOnce(ctx context.Context) error {
	if p == nil || p.Config == nil || !p.Config.Gmail.Enabled {
		return nil
	}
	if p.initErr != nil {
		return p.initErr
	}
	if p.DB == nil || p.Client == nil || p.Labels == nil {
		return fmt.Errorf("gmail poller is not initialized")
	}

	releasePoll, err := p.acquirePollSlot(ctx)
	if err != nil {
		return err
	}
	defer releasePoll()

	if err := p.checkReauthBackoff(); err != nil {
		return err
	}

	if _, qErr := p.processTagSyncQueue(ctx); qErr != nil {
		if errors.Is(qErr, ErrReauthRequired) {
			return p.handleAuthError(qErr)
		}
		log.Printf("Gmail tag sync queue flush warning: %v", qErr)
	}

	if err := p.Labels.SyncLabels(ctx); err != nil {
		return p.handleAuthError(err)
	}

	mappings := p.Labels.MailboxMappings()
	if len(mappings) == 0 {
		p.clearReauthOnSuccess()
		return nil
	}

	activeFolders, bootstrapFolders, incrementalFolders, err := p.prepareSyncFolders(mappings)
	if err != nil {
		return err
	}
	if len(activeFolders) == 0 {
		p.clearReauthOnSuccess()
		return nil
	}

	if len(bootstrapFolders) > 0 {
		if err := p.bootstrapFolders(ctx, bootstrapFolders); err != nil {
			return p.handleAuthError(err)
		}
	}

	if len(incrementalFolders) > 0 {
		if err := p.syncHistoryFolders(ctx, incrementalFolders); err != nil {
			return p.handleAuthError(err)
		}
	}

	p.clearReauthOnSuccess()
	return nil
}

type activeGmailFolder struct {
	mapping          MailboxMapping
	folder           *database.Folder
	migratedFromIMAP bool
}

func (p *Poller) prepareSyncFolders(mappings []MailboxMapping) (all, bootstrap, incremental []activeGmailFolder, err error) {
	all = make([]activeGmailFolder, 0, len(mappings))
	bootstrap = make([]activeGmailFolder, 0)
	incremental = make([]activeGmailFolder, 0)

	for _, mm := range mappings {
		folder, dbErr := p.DB.GetOrCreateProviderFolder(mm.LocalFolder, constants.SyncProviderGmail, true)
		if dbErr != nil {
			return nil, nil, nil, fmt.Errorf("get/create gmail folder %q: %w", mm.LocalFolder, dbErr)
		}
		if mm.GmailLabelID == "" {
			log.Printf("Gmail sync warning: remote label %q for folder %q not found", mm.GmailLabel, mm.LocalFolder)
			continue
		}
		legacyIMAPCount, countErr := p.DB.CountFolderIMAPOnlyMessages(folder.ID)
		if countErr != nil {
			log.Printf("Gmail sync warning: failed to count legacy IMAP messages in %s: %v", mm.LocalFolder, countErr)
		}
		migratedFromIMAP := legacyIMAPCount > 0
		af := activeGmailFolder{
			mapping:          mm,
			folder:           folder,
			migratedFromIMAP: migratedFromIMAP,
		}
		all = append(all, af)
		if strings.TrimSpace(folder.GmailHistoryID) == "" || migratedFromIMAP {
			bootstrap = append(bootstrap, af)
		} else {
			incremental = append(incremental, af)
		}
	}
	return all, bootstrap, incremental, nil
}

func (p *Poller) bootstrapFolders(ctx context.Context, folders []activeGmailFolder) error {
	prof, err := p.Client.GetProfile(ctx)
	if err != nil {
		return fmt.Errorf("fetch gmail profile for bootstrap: %w", err)
	}
	baselineHistoryID := strings.TrimSpace(prof.HistoryID)

	for _, af := range folders {
		localIDs, err := p.DB.GetFolderGmailMsgIDs(af.folder.ID)
		if err != nil {
			return fmt.Errorf("load local gmail ids for %s: %w", af.mapping.LocalFolder, err)
		}
		localSet := make(map[string]bool, len(localIDs))
		for _, gid := range localIDs {
			localSet[gid] = true
		}

		var missingIDs []string
		if af.migratedFromIMAP {
			log.Printf("Gmail folder %s contains legacy IMAP-synced messages; running full header backfill from Gmail", af.mapping.LocalFolder)
			serverIDs, _, listErr := p.listAllLabelMessageIDs(ctx, af.mapping.GmailLabelID, nil)
			if listErr != nil {
				return fmt.Errorf("list all gmail messages for IMAP-to-Gmail migration in %s: %w", af.mapping.LocalFolder, listErr)
			}
			missingIDs = make([]string, 0, len(serverIDs))
			for _, gid := range serverIDs {
				if !localSet[gid] {
					missingIDs = append(missingIDs, gid)
				}
			}
		} else {
			var listErr error
			missingIDs, listErr = p.listLatestMissingIDs(ctx, af.mapping.GmailLabelID, localSet, gmailBootstrapSummaryLimit)
			if listErr != nil {
				return fmt.Errorf("list bootstrap messages for %s: %w", af.mapping.LocalFolder, listErr)
			}
		}

		syncedCount, fetchErr := p.fetchAndInsertSummaries(ctx, af.folder.ID, missingIDs, nil)
		if fetchErr != nil {
			return fetchErr
		}
		if syncedCount < len(missingIDs) {
			return fmt.Errorf("incomplete bootstrap sync for %s: synced %d of %d messages", af.mapping.LocalFolder, syncedCount, len(missingIDs))
		}

		if af.migratedFromIMAP {
			cleared, clearErr := p.DB.ClearFolderIMAPUIDs(af.folder.ID)
			if clearErr != nil {
				return fmt.Errorf("clear legacy IMAP UIDs for %s: %w", af.mapping.LocalFolder, clearErr)
			}
			if cleared > 0 {
				log.Printf("Cleared %d legacy IMAP UID(s) in migrated Gmail folder %s", cleared, af.mapping.LocalFolder)
			}
		}

		if err := p.DB.UpdateFolderGmailMeta(af.folder.ID, af.mapping.GmailLabelID, baselineHistoryID); err != nil {
			return fmt.Errorf("persist bootstrap gmail history for %s: %w", af.mapping.LocalFolder, err)
		}

		p.publishSyncCompleted(af.mapping.LocalFolder, syncedCount, 0)
	}
	return nil
}

func (p *Poller) syncHistoryFolders(ctx context.Context, folders []activeGmailFolder) error {
	minHistNum := uint64(0)
	minHistStr := ""
	needBootstrap := make([]activeGmailFolder, 0)
	validFolders := make([]activeGmailFolder, 0, len(folders))

	for _, af := range folders {
		histStr := strings.TrimSpace(af.folder.GmailHistoryID)
		val, parseErr := strconv.ParseUint(histStr, 10, 64)
		if parseErr != nil || val == 0 {
			needBootstrap = append(needBootstrap, af)
			continue
		}
		validFolders = append(validFolders, af)
		if minHistStr == "" || val < minHistNum {
			minHistNum = val
			minHistStr = histStr
		}
	}

	if len(needBootstrap) > 0 {
		if err := p.bootstrapFolders(ctx, needBootstrap); err != nil {
			return err
		}
	}
	if len(validFolders) == 0 {
		return nil
	}

	records, latestHistoryID, err := p.fetchAllHistory(ctx, minHistStr)
	if errors.Is(err, ErrHistoryExpired) {
		return p.reconcileExpiredHistory(ctx, validFolders)
	}
	if err != nil {
		return err
	}

	addedByFolder, removedByFolder, err := p.applyHistoryRecords(ctx, validFolders, records)
	if err != nil {
		return err
	}

	if latestHistoryID == "" && len(records) > 0 {
		latestHistoryID = strings.TrimSpace(records[len(records)-1].ID)
	}

	latestNum, latestValid := parseHistoryIDUint(latestHistoryID)
	for _, af := range validFolders {
		if latestValid {
			curNum, curValid := parseHistoryIDUint(af.folder.GmailHistoryID)
			if !curValid || latestNum > curNum {
				if err := p.DB.UpdateFolderGmailMeta(af.folder.ID, af.mapping.GmailLabelID, latestHistoryID); err != nil {
					return fmt.Errorf("advance gmail history for %s: %w", af.mapping.LocalFolder, err)
				}
			}
		}
		p.publishSyncCompleted(af.mapping.LocalFolder, addedByFolder[af.folder.ID], removedByFolder[af.folder.ID])
	}
	return nil
}

func (p *Poller) fetchAllHistory(ctx context.Context, startHistoryID string) ([]HistoryRecord, string, error) {
	records := make([]HistoryRecord, 0)
	latestHistoryID := ""
	pageToken := ""
	seenTokens := make(map[string]struct{})

	for page := 1; ; page++ {
		if page > maxGmailPaginationPages {
			return nil, "", fmt.Errorf("gmail history pagination exceeded %d pages", maxGmailPaginationPages)
		}
		resp, err := p.Client.ListHistory(ctx, startHistoryID, pageToken)
		if err != nil {
			return nil, "", err
		}
		if trimmed := strings.TrimSpace(resp.HistoryID); trimmed != "" {
			latestHistoryID = trimmed
		}
		records = append(records, resp.History...)
		next := strings.TrimSpace(resp.NextPageToken)
		if next == "" {
			break
		}
		if _, seen := seenTokens[next]; seen {
			return nil, "", fmt.Errorf("gmail history pagination repeated pageToken %q", next)
		}
		seenTokens[next] = struct{}{}
		pageToken = next
	}
	return records, latestHistoryID, nil
}

func (p *Poller) reconcileExpiredHistory(ctx context.Context, folders []activeGmailFolder) error {
	prof, err := p.Client.GetProfile(ctx)
	if err != nil {
		return fmt.Errorf("fetch gmail profile after history expiration: %w", err)
	}
	baselineHistoryID := strings.TrimSpace(prof.HistoryID)

	for _, af := range folders {
		serverIDs, serverSet, err := p.listAllLabelMessageIDs(ctx, af.mapping.GmailLabelID, nil)
		if err != nil {
			return fmt.Errorf("list messages during expired history recovery for %s: %w", af.mapping.LocalFolder, err)
		}

		localIDs, err := p.DB.GetFolderGmailMsgIDs(af.folder.ID)
		if err != nil {
			return fmt.Errorf("load local gmail ids during recovery for %s: %w", af.mapping.LocalFolder, err)
		}

		localSet := make(map[string]bool, len(localIDs))
		removedIDs := make([]string, 0)
		for _, gid := range localIDs {
			localSet[gid] = true
			if !serverSet[gid] {
				removedIDs = append(removedIDs, gid)
			}
		}

		removedCount := 0
		if len(removedIDs) > 0 {
			n, delErr := p.deleteFolderGmailMessages(af.folder.ID, removedIDs)
			if delErr != nil {
				return fmt.Errorf("delete purged messages during recovery for %s: %w", af.mapping.LocalFolder, delErr)
			}
			removedCount += n
		}

		missingIDs := make([]string, 0)
		for _, gid := range serverIDs {
			if !localSet[gid] {
				missingIDs = append(missingIDs, gid)
			}
		}

		syncedCount, fetchErr := p.fetchAndInsertSummaries(ctx, af.folder.ID, missingIDs, nil)
		if fetchErr != nil {
			return fetchErr
		}
		if syncedCount < len(missingIDs) {
			return fmt.Errorf("incomplete recovery sync for %s: synced %d of %d messages", af.mapping.LocalFolder, syncedCount, len(missingIDs))
		}

		if err := p.DB.UpdateFolderGmailMeta(af.folder.ID, af.mapping.GmailLabelID, baselineHistoryID); err != nil {
			return fmt.Errorf("reset gmail history checkpoint for %s: %w", af.mapping.LocalFolder, err)
		}

		p.publishSyncCompleted(af.mapping.LocalFolder, syncedCount, removedCount)
	}
	return nil
}

func (p *Poller) applyHistoryRecords(ctx context.Context, folders []activeGmailFolder, records []HistoryRecord) (map[int64]int, map[int64]int, error) {
	folderByID := make(map[int64]activeGmailFolder, len(folders))
	folderHistNum := make(map[int64]uint64, len(folders))
	localIDsByFolder := make(map[int64]map[string]bool, len(folders))

	for _, af := range folders {
		folderByID[af.folder.ID] = af
		if val, ok := parseHistoryIDUint(af.folder.GmailHistoryID); ok {
			folderHistNum[af.folder.ID] = val
		}
		ids, err := p.DB.GetFolderGmailMsgIDs(af.folder.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("load local gmail ids for %s: %w", af.mapping.LocalFolder, err)
		}
		idSet := make(map[string]bool, len(ids))
		for _, gid := range ids {
			idSet[gid] = true
		}
		localIDsByFolder[af.folder.ID] = idSet
	}

	addedByFolder := make(map[int64]int, len(folders))
	removedByFolder := make(map[int64]int, len(folders))

	for _, rec := range records {
		recNum, hasRecNum := parseHistoryIDUint(rec.ID)
		recordMetaCache := make(map[string]*MessageResource)

		ensureAddedToFolder := func(folderID int64, gmailMsgID string) error {
			if gmailMsgID == "" {
				return nil
			}
			if _, active := folderByID[folderID]; !active {
				return nil
			}
			if hasRecNum && recNum <= folderHistNum[folderID] {
				return nil
			}
			if localIDsByFolder[folderID][gmailMsgID] {
				return nil
			}

			meta, cached := recordMetaCache[gmailMsgID]
			if !cached {
				var err error
				meta, err = p.Client.GetMessageMetadata(ctx, gmailMsgID, gmailSummaryHeaders)
				if err != nil {
					if errors.Is(err, ErrMessageNotFound) {
						return nil
					}
					return fmt.Errorf("fetch added gmail message %s: %w", gmailMsgID, err)
				}
				recordMetaCache[gmailMsgID] = meta
			}
			if _, err := p.insertMetadataSummary(folderID, meta); err != nil {
				return fmt.Errorf("insert added gmail message %s: %w", gmailMsgID, err)
			}
			localIDsByFolder[folderID][gmailMsgID] = true
			addedByFolder[folderID]++
			return nil
		}

		for _, ev := range rec.MessagesAdded {
			for _, lid := range ev.Message.LabelIDs {
				if mm, ok := p.Labels.MailboxByLabelID(lid); ok {
					if err := ensureAddedToFolder(mm.FolderID, ev.Message.ID); err != nil {
						return nil, nil, err
					}
				}
			}
		}

		for _, ev := range rec.LabelsAdded {
			var addTagKeys []string
			sawUnread := false
			for _, lid := range ev.LabelIDs {
				if mm, ok := p.Labels.MailboxByLabelID(lid); ok {
					if err := ensureAddedToFolder(mm.FolderID, ev.Message.ID); err != nil {
						return nil, nil, err
					}
					continue
				}
				if strings.EqualFold(lid, "UNREAD") {
					sawUnread = true
					continue
				}
				if tagKey, ok := p.Labels.TagKeyForLabelID(lid); ok {
					addTagKeys = append(addTagKeys, tagKey)
				}
			}
			if sawUnread {
				if err := p.applyInboundReadChange(ev.Message.ID, false, recNum, hasRecNum, folderHistNum); err != nil {
					return nil, nil, err
				}
			}
			if len(addTagKeys) > 0 {
				if err := p.applyInboundTagChanges(ev.Message.ID, addTagKeys, nil, recNum, hasRecNum, folderHistNum); err != nil {
					return nil, nil, err
				}
			}
		}

		for _, ev := range rec.MessagesDeleted {
			gid := strings.TrimSpace(ev.Message.ID)
			if gid == "" {
				continue
			}
			for folderID := range folderByID {
				if hasRecNum && recNum <= folderHistNum[folderID] {
					continue
				}
				if !localIDsByFolder[folderID][gid] {
					continue
				}
				n, err := p.deleteFolderGmailMessages(folderID, []string{gid})
				if err != nil {
					return nil, nil, fmt.Errorf("delete gmail message %s in folder %d: %w", gid, folderID, err)
				}
				delete(localIDsByFolder[folderID], gid)
				removedByFolder[folderID] += n
			}
		}

		for _, ev := range rec.LabelsRemoved {
			var removeMailboxFolderIDs []int64
			var removeTagKeys []string
			sawUnread := false
			for _, lid := range ev.LabelIDs {
				if mm, ok := p.Labels.MailboxByLabelID(lid); ok {
					if _, active := folderByID[mm.FolderID]; !active {
						continue
					}
					if hasRecNum && recNum <= folderHistNum[mm.FolderID] {
						continue
					}
					removeMailboxFolderIDs = append(removeMailboxFolderIDs, mm.FolderID)
					continue
				}
				if strings.EqualFold(lid, "UNREAD") {
					sawUnread = true
					continue
				}
				if tagKey, ok := p.Labels.TagKeyForLabelID(lid); ok {
					removeTagKeys = append(removeTagKeys, tagKey)
				}
			}
			// Apply UNREAD and custom-tag removals before deleting the mailbox row so
			// applyInboundTagChanges still observes an eligible remote copy and strips
			// the removed tags from local-only TODO/b4-imports copies too.
			if sawUnread {
				if err := p.applyInboundReadChange(ev.Message.ID, true, recNum, hasRecNum, folderHistNum); err != nil {
					return nil, nil, err
				}
			}
			if len(removeTagKeys) > 0 {
				if err := p.applyInboundTagChanges(ev.Message.ID, nil, removeTagKeys, recNum, hasRecNum, folderHistNum); err != nil {
					return nil, nil, err
				}
			}
			for _, folderID := range removeMailboxFolderIDs {
				if localIDsByFolder[folderID][ev.Message.ID] {
					n, err := p.deleteFolderGmailMessages(folderID, []string{ev.Message.ID})
					if err != nil {
						return nil, nil, fmt.Errorf("remove gmail message %s from folder %d: %w", ev.Message.ID, folderID, err)
					}
					delete(localIDsByFolder[folderID], ev.Message.ID)
					removedByFolder[folderID] += n
				}
			}
		}
	}

	return addedByFolder, removedByFolder, nil
}

func (p *Poller) applyInboundReadChange(gmailMsgID string, targetRead bool, recNum uint64, hasRecNum bool, folderHistNum map[int64]uint64) error {
	if strings.TrimSpace(gmailMsgID) == "" {
		return nil
	}
	copies, err := p.DB.GetMessagesByGmailMsgID(gmailMsgID)
	if err != nil {
		return fmt.Errorf("lookup copies for gmail read update %s: %w", gmailMsgID, err)
	}

	for _, m := range copies {
		if m == nil || database.IsLocalOnlyFolder(m.FolderName) {
			continue
		}
		if hasRecNum {
			if histNum, ok := folderHistNum[m.FolderID]; ok && recNum <= histNum {
				continue
			}
		}
		newFlags, newFlagsSlice := updateGmailSystemFlagTokens(m.Flags, targetRead, `\Seen`, `\Seen`, "Seen", "S")
		if m.IsRead == targetRead && newFlags == m.Flags {
			continue
		}
		if m.IsRead != targetRead {
			if err := p.DB.SetMessageRead(m.ID, targetRead); err != nil {
				return fmt.Errorf("update is_read for message %d: %w", m.ID, err)
			}
		}
		if newFlags != m.Flags {
			if err := p.DB.SetMessageFlags(m.ID, newFlags); err != nil {
				return fmt.Errorf("update flags for message %d: %w", m.ID, err)
			}
		}
		if p.Maildir != nil && m.FilePath != "" {
			var newPath string
			var flagErr error
			if targetRead {
				newPath, flagErr = p.Maildir.AddFlag(m.FilePath, constants.FlagSeen)
			} else {
				newPath, flagErr = p.Maildir.RemoveFlag(m.FilePath, constants.FlagSeen)
			}
			if flagErr != nil {
				log.Printf("Warning: failed to update Maildir seen flag for message %d: %v", m.ID, flagErr)
			} else if newPath != m.FilePath {
				if pathErr := p.DB.SetMessageFilePath(m.ID, newPath); pathErr != nil {
					log.Printf("Warning: failed to update file_path for message %d: %v", m.ID, pathErr)
				}
			}
		}

		p.publishEvent("message.updated", map[string]any{
			"message_id":    m.MessageID,
			"message_db_id": m.ID,
			"folder":        m.FolderName,
			"folder_id":     m.FolderID,
			"is_read":       targetRead,
			"flags":         newFlagsSlice,
		})
	}
	return nil
}

func (p *Poller) applyInboundTagChanges(gmailMsgID string, addTags, removeTags []string, recNum uint64, hasRecNum bool, folderHistNum map[int64]uint64) error {
	if strings.TrimSpace(gmailMsgID) == "" || (len(addTags) == 0 && len(removeTags) == 0) {
		return nil
	}
	copies, err := p.DB.GetMessagesByGmailMsgID(gmailMsgID)
	if err != nil {
		return fmt.Errorf("lookup copies for gmail tag update %s: %w", gmailMsgID, err)
	}
	if len(copies) == 0 {
		return nil
	}

	hasEligibleRemoteCopy := false
	for _, m := range copies {
		if m == nil || database.IsLocalOnlyFolder(m.FolderName) {
			continue
		}
		if !hasRecNum {
			hasEligibleRemoteCopy = true
			break
		}
		if histNum, ok := folderHistNum[m.FolderID]; !ok || recNum > histNum {
			hasEligibleRemoteCopy = true
			break
		}
	}
	if !hasEligibleRemoteCopy {
		return nil
	}

	targets := make([]*database.Message, 0, len(copies))
	seenDBIDs := make(map[int64]bool, len(copies))
	seenRFCIDs := make(map[string]bool)

	addTarget := func(m *database.Message) {
		if m == nil || seenDBIDs[m.ID] || m.IsAIReview {
			return
		}
		if m.FolderName == constants.FolderDrafts || m.FolderName == constants.FolderAIReviews {
			return
		}
		seenDBIDs[m.ID] = true
		targets = append(targets, m)
	}

	for _, m := range copies {
		addTarget(m)
		if m != nil && m.MessageID != "" && !m.IsAIReview && m.FolderName != constants.FolderDrafts && m.FolderName != constants.FolderAIReviews {
			seenRFCIDs[m.MessageID] = true
		}
	}

	for rfcID := range seenRFCIDs {
		msgCopies, copyErr := p.DB.GetMessagesByMsgID(rfcID)
		if copyErr != nil {
			log.Printf("Warning: failed to lookup Message-ID copies for %s: %v", rfcID, copyErr)
			continue
		}
		for _, c := range msgCopies {
			addTarget(c)
		}
	}

	for _, target := range targets {
		newFlags, changed := applyCustomTagFlagChanges(target.Flags, addTags, removeTags)
		if !changed {
			continue
		}
		if err := p.DB.SetMessageFlags(target.ID, newFlags); err != nil {
			return fmt.Errorf("update custom tags for message %d: %w", target.ID, err)
		}
		msgTags, tagKeyPtr, tagNamePtr, tagColorPtr := resolveGmailMessageTags(p.Config, newFlags)
		p.publishEvent("message.updated", map[string]any{
			"message_id":    target.MessageID,
			"message_db_id": target.ID,
			"folder":        target.FolderName,
			"folder_id":     target.FolderID,
			"tag":           derefStringOrNil(tagKeyPtr),
			"tag_name":      derefStringOrNil(tagNamePtr),
			"tag_color":     derefStringOrNil(tagColorPtr),
			"tags":          msgTags,
			"flags":         strings.Fields(newFlags),
		})
	}
	return nil
}

// ProcessTagSyncQueue drains pending Gmail label sync jobs from imap_sync_queue.
func (p *Poller) ProcessTagSyncQueue() (int, error) {
	ctx, cancel := p.operationContext()
	defer cancel()
	return p.processTagSyncQueue(ctx)
}

func (p *Poller) processTagSyncQueue(ctx context.Context) (int, error) {
	if p == nil || p.DB == nil || p.Client == nil || p.Labels == nil || p.Config == nil || !p.Config.Gmail.Enabled {
		return 0, nil
	}

	p.tagSyncMu.Lock()
	defer p.tagSyncMu.Unlock()

	var afterID int64
	totalSynced := 0

	for {
		if err := ctx.Err(); err != nil {
			return totalSynced, err
		}
		items, err := p.DB.ListPendingGmailSyncQueueAfter(afterID, gmailTagSyncBatchLimit)
		if err != nil {
			if afterID == 0 {
				return 0, fmt.Errorf("list pending gmail sync queue: %w", err)
			}
			return totalSynced, fmt.Errorf("list next pending gmail sync queue batch: %w", err)
		}
		if len(items) == 0 {
			break
		}
		afterID = items[len(items)-1].ID

		for _, item := range items {
			if err := ctx.Err(); err != nil {
				return totalSynced, err
			}
			if strings.TrimSpace(item.GmailMsgID) == "" || (len(item.AddTags) == 0 && len(item.RemoveTags) == 0) {
				if markErr := p.DB.MarkGmailSyncQueueDone(item.ID); markErr != nil {
					log.Printf("Gmail tag sync: failed to mark no-op queue item %d done: %v", item.ID, markErr)
				}
				continue
			}

			addLabelIDs, removeLabelIDs, mapErr := p.Labels.TagChangesToLabelIDs(ctx, item.AddTags, item.RemoveTags)
			if mapErr != nil {
				if markErr := p.DB.MarkIMAPSyncQueueFailed(item.ID, mapErr.Error(), gmailTagSyncMaxAttempts); markErr != nil {
					log.Printf("Gmail tag sync: failed to record error for queue item %d: %v", item.ID, markErr)
				}
				if errors.Is(mapErr, ErrReauthRequired) {
					return totalSynced, p.handleAuthError(mapErr)
				}
				continue
			}

			if len(addLabelIDs) > 0 || len(removeLabelIDs) > 0 {
				if modErr := p.Client.ModifyMessageLabels(ctx, item.GmailMsgID, addLabelIDs, removeLabelIDs); modErr != nil {
					if markErr := p.DB.MarkIMAPSyncQueueFailed(item.ID, modErr.Error(), gmailTagSyncMaxAttempts); markErr != nil {
						log.Printf("Gmail tag sync: failed to record error for queue item %d: %v", item.ID, markErr)
					}
					if errors.Is(modErr, ErrReauthRequired) {
						return totalSynced, p.handleAuthError(modErr)
					}
					continue
				}
			}

			if markErr := p.DB.MarkGmailSyncQueueDone(item.ID); markErr != nil {
				log.Printf("Gmail tag sync: failed to mark queue item %d done: %v", item.ID, markErr)
				continue
			}
			totalSynced++
		}

		if len(items) < gmailTagSyncBatchLimit {
			break
		}
	}

	return totalSynced, nil
}

// HydrateMessageByRFCMessageID resolves a Gmail message ID on demand via RFC 5322 Message-ID
// (used when a folder migrated from IMAP to Gmail still has legacy rows without gmail_msg_id),
// persists the resolved Gmail IDs, and downloads the full raw message body.
func (p *Poller) HydrateMessageByRFCMessageID(folderName string, folderID int64, rfcMsgID string, messageDBID int64) (*database.Message, error) {
	if p != nil && p.initErr != nil {
		return nil, p.initErr
	}
	if p == nil || p.Client == nil || p.DB == nil || p.Maildir == nil {
		return nil, fmt.Errorf("gmail hydration dependencies are not initialized")
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultOperationTimeout)
	defer cancel()

	ref, err := p.Client.FindMessageByRFC822MessageID(ctx, rfcMsgID)
	if err != nil {
		return nil, p.handleAuthError(fmt.Errorf("resolve gmail message by RFC Message-ID %q: %w", rfcMsgID, err))
	}
	if ref == nil || strings.TrimSpace(ref.ID) == "" {
		return nil, fmt.Errorf("message %q was not found in Gmail", rfcMsgID)
	}
	if messageDBID > 0 {
		if setErr := p.DB.SetMessageGmailIDs(messageDBID, ref.ID, ref.ThreadID); setErr != nil {
			log.Printf("Warning: failed to persist resolved gmail_msg_id %s for message %d: %v", ref.ID, messageDBID, setErr)
		}
	}
	return p.HydrateMessage(folderName, folderID, ref.ID, messageDBID)
}

// HydrateMessage downloads a raw RFC 5322 Gmail message on demand, stores it in Maildir,
// and updates or indexes the SQLite message record without emitting SSE events.
func (p *Poller) HydrateMessage(folderName string, folderID int64, gmailMsgID string, messageDBID int64) (*database.Message, error) {
	if p != nil && p.initErr != nil {
		return nil, p.initErr
	}
	if p == nil || p.Client == nil || p.DB == nil || p.Maildir == nil {
		return nil, fmt.Errorf("gmail hydration dependencies are not initialized")
	}
	trimmedID := strings.TrimSpace(gmailMsgID)
	if trimmedID == "" {
		return nil, fmt.Errorf("gmail message id must not be empty")
	}

	var existingMsg *database.Message
	if messageDBID > 0 {
		if msg, err := p.DB.GetMessageByID(messageDBID); err == nil {
			existingMsg = msg
			if folderName == "" && msg.FolderName != "" {
				folderName = msg.FolderName
			}
			if folderID <= 0 && msg.FolderID > 0 {
				folderID = msg.FolderID
			}
		}
	}
	if folderName == "" && folderID > 0 {
		if f, err := p.DB.GetFolderByID(folderID); err == nil && f != nil {
			folderName = f.Name
		}
	}
	if folderName == "" {
		return nil, fmt.Errorf("folder name is required to hydrate gmail message %s", trimmedID)
	}
	if messageDBID <= 0 && folderID <= 0 {
		f, err := p.DB.GetFolderByName(folderName)
		if err != nil || f == nil {
			return nil, fmt.Errorf("folder %q not found to hydrate gmail message %s", folderName, trimmedID)
		}
		folderID = f.ID
	}

	ctx, cancel := p.operationContext()
	defer cancel()

	rawRes, err := p.Client.GetMessageRaw(ctx, trimmedID)
	if err != nil {
		return nil, p.handleAuthError(fmt.Errorf("failed to fetch raw gmail message %s: %w", trimmedID, err))
	}
	if rawRes == nil || len(rawRes.RawBytes) == 0 {
		return nil, fmt.Errorf("no payload returned for gmail message %s", trimmedID)
	}

	isSeen := true
	if len(rawRes.LabelIDs) > 0 {
		for _, lid := range rawRes.LabelIDs {
			if strings.EqualFold(lid, "UNREAD") {
				isSeen = false
				break
			}
		}
	} else if existingMsg != nil {
		isSeen = existingMsg.IsRead
	}

	isAnswered := false
	if existingMsg != nil {
		if existingMsg.IsRead {
			isSeen = true
		}
		if existingMsg.IsReplied {
			isAnswered = true
		}
	}

	maildirFlags := ""
	if isAnswered {
		maildirFlags += constants.FlagReplied
	}
	if isSeen {
		maildirFlags += constants.FlagSeen
	}

	if err := p.Maildir.EnsureFolder(folderName); err != nil {
		return nil, fmt.Errorf("ensure maildir folder %s: %w", folderName, err)
	}
	savedPath, err := p.Maildir.AddMessage(folderName, rawRes.RawBytes, maildirFlags)
	if err != nil {
		return nil, fmt.Errorf("save hydrated gmail message to maildir: %w", err)
	}

	parsed, parseErr := parser.ParseEmail(rawRes.RawBytes)
	bodyPlain := ""
	isPatch := false
	if parseErr == nil && parsed != nil {
		bodyPlain = parsed.BodyPlain
		isPatch = parsed.IsPatch
	}

	if messageDBID > 0 {
		if err := p.DB.HydrateMessageBody(messageDBID, savedPath, bodyPlain, isPatch); err != nil {
			return nil, fmt.Errorf("hydrate gmail message body in db: %w", err)
		}
		if isAnswered {
			if repErr := p.DB.SetMessageReplied(messageDBID, true); repErr != nil {
				log.Printf("Warning: failed to preserve is_replied for hydrated message %d: %v", messageDBID, repErr)
			}
		}
		return p.DB.GetMessageByID(messageDBID)
	}

	dbID, err := p.mailStore().IndexGmailEmailFile(folderID, savedPath, trimmedID, rawRes.ThreadID)
	if err != nil {
		return nil, fmt.Errorf("index hydrated gmail message in db: %w", err)
	}
	return p.DB.GetMessageByID(dbID)
}

// MarkMessageRead toggles the Gmail UNREAD label on gmailMsgID to match isRead.
func (p *Poller) MarkMessageRead(gmailMsgID string, isRead bool) error {
	if strings.TrimSpace(gmailMsgID) == "" {
		return nil
	}
	if p == nil || p.Client == nil {
		return fmt.Errorf("gmail client is not configured")
	}
	var addIDs, removeIDs []string
	if isRead {
		removeIDs = []string{"UNREAD"}
	} else {
		addIDs = []string{"UNREAD"}
	}
	ctx, cancel := p.operationContext()
	defer cancel()
	return p.handleAuthError(p.Client.ModifyMessageLabels(ctx, gmailMsgID, addIDs, removeIDs))
}

// MarkMessageReplied is a no-op for Gmail because replied state is tracked locally via Sent reconciliation.
func (p *Poller) MarkMessageReplied(string, bool) error {
	return nil
}

// UpdateMessageCustomTags translates Undine color tags to Gmail label IDs and applies them on gmailMsgID.
func (p *Poller) UpdateMessageCustomTags(gmailMsgID string, addTags, removeTags []string) error {
	if strings.TrimSpace(gmailMsgID) == "" || (len(addTags) == 0 && len(removeTags) == 0) {
		return nil
	}
	if p == nil || p.Client == nil || p.Labels == nil {
		return fmt.Errorf("gmail client or label registry is not configured")
	}
	ctx, cancel := p.operationContext()
	defer cancel()
	addIDs, removeIDs, err := p.Labels.TagChangesToLabelIDs(ctx, addTags, removeTags)
	if err != nil {
		return p.handleAuthError(err)
	}
	if len(addIDs) == 0 && len(removeIDs) == 0 {
		return nil
	}
	return p.handleAuthError(p.Client.ModifyMessageLabels(ctx, gmailMsgID, addIDs, removeIDs))
}

// TrashMessage moves gmailMsgID to Trash on Gmail, treating 404 ErrMessageNotFound as already trashed.
func (p *Poller) TrashMessage(gmailMsgID string) error {
	if strings.TrimSpace(gmailMsgID) == "" {
		return nil
	}
	if p == nil || p.Client == nil {
		return fmt.Errorf("gmail client is not configured")
	}
	ctx, cancel := p.operationContext()
	defer cancel()
	err := p.Client.TrashMessage(ctx, gmailMsgID)
	if errors.Is(err, ErrMessageNotFound) {
		return nil
	}
	return p.handleAuthError(err)
}

func (p *Poller) listAllLabelMessageIDs(ctx context.Context, labelID string, cancelled func() bool) ([]string, map[string]bool, error) {
	allIDs := make([]string, 0)
	idSet := make(map[string]bool)
	pageToken := ""
	seenTokens := make(map[string]struct{})

	for page := 1; ; page++ {
		if page > maxGmailPaginationPages {
			return nil, nil, fmt.Errorf("gmail messages pagination exceeded %d pages", maxGmailPaginationPages)
		}
		if cancelled != nil && cancelled() {
			return allIDs, idSet, context.Canceled
		}
		resp, err := p.Client.ListMessages(ctx, []string{labelID}, pageToken, gmailListPageSize)
		if err != nil {
			return nil, nil, err
		}
		for _, ref := range resp.Messages {
			if ref.ID == "" || idSet[ref.ID] {
				continue
			}
			idSet[ref.ID] = true
			allIDs = append(allIDs, ref.ID)
		}
		next := strings.TrimSpace(resp.NextPageToken)
		if next == "" {
			break
		}
		if _, seen := seenTokens[next]; seen {
			return nil, nil, fmt.Errorf("gmail messages pagination repeated pageToken %q", next)
		}
		seenTokens[next] = struct{}{}
		pageToken = next
	}
	return allIDs, idSet, nil
}

func (p *Poller) listLatestMissingIDs(ctx context.Context, labelID string, localSet map[string]bool, limit int) ([]string, error) {
	missingIDs := make([]string, 0, limit)
	seen := make(map[string]bool)
	pageToken := ""
	seenTokens := make(map[string]struct{})
	pageSize := gmailListPageSize
	if limit > 0 && limit < pageSize {
		pageSize = limit
	}

	for page := 1; ; page++ {
		if page > maxGmailPaginationPages {
			return nil, fmt.Errorf("gmail messages pagination exceeded %d pages", maxGmailPaginationPages)
		}
		resp, err := p.Client.ListMessages(ctx, []string{labelID}, pageToken, pageSize)
		if err != nil {
			return nil, err
		}
		for _, ref := range resp.Messages {
			if ref.ID == "" || seen[ref.ID] || localSet[ref.ID] {
				continue
			}
			seen[ref.ID] = true
			missingIDs = append(missingIDs, ref.ID)
			if limit > 0 && len(missingIDs) >= limit {
				return missingIDs, nil
			}
		}
		next := strings.TrimSpace(resp.NextPageToken)
		if next == "" {
			break
		}
		if _, seen := seenTokens[next]; seen {
			return nil, fmt.Errorf("gmail messages pagination repeated pageToken %q", next)
		}
		seenTokens[next] = struct{}{}
		pageToken = next
	}
	return missingIDs, nil
}

func (p *Poller) fetchAndInsertSummaries(ctx context.Context, folderID int64, gmailIDs []string, onProgress func(synced int)) (int, error) {
	if len(gmailIDs) == 0 {
		return 0, nil
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	jobs := make(chan string)
	go func() {
		defer close(jobs)
		for _, gid := range gmailIDs {
			select {
			case <-workerCtx.Done():
				return
			case jobs <- gid:
			}
		}
	}()

	workerCount := gmailMetadataWorkers
	if len(gmailIDs) < workerCount {
		workerCount = len(gmailIDs)
	}

	var syncedCount atomic.Int64
	var errMu sync.Mutex
	var firstErr error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancelWorkers()
		}
		errMu.Unlock()
	}

	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-workerCtx.Done():
					return
				case gid, ok := <-jobs:
					if !ok {
						return
					}
					if p.isSyncCancelled(folderID) {
						cancelWorkers()
						return
					}
					meta, err := p.Client.GetMessageMetadata(workerCtx, gid, gmailSummaryHeaders)
					if err != nil {
						recordErr(err)
						return
					}
					if meta.ID == "" {
						meta.ID = gid
					}
					if _, insErr := p.insertMetadataSummary(folderID, meta); insErr != nil {
						recordErr(fmt.Errorf("insert gmail header summary %s: %w", gid, insErr))
						return
					}
					n := int(syncedCount.Add(1))
					if onProgress != nil {
						onProgress(n)
					}
				}
			}
		}()
	}
	wg.Wait()

	if p.isSyncCancelled(folderID) {
		return int(syncedCount.Load()), context.Canceled
	}
	if firstErr != nil {
		return int(syncedCount.Load()), firstErr
	}
	if err := ctx.Err(); err != nil {
		return int(syncedCount.Load()), err
	}
	return int(syncedCount.Load()), nil
}

func (p *Poller) insertMetadataSummary(folderID int64, meta *MessageResource) (int64, error) {
	headerBytes := ExtractHeaderBytes(meta.Payload.Headers)
	isRead, tagKeys := p.Labels.LabelsToState(meta.LabelIDs)
	flags := formatGmailMessageFlags(isRead, tagKeys)
	return p.mailStore().InsertGmailHeaderSummary(folderID, meta.ID, meta.ThreadID, headerBytes, isRead, flags)
}

func (p *Poller) deleteFolderGmailMessages(folderID int64, gmailIDs []string) (int, error) {
	deletedMsgs, err := p.DB.DeleteMessagesByGmailMsgIDs(folderID, gmailIDs)
	if err != nil {
		return 0, err
	}
	p.removeMaildirFiles(deletedMsgs)
	return len(deletedMsgs), nil
}

func (p *Poller) removeMaildirFiles(msgs []*database.Message) {
	if p.Maildir == nil {
		return
	}
	for _, m := range msgs {
		if m != nil && m.FilePath != "" {
			if err := p.Maildir.DeleteMessage(m.FilePath); err != nil {
				log.Printf("Warning: failed to delete maildir file %s: %v", m.FilePath, err)
			}
		}
	}
}

func formatGmailMessageFlags(isRead bool, tagKeys []string) string {
	tokens := make([]string, 0, len(tagKeys)+1)
	if isRead {
		tokens = append(tokens, `\Seen`)
	}
	tokens = append(tokens, tagKeys...)
	return strings.Join(tokens, " ")
}

func updateGmailSystemFlagTokens(origFlags string, add bool, canonicalToken string, matchTokens ...string) (string, []string) {
	tokens := strings.Fields(origFlags)
	out := make([]string, 0, len(tokens)+1)
	found := false
	isMatch := func(tok string) bool {
		for _, m := range matchTokens {
			if strings.EqualFold(tok, m) {
				return true
			}
		}
		return false
	}
	for _, f := range tokens {
		if isMatch(f) {
			if add && !found {
				found = true
				out = append(out, f)
			}
		} else {
			out = append(out, f)
		}
	}
	if add && !found {
		out = append(out, canonicalToken)
	}
	return strings.Join(out, " "), out
}

func applyCustomTagFlagChanges(origFlags string, addTags, removeTags []string) (string, bool) {
	tokens := strings.Fields(origFlags)
	removeSet := make(map[string]bool, len(removeTags))
	for _, t := range removeTags {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			removeSet[strings.ToLower(trimmed)] = true
		}
	}

	kept := make([]string, 0, len(tokens)+len(addTags))
	presentLower := make(map[string]bool, len(tokens))
	changed := false

	for _, tok := range tokens {
		lower := strings.ToLower(tok)
		if removeSet[lower] {
			changed = true
			continue
		}
		if !presentLower[lower] {
			presentLower[lower] = true
			kept = append(kept, tok)
		}
	}

	for _, t := range addTags {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if !presentLower[lower] {
			presentLower[lower] = true
			kept = append(kept, trimmed)
			changed = true
		}
	}

	if !changed {
		return origFlags, false
	}
	return strings.Join(kept, " "), true
}

func resolveGmailMessageTags(cfg *config.Config, flags string) (tags []database.MessageTag, tagKey, tagName, tagColor *string) {
	tags = make([]database.MessageTag, 0)
	resolvedCfg := cfg
	if resolvedCfg == nil {
		resolvedCfg = &config.Config{Tags: config.DefaultTags()}
	} else if len(resolvedCfg.Tags) == 0 {
		resolvedCfg = &config.Config{Tags: config.DefaultTags()}
	}
	for _, rt := range resolvedCfg.ResolveTags(flags) {
		tags = append(tags, database.MessageTag{
			Key:   rt.Key,
			Tag:   rt.Tag,
			Color: rt.Color,
		})
	}
	if len(tags) > 0 {
		primary := tags[0]
		tagKey = &primary.Key
		tagName = &primary.Tag
		tagColor = &primary.Color
	}
	return tags, tagKey, tagName, tagColor
}

func derefStringOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func parseHistoryIDUint(s string) (uint64, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0, false
	}
	val, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil {
		return 0, false
	}
	return val, true
}

var (
	_ service.FolderSynchronizer = (*Poller)(nil)
	_ service.GmailSyncBackend   = (*Poller)(nil)
)
