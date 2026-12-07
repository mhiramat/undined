package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"undined-go/internal/config"
	"undined-go/internal/gmail"
	"undined-go/internal/security"
	"undined-go/internal/smtp"
	"undined-go/internal/storage/mailstore"
)

func newWireTestConfig(t *testing.T, tmpDir string) *config.Config {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tmpDir
	cfg.General.DBPath = filepath.Join(tmpDir, "wire.db")
	cfg.General.MaildirPath = filepath.Join(tmpDir, "maildir")
	cfg.General.LogFile = filepath.Join(tmpDir, "undined.log")
	cfg.General.PIDFile = filepath.Join(tmpDir, "undined.pid")
	cfg.SMTP.FromName = "Kernel Developer"
	cfg.SMTP.FromEmail = "dev@kernel.org"
	cfg.IMAP.Username = ""
	return cfg
}

func TestBuildMCPServerWiring(t *testing.T) {
	if _, err := InitBaseRuntime(nil, false); err == nil {
		t.Fatal("InitBaseRuntime(nil, false) err = nil, want error")
	}

	tmpDir := t.TempDir()
	cfg := newWireTestConfig(t, tmpDir)

	base, err := InitBaseRuntime(cfg, false)
	if err != nil {
		t.Fatalf("InitBaseRuntime failed: %v", err)
	}
	t.Cleanup(func() {
		// Best-effort cleanup of test SQLite handle.
		_ = base.Close()
	})

	srv := BuildMCPServer(base)
	if srv == nil {
		t.Fatal("BuildMCPServer returned nil")
	}
	if srv.Config != cfg || srv.DB != base.DB || srv.Maildir != base.Maildir {
		t.Errorf("core dependencies mismatched in MCP server")
	}
	if srv.Events != nil {
		t.Errorf("srv.Events = %v, want nil (MCP STDIO uses NoOpEventPublisher)", srv.Events)
	}
	if srv.Comments == nil || srv.Messages == nil || srv.Drafts == nil || srv.Series == nil {
		t.Errorf("expected all MCP services and series manager wired: comments=%v messages=%v drafts=%v series=%v",
			srv.Comments != nil, srv.Messages != nil, srv.Drafts != nil, srv.Series != nil)
	}
	if srv.B4 == nil || srv.Patchwork == nil {
		t.Errorf("expected B4=%v and Patchwork=%v wired", srv.B4 != nil, srv.Patchwork != nil)
	}

	res, err := srv.CallTool(context.Background(), "list_tags", nil)
	if err != nil {
		t.Fatalf("CallTool(list_tags) failed: %v", err)
	}
	if _, ok := res.(map[string]interface{}); !ok {
		t.Fatalf("list_tags result = %T, want map[string]interface{}", res)
	}

	// Verify QueuedIMAPSyncer is wired in MCP mode by updating tags on an IMAP-backed copy.
	ms := mailstore.New(base.DB, base.Maildir)
	rawEmail := "From: Kernel Developer <dev@kernel.org>\n" +
		"Subject: [PATCH] wire test\n" +
		"Message-ID: <wire-mcp-queued@kernel.org>\n" +
		"Date: Mon, 1 Jan 2026 00:00:00 +0000\n\nBody\n"
	if _, _, err := ms.StoreAndIndex("INBOX", true, []byte(rawEmail), "", 77); err != nil {
		t.Fatalf("StoreAndIndex failed: %v", err)
	}
	tagRes, err := srv.CallTool(context.Background(), "update_email_tags", map[string]interface{}{
		"message_ids": []string{"wire-mcp-queued@kernel.org"},
		"add_tags":    []string{"$cl_1"},
	})
	if err != nil {
		t.Fatalf("CallTool(update_email_tags) failed: %v", err)
	}
	tagMap, ok := tagRes.(map[string]interface{})
	if !ok || tagMap["imap_sync_queued_count"] != 1 {
		t.Fatalf("update_email_tags = %#v, want imap_sync_queued_count=1", tagRes)
	}
	if srv.Messages.HasBodyFetcher() {
		t.Errorf("HasBodyFetcher() = true with empty IMAP username, want false")
	}

	// When IMAP username is configured, BuildMCPServer wires an on-demand body fetcher.
	cfg.IMAP.Username = "dev@example.com"
	srvWithIMAP := BuildMCPServer(base)
	if !srvWithIMAP.Messages.HasBodyFetcher() {
		t.Errorf("HasBodyFetcher() = false with IMAP username configured, want true")
	}
}

