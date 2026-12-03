package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"undined-go/internal/constants"
	"undined-go/internal/mcp"
	"undined-go/internal/storage/database"
	"undined-go/internal/storage/mailstore"
	"undined-go/test/e2e/mocks"
)

// Scenario S1 & S2: Ingestion, Full-Text Search, and Threading
func TestE2E_IngestionSearchAndThreading(t *testing.T) {
	env := setupE2EEnv(t)

	// 1. Seed Mock IMAP server with two patch emails
	uid1 := env.IMAPServer.AddMessage("INBOX", sampleKernelPatch1)
	uid2 := env.IMAPServer.AddMessage("INBOX", sampleKernelPatch2)

	inboxFolder, err := env.DB.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("failed to get INBOX folder: %v", err)
	}

	// 2. Hydrate messages from IMAP into Maildir & SQLite
	msg1, err := env.Poller.FetchAndHydrateMessage("INBOX", inboxFolder.ID, uid1, 0)
	if err != nil {
		t.Fatalf("FetchAndHydrateMessage 1 failed: %v", err)
	}
	msg2, err := env.Poller.FetchAndHydrateMessage("INBOX", inboxFolder.ID, uid2, 0)
	if err != nil {
		t.Fatalf("FetchAndHydrateMessage 2 failed: %v", err)
	}

	if msg1.Subject != "[PATCH v2 1/2] trace/kprobes: Add support for custom event probes" {
		t.Errorf("unexpected subject 1: %s", msg1.Subject)
	}
	if msg2.InReplyTo != "<patch-e2e-1@kernel.org>" {
		t.Errorf("unexpected in-reply-to 2: %s", msg2.InReplyTo)
	}

	// 3. FTS5 Search via API: GET /api/search?q=probes
	resp, err := env.Request("GET", "/api/search?q=probes", "")
	if err != nil {
		t.Fatalf("search request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from search, got %d", resp.StatusCode)
	}

	var searchRes []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&searchRes); err != nil {
		t.Fatalf("failed to decode search response: %v", err)
	}

	if len(searchRes) < 2 {
		t.Fatalf("expected at least 2 search results for 'kprobes', got: %+v", searchRes)
	}

	// 4. Threading: GET /api/messages?folder_id=...&threaded=true
	resp, err = env.Request("GET", fmt.Sprintf("/api/messages?folder_id=%d&threaded=true", inboxFolder.ID), "")
	if err != nil {
		t.Fatalf("threaded messages request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from threaded messages, got %d", resp.StatusCode)
	}

	var threads []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&threads); err != nil {
		t.Fatalf("failed to decode threads response: %v", err)
	}

	if len(threads) != 2 {
		t.Fatalf("expected 2 threaded messages, got %d", len(threads))
	}

	root := threads[0]
	child := threads[1]

	if root["message_id"] != "patch-e2e-1@kernel.org" {
		t.Errorf("expected root message_id patch-e2e-1@kernel.org, got %v", root["message_id"])
	}
	if depth, ok := root["thread_depth"].(float64); !ok || int(depth) != 0 {
		t.Errorf("expected root depth 0, got %v", root["thread_depth"])
	}
	if hasChildren, ok := root["has_children"].(bool); !ok || !hasChildren {
		t.Errorf("expected root has_children=true, got %v", root["has_children"])
	}

	if child["message_id"] != "patch-e2e-2@kernel.org" {
		t.Errorf("expected child message_id patch-e2e-2@kernel.org, got %v", child["message_id"])
	}
	if depth, ok := child["thread_depth"].(float64); !ok || int(depth) != 1 {
		t.Errorf("expected child depth 1, got %v", child["thread_depth"])
	}
}

