package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"undined-go/internal/api"
	"undined-go/internal/bridge"
	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/events"
	"undined-go/internal/gmail"
	"undined-go/internal/imap"
	"undined-go/internal/lkml/b4"
	"undined-go/internal/lkml/review"
	"undined-go/internal/mcp"
	"undined-go/internal/patchwork"
	"undined-go/internal/security"
	"undined-go/internal/series"
	"undined-go/internal/service"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
	"undined-go/internal/translate"
	"undined-go/test/e2e/mocks"
)

type gmailE2EEnv struct {
	T           *testing.T
	Dir         string
	Config      *config.Config
	DB          *database.Database
	Maildir     *maildir.MaildirStore
	Security    *security.SecurityManager
	IMAPServer  *mocks.MockIMAPServer
	SMTPServer  *mocks.MockSMTPServer
	GmailServer *mocks.MockGmailServer
	IMAPPoller  *imap.Poller
	GmailPoller *gmail.Poller
	Coord       *service.MultiProviderCoordinator
	TokenStore  *gmail.TokenStore
	GmailClient *gmail.Client
	SeriesMgr   *series.Manager
	Events      *events.Hub
	APIServer   *api.Server
	HTTPServer  *httptest.Server
	HTTPClient  *http.Client
	BaseURL     string
	AuthToken   string
}

func setupGmailE2EEnv(t *testing.T, configure func(cfg *config.Config), preAuth bool) *gmailE2EEnv {
	t.Helper()
	dir := t.TempDir()

	const (
		clientID     = "e2e-gmail-client-id"
		clientSecret = "e2e-gmail-client-secret"
		gmailEmail   = "dev@kernel.org"
	)

	imapSrv, err := mocks.NewMockIMAPServer()
	if err != nil {
		t.Fatalf("NewMockIMAPServer failed: %v", err)
	}
	t.Cleanup(func() { _ = imapSrv.Close() })

	smtpSrv, err := mocks.NewMockSMTPServer()
	if err != nil {
		t.Fatalf("NewMockSMTPServer failed: %v", err)
	}
	t.Cleanup(func() { _ = smtpSrv.Close() })

	gmailSrv := mocks.NewMockGmailServer(clientID, clientSecret, gmailEmail)
	t.Cleanup(gmailSrv.Close)

	dbPath := filepath.Join(dir, "undined.db")
	maildirPath := filepath.Join(dir, "maildir")
	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("NewDatabase failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := maildir.NewMaildirStore(maildirPath)

	for _, f := range []string{"TODO", "Sent", "Drafts", "b4-imports", "AI-reviews"} {
		_, _ = db.GetOrCreateFolder(f, false)
		_ = store.EnsureFolder(f)
	}

	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = dir
	cfg.General.DBPath = dbPath
	cfg.General.MaildirPath = maildirPath
	cfg.General.LogFile = filepath.Join(dir, "undined.log")
	cfg.General.PIDFile = filepath.Join(dir, "undined.pid")
	cfg.General.Host = "127.0.0.1"

	cfg.IMAP.Enabled = true
	cfg.IMAP.Host = "127.0.0.1"
	cfg.IMAP.Port = imapSrv.Port()
	cfg.IMAP.UseSSL = false
	cfg.IMAP.Username = "dev@example.com"
	cfg.IMAP.Password = "secret"
	cfg.IMAP.SyncFolders = []string{"INBOX"}
	cfg.IMAP.PollIntervalSeconds = 60

	cfg.SMTP.Host = "127.0.0.1"
	cfg.SMTP.Port = smtpSrv.Port()
	cfg.SMTP.UseSSL = false
	cfg.SMTP.UseSTARTTLS = false
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@example.com"
	cfg.SMTP.Username = "dev@example.com"

	cfg.Gmail.Enabled = true
	cfg.Gmail.UseForSend = true
	cfg.Gmail.Email = gmailEmail
	cfg.Gmail.ClientID = clientID
	cfg.Gmail.ClientSecret = clientSecret
	cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX", "lkml/trace"}
	cfg.Gmail.TagLabelPrefix = constants.DefaultGmailTagLabelPrefix
	cfg.Gmail.PollIntervalSeconds = 60

	if configure != nil {
		configure(cfg)
	}
	if err := cfg.ValidateMailSyncConfig(); err != nil {
		t.Fatalf("ValidateMailSyncConfig failed: %v", err)
	}

	sec, err := security.NewSecurityManager("127.0.0.1", 8080, dir)
	if err != nil {
		t.Fatalf("NewSecurityManager failed: %v", err)
	}

	tokenStore := gmail.NewTokenStore(dir, clientID, clientSecret, gmailSrv.Endpoints(), gmailSrv.Client())
	if preAuth {
		const (
			atok = "ya29.e2e-seeded-access"
			rtok = "1//e2e-seeded-refresh"
		)
		gmailSrv.SeedValidToken(atok, rtok)
		if err := tokenStore.Save(&gmail.StoredToken{
			AccessToken:  atok,
			RefreshToken: rtok,
			TokenType:    "Bearer",
			Expiry:       time.Now().Add(time.Hour),
			Scope:        gmail.DefaultOAuthScope,
			Email:        gmailEmail,
		}); err != nil {
			t.Fatalf("tokenStore.Save failed: %v", err)
		}
	}

	gmailClient := gmail.NewClient(tokenStore, gmailSrv.Client())
	gmailClient.SetBaseURL(gmailSrv.APIBaseURL())
	labelsReg, err := gmail.NewLabelRegistry(gmailClient, db, cfg)
	if err != nil {
		t.Fatalf("NewLabelRegistry failed: %v", err)
	}

	var imapPoller *imap.Poller
	if cfg.IMAP.Enabled && cfg.IMAP.Username != "" {
		imapPoller = imap.NewPoller(cfg, store, db)
	}
	var gmailPoller *gmail.Poller
	if cfg.Gmail.Enabled {
		gmailPoller = gmail.NewPoller(cfg, store, db, gmailClient, labelsReg)
	}

	coord := service.NewMultiProviderCoordinator(cfg, db, imapPoller, gmailPoller)
	hub := events.NewHub()
	pub := service.NewEventPublisher(hub)
	coord.SetEvents(hub)

	var mailSender service.MailSender = smtp.NewClient(cfg, store, db)
	if cfg.Gmail.Enabled && cfg.Gmail.UseForSend {
		mailSender = gmail.NewSender(cfg, store, db, gmailClient)
	}

	ms := service.NewMailStore(db, store)
	cmtSvc := service.NewCommentService(db, pub)
	msgSvc := service.NewMessageService(cfg, db, store, imapPoller, coord, pub)
	if coord.HasAnyBackend() {
		msgSvc.SetRemoteHydrator(coord)
		msgSvc.SetRemoteTrasher(coord)
	}
	draftSvc := service.NewDraftService(cfg, db, store, ms, mailSender, msgSvc, cmtSvc, pub)
	seriesMgr := series.NewManager(cfg, db, store, mailSender, hub)

	apiServer := api.NewServerWithDeps(api.Dependencies{
		Config:          cfg,
		DB:              db,
		Maildir:         store,
		Security:        sec,
		IMAP:            imapPoller,
		Gmail:           gmailPoller,
		GmailTokenStore: tokenStore,
		GmailEndpoints:  gmailSrv.Endpoints(),
		GmailHTTPClient: gmailSrv.Client(),
		Syncer:          coord,
		SMTP:            mailSender,
		B4:              b4.NewB4Runner(cfg, store, db),
		Review:          review.NewRunner(cfg, store, db),
		Patchwork:       patchwork.NewClient(cfg, db, store),
		Translate:       translate.NewClient(cfg),
		Series:          seriesMgr,
		Launcher:        bridge.NewLauncher(cfg, db),
		Events:          hub,
		Comments:        cmtSvc,
		Messages:        msgSvc,
		Drafts:          draftSvc,
	})
	ts := httptest.NewServer(apiServer.Router())
	t.Cleanup(ts.Close)
	t.Cleanup(apiServer.CancelGmailOAuth)
	sec.AllowedOrigins[ts.URL] = struct{}{}

	env := &gmailE2EEnv{
		T:           t,
		Dir:         dir,
		Config:      cfg,
		DB:          db,
		Maildir:     store,
		Security:    sec,
		IMAPServer:  imapSrv,
		SMTPServer:  smtpSrv,
		GmailServer: gmailSrv,
		IMAPPoller:  imapPoller,
		GmailPoller: gmailPoller,
		Coord:       coord,
		TokenStore:  tokenStore,
		GmailClient: gmailClient,
		SeriesMgr:   seriesMgr,
		Events:      hub,
		APIServer:   apiServer,
		HTTPServer:  ts,
		HTTPClient:  &http.Client{Timeout: 10 * time.Second},
		BaseURL:     ts.URL,
		AuthToken:   sec.Token,
	}

	return env
}

func (e *gmailE2EEnv) request(method, path, body string) (*http.Response, error) {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.BaseURL+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+e.AuthToken)
	if body != "" || method == http.MethodPost || method == http.MethodPut {
		req.Header.Set("Content-Type", "application/json")
	}
	return e.HTTPClient.Do(req)
}