func TestBuildDaemonRuntimeWiring(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := newWireTestConfig(t, tmpDir)

	base, err := InitBaseRuntime(cfg, true)
	if err != nil {
		t.Fatalf("InitBaseRuntime(reconcile=true) failed: %v", err)
	}
	t.Cleanup(func() {
		// Best-effort cleanup of test SQLite handle.
		_ = base.Close()
	})

	sec, err := security.NewSecurityManager("127.0.0.1", 8080, tmpDir, false)
	if err != nil {
		t.Fatalf("NewSecurityManager failed: %v", err)
	}

	// Without IMAP username, poller must remain nil.
	rt := BuildDaemonRuntime(base, sec, "")
	if rt == nil || rt.APIServer == nil {
		t.Fatal("BuildDaemonRuntime returned nil APIServer")
	}
	if rt.Poller != nil || rt.APIServer.IMAP != nil {
		t.Errorf("expected nil IMAP poller when username is empty")
	}
	if rt.Events == nil || rt.APIServer.Events != rt.Events {
		t.Errorf("expected shared Events hub wired on DaemonRuntime and APIServer")
	}
	if rt.APIServer.Comments == nil || rt.APIServer.Messages == nil || rt.APIServer.Drafts == nil ||
		rt.APIServer.Series == nil || rt.APIServer.Translate == nil || rt.APIServer.Review == nil ||
		rt.APIServer.SMTP == nil || rt.APIServer.Launcher == nil {
		t.Errorf("expected all daemon services and subsystems non-nil")
	}

	// Verify router serves authenticated /api/config cleanly.
	ts := httptest.NewServer(rt.APIServer.Router())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/config", nil)
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+sec.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/config failed: %v", err)
	}
	// Best-effort close of test HTTP response body after status verification.
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/config status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	// With IMAP username set, BuildDaemonRuntime initializes IMAP poller and applies allowed_hosts/allowed_origins.
	cfg.IMAP.Username = "dev@example.com"
	cfg.General.AllowedHosts = []string{"penguin.linux.test"}
	cfg.General.AllowedOrigins = []string{"https://undine.internal"}
	rtWithIMAP := BuildDaemonRuntime(base, sec, "")
	if rtWithIMAP.Poller == nil || rtWithIMAP.APIServer.IMAP != rtWithIMAP.Poller {
		t.Errorf("expected non-nil shared IMAP poller when username is configured")
	}
	if !sec.ValidateHost("penguin.linux.test:18080") {
		t.Errorf("ValidateHost(%q) = false, want true after BuildDaemonRuntime", "penguin.linux.test:18080")
	}
	if !sec.ValidateOrigin(http.MethodPost, "https://undine.internal", "") {
		t.Errorf("ValidateOrigin(%q) = false, want true after BuildDaemonRuntime", "https://undine.internal")
	}
}

func TestInitBaseRuntimeRejectsOverlappingIMAPAndGmailFolders(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := newWireTestConfig(t, tmpDir)
	cfg.IMAP.Enabled = true
	cfg.IMAP.Username = "dev@example.com"
	cfg.IMAP.SyncFolders = []string{"INBOX"}
	cfg.Gmail.Enabled = true
	cfg.Gmail.ClientID = "cid-overlap"
	cfg.Gmail.ClientSecret = "csec-overlap"
	cfg.Gmail.SyncLabels = []string{"INBOX"}

	if _, err := InitBaseRuntime(cfg, false); err == nil {
		t.Fatal("InitBaseRuntime(overlapping IMAP+Gmail folders) err = nil, want error")
	}
}