// Scenario S3 & S4: Patchwork Metadata Enrichment, Delegation, and TODO Sync
func TestE2E_PatchworkEnrichmentAndTodoSync(t *testing.T) {
	env := setupE2EEnv(t)

	// 1. Seed mock Patchwork server
	env.Patchwork.AddPatch(&mocks.MockPatchworkPatch{
		ID:    101,
		MsgID: "patch-e2e-1@kernel.org",
		Name:  "[PATCH v2 1/2] trace/kprobes: Add support for custom event probes",
		State: "under-review",
		Delegate: map[string]any{
			"id":       1,
			"username": "dev",
		},
		Mbox: sampleKernelPatch1,
	})

	// 2. Query Patchwork Info via API: GET /api/patchwork/info?msgid=patch-e2e-1@kernel.org
	resp, err := env.Request("GET", "/api/patchwork/info?msgid=patch-e2e-1@kernel.org", "")
	if err != nil {
		t.Fatalf("patchwork info request failed: %v", err)
	}
	defer resp.Body.Close()

	var pwInfo map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&pwInfo)

	if pwInfo["found"] != true {
		t.Fatalf("expected patch to be found in patchwork, got %+v", pwInfo)
	}
	if pwInfo["is_delegated_to_me"] != true {
		t.Fatalf("expected is_delegated_to_me=true, got %+v", pwInfo)
	}

	delUsers, ok := pwInfo["delegate_users"].([]any)
	if !ok || len(delUsers) != 3 {
		t.Errorf("expected 3 configured delegate users, got %+v", pwInfo["delegate_users"])
	}

	// 3. Synchronize TODO mailbox from Patchwork: POST /api/patchwork/sync-todo
	resp, err = env.Request("POST", "/api/patchwork/sync-todo", `{"states": ["under-review"]}`)
	if err != nil {
		t.Fatalf("sync-todo request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from sync-todo, got %d", resp.StatusCode)
	}

	var syncRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&syncRes)
	if synced, ok := syncRes["synced_count"].(float64); !ok || int(synced) != 1 {
		t.Fatalf("expected 1 patch synced to TODO, got %+v", syncRes)
	}

	// 4. Update Patch Delegate to 'maintainer2' from delegate-users: PATCH /api/patchwork/patches/101
	updatePayload := `{"state": "accepted", "delegate": "maintainer2"}`
	resp, err = env.Request("PATCH", "/api/patchwork/patches/101", updatePayload)
	if err != nil {
		t.Fatalf("update patch request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from patch update, got %d", resp.StatusCode)
	}

	var updatedPatch map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&updatedPatch)
	if updatedPatch["state"] != "accepted" {
		t.Errorf("expected state=accepted, got %v", updatedPatch["state"])
	}

	delMap, _ := updatedPatch["delegate"].(map[string]any)
	if delMap["username"] != "maintainer2" {
		t.Errorf("expected delegate username=maintainer2, got %+v", delMap)
	}

	// 5. Query Patchwork Info again: verify is_delegated_to_me is now false
	resp, err = env.Request("GET", "/api/patchwork/info?msgid=patch-e2e-1@kernel.org&refresh=true", "")
	if err != nil {
		t.Fatalf("refresh patchwork info failed: %v", err)
	}
	defer resp.Body.Close()

	var refreshedInfo map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&refreshedInfo)
	if refreshedInfo["is_delegated_to_me"] != false {
		t.Errorf("expected is_delegated_to_me=false after delegating to maintainer2, got %+v", refreshedInfo)
	}
}

// Scenario S5: SideDiff, Unified Diff Hunks, and Inline Comments
func TestE2E_DiffCommentsAndSideDiff(t *testing.T) {
	env := setupE2EEnv(t)

	inboxFolder, _ := env.DB.GetOrCreateFolder("INBOX", true)
	uid := env.IMAPServer.AddMessage("INBOX", sampleKernelPatch1)
	msg, err := env.Poller.FetchAndHydrateMessage("INBOX", inboxFolder.ID, uid, 0)
	if err != nil {
		t.Fatalf("hydrate failed: %v", err)
	}

	// 1. GET /api/messages/{id} to verify parsed diff hunks and paired SideDiff rows
	resp, err := env.Request("GET", fmt.Sprintf("/api/messages/%d", msg.ID), "")
	if err != nil {
		t.Fatalf("get message detail failed: %v", err)
	}
	defer resp.Body.Close()

	var detailRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&detailRes)

	parsedDiff, ok := detailRes["parsed_diff"].(map[string]any)
	if !ok || parsedDiff == nil {
		t.Fatalf("expected parsed_diff in message detail, got %+v", detailRes)
	}
	files, ok := parsedDiff["files"].([]any)
	if !ok || len(files) == 0 {
		t.Fatalf("expected files in parsed diff, got %+v", parsedDiff)
	}
	fileObj := files[0].(map[string]any)
	hunks, ok := fileObj["hunks"].([]any)
	if !ok || len(hunks) == 0 {
		t.Fatalf("expected hunks in parsed diff file, got %+v", fileObj)
	}
	firstHunk := hunks[0].(map[string]any)
	pairedRows, ok := firstHunk["paired_rows"].([]any)
	if !ok || len(pairedRows) == 0 {
		t.Fatalf("expected paired_rows for SideDiff rendering, got %+v", firstHunk)
	}

	// 2. POST /api/messages/{id}/comments to add line-specific comment
	commentPayload := `{"file_path": "kernel/trace/trace_kprobe.c", "line_no": 102, "side": "right", "text": "Check for lock coverage."}`
	resp, err = env.Request("POST", fmt.Sprintf("/api/messages/%d/comments", msg.ID), commentPayload)
	if err != nil {
		t.Fatalf("post comment failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from post comment, got %d", resp.StatusCode)
	}

	// 3. GET /api/messages/{id}/comments to read comments back
	resp, err = env.Request("GET", fmt.Sprintf("/api/messages/%d/comments", msg.ID), "")
	if err != nil {
		t.Fatalf("get comments failed: %v", err)
	}
	defer resp.Body.Close()

	var commentsRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&commentsRes)

	commentsList, ok := commentsRes["comments"].([]any)
	if !ok || len(commentsList) != 1 {
		t.Fatalf("expected 1 comment, got %+v", commentsRes)
	}
	firstComment := commentsList[0].(map[string]any)
	if firstComment["text"] != "Check for lock coverage." {
		t.Errorf("unexpected comment text: %v", firstComment["text"])
	}
	if lineNum, ok := firstComment["line_no"].(float64); !ok || int(lineNum) != 102 {
		t.Errorf("unexpected comment line number: %v", firstComment["line_no"])
	}
}

