package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/lkml/b4"
	"undined-go/internal/patchwork"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/maildir"
	"undined-go/internal/storage/mailstore"
	"undined-go/internal/storage/parser"
)

var sampleEmail = []byte(`From: Kernel Developer <dev@kernel.org>
To: linux-kernel@vger.kernel.org
Subject: [PATCH] ftrace: improve kprobe handling
Message-ID: <ftrace-patch-1@kernel.org>
Date: Sat, 03 Oct 2026 14:00:00 +0000

diff --git a/kernel/trace/ftrace.c b/kernel/trace/ftrace.c
--- a/kernel/trace/ftrace.c
+++ b/kernel/trace/ftrace.c
@@ -50,3 +50,3 @@ static void ftrace_test(void)
-	old_code();
+	new_code();
 }
`)

func setupTestMCPEnv(t *testing.T) (*Server, *database.Database, *maildir.MaildirStore, *config.Config, int64, *bytes.Buffer) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	maildirPath := filepath.Join(tmpDir, "maildir")

	cfg := config.NewDefaultConfig()
	cfg.General.DataDir = tmpDir
	cfg.General.DBPath = dbPath
	cfg.General.MaildirPath = maildirPath
	cfg.General.LogFile = filepath.Join(tmpDir, "undined.log")
	cfg.General.PIDFile = filepath.Join(tmpDir, "undined.pid")
	cfg.SMTP.FromName = "Dev"
	cfg.SMTP.FromEmail = "dev@kernel.org"

	db, err := database.NewDatabase(dbPath)
	if err != nil {
		t.Fatalf("Failed to create test database: %v", err)
	}

	store := maildir.NewMaildirStore(maildirPath)
	b4Folder, err := db.GetOrCreateFolder(constants.FolderB4Imports, false)
	if err != nil {
		t.Fatalf("Failed to create folder: %v", err)
	}

	savedPath, err := store.AddMessage(constants.FolderB4Imports, sampleEmail, "")
	if err != nil {
		t.Fatalf("Failed to save email: %v", err)
	}

	msgID, err := mailstore.New(db, store).IndexEmailFile(b4Folder.ID, savedPath)
	if err != nil {
		t.Fatalf("Failed to index email: %v", err)
	}

	b4Runner := b4.NewB4Runner(cfg, store, db)
	server := NewServer(cfg, store, db, b4Runner, nil)

	logBuf := &bytes.Buffer{}
	server.SetLogWriter(logBuf)

	return server, db, store, cfg, msgID, logBuf
}

func TestMCPToolsCore(t *testing.T) {
	server, db, _, _, _, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	// 1. list_recent_emails
	res, err := server.CallTool(ctx, "list_recent_emails", map[string]interface{}{"folder": "b4-imports"})
	if err != nil {
		t.Fatalf("list_recent_emails failed: %v", err)
	}
	emails, ok := res.([]map[string]interface{})
	if !ok || len(emails) != 1 {
		t.Fatalf("expected 1 email, got %v", res)
	}
	if emails[0]["message_id"] != "ftrace-patch-1@kernel.org" {
		t.Errorf("expected message_id ftrace-patch-1@kernel.org, got %v", emails[0]["message_id"])
	}
	if emails[0]["is_patch"] != true {
		t.Errorf("expected is_patch true, got %v", emails[0]["is_patch"])
	}

	// 2. search_emails
	searchRes, err := server.CallTool(ctx, "search_emails", map[string]interface{}{"query": "kprobe"})
	if err != nil {
		t.Fatalf("search_emails failed: %v", err)
	}
	matches, ok := searchRes.([]map[string]interface{})
	if !ok || len(matches) < 1 {
		t.Fatalf("expected at least 1 match, got %v", searchRes)
	}
	subjStr, _ := matches[0]["subject"].(string)
	if !strings.Contains(strings.ToLower(subjStr), "kprobe") {
		t.Errorf("expected subject to contain kprobe, got %s", subjStr)
	}
	if matches[0]["folder_name"] != constants.FolderB4Imports {
		t.Errorf("expected folder_name %q, got %v", constants.FolderB4Imports, matches[0]["folder_name"])
	}

	// 3. get_thread_context
	ctxRes, err := server.CallTool(ctx, "get_thread_context", map[string]interface{}{"message_id": "ftrace-patch-1@kernel.org"})
	if err != nil {
		t.Fatalf("get_thread_context failed: %v", err)
	}
	threads, ok := ctxRes.([]map[string]interface{})
	if !ok || len(threads) != 1 {
		t.Fatalf("expected 1 thread message, got %v", ctxRes)
	}
	if !strings.Contains(threads[0]["body_plain"].(string), "new_code") {
		t.Errorf("expected body to contain new_code, got %v", threads[0]["body_plain"])
	}

	// 4. create_review_draft
	draftRes, err := server.CallTool(ctx, "create_review_draft", map[string]interface{}{
		"target_message_id": "ftrace-patch-1@kernel.org",
		"general_feedback":  "Looks clean to me.",
		"inline_notes": []interface{}{
			map[string]interface{}{
				"file":    "kernel/trace/ftrace.c",
				"line_no": 50,
				"comment": "Nice refactoring here.",
			},
		},
	})
	if err != nil {
		t.Fatalf("create_review_draft failed: %v", err)
	}
	draftMap, ok := draftRes.(map[string]interface{})
	if !ok || draftMap["success"] != true {
		t.Fatalf("expected draft success, got %v", draftRes)
	}
	draftID := int64(draftMap["draft_id"].(int64))
	draftMsg, err := db.GetMessageByID(draftID)
	if err != nil || draftMsg == nil {
		t.Fatalf("failed to retrieve draft message %d: %v", draftID, err)
	}
	if !strings.Contains(draftMsg.BodyPlain, "Looks clean to me.") {
		t.Errorf("expected draft to contain general feedback, got %s", draftMsg.BodyPlain)
	}
	if !strings.Contains(draftMsg.BodyPlain, "Nice refactoring here.") {
		t.Errorf("expected draft to contain inline note, got %s", draftMsg.BodyPlain)
	}
}

func TestMCPPostReviewCommentMapped(t *testing.T) {
	server, db, _, _, msgID, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	res, err := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "ftrace-patch-1@kernel.org",
		"target":     "kernel/trace/ftrace.c:50",
		"comment":    "Check new_code() error return handling.",
		"side":       "new",
	})
	if err != nil {
		t.Fatalf("post_review_comment failed: %v", err)
	}
	resMap, ok := res.(map[string]interface{})
	if !ok || resMap["success"] != true {
		t.Fatalf("expected success, got %v", res)
	}
	if resMap["mapped"] != true {
		t.Errorf("expected mapped=true, got %v", resMap["mapped"])
	}
	if resMap["file"] != "kernel/trace/ftrace.c" {
		t.Errorf("expected file kernel/trace/ftrace.c, got %v", resMap["file"])
	}
	if resMap["line_no"] != 50 {
		t.Errorf("expected line_no 50, got %v", resMap["line_no"])
	}

	// Verify DB persistence
	comments, err := db.GetMessageComments("ftrace-patch-1@kernel.org")
	if err != nil || len(comments) != 1 {
		t.Fatalf("expected 1 comment in DB, got %v (err=%v)", len(comments), err)
	}
	c := comments[0]
	if c.FilePath != "kernel/trace/ftrace.c" || c.LineNo != 50 || c.Side != "new" || c.Text != "Check new_code() error return handling." {
		t.Errorf("unexpected comment in DB: %+v", c)
	}
	if c.State != "draft" {
		t.Errorf("expected comment state to be draft, got %q", c.State)
	}

	// Post comment containing [review] prefix - must also be saved in 'draft' state
	_, err = server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "ftrace-patch-1@kernel.org",
		"target":     "kernel/trace/ftrace.c:51",
		"comment":    "[review] Please add the appropriate Fixes tag.",
		"side":       "new",
	})
	if err != nil {
		t.Fatalf("post_review_comment with [review] prefix failed: %v", err)
	}
	comments2, _ := db.GetMessageComments("ftrace-patch-1@kernel.org")
	if len(comments2) != 2 {
		t.Fatalf("expected 2 comments in DB, got %d", len(comments2))
	}
	for _, cmt := range comments2 {
		if cmt.State != "draft" {
			t.Errorf("expected comment state 'draft', got %q for %+v", cmt.State, cmt)
		}
	}

	// Verify has_notes set to 1
	msg, err := db.GetMessageByID(msgID)
	if err != nil || !msg.HasNotes {
		t.Errorf("expected has_notes true on message, got %v", msg)
	}

	// Verify comments can be discarded
	discarded, err := db.DiscardDraftComments("ftrace-patch-1@kernel.org")
	if err != nil || discarded != 2 {
		t.Fatalf("expected 2 discarded comments, got %d (err=%v)", discarded, err)
	}

	// Verify has_notes reset to 0 after discard
	msgAfter, _ := db.GetMessageByID(msgID)
	if msgAfter != nil && msgAfter.HasNotes {
		t.Errorf("expected has_notes false after discard, got %v", msgAfter)
	}
}