func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

type e2eSSEEvent struct {
	Event string
	Data  string
}

func subscribeSSE(t *testing.T, baseURL, token string) (<-chan e2eSSEEvent, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/events", nil)
	if err != nil {
		cancel()
		t.Fatalf("NewRequest(/api/events) failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET /api/events failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("GET /api/events status = %d, want 200", resp.StatusCode)
	}

	ch := make(chan e2eSSEEvent, 64)
	go func() {
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		var evName string
		var dataLines []string
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if evName != "" || len(dataLines) > 0 {
					select {
					case ch <- e2eSSEEvent{Event: evName, Data: strings.Join(dataLines, "\n")}:
					case <-ctx.Done():
						return
					}
				}
				evName = ""
				dataLines = nil
				continue
			}
			if strings.HasPrefix(line, "event:") {
				evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
	}()

	return ch, cancel
}

func TestE2E_GmailCLILoginStatusLogout(t *testing.T) {
	repoRoot := findRepoRoot(t)
	dir := t.TempDir()
	binPath := filepath.Join(dir, "undined")

	buildCmd := exec.Command("go", "build", "-tags", "fts5", "-o", binPath, "./cmd/undined")
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build undined failed: %s (%v)", string(out), err)
	}

	const (
		cid   = "cli-e2e-cid"
		csec  = "cli-e2e-secret"
		email = "dev@kernel.org"
	)
	gmailSrv := mocks.NewMockGmailServer(cid, csec, email)
	defer gmailSrv.Close()

	dataDir := filepath.Join(dir, "data")
	confPath := filepath.Join(dir, "config.toml")
	conf := fmt.Sprintf(`[general]
data_dir = %q
maildir_path = %q
db_path = %q

[gmail]
enabled = true
email = %q
client_id = %q
client_secret = %q
sync_labels = ["Gmail-INBOX=INBOX"]
`, dataDir, filepath.Join(dir, "maildir"), filepath.Join(dir, "undined.db"), email, cid, csec)
	if err := os.WriteFile(confPath, []byte(conf), 0600); err != nil {
		t.Fatalf("WriteFile(config.toml) failed: %v", err)
	}

	ep := gmailSrv.Endpoints()
	envVars := append(os.Environ(),
		"HOME="+dir,
		"UNDINED_GMAIL_AUTH_URL="+ep.AuthURL,
		"UNDINED_GMAIL_TOKEN_URL="+ep.TokenURL,
		"UNDINED_GMAIL_REVOKE_URL="+ep.RevokeURL,
		"UNDINED_GMAIL_PROFILE_URL="+ep.ProfileURL,
	)

	// 1. CLI `undined auth gmail login --no-browser` with stdin callback URL paste
	loginCmd := exec.Command(binPath, "auth", "gmail", "login", "--no-browser", "-C", confPath, "--timeout", "15s")
	loginCmd.Env = envVars
	stdinPipe, err := loginCmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe failed: %v", err)
	}
	stdoutPipe, err := loginCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe failed: %v", err)
	}
	var stderrBuf bytes.Buffer
	loginCmd.Stderr = &stderrBuf

	if err := loginCmd.Start(); err != nil {
		t.Fatalf("loginCmd.Start failed: %v", err)
	}

	var stdoutBuf bytes.Buffer
	var outMu sync.Mutex
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 1024)
		for {
			n, rErr := stdoutPipe.Read(buf)
			if n > 0 {
				outMu.Lock()
				stdoutBuf.Write(buf[:n])
				outMu.Unlock()
			}
			if rErr != nil {
				return
			}
		}
	}()

	var authURL string
	eventually(t, 5*time.Second, "CLI auth URL output", func() bool {
		outMu.Lock()
		text := stdoutBuf.String()
		outMu.Unlock()
		for _, field := range strings.Fields(text) {
			if strings.HasPrefix(field, gmailSrv.URL+"/oauth/auth?") {
				authURL = field
				return true
			}
		}
		return false
	})

	// Follow authorize endpoint without following redirect to loopback, then paste redirect Location to stdin.
	noFollowClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	authResp, err := noFollowClient.Get(authURL)
	if err != nil {
		t.Fatalf("GET mock auth URL failed: %v", err)
	}
	_ = authResp.Body.Close()
	callbackURL := authResp.Header.Get("Location")
	if callbackURL == "" {
		t.Fatalf("expected 302 Location callback URL from mock OAuth server")
	}

	_, _ = io.WriteString(stdinPipe, callbackURL+"\n")
	_ = stdinPipe.Close()

	if err := loginCmd.Wait(); err != nil {
		t.Fatalf("undined auth gmail login failed: %v; stderr=%s", err, stderrBuf.String())
	}
	<-readDone

	outMu.Lock()
	loginOut := stdoutBuf.String()
	outMu.Unlock()
	if !strings.Contains(loginOut, "Gmail OAuth login succeeded.") || !strings.Contains(loginOut, email) {
		t.Errorf("unexpected login stdout: %s", loginOut)
	}

	tokenPath := filepath.Join(dataDir, constants.GmailOAuthTokenFileName)
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("token file missing after login: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("token file mode = %04o, want 0600", info.Mode().Perm())
	}

	// 2. CLI `undined auth gmail status --verify`
	statusCmd := exec.Command(binPath, "auth", "gmail", "status", "--verify", "-C", confPath)
	statusCmd.Env = envVars
	statusOut, err := statusCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("undined auth gmail status --verify failed: %s (%v)", string(statusOut), err)
	}
	for _, want := range []string{"Authenticated: true", "Needs reauth:  false", "Verified:      true", email} {
		if !strings.Contains(string(statusOut), want) {
			t.Errorf("status output missing %q:\n%s", want, string(statusOut))
		}
	}

	// 3. CLI `undined auth gmail logout`
	logoutCmd := exec.Command(binPath, "auth", "gmail", "logout", "-C", confPath)
	logoutCmd.Env = envVars
	logoutOut, err := logoutCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("undined auth gmail logout failed: %s (%v)", string(logoutOut), err)
	}
	if !strings.Contains(string(logoutOut), "Revoked Gmail OAuth token") {
		t.Errorf("unexpected logout output: %s", string(logoutOut))
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Errorf("expected token file deleted after logout, stat err = %v", err)
	}
	if len(gmailSrv.RevokedTokens()) == 0 {
		t.Errorf("expected mock OAuth server to record token revocation")
	}
}