// Scenario S6: Review Quoting and SMTP Dispatch
func TestE2E_ReviewQuotingAndSMTPSending(t *testing.T) {
	env := setupE2EEnv(t)

	inboxFolder, _ := env.DB.GetOrCreateFolder("INBOX", true)
	uid := env.IMAPServer.AddMessage("INBOX", sampleKernelPatch1)
	_, err := env.Poller.FetchAndHydrateMessage("INBOX", inboxFolder.ID, uid, 0)
	if err != nil {
		t.Fatalf("hydrate failed: %v", err)
	}

	// 1. Preview quote: POST /api/composer/preview-quote
	quoteReq := `{"message_id": "<patch-e2e-1@kernel.org>"}`
	resp, err := env.Request("POST", "/api/composer/preview-quote", quoteReq)
	if err != nil {
		t.Fatalf("preview quote failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from preview quote, got %d", resp.StatusCode)
	}

	var quoteRes map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&quoteRes)

	quoteBody, _ := quoteRes["quote"].(string)
	if !strings.Contains(quoteBody, "> Signed-off-by: Kernel Developer <dev@example.com>") {
		t.Fatalf("expected full RFC quote with > prefixes, got:\n%s", quoteBody)
	}

	// 2. Dispatch review response: POST /api/smtp/send
	sendPayload := map[string]any{
		"to":          "linux-trace@vger.kernel.org",
		"subject":     "Re: [PATCH v2 1/2] trace/kprobes: Add support for custom event probes",
		"body":        "Looks good to me.\n\nAcked-by: Kernel Developer <dev@example.com>\n",
		"in_reply_to": "<patch-e2e-1@kernel.org>",
		"references":  "<patch-e2e-1@kernel.org>",
	}
	sendBytes, _ := json.Marshal(sendPayload)

	resp, err = env.Request("POST", "/api/smtp/send", string(sendBytes))
	if err != nil {
		t.Fatalf("send message failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from send message, got %d", resp.StatusCode)
	}

	// 3. Verify Mock SMTP Server captured the message with correct headers
	captured := env.SMTPServer.GetCapturedEmails()
	if len(captured) != 1 {
		t.Fatalf("expected 1 captured email in mock SMTP, got %d", len(captured))
	}

	email := captured[0]
	if email.From != "dev@example.com" {
		t.Errorf("expected From: dev@example.com, got %q", email.From)
	}
	if len(email.To) == 0 || email.To[0] != "linux-trace@vger.kernel.org" {
		t.Errorf("expected To: linux-trace@vger.kernel.org, got %+v", email.To)
	}
	if email.InReplyTo != "<patch-e2e-1@kernel.org>" {
		t.Errorf("expected In-Reply-To: <patch-e2e-1@kernel.org>, got %q", email.InReplyTo)
	}
	if email.References != "<patch-e2e-1@kernel.org>" {
		t.Errorf("expected References: <patch-e2e-1@kernel.org>, got %q", email.References)
	}
	if !strings.Contains(email.Body, "Acked-by: Kernel Developer <dev@example.com>") {
		t.Errorf("expected Acked-by in email body, got:\n%s", email.Body)
	}

	// 4. Verify message saved to local Sent folder
	sentFolder, err := env.DB.GetOrCreateFolder("Sent", false)
	if err != nil {
		t.Fatalf("failed to get Sent folder: %v", err)
	}
	sentMsgs, err := env.DB.ListMessages(&sentFolder.ID, 10, 0)
	if err != nil || len(sentMsgs) != 1 {
		t.Fatalf("expected 1 message in Sent folder, got %d (err: %v)", len(sentMsgs), err)
	}
}