func TestMCPPostDiffCommentAlias(t *testing.T) {
	server, db, _, _, _, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	// 1. post_diff_comment
	res1, err := server.CallTool(ctx, "post_diff_comment", map[string]interface{}{
		"message_id": "ftrace-patch-1@kernel.org",
		"target":     "kernel/trace/ftrace.c:50",
		"comment":    "Verify removal of old_code().",
		"side":       "old",
	})
	if err != nil {
		t.Fatalf("post_diff_comment failed: %v", err)
	}
	res1Map := res1.(map[string]interface{})
	if res1Map["success"] != true || res1Map["side"] != "old" {
		t.Errorf("unexpected res1: %v", res1)
	}

	// 2. add_diff_comment with target_message_id
	res2, err := server.CallTool(ctx, "add_diff_comment", map[string]interface{}{
		"target_message_id": "ftrace-patch-1@kernel.org",
		"target":            "kernel/trace/ftrace.c:51",
		"comment":           "Context note via target_message_id parameter.",
		"side":              "new",
	})
	if err != nil {
		t.Fatalf("add_diff_comment failed: %v", err)
	}
	res2Map := res2.(map[string]interface{})
	if res2Map["success"] != true {
		t.Errorf("unexpected res2: %v", res2)
	}

	comments, _ := db.GetMessageComments("ftrace-patch-1@kernel.org")
	if len(comments) != 2 {
		t.Errorf("expected 2 comments in DB, got %d", len(comments))
	}
}

func TestMCPPostReviewCommentDescription(t *testing.T) {
	server, db, store, _, _, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	descEmail := []byte(`From: Kernel Developer <dev@kernel.org>
To: linux-kernel@vger.kernel.org
Subject: [PATCH] ftrace: update description
Message-ID: <desc-email-1@kernel.org>
Date: Sat, 03 Oct 2026 14:00:00 +0000

This is line 1 of the patch description.
This is line 2 of the patch description.
This is line 3 of the patch description.

diff --git a/kernel/trace/ftrace.c b/kernel/trace/ftrace.c
--- a/kernel/trace/ftrace.c
+++ b/kernel/trace/ftrace.c
@@ -50,3 +50,3 @@ static void ftrace_test(void)
-	old_code();
+	new_code();
 }
`)
	b4Folder, _ := db.GetOrCreateFolder(constants.FolderB4Imports, false)
	savedPath, err := store.AddMessage(constants.FolderB4Imports, descEmail, "")
	if err != nil {
		t.Fatalf("Failed to save email: %v", err)
	}
	_, err = mailstore.New(db, store).IndexEmailFile(b4Folder.ID, savedPath)
	if err != nil {
		t.Fatalf("Failed to index email: %v", err)
	}

	// 1. Post comment on DESCRIPTION:2 (within bounds -> mapped: true)
	res, err := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "desc-email-1@kernel.org",
		"target":     "DESCRIPTION:2",
		"comment":    "Clarify line 2 in description.",
	})
	if err != nil {
		t.Fatalf("post_review_comment failed: %v", err)
	}
	resMap, ok := res.(map[string]interface{})
	if !ok || resMap["success"] != true {
		t.Fatalf("expected success, got %v", res)
	}
	if resMap["file"] != "DESCRIPTION" {
		t.Errorf("expected file DESCRIPTION, got %v", resMap["file"])
	}
	if resMap["line_no"] != 2 {
		t.Errorf("expected line_no 2, got %v", resMap["line_no"])
	}
	if resMap["mapped"] != true {
		t.Errorf("expected mapped=true for valid description line, got %v", resMap["mapped"])
	}

	// 2. Post comment with lowercase "description:1" (case insensitivity)
	resLower, err := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "desc-email-1@kernel.org",
		"target":     "description:1",
		"comment":    "Good title summary.",
	})
	if err != nil {
		t.Fatalf("post_review_comment failed: %v", err)
	}
	resLowerMap := resLower.(map[string]interface{})
	if resLowerMap["file"] != "DESCRIPTION" || resLowerMap["mapped"] != true {
		t.Errorf("expected canonical DESCRIPTION and mapped=true, got %v", resLower)
	}

	// 3. Post comment out-of-bounds on DESCRIPTION:99 (mapped: false)
	resOOB, err := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "desc-email-1@kernel.org",
		"target":     "DESCRIPTION:99",
		"comment":    "Line out of range.",
	})
	if err != nil {
		t.Fatalf("post_review_comment failed: %v", err)
	}
	resOOBMap := resOOB.(map[string]interface{})
	if resOOBMap["file"] != "DESCRIPTION" || resOOBMap["mapped"] != false {
		t.Errorf("expected mapped=false for line out of range, got %v", resOOB)
	}

	// 4. Verify DB comments
	comments, err := db.GetMessageComments("desc-email-1@kernel.org")
	if err != nil || len(comments) != 3 {
		t.Fatalf("expected 3 comments, got %d (err=%v)", len(comments), err)
	}

	// 5. Create review draft containing DESCRIPTION inline note
	draftRes, err := server.CallTool(ctx, "create_review_draft", map[string]interface{}{
		"target_message_id": "desc-email-1@kernel.org",
		"general_feedback":  "Patch looks good, small remarks on description.",
		"inline_notes": []interface{}{
			map[string]interface{}{
				"file":    "DESCRIPTION",
				"line_no": 2,
				"comment": "Line 2 needs more detail.",
			},
		},
	})
	if err != nil {
		t.Fatalf("create_review_draft failed: %v", err)
	}
	draftMap := draftRes.(map[string]interface{})
	draftID := int64(draftMap["draft_id"].(int64))
	draftMsg, err := db.GetMessageByID(draftID)
	if err != nil || draftMsg == nil {
		t.Fatalf("failed to retrieve draft message: %v", err)
	}
	if !strings.Contains(draftMsg.BodyPlain, "> This is line 2 of the patch description.") {
		t.Errorf("expected draft to quote line 2 of description, got %s", draftMsg.BodyPlain)
	}
	if !strings.Contains(draftMsg.BodyPlain, "Line 2 needs more detail.") {
		t.Errorf("expected draft to contain comment under line 2, got %s", draftMsg.BodyPlain)
	}
}