func TestE2E_GmailConfigValidationOverlapVsAlias(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.IMAP.Enabled = true
	cfg.IMAP.Username = "dev@example.com"
	cfg.IMAP.SyncFolders = []string{"INBOX"}
	cfg.Gmail.Enabled = true
	cfg.Gmail.ClientID = "cid"
	cfg.Gmail.ClientSecret = "csec"
	cfg.Gmail.SyncLabels = []string{"INBOX"}

	if err := cfg.ValidateMailSyncConfig(); err == nil {
		t.Fatalf("ValidateMailSyncConfig() = nil for overlapping INBOX folder, want error")
	}

	cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX"}
	if err := cfg.ValidateMailSyncConfig(); err != nil {
		t.Fatalf("ValidateMailSyncConfig() failed with aliased Gmail-INBOX=INBOX: %v", err)
	}
}

func listFolderMessages(t *testing.T, db *database.Database, folderID int64) []*database.Message {
	t.Helper()
	msgs, err := db.ListMessages(&folderID, 100, 0)
	if err != nil {
		t.Fatalf("ListMessages(%d) failed: %v", folderID, err)
	}
	return msgs
}

func TestE2E_DualProviderConcurrentSyncAndDeltaHistory(t *testing.T) {
	env := setupGmailE2EEnv(t, nil, true)

	// Seed IMAP INBOX message
	env.IMAPServer.AddMessage("INBOX", sampleKernelPatch1)

	// Seed Gmail messages in INBOX and lkml/trace
	env.GmailServer.EnsureUserLabel("lkml/trace")
	gmailMsg1 := env.GmailServer.SeedMessage([]byte("From: Kernel Developer <dev@kernel.org>\r\n"+
		"To: dev@kernel.org\r\n"+
		"Subject: [PATCH] gmail-only inbox patch\r\n"+
		"Message-ID: <gmail-inbox-1@kernel.org>\r\n"+
		"Date: Mon, 02 Nov 2026 10:00:00 +0000\r\n\r\nBody 1\r\n"), []string{"INBOX", "UNREAD"}, "")
	gmailMsg2 := env.GmailServer.SeedMessage([]byte("From: Kernel Developer <dev@kernel.org>\r\n"+
		"To: linux-trace-kernel@vger.kernel.org\r\n"+
		"Subject: [PATCH] trace subsystem change\r\n"+
		"Message-ID: <gmail-trace-1@kernel.org>\r\n"+
		"Date: Mon, 02 Nov 2026 10:05:00 +0000\r\n\r\nBody 2\r\n"), []string{"lkml/trace"}, "")

	// Run initial IMAP + Gmail sync concurrently via coordinator
	var wg sync.WaitGroup
	var imapErr, gmailErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		imapErr = env.IMAPPoller.PollOnce()
	}()
	go func() {
		defer wg.Done()
		gmailErr = env.GmailPoller.PollOnce()
	}()
	wg.Wait()
	if imapErr != nil {
		t.Fatalf("IMAP PollOnce failed: %v", imapErr)
	}
	if gmailErr != nil {
		t.Fatalf("Gmail PollOnce failed: %v", gmailErr)
	}

	// Verify folder providers and zero cross-contamination
	resp, err := env.request(http.MethodGet, "/api/folders", "")
	if err != nil {
		t.Fatalf("GET /api/folders failed: %v", err)
	}
	var folders []database.Folder
	_ = json.NewDecoder(resp.Body).Decode(&folders)
	_ = resp.Body.Close()

	folderMap := make(map[string]database.Folder)
	for _, f := range folders {
		folderMap[f.Name] = f
	}
	if !folderMap["INBOX"].IsIMAP || (folderMap["INBOX"].SyncProvider != "" && folderMap["INBOX"].SyncProvider != constants.SyncProviderIMAP) {
		t.Errorf("INBOX is_imap=%v sync_provider=%q, want IMAP folder", folderMap["INBOX"].IsIMAP, folderMap["INBOX"].SyncProvider)
	}
	if folderMap["Gmail-INBOX"].SyncProvider != constants.SyncProviderGmail {
		t.Errorf("Gmail-INBOX sync_provider = %q, want gmail", folderMap["Gmail-INBOX"].SyncProvider)
	}
	if folderMap["lkml/trace"].SyncProvider != constants.SyncProviderGmail {
		t.Errorf("lkml/trace sync_provider = %q, want gmail", folderMap["lkml/trace"].SyncProvider)
	}

	imapMsgs := listFolderMessages(t, env.DB, folderMap["INBOX"].ID)
	gmailInboxMsgs := listFolderMessages(t, env.DB, folderMap["Gmail-INBOX"].ID)
	traceMsgs := listFolderMessages(t, env.DB, folderMap["lkml/trace"].ID)
	if len(imapMsgs) != 1 || imapMsgs[0].MessageID != "patch-e2e-1@kernel.org" {
		t.Fatalf("unexpected IMAP INBOX messages: %+v", imapMsgs)
	}
	if len(gmailInboxMsgs) != 1 || gmailInboxMsgs[0].MessageID != "gmail-inbox-1@kernel.org" || gmailInboxMsgs[0].IsRead {
		t.Fatalf("unexpected Gmail-INBOX messages: %+v", gmailInboxMsgs)
	}
	if len(traceMsgs) != 1 || traceMsgs[0].MessageID != "gmail-trace-1@kernel.org" {
		t.Fatalf("unexpected lkml/trace messages: %+v", traceMsgs)
	}

	// Incremental history.list delta sync:
	// 1. Seed new message in INBOX, remove UNREAD on gmailMsg1, add lkml/trace to gmailMsg1
	env.GmailServer.SeedMessage([]byte("From: Kernel Developer <dev@kernel.org>\r\n"+
		"Subject: [PATCH] delta mail\r\n"+
		"Message-ID: <gmail-delta-2@kernel.org>\r\n"+
		"Date: Mon, 02 Nov 2026 10:10:00 +0000\r\n\r\nDelta body\r\n"), []string{"INBOX", "UNREAD"}, "")
	env.GmailServer.RemoveMessageLabels(gmailMsg1, "UNREAD")
	env.GmailServer.AddMessageLabels(gmailMsg1, "lkml/trace")
	env.GmailServer.RemoveMessageLabels(gmailMsg2, "lkml/trace")

	if err := env.GmailPoller.PollOnce(); err != nil {
		t.Fatalf("Gmail incremental PollOnce failed: %v", err)
	}

	gmailInboxMsgs = listFolderMessages(t, env.DB, folderMap["Gmail-INBOX"].ID)
	traceMsgs = listFolderMessages(t, env.DB, folderMap["lkml/trace"].ID)
	if len(gmailInboxMsgs) != 2 {
		t.Fatalf("Gmail-INBOX count after delta = %d, want 2", len(gmailInboxMsgs))
	}
	for _, m := range gmailInboxMsgs {
		if m.GmailMsgID == gmailMsg1 && !m.IsRead {
			t.Errorf("expected gmailMsg1 to become read after remote UNREAD removal")
		}
	}
	if len(traceMsgs) != 1 || traceMsgs[0].GmailMsgID != gmailMsg1 {
		t.Fatalf("lkml/trace after label add/remove = %+v, want only gmailMsg1", traceMsgs)
	}

	// 2. HTTP 404 history expiration recovery
	env.GmailServer.SetForceHistoryExpired(true)
	env.GmailServer.SeedMessage([]byte("From: Kernel Developer <dev@kernel.org>\r\n"+
		"Subject: [PATCH] post-404 recovery mail\r\n"+
		"Message-ID: <gmail-recovery-3@kernel.org>\r\n"+
		"Date: Mon, 02 Nov 2026 10:20:00 +0000\r\n\r\nRecovery\r\n"), []string{"INBOX"}, "")

	if err := env.GmailPoller.PollOnce(); err != nil {
		t.Fatalf("Gmail PollOnce during 404 history recovery failed: %v", err)
	}
	env.GmailServer.SetForceHistoryExpired(false)

	gmailInboxMsgs = listFolderMessages(t, env.DB, folderMap["Gmail-INBOX"].ID)
	if len(gmailInboxMsgs) != 3 {
		t.Fatalf("Gmail-INBOX count after 404 recovery = %d, want 3", len(gmailInboxMsgs))
	}
}