// Scenario S6b: Draft Overwrite and Purge on Send
func TestE2E_DraftOverwriteAndSendPurge(t *testing.T) {
	env := setupE2EEnv(t)

	// 1. Initial draft saving
	draft1Payload := map[string]any{
		"to":      "linux-trace@vger.kernel.org",
		"subject": "Draft v1: initial notes",
		"body":    "First version of review comments\n",
	}
	d1Bytes, _ := json.Marshal(draft1Payload)
	resp, err := env.Request("POST", "/api/composer/save-draft", string(d1Bytes))
	if err != nil {
		t.Fatalf("save draft 1 failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from save draft 1, got %d", resp.StatusCode)
	}

	var d1Res map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&d1Res)
	d1IDFloat, ok := d1Res["db_id"].(float64)
	if !ok || d1IDFloat <= 0 {
		t.Fatalf("expected positive db_id in save draft response, got: %v", d1Res["db_id"])
	}
	draft1ID := int64(d1IDFloat)

	draftFolder, err := env.DB.GetOrCreateFolder("Drafts", false)
	if err != nil {
		t.Fatalf("failed to get Drafts folder: %v", err)
	}
	drafts, err := env.DB.ListMessages(&draftFolder.ID, 10, 0)
	if err != nil || len(drafts) != 1 {
		t.Fatalf("expected 1 draft in Drafts folder, got %d", len(drafts))
	}
	if drafts[0].Subject != "Draft v1: initial notes" {
		t.Errorf("unexpected draft subject: %s", drafts[0].Subject)
	}

	// 2. Overwrite draft with draft_id
	draft2Payload := map[string]any{
		"to":       "linux-trace@vger.kernel.org",
		"subject":  "Draft v2: updated review",
		"body":     "Second version of review comments\n",
		"draft_id": draft1ID,
	}
	d2Bytes, _ := json.Marshal(draft2Payload)
	resp, err = env.Request("POST", "/api/composer/save-draft", string(d2Bytes))
	if err != nil {
		t.Fatalf("save draft 2 failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from save draft 2, got %d", resp.StatusCode)
	}

	var d2Res map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&d2Res)
	d2IDFloat, ok := d2Res["db_id"].(float64)
	if !ok || d2IDFloat <= 0 {
		t.Fatalf("expected positive db_id in save draft 2 response, got: %v", d2Res["db_id"])
	}
	draft2ID := int64(d2IDFloat)

	// Verify previous draft was replaced (still only 1 draft in Drafts)
	drafts, err = env.DB.ListMessages(&draftFolder.ID, 10, 0)
	if err != nil || len(drafts) != 1 {
		t.Fatalf("expected exactly 1 draft in Drafts folder after overwrite, got %d", len(drafts))
	}
	if drafts[0].Subject != "Draft v2: updated review" {
		t.Errorf("expected updated subject in draft, got: %s", drafts[0].Subject)
	}

	// 3. Send email with draft_id -> should send via SMTP and delete draft from Drafts
	sendPayload := map[string]any{
		"to":       "linux-trace@vger.kernel.org",
		"subject":  "Draft v2: updated review",
		"body":     "Final version sent\n",
		"draft_id": draft2ID,
	}
	sBytes, _ := json.Marshal(sendPayload)
	resp, err = env.Request("POST", "/api/smtp/send", string(sBytes))
	if err != nil {
		t.Fatalf("send draft failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from send draft, got %d", resp.StatusCode)
	}

	// Verify draft was purged from Drafts folder
	drafts, err = env.DB.ListMessages(&draftFolder.ID, 10, 0)
	if err != nil || len(drafts) != 0 {
		t.Fatalf("expected 0 drafts in Drafts folder after send, got %d", len(drafts))
	}

	// Verify message is in Sent folder
	sentFolder, _ := env.DB.GetOrCreateFolder("Sent", false)
	sentMsgs, err := env.DB.ListMessages(&sentFolder.ID, 10, 0)
	if err != nil || len(sentMsgs) != 1 {
		t.Fatalf("expected 1 message in Sent folder, got %d", len(sentMsgs))
	}
}