func TestMCPTargetNormalization(t *testing.T) {
	server, db, _, _, _, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	// Target with b/ prefix
	resB, err := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "ftrace-patch-1@kernel.org",
		"target":     "b/kernel/trace/ftrace.c:50",
		"comment":    "Normalized b/ target prefix.",
		"side":       "new",
	})
	if err != nil || resB.(map[string]interface{})["file"] != "kernel/trace/ftrace.c" {
		t.Errorf("b/ normalization failed: %v", resB)
	}

	// Target with a/ prefix
	resA, err := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "ftrace-patch-1@kernel.org",
		"target":     "a/kernel/trace/ftrace.c:50",
		"comment":    "Normalized a/ target prefix.",
		"side":       "old",
	})
	if err != nil || resA.(map[string]interface{})["file"] != "kernel/trace/ftrace.c" {
		t.Errorf("a/ normalization failed: %v", resA)
	}

	comments, _ := db.GetMessageComments("ftrace-patch-1@kernel.org")
	for _, c := range comments {
		if strings.HasPrefix(c.FilePath, "a/") || strings.HasPrefix(c.FilePath, "b/") {
			t.Errorf("comment file path retains prefix: %s", c.FilePath)
		}
	}
}

func TestMCPUnmappedLinesOutsideHunks(t *testing.T) {
	server, db, _, _, msgID, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	res, err := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "ftrace-patch-1@kernel.org",
		"target":     "kernel/trace/ftrace.c:999",
		"comment":    "Feedback on line outside hunk boundary.",
		"side":       "new",
	})
	if err != nil {
		t.Fatalf("post_review_comment failed: %v", err)
	}
	resMap := res.(map[string]interface{})
	if resMap["success"] != true {
		t.Fatalf("expected success, got %v", res)
	}
	if resMap["mapped"] != false {
		t.Errorf("expected mapped=false, got %v", resMap["mapped"])
	}

	// Comment must still be persisted
	comments, _ := db.GetMessageComments("ftrace-patch-1@kernel.org")
	if len(comments) != 1 || comments[0].LineNo != 999 {
		t.Errorf("expected 1 comment at line 999, got %v", comments)
	}

	// Flag must be updated
	msg, _ := db.GetMessageByID(msgID)
	if !msg.HasNotes {
		t.Errorf("expected has_notes true")
	}
}

func TestMCPMalformedTargetsAndMissingMessages(t *testing.T) {
	server, db, _, _, _, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	malformedTargets := []string{
		"kernel/trace/ftrace.c",
		"kernel/trace/ftrace.c:abc",
		"",
		":50",
		"kernel/trace/ftrace.c:0",
		"kernel/trace/ftrace.c:-10",
	}

	for _, target := range malformedTargets {
		res, err := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
			"message_id": "ftrace-patch-1@kernel.org",
			"target":     target,
			"comment":    "Should not be persisted",
		})
		if err != nil {
			t.Fatalf("unexpected call error: %v", err)
		}
		resMap := res.(map[string]interface{})
		if resMap["success"] != false || resMap["error"] == "" {
			t.Errorf("expected failure for target %q, got %v", target, res)
		}
	}

	// Non-existent message
	resNon, _ := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "nonexistent@kernel.org",
		"target":     "kernel/trace/ftrace.c:50",
		"comment":    "Non-existent message",
	})
	resNonMap := resNon.(map[string]interface{})
	if resNonMap["success"] != false {
		t.Errorf("expected failure for nonexistent message, got %v", resNon)
	}

	// Empty message ID
	resEmpty, _ := server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "",
		"target":     "kernel/trace/ftrace.c:50",
		"comment":    "Empty ID",
	})
	resEmptyMap := resEmpty.(map[string]interface{})
	if resEmptyMap["success"] != false {
		t.Errorf("expected failure for empty message ID, got %v", resEmpty)
	}

	// No comments persisted
	comments, _ := db.GetMessageComments("ftrace-patch-1@kernel.org")
	if len(comments) != 0 {
		t.Errorf("expected 0 comments, got %d", len(comments))
	}
}

func TestMCPAccessLogging(t *testing.T) {
	server, _, _, cfg, _, logBuf := setupTestMCPEnv(t)
	ctx := context.Background()

	_, _ = server.CallTool(ctx, "list_recent_emails", map[string]interface{}{"folder": "b4-imports"})
	_, _ = server.CallTool(ctx, "get_thread_context", map[string]interface{}{"message_id": "ftrace-patch-1@kernel.org"})
	_, _ = server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "ftrace-patch-1@kernel.org",
		"target":     "kernel/trace/ftrace.c:50",
		"comment":    "Audit test comment",
	})
	_, _ = server.CallTool(ctx, "post_review_comment", map[string]interface{}{
		"message_id": "ftrace-patch-1@kernel.org",
		"target":     "bad_target_no_colon",
		"comment":    "Should fail",
	})

	logText := logBuf.String()
	if !strings.Contains(logText, "MCP access: list_recent_emails") {
		t.Errorf("expected list_recent_emails in access log, got:\n%s", logText)
	}
	if !strings.Contains(logText, "MCP access: get_thread_context") {
		t.Errorf("expected get_thread_context in access log, got:\n%s", logText)
	}
	if !strings.Contains(logText, "MCP access: post_review_comment") {
		t.Errorf("expected post_review_comment in access log, got:\n%s", logText)
	}
	if !strings.Contains(logText, "REJECTED (Invalid target format)") {
		t.Errorf("expected REJECTED (Invalid target format) in access log, got:\n%s", logText)
	}

	// Verify file logging
	fileBytes, err := os.ReadFile(cfg.General.LogFile)
	if err != nil || !strings.Contains(string(fileBytes), "MCP access:") {
		t.Errorf("expected file log to contain MCP access: %v", err)
	}
}

func TestMCPSTDIOJSONRPC(t *testing.T) {
	server, _, _, _, _, _ := setupTestMCPEnv(t)

	var inBuf bytes.Buffer
	var outBuf bytes.Buffer

	// 1. initialize
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05"}}` + "\n")
	// 2. notifications/initialized (notification - no response expected)
	inBuf.WriteString(`{"jsonrpc": "2.0", "method": "notifications/initialized"}` + "\n")
	// 3. ping
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 2, "method": "ping"}` + "\n")
	// 4. tools/list
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 3, "method": "tools/list"}` + "\n")
	// 5. tools/call
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {"name": "list_recent_emails", "arguments": {"limit": 5}}}` + "\n")
	// 6. invalid method
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 5, "method": "unknown_method"}` + "\n")

	err := server.HandleSTDIO(context.Background(), &inBuf, &outBuf)
	if err != nil {
		t.Fatalf("HandleSTDIO error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 response lines (1 init, 1 ping, 1 tools/list, 1 tools/call, 1 error), got %d:\n%s", len(lines), outBuf.String())
	}

	// Verify initialize response
	var initResp map[string]interface{}
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("failed to parse initResp: %v", err)
	}
	resultMap := initResp["result"].(map[string]interface{})
	serverInfo := resultMap["serverInfo"].(map[string]interface{})
	if serverInfo["name"] != "undined" {
		t.Errorf("expected server name undined, got %v", serverInfo["name"])
	}

	// Verify ping
	var pingResp map[string]interface{}
	_ = json.Unmarshal([]byte(lines[1]), &pingResp)
	if pingResp["id"].(float64) != 2 {
		t.Errorf("expected ping id 2, got %v", pingResp["id"])
	}

	// Verify tools/list
	var toolsResp map[string]interface{}
	_ = json.Unmarshal([]byte(lines[2]), &toolsResp)
	toolsList := toolsResp["result"].(map[string]interface{})["tools"].([]interface{})
	if len(toolsList) != 24 {
		t.Errorf("expected 24 tools, got %d", len(toolsList))
	}

	// Verify tools/call
	var callResp map[string]interface{}
	_ = json.Unmarshal([]byte(lines[3]), &callResp)
	callResult := callResp["result"].(map[string]interface{})
	if callResult["isError"] != false {
		t.Errorf("expected isError=false, got %v", callResult["isError"])
	}
	content := callResult["content"].([]interface{})
	if len(content) == 0 {
		t.Errorf("expected non-empty content in call response")
	}

	// Verify unknown method error
	var errResp map[string]interface{}
	_ = json.Unmarshal([]byte(lines[4]), &errResp)
	if errResp["error"] == nil {
		t.Errorf("expected error response for unknown method")
	}
}