func TestE2E_GmailRawHydrationPreservesTabsDetectsNBSPAndSilentSSE(t *testing.T) {
	env := setupGmailE2EEnv(t, func(cfg *config.Config) {
		cfg.IMAP.Enabled = false
	}, true)

	tabPatch := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"Subject: [PATCH] preserve literal tabs\r\n" +
		"Message-ID: <gmail-tab-patch@kernel.org>\r\n" +
		"Date: Tue, 03 Nov 2026 09:00:00 +0000\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Tab indentation check.\r\n\r\n" +
		"--- a/kernel/test.c\r\n" +
		"+++ b/kernel/test.c\r\n" +
		"@@ -1,2 +1,3 @@\r\n" +
		" int fn(void) {\r\n" +
		"+\treturn 0;\r\n" +
		" }\r\n"

	nbspPatch := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"Subject: [PATCH] corrupted nbsp patch\r\n" +
		"Message-ID: <gmail-nbsp-patch@kernel.org>\r\n" +
		"Date: Tue, 03 Nov 2026 09:05:00 +0000\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"NBSP corruption check.\r\n\r\n" +
		"--- a/kernel/nbsp.c\r\n" +
		"+++ b/kernel/nbsp.c\r\n" +
		"@@ -1,2 +1,3 @@\r\n" +
		" int fn(void) {\r\n" +
		"+\u00a0return 0;\r\n" +
		" }\r\n"

	env.GmailServer.SeedMessage([]byte(tabPatch), []string{"INBOX"}, "")
	env.GmailServer.SeedMessage([]byte(nbspPatch), []string{"INBOX"}, "")

	if err := env.GmailPoller.PollOnce(); err != nil {
		t.Fatalf("PollOnce failed: %v", err)
	}

	evCh, cancelSSE := subscribeSSE(t, env.BaseURL, env.AuthToken)
	defer cancelSSE()
	// Drain initial connected event if emitted
	select {
	case <-evCh:
	case <-time.After(150 * time.Millisecond):
	}

	tabMsg, err := env.DB.GetMessageByMsgID("gmail-tab-patch@kernel.org")
	if err != nil || tabMsg == nil {
		t.Fatalf("tabMsg lookup failed: %v", err)
	}
	nbspMsg, err := env.DB.GetMessageByMsgID("gmail-nbsp-patch@kernel.org")
	if err != nil || nbspMsg == nil {
		t.Fatalf("nbspMsg lookup failed: %v", err)
	}

	// Hydrate both on demand via GET /api/messages/{id}
	resp1, err := env.request(http.MethodGet, fmt.Sprintf("/api/messages/%d", tabMsg.ID), "")
	if err != nil {
		t.Fatalf("GET tabMsg detail failed: %v", err)
	}
	var detail1 map[string]any
	_ = json.NewDecoder(resp1.Body).Decode(&detail1)
	_ = resp1.Body.Close()

	msg1Obj, ok := detail1["message"].(map[string]any)
	if !ok {
		t.Fatalf("detail1.message missing or wrong type: %#v", detail1["message"])
	}
	if patch1Obj, ok := detail1["patch"].(map[string]any); ok && patch1Obj["is_corrupted"] == true {
		t.Errorf("tab patch unexpectedly marked patch.is_corrupted=true")
	}
	if body, _ := msg1Obj["body_plain"].(string); !strings.Contains(body, "+\treturn 0;") {
		t.Errorf("tab patch lost literal tab in body_plain: %q", body)
	}

	resp2, err := env.request(http.MethodGet, fmt.Sprintf("/api/messages/%d", nbspMsg.ID), "")
	if err != nil {
		t.Fatalf("GET nbspMsg detail failed: %v", err)
	}
	var detail2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&detail2)
	_ = resp2.Body.Close()

	if _, ok := detail2["message"].(map[string]any); !ok {
		t.Fatalf("detail2.message missing or wrong type: %#v", detail2["message"])
	}
	patch2Obj, ok := detail2["patch"].(map[string]any)
	if !ok || patch2Obj["is_corrupted"] != true {
		t.Errorf("nbsp patch expected patch.is_corrupted=true, got %#v", detail2["patch"])
	}

	// Ensure NO mail.sync_completed was emitted during read-path hydration
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case ev := <-evCh:
			if ev.Event == "mail.sync_completed" {
				t.Fatalf("unexpected mail.sync_completed SSE event during read-path hydration: %s", ev.Data)
			}
		case <-timer.C:
			return
		}
	}
}