// Scenario S7: b4 Series Apply
func TestE2E_B4SeriesApply(t *testing.T) {
	env := setupE2EEnv(t)

	// Seed multi-patch series emails in database
	inbox, _ := env.DB.GetOrCreateFolder("INBOX", true)
	patch1Header := []byte("Message-ID: <series-multi-1@kernel.org>\nSubject: [PATCH 1/2] trace/kprobes: Add support for custom event probes\nFrom: Kernel Developer <dev@example.com>\nDate: Sat, 24 Oct 2026 12:00:00 +0000\n\n")
	patch2Header := []byte("Message-ID: <series-multi-2@kernel.org>\nSubject: [PATCH 2/2] trace/kprobes: Add self-test for custom event probes\nFrom: Kernel Developer <dev@example.com>\nDate: Sat, 24 Oct 2026 12:00:01 +0000\nIn-Reply-To: <series-multi-1@kernel.org>\nReferences: <series-multi-1@kernel.org>\n\n")
	_, err := mailstore.New(env.DB, nil).InsertHeaderSummary(inbox.ID, 101, patch1Header, false, "")
	if err != nil {
		t.Fatalf("failed to insert patch 1: %v", err)
	}
	id2, err := mailstore.New(env.DB, nil).InsertHeaderSummary(inbox.ID, 102, patch2Header, false, "")
	if err != nil {
		t.Fatalf("failed to insert patch 2: %v", err)
	}

	applyPayload := fmt.Sprintf(`{"message_id": "series-multi-1@kernel.org", "target_git_repo": %q}`, env.Config.General.KernelGitDir)
	resp, err := env.Request("POST", "/api/patch/apply", applyPayload)
	if err != nil {
		t.Fatalf("b4 apply request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /api/patch/apply, got %d", resp.StatusCode)
	}

	var res map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&res)
	if success, ok := res["success"].(bool); !ok || !success {
		t.Fatalf("expected apply success=true, got %+v", res)
	}

	appliedCommits, ok := res["applied_commits"].([]any)
	if !ok || len(appliedCommits) != 2 {
		t.Fatalf("expected 2 applied commits in result, got: %+v", res["applied_commits"])
	}

	c1 := appliedCommits[0].(string)
	c2 := appliedCommits[1].(string)

	// Verify that commit 1 is recorded on patch 1
	rec1, err := env.DB.GetReviewCommit("series-multi-1@kernel.org")
	if err != nil || rec1 != c1 {
		t.Errorf("expected review commit for patch 1 to be %s, got %s (err: %v)", c1, rec1, err)
	}

	// Verify that commit 2 is recorded on patch 2 (sibling mail in the series)
	rec2, err := env.DB.GetReviewCommit("series-multi-2@kernel.org")
	if err != nil || rec2 != c2 {
		t.Errorf("expected review commit for patch 2 to be %s, got %s (err: %v)", c2, rec2, err)
	}

	// Verify that GET /api/messages/{id2} returns the commit in its response
	resp2, err := env.Request("GET", fmt.Sprintf("/api/messages/%d", id2), "")
	if err != nil {
		t.Fatalf("failed to fetch message 2: %v", err)
	}
	defer resp2.Body.Close()
	var detail2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&detail2)
	msgObj, ok := detail2["message"].(map[string]any)
	if !ok {
		t.Fatalf("expected message object in response, got %+v", detail2)
	}
	if msgObj["review_commit_id"] != c2 {
		t.Errorf("expected message 2 review_commit_id to be %s, got %v", c2, msgObj["review_commit_id"])
	}

	invocations := env.B4Runner.GetInvocations()
	if len(invocations) == 0 {
		t.Fatalf("expected mock b4 to be invoked, got 0 invocations")
	}

	foundAm := false
	for _, inv := range invocations {
		if strings.Contains(inv, "am") && strings.Contains(inv, "series-multi-1@kernel.org") {
			foundAm = true
			break
		}
	}
	if !foundAm {
		t.Errorf("expected b4 am invocation for series-multi-1@kernel.org, got: %+v", invocations)
	}
}