func TestMultiProviderAndSelectableMailSenderWiring(t *testing.T) {
	t.Run("gmail_only_mcp_and_daemon_with_gmail_sender", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := newWireTestConfig(t, tmpDir)
		cfg.IMAP.Enabled = false
		cfg.IMAP.Username = "dev@example.com" // Disabled IMAP must not wire an IMAP poller.
		cfg.Gmail.Enabled = true
		cfg.Gmail.UseForSend = true
		cfg.Gmail.Email = "dev@kernel.org"
		cfg.Gmail.ClientID = "cid-gmail-only"
		cfg.Gmail.ClientSecret = "csec-gmail-only"
		cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX"}

		base, err := InitBaseRuntime(cfg, false)
		if err != nil {
			t.Fatalf("InitBaseRuntime failed: %v", err)
		}
		t.Cleanup(func() {
			if closeErr := base.Close(); closeErr != nil {
				t.Errorf("base.Close() error = %v", closeErr)
			}
		})

		mcpSrv := BuildMCPServer(base)
		if !mcpSrv.Messages.HasBodyFetcher() {
			t.Errorf("MCP HasBodyFetcher() = false with Gmail enabled, want true")
		}

		sec, err := security.NewSecurityManager("127.0.0.1", 8080, tmpDir, false)
		if err != nil {
			t.Fatalf("NewSecurityManager failed: %v", err)
		}
		rt := BuildDaemonRuntime(base, sec, "")
		if rt.Poller != nil || rt.APIServer.IMAP != nil {
			t.Errorf("expected nil IMAP poller when imap.enabled=false")
		}
		if rt.GmailPoller == nil {
			t.Fatal("expected non-nil GmailPoller when gmail.enabled=true")
		}
		if rt.Syncer == nil || rt.APIServer.Syncer != rt.Syncer {
			t.Errorf("expected shared Syncer wired on DaemonRuntime and APIServer")
		}
		if !rt.APIServer.Messages.HasBodyFetcher() {
			t.Errorf("Daemon HasBodyFetcher() = false with Gmail enabled, want true")
		}
		gmailSender, ok := rt.APIServer.SMTP.(*gmail.Sender)
		if !ok {
			t.Fatalf("APIServer.SMTP = %T, want *gmail.Sender", rt.APIServer.SMTP)
		}
		if gmailSender.Client != rt.GmailPoller.Client {
			t.Errorf("gmail.Sender did not reuse GmailPoller.Client")
		}
		if _, ok := rt.APIServer.Series.SMTP.(*gmail.Sender); !ok {
			t.Errorf("APIServer.Series.SMTP = %T, want *gmail.Sender", rt.APIServer.Series.SMTP)
		}
	})

	t.Run("dual_imap_and_gmail_with_smtp_sender_when_use_for_send_false", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := newWireTestConfig(t, tmpDir)
		cfg.IMAP.Enabled = true
		cfg.IMAP.Username = "dev@example.com"
		cfg.IMAP.SyncFolders = []string{"INBOX"}
		cfg.Gmail.Enabled = true
		cfg.Gmail.UseForSend = false
		cfg.Gmail.Email = "dev@kernel.org"
		cfg.Gmail.ClientID = "cid-dual"
		cfg.Gmail.ClientSecret = "csec-dual"
		cfg.Gmail.SyncLabels = []string{"Gmail-INBOX=INBOX"}

		base, err := InitBaseRuntime(cfg, false)
		if err != nil {
			t.Fatalf("InitBaseRuntime failed: %v", err)
		}
		t.Cleanup(func() {
			if closeErr := base.Close(); closeErr != nil {
				t.Errorf("base.Close() error = %v", closeErr)
			}
		})

		mcpSrv := BuildMCPServer(base)
		if !mcpSrv.Messages.HasBodyFetcher() {
			t.Errorf("MCP HasBodyFetcher() = false with IMAP+Gmail enabled, want true")
		}

		sec, err := security.NewSecurityManager("127.0.0.1", 8080, tmpDir, false)
		if err != nil {
			t.Fatalf("NewSecurityManager failed: %v", err)
		}
		rt := BuildDaemonRuntime(base, sec, "")
		if rt.Poller == nil || rt.APIServer.IMAP != rt.Poller {
			t.Errorf("expected non-nil IMAP poller in dual mode")
		}
		if rt.GmailPoller == nil {
			t.Errorf("expected non-nil GmailPoller in dual mode")
		}
		if rt.Syncer == nil || rt.APIServer.Syncer != rt.Syncer {
			t.Errorf("expected non-nil Syncer shared between DaemonRuntime and APIServer")
		}
		if !rt.APIServer.Messages.HasBodyFetcher() {
			t.Errorf("Daemon HasBodyFetcher() = false in dual mode, want true")
		}
		if _, ok := rt.APIServer.SMTP.(*smtp.Client); !ok {
			t.Errorf("APIServer.SMTP = %T, want *smtp.Client when gmail.use_for_send=false", rt.APIServer.SMTP)
		}
		if _, ok := rt.APIServer.Series.SMTP.(*smtp.Client); !ok {
			t.Errorf("APIServer.Series.SMTP = %T, want *smtp.Client when gmail.use_for_send=false", rt.APIServer.Series.SMTP)
		}
	})

	t.Run("imap_only_and_smtp_sender_when_gmail_disabled", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := newWireTestConfig(t, tmpDir)
		cfg.IMAP.Enabled = true
		cfg.IMAP.Username = "dev@example.com"
		cfg.IMAP.SyncFolders = []string{"INBOX"}
		cfg.Gmail.Enabled = false
		cfg.Gmail.UseForSend = true // Disabled Gmail must keep SMTP sender.

		base, err := InitBaseRuntime(cfg, false)
		if err != nil {
			t.Fatalf("InitBaseRuntime failed: %v", err)
		}
		t.Cleanup(func() {
			if closeErr := base.Close(); closeErr != nil {
				t.Errorf("base.Close() error = %v", closeErr)
			}
		})

		sec, err := security.NewSecurityManager("127.0.0.1", 8080, tmpDir, false)
		if err != nil {
			t.Fatalf("NewSecurityManager failed: %v", err)
		}
		rt := BuildDaemonRuntime(base, sec, "")
		if rt.Poller == nil || rt.GmailPoller != nil || rt.Syncer == nil {
			t.Errorf("unexpected providers: poller=%v gmail=%v syncer=%v", rt.Poller != nil, rt.GmailPoller != nil, rt.Syncer != nil)
		}
		if !rt.APIServer.Messages.HasBodyFetcher() {
			t.Errorf("HasBodyFetcher() = false for IMAP-only mode, want true")
		}
		if _, ok := rt.APIServer.SMTP.(*smtp.Client); !ok {
			t.Errorf("APIServer.SMTP = %T, want *smtp.Client when gmail.enabled=false", rt.APIServer.SMTP)
		}
	})
}