func TestE2E_GmailDeleteMovesToTrashPreservingLocalTodoCopy(t *testing.T) {
	env := setupGmailE2EEnv(t, func(cfg *config.Config) {
		cfg.IMAP.Enabled = false
	}, true)

	rawEmail := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"Subject: [PATCH] trash vs local todo\r\n" +
		"Message-ID: <gmail-trash-todo@kernel.org>\r\n" +
		"Date: Tue, 03 Nov 2026 11:00:00 +0000\r\n\r\nPatch body\r\n"

	gid := env.GmailServer.SeedMessage([]byte(rawEmail), []string{"INBOX"}, "")
	if err := env.GmailPoller.PollOnce(); err != nil {
		t.Fatalf("PollOnce failed: %v", err)
	}

	// Store an independent local copy in TODO
	todoID, _, err := mailstore.New(env.DB, env.Maildir).StoreAndIndex(constants.FolderTODO, false, []byte(rawEmail), constants.FlagSeen, 0)
	if err != nil {
		t.Fatalf("StoreAndIndex(TODO) failed: %v", err)
	}

	gmailFolder, err := env.DB.GetFolderByName("Gmail-INBOX")
	if err != nil || gmailFolder == nil {
		t.Fatalf("GetFolderByName(Gmail-INBOX) failed: %v", err)
	}
	msgs := listFolderMessages(t, env.DB, gmailFolder.ID)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message in Gmail-INBOX, got %d", len(msgs))
	}

	delResp, err := env.request(http.MethodDelete, fmt.Sprintf("/api/messages/%d", msgs[0].ID), "")
	if err != nil {
		t.Fatalf("DELETE /api/messages/%d failed: %v", msgs[0].ID, err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d, want 200", delResp.StatusCode)
	}

	if !env.GmailServer.IsTrashed(gid) {
		t.Errorf("expected Gmail message %s moved to TRASH", gid)
	}
	afterGmailMsgs := listFolderMessages(t, env.DB, gmailFolder.ID)
	if len(afterGmailMsgs) != 0 {
		t.Errorf("expected Gmail-INBOX empty after delete, got %d", len(afterGmailMsgs))
	}
	if todoMsg, err := env.DB.GetMessageByID(todoID); err != nil || todoMsg == nil {
		t.Errorf("expected local TODO copy (id=%d) preserved after Gmail delete, err=%v", todoID, err)
	}
}