// Scenario S8: MCP Agent Review Tools
func TestE2E_MCPAgentReview(t *testing.T) {
	env := setupE2EEnv(t)

	inboxFolder, _ := env.DB.GetOrCreateFolder("INBOX", true)
	uid := env.IMAPServer.AddMessage("INBOX", sampleKernelPatch1)
	_, err := env.Poller.FetchAndHydrateMessage("INBOX", inboxFolder.ID, uid, 0)
	if err != nil {
		t.Fatalf("hydrate failed: %v", err)
	}

	mcpServer := mcp.NewServer(env.Config, env.Maildir, env.DB, env.B4Client, env.PWClient)
	logBuf := &bytes.Buffer{}
	mcpServer.SetLogWriter(logBuf)

	var inBuf, outBuf bytes.Buffer

	// 1. initialize
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 1, "method": "initialize"}` + "\n")
	// 2. tools/list
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 2, "method": "tools/list"}` + "\n")
	// 3. tools/call: list_recent_emails
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "list_recent_emails", "arguments": {"limit": 5}}}` + "\n")
	// 4. tools/call: search_emails
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {"name": "search_emails", "arguments": {"query": "probes"}}}` + "\n")
	// 5. tools/call: post_review_comment
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": {"name": "post_review_comment", "arguments": {"message_id": "patch-e2e-1@kernel.org", "target": "kernel/trace/trace_kprobe.c:102", "comment": "MCP review comment"}}}` + "\n")
	// 6. tools/call: get_email
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": {"name": "get_email", "arguments": {"message_id": "<patch-e2e-1@kernel.org>"}}}` + "\n")

	if err := mcpServer.HandleSTDIO(context.Background(), &inBuf, &outBuf); err != nil {
		t.Fatalf("HandleSTDIO failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 JSON-RPC responses, got %d:\n%s", len(lines), outBuf.String())
	}

	// Verify tools/list
	var toolsResp map[string]any
	_ = json.Unmarshal([]byte(lines[1]), &toolsResp)
	toolsResult := toolsResp["result"].(map[string]any)
	toolsList := toolsResult["tools"].([]any)
	if len(toolsList) != 24 {
		t.Errorf("expected 24 MCP tools, got %d", len(toolsList))
	}

	// Verify list_recent_emails
	var recentResp map[string]any
	_ = json.Unmarshal([]byte(lines[2]), &recentResp)
	recentResult, ok := recentResp["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected result object in recentResp: %+v", recentResp)
	}
	structContent, ok := recentResult["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("expected structuredContent in recentResult: %+v", recentResult)
	}
	items, ok := structContent["result"].([]any)
	if !ok || len(items) == 0 {
		t.Errorf("expected at least 1 recent email in structuredContent, got %+v", structContent)
	}

	// Verify post_review_comment saved to database
	comments, err := env.DB.GetMessageComments("patch-e2e-1@kernel.org")
	if err != nil {
		t.Fatalf("failed to retrieve comments: %v", err)
	}
	if len(comments) != 1 || comments[0].Text != "MCP review comment" {
		t.Errorf("expected 1 MCP comment with content, got %+v", comments)
	}

	// Verify get_email
	var getEmailResp map[string]any
	_ = json.Unmarshal([]byte(lines[5]), &getEmailResp)
	getEmailResult, ok := getEmailResp["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected result object in getEmailResp: %+v", getEmailResp)
	}
	getEmailStruct, ok := getEmailResult["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("expected structuredContent in getEmailResult: %+v", getEmailResult)
	}
	emailObj, ok := getEmailStruct["result"].(map[string]any)
	if !ok || emailObj["found"] != true {
		t.Fatalf("expected found=true in get_email response, got %+v", emailObj)
	}
	bodyPlain, ok := emailObj["body_plain"].(string)
	if !ok || !strings.Contains(bodyPlain, "trace_kprobe") {
		t.Errorf("expected body_plain to contain trace_kprobe, got %+v", emailObj["body_plain"])
	}

	// Verify MCP access logging
	if !strings.Contains(logBuf.String(), "[undine.mcp]") {
		t.Errorf("expected [undine.mcp] log output, got:\n%s", logBuf.String())
	}
}