func TestMCPPatchworkAndB4Tools(t *testing.T) {
	mockPW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/patches/"):
			if r.Method == "PATCH" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id": 123, "state": "under-review"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"id": 123, "state": "new", "msgid": "ftrace-patch-1@kernel.org"}]`))
		case strings.Contains(r.URL.Path, "/users/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"id": 99, "username": "dev"}]`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer mockPW.Close()

	server, db, store, cfg, _, _ := setupTestMCPEnv(t)
	cfg.Patchwork.URL = mockPW.URL
	cfg.Patchwork.APIVersion = "1.4"
	cfg.Patchwork.Token = "mock-token"
	server.Patchwork = patchwork.NewClient(cfg, db, store)

	ctx := context.Background()

	// 1. get_patchwork_patch_info
	pwInfo, err := server.CallTool(ctx, "get_patchwork_patch_info", map[string]interface{}{"message_id": "ftrace-patch-1@kernel.org"})
	if err != nil {
		t.Fatalf("get_patchwork_patch_info failed: %v", err)
	}
	pwMap, ok := pwInfo.(map[string]any)
	if !ok || pwMap["id"] == nil {
		t.Fatalf("expected patch info with id, got %v", pwInfo)
	}

	// 2. update_patchwork_patch
	pwUpdate, err := server.CallTool(ctx, "update_patchwork_patch", map[string]interface{}{
		"patch_id": 123,
		"state":    "under-review",
	})
	if err != nil {
		t.Fatalf("update_patchwork_patch failed: %v", err)
	}
	updateMap, ok := pwUpdate.(map[string]any)
	if !ok || updateMap["state"] != "under-review" {
		t.Errorf("expected state under-review, got %v", pwUpdate)
	}

	// 3. list_my_delegated_patches
	listPatches, err := server.CallTool(ctx, "list_my_delegated_patches", map[string]interface{}{
		"limit": 10,
	})
	if err != nil {
		t.Fatalf("list_my_delegated_patches failed: %v", err)
	}
	if listPatches == nil {
		t.Errorf("expected slice result from list_my_delegated_patches")
	}

	// 4. import_patch_series_b4 with empty/failing b4
	b4Res, err := server.CallTool(ctx, "import_patch_series_b4", map[string]interface{}{
		"message_id_or_url": "nonexistent-b4-url",
	})
	if err != nil {
		t.Fatalf("import_patch_series_b4 returned unexpected fatal error: %v", err)
	}
	b4Map, ok := b4Res.(map[string]interface{})
	if !ok {
		t.Fatalf("expected map result from import_patch_series_b4, got %v", b4Res)
	}
	if b4Map["message_id"] != "nonexistent-b4-url" {
		t.Errorf("expected message_id reflected, got %v", b4Map)
	}
}

func TestMCPWriteDraftMessage(t *testing.T) {
	server, db, _, _, _, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	// 1. Write draft as a reply to an existing patch (auto-deriving To, Cc, Subject)
	replyRes, err := server.CallTool(ctx, "write_draft_message", map[string]interface{}{
		"in_reply_to": "ftrace-patch-1@kernel.org",
		"body":        "Looks good to me.\n\nReviewed-by: Kernel Developer <dev@example.com>",
	})
	if err != nil {
		t.Fatalf("write_draft_message failed: %v", err)
	}
	replyMap, ok := replyRes.(map[string]interface{})
	if !ok || replyMap["success"] != true {
		t.Fatalf("expected write_draft_message success, got %v", replyRes)
	}
	draftID := int64(replyMap["draft_id"].(int64))
	draftMsg, err := db.GetMessageByID(draftID)
	if err != nil || draftMsg == nil {
		t.Fatalf("failed to retrieve draft message %d: %v", draftID, err)
	}
	if !strings.HasPrefix(draftMsg.Subject, "Re: ") {
		t.Errorf("expected subject prefixed with 'Re: ', got %s", draftMsg.Subject)
	}
	if !strings.Contains(draftMsg.BodyPlain, "Reviewed-by: Kernel Developer") {
		t.Errorf("expected draft body to contain review tag, got %s", draftMsg.BodyPlain)
	}
	if !strings.Contains(draftMsg.InReplyTo, "ftrace-patch-1@kernel.org") {
		t.Errorf("expected in_reply_to to contain parent msgid, got %s", draftMsg.InReplyTo)
	}

	// 2. Write standalone new draft with explicit To and Subject
	newDraftRes, err := server.CallTool(ctx, "save_draft", map[string]interface{}{
		"to":      "linux-trace-kernel@vger.kernel.org",
		"subject": "[RFC] tracing: Proposal for new probe feature",
		"body":    "Hi all,\n\nHere is a proposal for discussion.",
	})
	if err != nil {
		t.Fatalf("save_draft failed: %v", err)
	}
	newMap, ok := newDraftRes.(map[string]interface{})
	if !ok || newMap["success"] != true {
		t.Fatalf("expected save_draft success, got %v", newDraftRes)
	}
	newDraftID := int64(newMap["draft_id"].(int64))
	newMsg, err := db.GetMessageByID(newDraftID)
	if err != nil || newMsg == nil {
		t.Fatalf("failed to retrieve new draft %d: %v", newDraftID, err)
	}
	if newMsg.Subject != "[RFC] tracing: Proposal for new probe feature" {
		t.Errorf("expected exact subject, got %s", newMsg.Subject)
	}
	if newMsg.ToAddr != "linux-trace-kernel@vger.kernel.org" {
		t.Errorf("expected exact to_addr, got %s", newMsg.ToAddr)
	}

	// 3. Write draft via write_draft alias
	aliasRes, err := server.CallTool(ctx, "write_draft", map[string]interface{}{
		"to":      "dev@example.org",
		"subject": "Ping on patch status",
		"body":    "Any update on this?",
	})
	if err != nil {
		t.Fatalf("write_draft alias failed: %v", err)
	}
	aliasMap, ok := aliasRes.(map[string]interface{})
	if !ok || aliasMap["success"] != true {
		t.Fatalf("expected write_draft success, got %v", aliasRes)
	}
}

func TestMCPWriteDraftValidation(t *testing.T) {
	server, _, _, _, _, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	// 1. Missing body
	emptyRes, err := server.CallTool(ctx, "write_draft_message", map[string]interface{}{
		"to":      "dev@example.com",
		"subject": "Empty body test",
		"body":    "",
	})
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	emptyMap := emptyRes.(map[string]interface{})
	if emptyMap["success"] == true {
		t.Errorf("expected failure on empty body, got %v", emptyMap)
	}

	// 2. Nonexistent parent message when to/subject omitted
	missingRes, err := server.CallTool(ctx, "write_draft_message", map[string]interface{}{
		"in_reply_to": "nonexistent-message-id@example.com",
		"body":        "Reply to nothing",
	})
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	missingMap := missingRes.(map[string]interface{})
	if missingMap["success"] == true {
		t.Errorf("expected failure on nonexistent parent message, got %v", missingMap)
	}
}

func TestMCPGetEmailAndBody(t *testing.T) {
	server, db, store, _, msgID, _ := setupTestMCPEnv(t)
	ctx := context.Background()

	// 1. Get email using canonical Message-ID
	res1, err := server.CallTool(ctx, "get_email", map[string]interface{}{
		"message_id": "ftrace-patch-1@kernel.org",
	})
	if err != nil {
		t.Fatalf("get_email failed: %v", err)
	}
	email1, ok := res1.(map[string]interface{})
	if !ok || email1["found"] != true {
		t.Fatalf("expected found=true, got %v", res1)
	}
	if email1["message_id"] != "ftrace-patch-1@kernel.org" {
		t.Errorf("unexpected message_id: %v", email1["message_id"])
	}
	body1, ok := email1["body_plain"].(string)
	if !ok || !strings.Contains(body1, "new_code") {
		t.Errorf("expected body_plain to contain new_code, got %v", email1["body_plain"])
	}

	// 2. Get email using angle brackets <...> and alias get_message
	res2, err := server.CallTool(ctx, "get_message", map[string]interface{}{
		"message_id": "<ftrace-patch-1@kernel.org>",
	})
	if err != nil {
		t.Fatalf("get_message with brackets failed: %v", err)
	}
	email2, ok := res2.(map[string]interface{})
	if !ok || email2["found"] != true {
		t.Fatalf("expected found=true with brackets, got %v", res2)
	}
	if email2["body_plain"] != body1 {
		t.Errorf("expected matching body_plain")
	}

	// 3. Get email using numeric DB ID via 'id' parameter
	res3, err := server.CallTool(ctx, "get_email", map[string]interface{}{
		"id": fmt.Sprintf("%d", msgID),
	})
	if err != nil {
		t.Fatalf("get_email with db id failed: %v", err)
	}
	email3, ok := res3.(map[string]interface{})
	if !ok || email3["found"] != true {
		t.Fatalf("expected found=true with db id, got %v", res3)
	}
	if email3["id"] != msgID {
		t.Errorf("expected id=%d, got %v", msgID, email3["id"])
	}

	// 4. Test hydration when body_plain is empty in DB but file exists on disk
	unhydratedPath, err := store.AddMessage(constants.FolderB4Imports, sampleEmail, "")
	if err != nil {
		t.Fatalf("failed to add second email: %v", err)
	}
	b4Folder, _ := db.GetFolderByName(constants.FolderB4Imports)
	emptyBodyMsgID := "unhydrated-patch@kernel.org"
	_, err = db.DB.Exec(`
		INSERT INTO messages (message_id, folder_id, file_path, subject, from_addr, body_plain)
		VALUES (?, ?, ?, 'Unhydrated Subject', 'dev@kernel.org', '');
	`, emptyBodyMsgID, b4Folder.ID, unhydratedPath)
	if err != nil {
		t.Fatalf("failed to insert unhydrated message: %v", err)
	}

	res4, err := server.CallTool(ctx, "get_email", map[string]interface{}{
		"message_id": emptyBodyMsgID,
	})
	if err != nil {
		t.Fatalf("get_email unhydrated failed: %v", err)
	}
	email4 := res4.(map[string]interface{})
	if email4["found"] != true {
		t.Fatalf("expected found=true for unhydrated message")
	}
	if !strings.Contains(email4["body_plain"].(string), "new_code") {
		t.Errorf("expected body to be hydrated from disk, got %v", email4["body_plain"])
	}

	// 5. Test not found
	res5, err := server.CallTool(ctx, "get_email", map[string]interface{}{
		"message_id": "nonexistent@kernel.org",
	})
	if err != nil {
		t.Fatalf("expected no error for not found, got %v", err)
	}
	email5 := res5.(map[string]interface{})
	if email5["found"] != false {
		t.Errorf("expected found=false for nonexistent message")
	}
}

func TestMCPWriteDraftWithAttachments(t *testing.T) {
	server, db, _, _, _, _ := setupTestMCPEnv(t)
	defer db.Close()
	ctx := context.Background()

	// Create a local artifact file to attach by path
	artifactDir := t.TempDir()
	artifactPath := filepath.Join(artifactDir, "analysis.md")
	artifactBody := "# AI Review Artifact\n\nDetailed findings.\n"
	if err := os.WriteFile(artifactPath, []byte(artifactBody), 0600); err != nil {
		t.Fatalf("failed to write artifact file: %v", err)
	}

	binaryBytes := []byte{0x00, 0x01, 0x02, 0xfe, 0xff}

	res, err := server.CallTool(ctx, "write_draft_message", map[string]interface{}{
		"to":      "dev@example.com",
		"subject": "Draft with AI artifacts",
		"body":    "Attached are the generated review artifacts.",
		"attachments": []interface{}{
			artifactPath,
			map[string]interface{}{
				"filename": "summary.txt",
				"content":  "Inline summary text",
			},
			map[string]interface{}{
				"filename":       "trace.bin",
				"content_type":   "application/octet-stream",
				"content_base64": base64.StdEncoding.EncodeToString(binaryBytes),
			},
		},
	})
	if err != nil {
		t.Fatalf("write_draft_message failed: %v", err)
	}

	resMap, ok := res.(map[string]interface{})
	if !ok || resMap["success"] != true {
		t.Fatalf("write_draft_message result = %v, want success=true", res)
	}
	if resMap["attachment_count"] != 3 {
		t.Fatalf("attachment_count = %v, want 3", resMap["attachment_count"])
	}

	savedPath, ok := resMap["file_path"].(string)
	if !ok || savedPath == "" {
		t.Fatalf("file_path = %v, want non-empty string", resMap["file_path"])
	}
	rawBytes, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatalf("failed to read saved draft: %v", err)
	}
	atts, err := parser.ExtractAttachments(rawBytes)
	if err != nil {
		t.Fatalf("ExtractAttachments failed: %v", err)
	}
	if len(atts) != 3 {
		t.Fatalf("len(atts) = %d, want 3", len(atts))
	}
	if atts[0].FileName != "analysis.md" || string(atts[0].Payload) != artifactBody {
		t.Errorf("atts[0] = (%q, %q), want (%q, %q)", atts[0].FileName, string(atts[0].Payload), "analysis.md", artifactBody)
	}
	if atts[1].FileName != "summary.txt" || string(atts[1].Payload) != "Inline summary text" {
		t.Errorf("atts[1] = (%q, %q), want (%q, %q)", atts[1].FileName, string(atts[1].Payload), "summary.txt", "Inline summary text")
	}
	if atts[2].FileName != "trace.bin" || !bytes.Equal(atts[2].Payload, binaryBytes) {
		t.Errorf("atts[2] = (%q, %v), want (%q, %v)", atts[2].FileName, atts[2].Payload, "trace.bin", binaryBytes)
	}

	// Verify get_email returns attachments metadata for the saved draft
	draftID, ok := resMap["draft_id"].(int64)
	if !ok {
		t.Fatalf("draft_id type = %T, want int64", resMap["draft_id"])
	}
	getRes, err := server.CallTool(ctx, "get_email", map[string]interface{}{
		"message_id": fmt.Sprintf("%d", draftID),
	})
	if err != nil {
		t.Fatalf("get_email failed: %v", err)
	}
	getMap, ok := getRes.(map[string]interface{})
	if !ok {
		t.Fatalf("get_email result type = %T, want map[string]interface{}", getRes)
	}
	gotAtts, ok := getMap["attachments"].([]*parser.Attachment)
	if !ok || len(gotAtts) != 3 {
		t.Fatalf("get_email attachments = %#v, want 3 attachments", getMap["attachments"])
	}

	// Verify nonexistent attachment path returns structured error
	errRes, err := server.CallTool(ctx, "write_draft_message", map[string]interface{}{
		"to":          "dev@example.com",
		"subject":     "Missing file",
		"body":        "Body",
		"attachments": []interface{}{filepath.Join(artifactDir, "does-not-exist.txt")},
	})
	if err != nil {
		t.Fatalf("unexpected RPC error for missing file: %v", err)
	}
	errMap, ok := errRes.(map[string]interface{})
	if !ok {
		t.Fatalf("missing file result type = %T, want map[string]interface{}", errRes)
	}
	if errMap["success"] != false {
		t.Fatalf("missing file result = %v, want success=false", errMap)
	}

	// Verify sensitive UndineD files (direct and via symlink) cannot be attached via MCP
	cleanDataDir := filepath.Clean(server.Config.General.DataDir)
	cleanTempRoot := filepath.Clean(os.TempDir())
	if !isPathWithin(cleanDataDir, cleanTempRoot) || cleanDataDir == cleanTempRoot {
		t.Fatalf("server.Config.General.DataDir = %q, want isolated directory inside %q", cleanDataDir, cleanTempRoot)
	}
	tokenPath := filepath.Join(server.Config.General.DataDir, "auth_token")
	if err := os.WriteFile(tokenPath, []byte("secret-token-value"), 0600); err != nil {
		t.Fatalf("os.WriteFile(auth_token) failed: %v", err)
	}
	symlinkPath := filepath.Join(artifactDir, "innocent.txt")
	if err := os.Symlink(tokenPath, symlinkPath); err != nil {
		t.Fatalf("os.Symlink failed: %v", err)
	}
	gmailTokenPath := filepath.Join(artifactDir, constants.GmailOAuthTokenFileName)
	if err := os.WriteFile(gmailTokenPath, []byte(`{"access_token":"secret"}`), 0600); err != nil {
		t.Fatalf("os.WriteFile(gmail_oauth_token.json) failed: %v", err)
	}
	gmailMCPTokenPath := filepath.Join(artifactDir, constants.GmailMCPOAuthTokenFileName)
	if err := os.WriteFile(gmailMCPTokenPath, []byte(`{"access_token":"mcp-secret"}`), 0600); err != nil {
		t.Fatalf("os.WriteFile(gmail_mcp_oauth_token.json) failed: %v", err)
	}
	customCredsDir := t.TempDir()
	customCredsPath := filepath.Join(customCredsDir, "oauth_client.json")
	if err := os.WriteFile(customCredsPath, []byte(`{"installed":{"client_id":"id","client_secret":"sec"}}`), 0600); err != nil {
		t.Fatalf("os.WriteFile(customCredsPath) failed: %v", err)
	}
	customMCPCredsPath := filepath.Join(customCredsDir, "mcp_oauth_client.json")
	if err := os.WriteFile(customMCPCredsPath, []byte(`{"installed":{"client_id":"mcp-id","client_secret":"mcp-sec"}}`), 0600); err != nil {
		t.Fatalf("os.WriteFile(customMCPCredsPath) failed: %v", err)
	}
	customMCPTokenPath := filepath.Join(customCredsDir, "custom_agent_token.json")
	if err := os.WriteFile(customMCPTokenPath, []byte(`{"access_token":"custom-mcp-secret"}`), 0600); err != nil {
		t.Fatalf("os.WriteFile(customMCPTokenPath) failed: %v", err)
	}
	server.Config.Gmail.CredentialsFile = customCredsPath
	server.Config.Gmail.MCPCredentialsFile = customMCPCredsPath
	server.Config.Gmail.MCPTokenFile = customMCPTokenPath
	customCredsSymlink := filepath.Join(artifactDir, "creds_link.json")
	if err := os.Symlink(customCredsPath, customCredsSymlink); err != nil {
		t.Fatalf("os.Symlink(customCredsPath) failed: %v", err)
	}

	for _, blockedPath := range []string{tokenPath, symlinkPath, gmailTokenPath, gmailMCPTokenPath, customCredsPath, customMCPCredsPath, customMCPTokenPath, customCredsSymlink} {
		blockedRes, callErr := server.CallTool(ctx, "write_draft_message", map[string]interface{}{
			"to":          "dev@example.com",
			"subject":     "Blocked attachment",
			"body":        "Body",
			"attachments": []interface{}{blockedPath},
		})
		if callErr != nil {
			t.Fatalf("write_draft_message(%q) returned RPC error: %v", blockedPath, callErr)
		}
		resMap, ok := blockedRes.(map[string]interface{})
		if !ok || resMap["success"] != false {
			t.Errorf("write_draft_message(%q) = %v, want success=false rejection", blockedPath, blockedRes)
		}
	}
}