func TestE2E_GmailBidirectionalColorTagSyncAndMCPQueue(t *testing.T) {
	env := setupGmailE2EEnv(t, func(cfg *config.Config) {
		cfg.IMAP.Enabled = false
	}, true)

	rawEmail := "From: Kernel Developer <dev@kernel.org>\r\n" +
		"Subject: [PATCH] bidirectional tag sync\r\n" +
		"Message-ID: <gmail-tags-e2e@kernel.org>\r\n" +
		"Date: Tue, 03 Nov 2026 12:00:00 +0000\r\n\r\nTag test body\r\n"

	gid := env.GmailServer.SeedMessage([]byte(rawEmail), []string{"INBOX"}, "")
	if err := env.GmailPoller.PollOnce(); err != nil {
		t.Fatalf("PollOnce failed: %v", err)
	}

	msg, err := env.DB.GetMessageByMsgID("gmail-tags-e2e@kernel.org")
	if err != nil || msg == nil {
		t.Fatalf("GetMessageByMsgID failed: %v", err)
	}

	// 1. UI API tag update ($cl_1 -> undine/Red) -> creates label & modifies remote message
	tagResp, err := env.request(http.MethodPost, fmt.Sprintf("/api/messages/%d/tag", msg.ID), `{"tag":"$cl_1"}`)
	if err != nil {
		t.Fatalf("POST /tag failed: %v", err)
	}
	_ = tagResp.Body.Close()
	if tagResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /tag status = %d, want 200", tagResp.StatusCode)
	}

	eventually(t, 3*time.Second, "remote undine/Red label applied", func() bool {
		return slices.Contains(env.GmailServer.MessageLabels(gid), "undine/Red")
	})

	// 2. Remote Gmail labelsAdded/labelsRemoved via history.list -> SQLite + SSE
	evCh, cancelSSE := subscribeSSE(t, env.BaseURL, env.AuthToken)
	defer cancelSSE()

	env.GmailServer.AddMessageLabels(gid, "undine/Blue")
	env.GmailServer.RemoveMessageLabels(gid, "undine/Red")
	if err := env.GmailPoller.PollOnce(); err != nil {
		t.Fatalf("PollOnce(inbound tag delta) failed: %v", err)
	}

	updatedMsg, err := env.DB.GetMessageByID(msg.ID)
	if err != nil || updatedMsg == nil {
		t.Fatalf("GetMessageByID(%d) failed: %v", msg.ID, err)
	}
	if !strings.Contains(updatedMsg.Flags, "$cl_2") || strings.Contains(updatedMsg.Flags, "$cl_1") {
		t.Errorf("SQLite flags after inbound delta = %q, want $cl_2 without $cl_1", updatedMsg.Flags)
	}

	eventually(t, 2*time.Second, "message.updated SSE for inbound tag change", func() bool {
		select {
		case ev := <-evCh:
			return ev.Event == "message.updated" && strings.Contains(ev.Data, "$cl_2")
		default:
			return false
		}
	})

	// 3. MCP QueuedIMAPSyncer -> MultiProviderCoordinator.ProcessTagSyncQueue()
	ms := service.NewMailStore(env.DB, env.Maildir)
	mcpPub := service.NoOpEventPublisher{}
	mcpCmt := service.NewCommentService(env.DB, mcpPub)
	mcpMsgSvc := service.NewMessageService(env.Config, env.DB, env.Maildir, nil, service.NewQueuedIMAPSyncer(env.DB), mcpPub)
	mcpSrv := mcp.NewServerWithDeps(mcp.Dependencies{
		Config:   env.Config,
		Maildir:  env.Maildir,
		DB:       env.DB,
		Comments: mcpCmt,
		Messages: mcpMsgSvc,
		Drafts:   service.NewDraftService(env.Config, env.DB, env.Maildir, ms, nil, mcpMsgSvc, mcpCmt, mcpPub),
	})

	if _, err := mcpSrv.CallTool(context.Background(), "update_email_tags", map[string]any{
		"message_ids": []string{"gmail-tags-e2e@kernel.org"},
		"add_tags":    []string{"$cl_3"},
	}); err != nil {
		t.Fatalf("MCP update_email_tags failed: %v", err)
	}

	processed, err := env.Coord.ProcessTagSyncQueue()
	if err != nil {
		t.Fatalf("ProcessTagSyncQueue failed: %v", err)
	}
	if processed < 1 {
		t.Fatalf("ProcessTagSyncQueue processed = %d, want >= 1", processed)
	}
	if !slices.Contains(env.GmailServer.MessageLabels(gid), "undine/Green") {
		t.Errorf("expected undine/Green on Gmail message after MCP queue flush, got %v", env.GmailServer.MessageLabels(gid))
	}
}