// TestE2E_FullSyncPurgesRemovedMessages tests that POST /api/folders/{id}/sync-full
// detects emails deleted remotely from the IMAP server (e.g. Gmail side) and removes
// them from the message database and Maildir storage.
func TestE2E_FullSyncPurgesRemovedMessages(t *testing.T) {
	env := setupE2EEnv(t)

	// 1. Seed Mock IMAP server with two patch emails
	uid1 := env.IMAPServer.AddMessage("INBOX", sampleKernelPatch1)
	uid2 := env.IMAPServer.AddMessage("INBOX", sampleKernelPatch2)

	inboxFolder, err := env.DB.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("failed to get INBOX folder: %v", err)
	}

	// 2. Hydrate both messages into SQLite & Maildir
	msg1, err := env.Poller.FetchAndHydrateMessage("INBOX", inboxFolder.ID, uid1, 0)
	if err != nil {
		t.Fatalf("FetchAndHydrateMessage 1 failed: %v", err)
	}
	msg2, err := env.Poller.FetchAndHydrateMessage("INBOX", inboxFolder.ID, uid2, 0)
	if err != nil {
		t.Fatalf("FetchAndHydrateMessage 2 failed: %v", err)
	}

	// Verify both are present in database
	uids, err := env.DB.GetFolderIMAPUIDs(inboxFolder.ID)
	if err != nil || len(uids) != 2 {
		t.Fatalf("expected 2 UIDs in database, got %v (err: %v)", uids, err)
	}

	// 3. Remove message 1 from the IMAP server (simulating removal on Gmail side)
	removed := env.IMAPServer.RemoveMessage("INBOX", uid1)
	if !removed {
		t.Fatalf("failed to remove message 1 from mock IMAP server")
	}

	// 4. Trigger full sync via REST API: POST /api/folders/{id}/sync-full
	resp, err := env.Request("POST", fmt.Sprintf("/api/folders/%d/sync-full", inboxFolder.ID), "")
	if err != nil {
		t.Fatalf("sync-full request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from sync-full, got %d", resp.StatusCode)
	}

	var syncRes map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&syncRes); err != nil {
		t.Fatalf("failed to decode sync-full response: %v", err)
	}

	if removedCount, ok := syncRes["removed_count"].(float64); !ok || int(removedCount) != 1 {
		t.Errorf("expected removed_count=1 in response, got %+v", syncRes)
	}

	// 5. Verify database now only contains message 2
	uidsAfter, err := env.DB.GetFolderIMAPUIDs(inboxFolder.ID)
	if err != nil || len(uidsAfter) != 1 || uidsAfter[0] != uid2 {
		t.Errorf("expected only UID %d remaining in DB, got %v", uid2, uidsAfter)
	}

	// Verify deleted message is no longer retrievable by ID
	deletedMsg, _ := env.DB.GetMessageByID(msg1.ID)
	if deletedMsg != nil {
		t.Errorf("expected message 1 to be deleted from DB, but still found: %+v", deletedMsg)
	}

	// Verify remaining message 2 is still retrievable
	remainingMsg, err := env.DB.GetMessageByID(msg2.ID)
	if err != nil || remainingMsg == nil {
		t.Errorf("expected message 2 to remain in DB, err: %v", err)
	}
}

