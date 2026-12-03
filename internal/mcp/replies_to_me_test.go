package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"undined-go/internal/constants"
	"undined-go/internal/service"
)

func TestMCPRepliesToMeVirtualFolderTools(t *testing.T) {
	srv, db, store, _, _ := setupTriageTestServer(t)
	ctx := context.Background()

	// Seed a 2-part user patch series (0/2 cover letter + 1/2 + 2/2)
	// Only 2/2 receives an external reply.
	indexRawMail(t, db, store, constants.FolderSent,
		"Message-ID: <mcp-series-0@kernel.org>\r\n"+
			"Subject: [PATCH 0/2] sample series\r\n"+
			"From: Kernel Developer <dev@kernel.org>\r\n"+
			"To: linux-kernel@vger.kernel.org\r\n"+
			"Date: Tue, 01 Dec 2026 10:00:00 +0000\r\n"+
			"\r\n"+
			"Cover letter for sample series.\r\n")

	indexRawMail(t, db, store, "INBOX",
		"Message-ID: <mcp-series-1@kernel.org>\r\n"+
			"In-Reply-To: <mcp-series-0@kernel.org>\r\n"+
			"References: <mcp-series-0@kernel.org>\r\n"+
			"Subject: [PATCH 1/2] unreplied sibling\r\n"+
			"From: Kernel Developer <dev@kernel.org>\r\n"+
			"Date: Tue, 01 Dec 2026 10:01:00 +0000\r\n"+
			"\r\n"+
			"unreplied_unique_keyword_1\r\n"+
			"---\n a.c | 1 +\n 1 file changed, 1 insertion(+)\n\n"+
			"diff --git a/a.c b/a.c\n--- a/a.c\n+++ b/a.c\n@@ -1 +1 @@\n-a\n+b\n", 101)

	patch2ID := indexRawMail(t, db, store, "INBOX",
		"Message-ID: <mcp-series-2@kernel.org>\r\n"+
			"In-Reply-To: <mcp-series-0@kernel.org>\r\n"+
			"References: <mcp-series-0@kernel.org>\r\n"+
			"Subject: [PATCH 2/2] replied patch\r\n"+
			"From: Kernel Developer <dev@kernel.org>\r\n"+
			"Date: Tue, 01 Dec 2026 10:02:00 +0000\r\n"+
			"\r\n"+
			"replied_patch_keyword_2\r\n"+
			"---\n b.c | 1 +\n 1 file changed, 1 insertion(+)\n\n"+
			"diff --git a/b.c b/b.c\n--- a/b.c\n+++ b/b.c\n@@ -1 +1 @@\n-c\n+d\n", 102)

	reply2ID := indexRawMail(t, db, store, "INBOX",
		"Message-ID: <mcp-reply-2@example.com>\r\n"+
			"In-Reply-To: <mcp-series-2@kernel.org>\r\n"+
			"References: <mcp-series-0@kernel.org> <mcp-series-2@kernel.org>\r\n"+
			"Subject: Re: [PATCH 2/2] replied patch\r\n"+
			"From: Reviewer <reviewer@example.com>\r\n"+
			"Date: Tue, 01 Dec 2026 11:00:00 +0000\r\n"+
			"\r\n"+
			"Looks good except one nitpick: check NULL deref.\r\n", 103)

	// Mark patch2 as read and apply $cl_1 tag on reply2
	if err := db.SetMessageRead(patch2ID, true); err != nil {
		t.Fatalf("SetMessageRead failed: %v", err)
	}
	if _, err := srv.CallTool(ctx, "update_email_tags", map[string]interface{}{
		"message_ids": []string{fmt.Sprintf("%d", reply2ID)},
		"add_tags":    []string{"$cl_1"},
	}); err != nil {
		t.Fatalf("update_email_tags failed: %v", err)
	}

	// 1. list_folders must expose "Replies to Me" with unread_count=1, total_count=2
	foldersRaw, err := srv.CallTool(ctx, "list_folders", map[string]interface{}{})
	if err != nil {
		t.Fatalf("list_folders failed: %v", err)
	}
	foldersMap := foldersRaw.(map[string]interface{})
	folderList := foldersMap["folders"].([]map[string]interface{})
	if len(folderList) == 0 || folderList[0]["name"] != constants.FolderRepliesToMe || folderList[0]["is_virtual"] != true {
		t.Fatalf("expected virtual folder first, got %+v", folderList)
	}
	if folderList[0]["unread_count"] != 1 || folderList[0]["total_count"] != 2 {
		t.Fatalf("unexpected Replies to Me counts: %+v", folderList[0])
	}

	// 2. list_recent_emails(folder="Replies to Me", exclude_from=["self"])
	recentRaw, err := srv.CallTool(ctx, "list_recent_emails", map[string]interface{}{
		"folder":       "replies-to-me",
		"exclude_from": []string{"self"},
	})
	if err != nil {
		t.Fatalf("list_recent_emails virtual failed: %v", err)
	}
	recentItems := recentRaw.([]map[string]interface{})
	if len(recentItems) != 1 || recentItems[0]["message_id"] != "mcp-reply-2@example.com" {
		t.Fatalf("expected only external reply, got %+v", recentItems)
	}

	// 3. list_threads(folder="Replies to Me")
	threadsRaw, err := srv.CallTool(ctx, "list_threads", map[string]interface{}{
		"folder": constants.FolderRepliesToMe,
	})
	if err != nil {
		t.Fatalf("list_threads virtual failed: %v", err)
	}
	threadsRes := threadsRaw.(map[string]interface{})
	if threadsRes["total_threads"] != 1 {
		t.Fatalf("expected 1 subtree thread, got %+v", threadsRes)
	}
	threadsList := threadsRes["threads"].([]map[string]interface{})
	if threadsList[0]["root_message_id"] != "mcp-series-2@kernel.org" || threadsList[0]["unread_reply_count"] != 1 {
		t.Fatalf("unexpected virtual thread entry: %+v", threadsList[0])
	}

	// 4. search_emails(folder="Replies to Me")
	searchHitRaw, err := srv.CallTool(ctx, "search_emails", map[string]interface{}{
		"query":  "nitpick",
		"folder": constants.FolderRepliesToMe,
	})
	if err != nil {
		t.Fatalf("search_emails hit failed: %v", err)
	}
	searchHits := searchHitRaw.([]map[string]interface{})
	if len(searchHits) != 1 || searchHits[0]["message_id"] != "mcp-reply-2@example.com" {
		t.Fatalf("expected search hit inside Replies to Me, got %+v", searchHits)
	}

	searchMissRaw, err := srv.CallTool(ctx, "search_emails", map[string]interface{}{
		"query":  "unreplied_unique_keyword_1",
		"folder": constants.FolderRepliesToMe,
	})
	if err != nil {
		t.Fatalf("search_emails miss failed: %v", err)
	}
	if len(searchMissRaw.([]map[string]interface{})) != 0 {
		t.Fatalf("expected unreplied sibling keyword to be excluded from Replies to Me search, got %+v", searchMissRaw)
	}

	// 5. list_tags(folder="Replies to Me")
	tagsRaw, err := srv.CallTool(ctx, "list_tags", map[string]interface{}{
		"folder": constants.FolderRepliesToMe,
	})
	if err != nil {
		t.Fatalf("list_tags virtual failed: %v", err)
	}
	colorLabels := tagsRaw.(map[string]interface{})["color_labels"].([]map[string]interface{})
	foundCL1 := false
	for _, cl := range colorLabels {
		if cl["tag"] == "$cl_1" && cl["count"] == 1 {
			foundCL1 = true
		}
	}
	if !foundCL1 {
		t.Fatalf("expected $cl_1 count=1 in Replies to Me list_tags, got %+v", colorLabels)
	}

	// 6. update_email_tags rejects virtual folder filter cleanly
	_, err = srv.CallTool(ctx, "update_email_tags", map[string]interface{}{
		"message_ids": []string{"mcp-reply-2@example.com"},
		"add_tags":    []string{"$cl_2"},
		"folder":      constants.FolderRepliesToMe,
	})
	var invErr *service.InvalidParamsError
	if !errors.As(err, &invErr) {
		t.Fatalf("expected *service.InvalidParamsError for virtual folder in update_email_tags, got %v", err)
	}

	// 7. list_threads(folder="Replies to Me", exclude_from=["self"]) excludes all self-rooted subtrees,
	// and the schema documents this behavior explicitly.
	exclRaw, err := srv.CallTool(ctx, "list_threads", map[string]interface{}{
		"folder":       constants.FolderRepliesToMe,
		"exclude_from": []string{"self"},
	})
	if err != nil {
		t.Fatalf("list_threads with exclude_from=self failed: %v", err)
	}
	exclRes, ok := exclRaw.(map[string]interface{})
	if !ok {
		t.Fatalf("unexpected list_threads result type %T", exclRaw)
	}
	if exclRes["total_threads"] != 0 {
		t.Fatalf("list_threads(Replies to Me, exclude_from=['self']) total_threads = %v, want 0 (result=%+v)", exclRes["total_threads"], exclRes)
	}

	var listThreadsSchema map[string]interface{}
	for _, tool := range srv.getToolsList() {
		if tool["name"] == "list_threads" {
			listThreadsSchema = tool
			break
		}
	}
	if listThreadsSchema == nil {
		t.Fatalf("list_threads tool definition missing from getToolsList()")
	}
	inputSchema, ok := listThreadsSchema["inputSchema"].(map[string]interface{})
	if !ok {
		t.Fatalf("list_threads inputSchema missing or unexpected type %T", listThreadsSchema["inputSchema"])
	}
	props, ok := inputSchema["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("list_threads inputSchema.properties missing or unexpected type %T", inputSchema["properties"])
	}
	excludeProp, ok := props["exclude_from"].(map[string]interface{})
	if !ok {
		t.Fatalf("list_threads exclude_from property missing or unexpected type %T", props["exclude_from"])
	}
	desc, ok := excludeProp["description"].(string)
	if !ok {
		t.Fatalf("list_threads exclude_from description missing or unexpected type %T", excludeProp["description"])
	}
	if !strings.Contains(desc, "'Replies to Me'") || !strings.Contains(desc, "'self'") {
		t.Fatalf("list_threads exclude_from description = %q, want substrings %q and %q", desc, "'Replies to Me'", "'self'")
	}
}