func cloneTestConfig(t *testing.T, cfg *config.Config) *config.Config {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal(cfg) failed: %v", err)
	}
	var cloned config.Config
	if err := json.Unmarshal(raw, &cloned); err != nil {
		t.Fatalf("json.Unmarshal(cfg) failed: %v", err)
	}
	// Preserve json:"-" fields so reflect.DeepEqual detects mutations to them as well.
	cloned.Patchwork.TodoStatesKebab = cfg.Patchwork.TodoStatesKebab
	cloned.Patchwork.DelegateUsersKebab = cfg.Patchwork.DelegateUsersKebab
	return &cloned
}

func TestServerToolsDoNotMutateConfig(t *testing.T) {
	mockPW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/patches/") && r.Method == "PATCH":
			_, _ = w.Write([]byte(`{"id": 123, "state": "under-review"}`))
		case strings.Contains(r.URL.Path, "/patches/"):
			_, _ = w.Write([]byte(`[{"id": 123, "state": "new", "msgid": "ftrace-patch-1@kernel.org"}]`))
		case strings.Contains(r.URL.Path, "/users/"):
			_, _ = w.Write([]byte(`[{"id": 99, "username": "dev"}]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer mockPW.Close()

	server, db, store, cfg, _, _ := setupTestMCPEnv(t)
	t.Cleanup(func() { _ = db.Close() })

	cfg.Patchwork.URL = mockPW.URL
	cfg.Patchwork.APIVersion = "1.4"
	cfg.Patchwork.Token = "mock-token"
	server.Patchwork = patchwork.NewClient(cfg, db, store)

	wantCfg := cloneTestConfig(t, cfg)

	ctx := context.Background()
	calls := []struct {
		name string
		args map[string]interface{}
	}{
		{name: "list_folders", args: map[string]interface{}{}},
		{name: "list_recent_emails", args: map[string]interface{}{"folder": constants.FolderB4Imports}},
		{name: "list_recent_emails", args: map[string]interface{}{"folder": constants.FolderRepliesToMe}},
		{name: "search_emails", args: map[string]interface{}{"query": "kprobe", "folder": constants.FolderRepliesToMe}},
		{name: "list_tags", args: map[string]interface{}{"folder": constants.FolderRepliesToMe}},
		{name: "list_threads", args: map[string]interface{}{"folder": constants.FolderRepliesToMe}},
		{name: "search_emails", args: map[string]interface{}{"query": "kprobe"}},
		{name: "get_email", args: map[string]interface{}{"message_id": "ftrace-patch-1@kernel.org"}},
		{name: "get_thread_context", args: map[string]interface{}{"message_id": "ftrace-patch-1@kernel.org"}},
		{name: "list_tags", args: map[string]interface{}{}},
		{name: "get_user_identity", args: map[string]interface{}{}},
		{name: "list_threads", args: map[string]interface{}{"folder": constants.FolderB4Imports}},
		{name: "update_email_tags", args: map[string]interface{}{
			"message_ids": []string{"ftrace-patch-1@kernel.org"},
			"add_tags":    []string{"$cl_1"},
		}},
		{name: "post_review_comment", args: map[string]interface{}{
			"message_id": "ftrace-patch-1@kernel.org",
			"target":     "kernel/trace/ftrace.c:51",
			"comment":    "Looks clean.",
		}},
		{name: "create_review_draft", args: map[string]interface{}{
			"target_message_id": "ftrace-patch-1@kernel.org",
			"general_feedback":  "Ack.",
		}},
		{name: "write_draft_message", args: map[string]interface{}{
			"target_message_id": "ftrace-patch-1@kernel.org",
			"body":              "Reviewed-by: Kernel Developer <dev@kernel.org>",
		}},
		{name: "create_mail_draft", args: map[string]interface{}{
			"to":      []string{"linux-kernel@vger.kernel.org"},
			"subject": "Test draft",
			"body":    "Hello kernel maintainers.\n",
		}},
		{name: "stage_patch_series", args: map[string]interface{}{
			"series_key": "test/readonly-cfg:v1",
			"to":         []string{"linux-kernel@vger.kernel.org"},
			"messages": []interface{}{
				map[string]interface{}{
					"index":   1,
					"subject": "[PATCH] sample patch",
					"body":    "Commit message\n---\n kernel/trace/ftrace.c | 1 +\n 1 file changed, 1 insertion(+)\n\ndiff --git a/kernel/trace/ftrace.c b/kernel/trace/ftrace.c\n--- a/kernel/trace/ftrace.c\n+++ b/kernel/trace/ftrace.c\n@@ -1 +1 @@\n-old\n+new\n",
				},
			},
		}},
		{name: "export_thread_mbox", args: map[string]interface{}{
			"message_id": "ftrace-patch-1@kernel.org",
		}},
		{name: "get_patchwork_patch_info", args: map[string]interface{}{
			"message_id": "ftrace-patch-1@kernel.org",
		}},
		{name: "list_my_delegated_patches", args: map[string]interface{}{
			"limit": 10,
		}},
		{name: "update_patchwork_patch", args: map[string]interface{}{
			"patch_id": 123,
			"state":    "under-review",
		}},
		{name: "import_patch_series_b4", args: map[string]interface{}{
			"message_id_or_url": "nonexistent-b4-url",
		}},
	}

	for _, tc := range calls {
		res, callErr := server.CallTool(ctx, tc.name, tc.args)
		if callErr != nil {
			t.Fatalf("CallTool(%q) returned error: %v", tc.name, callErr)
		}
		if m, ok := res.(map[string]interface{}); ok {
			if p, hasPath := m["mbox_path"].(string); hasPath && p != "" {
				mboxPath := p
				t.Cleanup(func() {
					// Best-effort cleanup of test-created temporary mbox file.
					_ = os.Remove(mboxPath)
				})
			}
		}
	}

	if !reflect.DeepEqual(cfg, wantCfg) {
		t.Fatalf("MCP tool execution mutated Config:\ngot:  %+v\nwant: %+v", cfg, wantCfg)
	}
}

func TestAttachmentBlockingHardeningCustomConfigDBDirCaseAndSymlink(t *testing.T) {
	server, db, _, _, _, _ := setupTestMCPEnv(t)
	defer db.Close()

	// 1. Custom ConfigPath is blocked.
	customCfgDir := t.TempDir()
	customCfgPath := filepath.Join(customCfgDir, "custom-undined.toml")
	if err := os.WriteFile(customCfgPath, []byte("[imap]\npassword = \"top-secret\"\n"), 0600); err != nil {
		t.Fatalf("WriteFile(customCfgPath) failed: %v", err)
	}
	server.ConfigPath = customCfgPath

	// 2. Case variants and temp-file prefixes of auth_token / gmail_oauth_token.json are blocked.
	workDir := t.TempDir()
	caseAuth := filepath.Join(workDir, "Auth_Token")
	caseGmail := filepath.Join(workDir, "Gmail_OAuth_Token.JSON")
	tmpAuth := filepath.Join(workDir, ".auth_token.12345.tmp")
	tmpGmail := filepath.Join(workDir, ".GMAIL_OAUTH_TOKEN.99999.tmp")
	for _, p := range []string{caseAuth, caseGmail, tmpAuth, tmpGmail} {
		if err := os.WriteFile(p, []byte("secret"), 0600); err != nil {
			t.Fatalf("WriteFile(%s) failed: %v", p, err)
		}
	}

	ctx := context.Background()
	for _, blockedPath := range []string{customCfgPath, caseAuth, caseGmail, tmpAuth, tmpGmail} {
		res, err := server.CallTool(ctx, "write_draft_message", map[string]interface{}{
			"to":          "dev@example.com",
			"subject":     "Blocked hardened",
			"body":        "Body",
			"attachments": []interface{}{blockedPath},
		})
		if err != nil {
			t.Fatalf("CallTool(%q) RPC error = %v", blockedPath, err)
		}
		m, ok := res.(map[string]interface{})
		if !ok || m["success"] != false {
			t.Errorf("write_draft_message(%q) = %v, want success=false", blockedPath, res)
		}
	}

	// 3. DBPath directory is blocked when DataDir is empty.
	dbOnlyDir := t.TempDir()
	dbOnlyFile := filepath.Join(dbOnlyDir, "secret-next-to-db.txt")
	if err := os.WriteFile(dbOnlyFile, []byte("secret"), 0600); err != nil {
		t.Fatalf("WriteFile(dbOnlyFile) failed: %v", err)
	}
	dbOnlyCfg := &config.Config{
		General: config.GeneralConfig{
			DataDir: "",
			DBPath:  filepath.Join(dbOnlyDir, "undined.db"),
		},
	}
	if blocked, _ := isBlockedMCPAttachmentPath(dbOnlyFile, dbOnlyCfg, ""); !blocked {
		t.Errorf("isBlockedMCPAttachmentPath(%q) with DataDir=\"\" = false, want true", dbOnlyFile)
	}

	// Custom DBPath outside DataDir is also blocked as a protected file.
	customDBPath := filepath.Join(workDir, "custom-undined.db")
	if err := os.WriteFile(customDBPath, []byte("sqlite"), 0600); err != nil {
		t.Fatalf("WriteFile(customDBPath) failed: %v", err)
	}
	customDBCfg := &config.Config{
		General: config.GeneralConfig{
			DataDir: t.TempDir(),
			DBPath:  customDBPath,
		},
	}
	if blocked, _ := isBlockedMCPAttachmentPath(customDBPath, customDBCfg, ""); !blocked {
		t.Errorf("isBlockedMCPAttachmentPath(%q) outside DataDir = false, want true", customDBPath)
	}

	// 4. readRegularAttachmentFile rejects symlinks via Lstat + O_NOFOLLOW.
	regFile := filepath.Join(workDir, "regular.txt")
	if err := os.WriteFile(regFile, []byte("hello"), 0600); err != nil {
		t.Fatalf("WriteFile(regFile) failed: %v", err)
	}
	symFile := filepath.Join(workDir, "sym.txt")
	if err := os.Symlink(regFile, symFile); err != nil {
		t.Fatalf("Symlink failed: %v", err)
	}
	if _, err := readRegularAttachmentFile(symFile, symFile, 1024); err == nil {
		t.Errorf("readRegularAttachmentFile(symlink) succeeded, want error")
	}
	if data, err := readRegularAttachmentFile(regFile, regFile, 1024); err != nil || string(data) != "hello" {
		t.Errorf("readRegularAttachmentFile(regular) = (%q, %v), want (hello, nil)", string(data), err)
	}
}

func TestMCPMailAddressFilters(t *testing.T) {
	server, db, _, cfg, _, _ := setupTestMCPEnv(t)
	defer db.Close()
	cfg.SMTP.FromEmail = "dev@kernel.org"
	cfg.Patchwork.Email = "dev-alias@example.com"

	inbox, err := db.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder(INBOX) failed: %v", err)
	}

	insert := func(msgID, subject, fromName, fromAddr, toAddr, ccAddr, inReplyTo, body string, ts int64) int64 {
		t.Helper()
		id, iErr := db.UpsertMessage(database.MessageRecord{
			MessageID:      msgID,
			FolderID:       inbox.ID,
			FilePath:       "mock/" + msgID,
			Subject:        subject,
			FromName:       fromName,
			FromAddr:       fromAddr,
			ToAddr:         toAddr,
			CcAddr:         ccAddr,
			Date:           "Tue, 15 Dec 2026 10:00:00 +0000",
			EpochTimestamp: ts,
			InReplyTo:      inReplyTo,
			BodyPlain:      body,
		})
		if iErr != nil {
			t.Fatalf("UpsertMessage(%s) failed: %v", msgID, iErr)
		}
		return id
	}

	idSelfSent := insert(
		"addr-1@kernel.org",
		"[PATCH] ftrace: self authored",
		"Kernel Developer",
		"dev@kernel.org",
		"linux-trace-kernel@vger.kernel.org",
		"reviewer@example.com",
		"",
		"ftrace probe body alpha",
		1797328800,
	)
	idToSelf := insert(
		"addr-2@kernel.org",
		"Re: [PATCH] ftrace: self authored",
		"Alice Reviewer",
		"alice@example.com",
		"Kernel Developer <dev@kernel.org>, linux-trace-kernel@vger.kernel.org",
		"bob_reviewer@example.com",
		"addr-1@kernel.org",
		"ftrace probe reply beta",
		1797328900,
	)
	idCcAlias := insert(
		"addr-3@kernel.org",
		"Re: [PATCH] ftrace: self authored",
		"Bob Reviewer",
		"bob_reviewer@example.com",
		"alice@example.com",
		"dev-alias@example.com, stable@vger.kernel.org",
		"addr-1@kernel.org",
		"ftrace probe reply gamma",
		1797329000,
	)

	extractIDs := func(t *testing.T, res interface{}) []int64 {
		t.Helper()
		items, ok := res.([]map[string]interface{})
		if !ok {
			t.Fatalf("result type = %T, want []map[string]interface{}", res)
		}
		ids := make([]int64, 0, len(items))
		for _, item := range items {
			idVal, ok := item["id"].(int64)
			if !ok {
				t.Fatalf("item[id] type = %T, want int64", item["id"])
			}
			ids = append(ids, idVal)
		}
		return ids
	}

	// 1. list_recent_emails returns to_addr and cc_addr and filters by to / cc / recipient / from
	resToSelf, err := server.toolListRecentEmails(map[string]interface{}{
		"folder": "INBOX",
		"to":     "self",
	})
	if err != nil {
		t.Fatalf("list_recent_emails(to=self) failed: %v", err)
	}
	if got := extractIDs(t, resToSelf); !reflect.DeepEqual(got, []int64{idToSelf}) {
		t.Fatalf("list_recent_emails(to=self) ids = %v, want [%d]", got, idToSelf)
	}
	itemsToSelf := resToSelf.([]map[string]interface{})
	if itemsToSelf[0]["to_addr"] != "Kernel Developer <dev@kernel.org>, linux-trace-kernel@vger.kernel.org" ||
		itemsToSelf[0]["cc_addr"] != "bob_reviewer@example.com" {
		t.Errorf("list_recent_emails returned to_addr=%q cc_addr=%q, want populated addresses",
			itemsToSelf[0]["to_addr"], itemsToSelf[0]["cc_addr"])
	}

	// 2. Underscore in cc is matched literally (not SQL LIKE wildcard)
	resCcUnderscore, err := server.toolListRecentEmails(map[string]interface{}{
		"folder": "INBOX",
		"cc":     "bob_reviewer",
	})
	if err != nil {
		t.Fatalf("list_recent_emails(cc=bob_reviewer) failed: %v", err)
	}
	if got := extractIDs(t, resCcUnderscore); !reflect.DeepEqual(got, []int64{idToSelf}) {
		t.Errorf("list_recent_emails(cc=bob_reviewer) ids = %v, want [%d]", got, idToSelf)
	}
	resCcWildcard, err := server.toolListRecentEmails(map[string]interface{}{
		"folder": "INBOX",
		"cc":     "dev_alias",
	})
	if err != nil {
		t.Fatalf("list_recent_emails(cc=dev_alias) failed: %v", err)
	}
	if got := extractIDs(t, resCcWildcard); len(got) != 0 {
		t.Errorf("list_recent_emails(cc=dev_alias) ids = %v, want empty (underscore must not match hyphen)", got)
	}

	// 3. recipient=me matches both To (dev@kernel.org) and Cc (dev-alias@example.com)
	resRecipientMe, err := server.toolListRecentEmails(map[string]interface{}{
		"folder":    "INBOX",
		"recipient": "me",
	})
	if err != nil {
		t.Fatalf("list_recent_emails(recipient=me) failed: %v", err)
	}
	if got := extractIDs(t, resRecipientMe); !reflect.DeepEqual(got, []int64{idCcAlias, idToSelf}) {
		t.Errorf("list_recent_emails(recipient=me) ids = %v, want [%d %d]", got, idCcAlias, idToSelf)
	}

	// 4. from as array OR-matches across items
	resFromArr, err := server.toolListRecentEmails(map[string]interface{}{
		"folder": "INBOX",
		"from":   []interface{}{"alice@example.com", "self"},
	})
	if err != nil {
		t.Fatalf("list_recent_emails(from array) failed: %v", err)
	}
	if got := extractIDs(t, resFromArr); !reflect.DeepEqual(got, []int64{idToSelf, idSelfSent}) {
		t.Errorf("list_recent_emails(from array) ids = %v, want [%d %d]", got, idToSelf, idSelfSent)
	}

	// 5. Replies to Me virtual folder applies cc filter cleanly
	resRepliesCc, err := server.toolListRecentEmails(map[string]interface{}{
		"folder": constants.FolderRepliesToMe,
		"cc":     "stable@vger.kernel.org",
	})
	if err != nil {
		t.Fatalf("list_recent_emails(Replies to Me, cc) failed: %v", err)
	}
	if got := extractIDs(t, resRepliesCc); !reflect.DeepEqual(got, []int64{idCcAlias}) {
		t.Errorf("list_recent_emails(Replies to Me, cc) ids = %v, want [%d]", got, idCcAlias)
	}

	// 6. search_emails applies to/cc/recipient filters and includes to_addr/cc_addr
	resSearchCc, err := server.toolSearchEmails(map[string]interface{}{
		"query":  "ftrace",
		"folder": "INBOX",
		"cc":     "self",
	})
	if err != nil {
		t.Fatalf("search_emails(cc=self) failed: %v", err)
	}
	if got := extractIDs(t, resSearchCc); !reflect.DeepEqual(got, []int64{idCcAlias}) {
		t.Fatalf("search_emails(cc=self) ids = %v, want [%d]", got, idCcAlias)
	}
	searchItems := resSearchCc.([]map[string]interface{})
	if searchItems[0]["to_addr"] != "alice@example.com" ||
		searchItems[0]["cc_addr"] != "dev-alias@example.com, stable@vger.kernel.org" {
		t.Errorf("search_emails returned to_addr=%q cc_addr=%q, want populated addresses",
			searchItems[0]["to_addr"], searchItems[0]["cc_addr"])
	}

	// 7. Invalid type returns *InvalidParamsError
	if _, err := server.toolSearchEmails(map[string]interface{}{
		"query": "ftrace",
		"to":    12345,
	}); err == nil {
		t.Errorf("search_emails(to=12345) err = nil, want *InvalidParamsError")
	} else if _, ok := err.(*InvalidParamsError); !ok {
		t.Errorf("search_emails(to=12345) err = %T (%v), want *InvalidParamsError", err, err)
	}

	// 8. Unsatisfiable self filter (no configured user emails) returns empty slice
	cfg.SMTP.FromEmail = ""
	cfg.Patchwork.Email = ""
	cfg.IMAP.Username = ""
	cfg.Gmail.Enabled = false
	resNoSelf, err := server.toolListRecentEmails(map[string]interface{}{
		"folder": "INBOX",
		"to":     "self",
	})
	if err != nil {
		t.Fatalf("list_recent_emails(to=self, unconfigured) failed: %v", err)
	}
	if got := extractIDs(t, resNoSelf); len(got) != 0 {
		t.Errorf("list_recent_emails(to=self, unconfigured) ids = %v, want empty", got)
	}
}