func TestE2E_RepliesToMeVirtualFolder(t *testing.T) {
	env := setupE2EEnv(t)
	env.Config.SMTP.FromName = "Kernel Developer"
	env.Config.SMTP.FromEmail = "dev@kernel.org"

	inbox, err := env.DB.GetOrCreateFolder("INBOX", true)
	if err != nil {
		t.Fatalf("GetOrCreateFolder INBOX failed: %v", err)
	}
	sent, err := env.DB.GetOrCreateFolder(constants.FolderSent, false)
	if err != nil {
		t.Fatalf("GetOrCreateFolder Sent failed: %v", err)
	}

	// Sent-only user parent email + IMAP unreplied email + IMAP unread reply
	if _, err := env.DB.UpsertMessage(database.MessageRecord{
		MessageID: "e2e-sent-root@kernel.org", FolderID: sent.ID,
		Subject: "[PATCH] fprobe: fix race condition", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		Date: "Tue, 01 Dec 2026 09:00:00 +0000", EpochTimestamp: 1000, IsPatch: true, IsRead: true,
	}); err != nil {
		t.Fatalf("upsert sent root failed: %v", err)
	}
	uidUnreplied := uint32(1)
	if _, err := env.DB.UpsertMessage(database.MessageRecord{
		MessageID: "e2e-unreplied@kernel.org", FolderID: inbox.ID, IMAPUID: &uidUnreplied,
		Subject: "[PATCH] unrelated self patch", FromName: "Kernel Developer", FromAddr: "dev@kernel.org",
		Date: "Tue, 01 Dec 2026 09:30:00 +0000", EpochTimestamp: 1050, IsPatch: true, IsRead: true,
	}); err != nil {
		t.Fatalf("upsert unreplied failed: %v", err)
	}
	uidReply := uint32(2)
	if _, err := env.DB.UpsertMessage(database.MessageRecord{
		MessageID: "e2e-reply@example.com", FolderID: inbox.ID, IMAPUID: &uidReply,
		Subject: "Re: [PATCH] fprobe: fix race condition", FromName: "Reviewer", FromAddr: "reviewer@example.com",
		InReplyTo: "<e2e-sent-root@kernel.org>", ReferencesHeader: "<e2e-sent-root@kernel.org>",
		Date: "Tue, 01 Dec 2026 10:00:00 +0000", EpochTimestamp: 1100, IsRead: false,
	}); err != nil {
		t.Fatalf("upsert reply failed: %v", err)
	}

	// 1. REST API: GET /api/folders and GET /api/messages?folder_id=-1
	foldersResp, err := env.Request("GET", "/api/folders", "")
	if err != nil {
		t.Fatalf("GET /api/folders failed: %v", err)
	}
	defer foldersResp.Body.Close()
	if foldersResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/folders status = %d", foldersResp.StatusCode)
	}
	var folders []database.Folder
	if err := json.NewDecoder(foldersResp.Body).Decode(&folders); err != nil {
		t.Fatalf("decode folders failed: %v", err)
	}
	if len(folders) == 0 || !folders[0].IsVirtual || folders[0].Name != constants.FolderRepliesToMe || folders[0].UnreadCount != 1 || folders[0].TotalCount != 2 {
		t.Fatalf("unexpected folders payload: %+v", folders)
	}

	msgsResp, err := env.Request("GET", fmt.Sprintf("/api/messages?folder_id=%d", constants.VirtualFolderIDRepliesToMe), "")
	if err != nil {
		t.Fatalf("GET /api/messages?folder_id=-1 failed: %v", err)
	}
	defer msgsResp.Body.Close()
	var msgs []database.Message
	if err := json.NewDecoder(msgsResp.Body).Decode(&msgs); err != nil {
		t.Fatalf("decode virtual messages failed: %v", err)
	}
	if len(msgs) != 2 || msgs[0].MessageID != "e2e-sent-root@kernel.org" || msgs[1].MessageID != "e2e-reply@example.com" {
		t.Fatalf("unexpected virtual messages: %+v", msgs)
	}

	// 2. MCP STDIO: list_folders + list_threads(folder="Replies to Me")
	mcpServer := mcp.NewServer(env.Config, env.Maildir, env.DB, env.B4Client, env.PWClient)
	mcpServer.SetLogWriter(&bytes.Buffer{})
	var inBuf, outBuf bytes.Buffer
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 1, "method": "initialize"}` + "\n")
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "list_folders", "arguments": {}}}` + "\n")
	inBuf.WriteString(`{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "list_threads", "arguments": {"folder": "Replies to Me"}}}` + "\n")

	if err := mcpServer.HandleSTDIO(context.Background(), &inBuf, &outBuf); err != nil {
		t.Fatalf("HandleSTDIO failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON-RPC responses, got %d:\n%s", len(lines), outBuf.String())
	}

	var listFoldersResp map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &listFoldersResp); err != nil {
		t.Fatalf("unmarshal list_folders resp failed: %v", err)
	}
	foldersSC := listFoldersResp["result"].(map[string]any)["structuredContent"].(map[string]any)["result"].(map[string]any)
	mcpFolders := foldersSC["folders"].([]any)
	if len(mcpFolders) == 0 || mcpFolders[0].(map[string]any)["name"] != constants.FolderRepliesToMe {
		t.Fatalf("expected Replies to Me first in MCP list_folders, got %+v", foldersSC)
	}

	var listThreadsResp map[string]any
	if err := json.Unmarshal([]byte(lines[2]), &listThreadsResp); err != nil {
		t.Fatalf("unmarshal list_threads resp failed: %v", err)
	}
	sc := listThreadsResp["result"].(map[string]any)["structuredContent"].(map[string]any)["result"].(map[string]any)
	threads := sc["threads"].([]any)
	if len(threads) != 1 {
		t.Fatalf("expected 1 thread in Replies to Me via MCP, got %+v", sc)
	}
}