func TestE2E_GmailOutboundSendAndUseForSendToggle(t *testing.T) {
	t.Run("gmail_use_for_send_true_reply_thread_and_series_msgid_rewrite", func(t *testing.T) {
		env := setupGmailE2EEnv(t, func(cfg *config.Config) {
			cfg.IMAP.Enabled = false
			cfg.Gmail.UseForSend = true
		}, true)

		origRaw := "From: Reviewer <reviewer@kernel.org>\r\n" +
			"To: Kernel Developer <dev@kernel.org>\r\n" +
			"Subject: [PATCH] parent thread\r\n" +
			"Message-ID: <parent-gmail-thread@kernel.org>\r\n" +
			"Date: Tue, 03 Nov 2026 13:00:00 +0000\r\n\r\nOriginal\r\n"
		env.GmailServer.SeedMessage([]byte(origRaw), []string{"INBOX"}, "gthread-777")
		if err := env.GmailPoller.PollOnce(); err != nil {
			t.Fatalf("PollOnce failed: %v", err)
		}

		// 1. Single reply via POST /api/smtp/send -> Gmail messages.send with threadId=gthread-777
		replyPayload := `{"to":"reviewer@kernel.org","subject":"Re: [PATCH] parent thread","body":"Acked-by: Kernel Developer <dev@example.com>","in_reply_to":"<parent-gmail-thread@kernel.org>","references":"<parent-gmail-thread@kernel.org>"}`
		sendResp, err := env.request(http.MethodPost, "/api/smtp/send", replyPayload)
		if err != nil {
			t.Fatalf("POST /api/smtp/send failed: %v", err)
		}
		_ = sendResp.Body.Close()
		if sendResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/smtp/send status = %d, want 200", sendResp.StatusCode)
		}

		sent := env.GmailServer.SentMessages()
		if len(sent) != 1 || sent[0].RequestedThreadID != "gthread-777" {
			t.Fatalf("Gmail sent messages = %+v, want 1 message with threadId=gthread-777", sent)
		}
		if smtpSent := env.SMTPServer.GetCapturedEmails(); len(smtpSent) != 0 {
			t.Fatalf("expected 0 SMTP emails when gmail.use_for_send=true, got %d", len(smtpSent))
		}

		// 2. Patch series send with Message-ID rewrite enabled -> item 2 references rewritten root ID
		env.GmailServer.SetRewriteSentMessageID(true)
		staged, err := env.SeriesMgr.StageSeries(series.StageSeriesRequest{
			SeriesKey: "e2e-gmail-series",
			Branch:    "main",
			Version:   1,
			To:        []string{"linux-trace@vger.kernel.org"},
			Messages: []series.StageMessageInput{
				{
					Index:         0,
					IsCoverLetter: true,
					Subject:       "[PATCH 0/1] cover letter",
					Body:          "Cover letter body.\n",
				},
				{
					Index:     1,
					Subject:   "[PATCH 1/1] implementation",
					Body:      "Implementation body.\n\nSigned-off-by: Kernel Developer <dev@kernel.org>\n",
					CommitSHA: "deadbeef",
				},
			},
		})
		if err != nil {
			t.Fatalf("StageSeries failed: %v", err)
		}

		if _, err := env.SeriesMgr.UpdateHeaders(staged.SeriesID, []string{"linux-trace@vger.kernel.org"}, nil, "", 1); err != nil {
			t.Fatalf("UpdateHeaders failed: %v", err)
		}
		if err := env.SeriesMgr.StartSend(staged.SeriesID); err != nil {
			t.Fatalf("StartSend failed: %v", err)
		}
		eventually(t, 10*time.Second, "series send completes via Gmail", func() bool {
			return !env.SeriesMgr.IsSending(staged.SeriesID) && len(env.GmailServer.SentMessages()) == 3
		})
		env.SeriesMgr.Wait()

		allSent := env.GmailServer.SentMessages()
		if len(allSent) != 3 {
			t.Fatalf("total Gmail sent messages = %d, want 3 (1 reply + 2 series items)", len(allSent))
		}
		coverSent := allSent[1]
		patchSent := allSent[2]
		if coverSent.DeliveredMessageID == coverSent.OriginalMessageID {
			t.Fatalf("expected mock Gmail to rewrite cover Message-ID, got %q", coverSent.DeliveredMessageID)
		}
		if !strings.Contains(patchSent.Raw, "In-Reply-To: "+coverSent.DeliveredMessageID) {
			t.Errorf("patch item In-Reply-To did not propagate rewritten cover Message-ID %q:\n%s", coverSent.DeliveredMessageID, patchSent.Raw)
		}
		if !strings.Contains(patchSent.Raw, "References: "+coverSent.DeliveredMessageID) {
			t.Errorf("patch item References did not propagate rewritten cover Message-ID %q:\n%s", coverSent.DeliveredMessageID, patchSent.Raw)
		}
	})

	t.Run("gmail_use_for_send_false_routes_through_smtp", func(t *testing.T) {
		env := setupGmailE2EEnv(t, func(cfg *config.Config) {
			cfg.IMAP.Enabled = false
			cfg.Gmail.UseForSend = false
		}, true)

		payload := `{"to":"reviewer@kernel.org","subject":"SMTP fallback test","body":"Sent over SMTP"}`
		resp, err := env.request(http.MethodPost, "/api/smtp/send", payload)
		if err != nil {
			t.Fatalf("POST /api/smtp/send failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/smtp/send status = %d, want 200", resp.StatusCode)
		}
		if got := len(env.SMTPServer.GetCapturedEmails()); got != 1 {
			t.Fatalf("SMTP captured emails = %d, want 1", got)
		}
		if got := len(env.GmailServer.SentMessages()); got != 0 {
			t.Fatalf("Gmail sent messages = %d, want 0 when use_for_send=false", got)
		}
	})
}

func TestE2E_GmailWebUIReauthRecoveryFlow(t *testing.T) {
	env := setupGmailE2EEnv(t, func(cfg *config.Config) {
		cfg.IMAP.Enabled = false
	}, false)

	// Seed an expired access token with refresh token, then force invalid_grant
	env.GmailServer.SeedValidToken("ya29.expired", "1//revoked-refresh")
	if err := env.TokenStore.Save(&gmail.StoredToken{
		AccessToken:  "ya29.expired",
		RefreshToken: "1//revoked-refresh",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(-15 * time.Minute),
		Scope:        gmail.DefaultOAuthScope,
		Email:        "dev@kernel.org",
	}); err != nil {
		t.Fatalf("TokenStore.Save failed: %v", err)
	}
	env.GmailServer.SetForceInvalidGrant(true)

	evCh, cancelSSE := subscribeSSE(t, env.BaseURL, env.AuthToken)
	defer cancelSSE()

	// Trigger poller failure -> ErrReauthRequired -> needs_reauth
	if err := env.GmailPoller.PollOnce(); err == nil {
		t.Fatal("expected PollOnce to fail with invalid_grant")
	}

	// Verify GET /api/config & GET /api/auth/gmail/status report needs_reauth
	for _, ep := range []string{"/api/config", "/api/auth/gmail/status"} {
		resp, err := env.request(http.MethodGet, ep, "")
		if err != nil {
			t.Fatalf("GET %s failed: %v", ep, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(string(raw), `"auth_state":"needs_reauth"`) {
			t.Errorf("%s expected auth_state=needs_reauth, got: %s", ep, string(raw))
		}
	}

	// Clear invalid_grant simulation and seed a fresh Gmail email waiting to be synced
	env.GmailServer.SetForceInvalidGrant(false)
	env.GmailServer.SeedMessage([]byte("From: Kernel Developer <dev@kernel.org>\r\n"+
		"Subject: [PATCH] post-reauth mail\r\n"+
		"Message-ID: <gmail-post-reauth@kernel.org>\r\n"+
		"Date: Tue, 03 Nov 2026 15:00:00 +0000\r\n\r\nRecovered!\r\n"), []string{"INBOX"}, "")

	// Start Web UI OAuth recovery via POST /api/auth/gmail/start
	startResp, err := env.request(http.MethodPost, "/api/auth/gmail/start", `{}`)
	if err != nil {
		t.Fatalf("POST /api/auth/gmail/start failed: %v", err)
	}
	var startRes struct {
		AuthURL string `json:"auth_url"`
	}
	_ = json.NewDecoder(startResp.Body).Decode(&startRes)
	_ = startResp.Body.Close()
	if startRes.AuthURL == "" {
		t.Fatalf("expected non-empty auth_url from /api/auth/gmail/start")
	}

	// Simulate user completing browser sign-in against mock OAuth2 authorize URL
	cbResp, err := env.GmailServer.Client().Get(startRes.AuthURL)
	if err != nil {
		t.Fatalf("GET auth_url failed: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("OAuth callback status = %d, want 200", cbResp.StatusCode)
	}

	// Receive auth.gmail_updated SSE with auth_state=authenticated
	eventually(t, 3*time.Second, "auth.gmail_updated authenticated SSE", func() bool {
		for {
			select {
			case ev := <-evCh:
				if ev.Event == "auth.gmail_updated" && strings.Contains(ev.Data, `"auth_state":"authenticated"`) {
					return true
				}
			default:
				return false
			}
		}
	})

	// Backoff is cleared and PollOnce succeeds, ingesting the newly seeded message
	if err := env.GmailPoller.PollOnce(); err != nil {
		t.Fatalf("PollOnce after Web UI reauth recovery failed: %v", err)
	}
	recoveredMsg, err := env.DB.GetMessageByMsgID("gmail-post-reauth@kernel.org")
	if err != nil || recoveredMsg == nil {
		t.Fatalf("expected post-reauth email synced into DB, err=%v", err)
	}
}
