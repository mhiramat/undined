package mcp

// Tool definitions schema returned by tools/list
func (s *Server) getToolsList() []map[string]interface{} {
	return []map[string]interface{}{
		{
			"name":        "list_folders",
			"description": "List all local mailboxes and virtual folders (including 'Replies to Me') with unread and total counts using only the local SQLite cache.",
			"inputSchema": map[string]interface{}{
				"type":       "object",
				"title":      "list_foldersArguments",
				"properties": map[string]interface{}{},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "list_foldersOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "list_recent_emails",
			"description": "List recent emails optionally filtered by folder name (including virtual folder 'Replies to Me'), sender/recipient addresses (from, to, cc, recipient), sender exclusions, tags, or patch status.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "list_recent_emailsArguments",
				"properties": map[string]interface{}{
					"folder": map[string]interface{}{
						"title":       "Folder",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "null"}},
						"default":     nil,
						"description": "Optional folder name (e.g. 'INBOX', 'TODO', 'b4-imports', or virtual folder 'Replies to Me').",
					},
					"limit": map[string]interface{}{
						"title":   "Limit",
						"type":    "integer",
						"default": 20,
					},
					"offset": map[string]interface{}{
						"title":   "Offset",
						"type":    "integer",
						"default": 0,
					},
					"from": map[string]interface{}{
						"title":       "From",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "array", "items": map[string]interface{}{"type": "string"}}, {"type": "null"}},
						"default":     nil,
						"description": "Filter by sender name or email substring (OR across array items). Special values 'self'/'me' expand to configured user emails.",
					},
					"to": map[string]interface{}{
						"title":       "To",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "array", "items": map[string]interface{}{"type": "string"}}, {"type": "null"}},
						"default":     nil,
						"description": "Filter by To header substring (OR across array items). Special values 'self'/'me' expand to configured user emails.",
					},
					"cc": map[string]interface{}{
						"title":       "Cc",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "array", "items": map[string]interface{}{"type": "string"}}, {"type": "null"}},
						"default":     nil,
						"description": "Filter by Cc header substring (OR across array items). Special values 'self'/'me' expand to configured user emails.",
					},
					"recipient": map[string]interface{}{
						"title":       "Recipient",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "array", "items": map[string]interface{}{"type": "string"}}, {"type": "null"}},
						"default":     nil,
						"description": "Filter by To or Cc header substring (OR across array items). Special values 'self'/'me' expand to configured user emails.",
					},
					"exclude_from": map[string]interface{}{
						"title":       "Exclude From",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"default":     []string{},
						"description": "Email addresses to exclude. Special value 'self' expands to configured user emails.",
					},
					"has_tags": map[string]interface{}{
						"title":       "Has Tags",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"default":     []string{},
						"description": "Return only messages that have at least one of these tags.",
					},
					"without_tags": map[string]interface{}{
						"title":       "Without Tags",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"default":     []string{},
						"description": "Exclude messages that have any of these tags.",
					},
					"is_patch": map[string]interface{}{
						"title":   "Is Patch",
						"anyOf":   []map[string]interface{}{{"type": "boolean"}, {"type": "null"}},
						"default": nil,
					},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "list_recent_emailsOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title": "Result",
						"type":  "array",
						"items": map[string]interface{}{"type": "object", "additionalProperties": true},
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "search_emails",
			"description": "Full-text search indexed kernel emails using SQLite FTS5 with matched snippets and optional folder, address (from/to/cc/recipient), and tag filters.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "search_emailsArguments",
				"properties": map[string]interface{}{
					"query":  map[string]interface{}{"title": "Query", "type": "string"},
					"limit":  map[string]interface{}{"title": "Limit", "type": "integer", "default": 20},
					"folder": map[string]interface{}{"title": "Folder", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil, "description": "Optional folder name (including virtual folder 'Replies to Me')."},
					"from": map[string]interface{}{
						"title":       "From",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "array", "items": map[string]interface{}{"type": "string"}}, {"type": "null"}},
						"default":     nil,
						"description": "Filter by sender name or email substring (OR across array items). Special values 'self'/'me' expand to configured user emails.",
					},
					"to": map[string]interface{}{
						"title":       "To",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "array", "items": map[string]interface{}{"type": "string"}}, {"type": "null"}},
						"default":     nil,
						"description": "Filter by To header substring (OR across array items). Special values 'self'/'me' expand to configured user emails.",
					},
					"cc": map[string]interface{}{
						"title":       "Cc",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "array", "items": map[string]interface{}{"type": "string"}}, {"type": "null"}},
						"default":     nil,
						"description": "Filter by Cc header substring (OR across array items). Special values 'self'/'me' expand to configured user emails.",
					},
					"recipient": map[string]interface{}{
						"title":       "Recipient",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "array", "items": map[string]interface{}{"type": "string"}}, {"type": "null"}},
						"default":     nil,
						"description": "Filter by To or Cc header substring (OR across array items). Special values 'self'/'me' expand to configured user emails.",
					},
					"has_tags": map[string]interface{}{
						"title":   "Has Tags",
						"type":    "array",
						"items":   map[string]interface{}{"type": "string"},
						"default": []string{},
					},
					"without_tags": map[string]interface{}{
						"title":   "Without Tags",
						"type":    "array",
						"items":   map[string]interface{}{"type": "string"},
						"default": []string{},
					},
				},
				"required": []string{"query"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "search_emailsOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title": "Result",
						"type":  "array",
						"items": map[string]interface{}{"type": "object", "additionalProperties": true},
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "get_email",
			"description": "Find an email by Message-ID (or database ID) and retrieve its metadata, tags, trailers, diffstat, and plaintext body. Uses the local cache by default; pass hydrate=true to fetch an uncached body from IMAP (BODY.PEEK[], preserving unread status).",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "get_emailArguments",
				"properties": map[string]interface{}{
					"message_id": map[string]interface{}{
						"title":       "Message Id",
						"type":        "string",
						"description": "Message-ID (with or without angle brackets <...>) or numeric database ID.",
					},
					"id": map[string]interface{}{
						"title":       "Id",
						"type":        "string",
						"description": "Alias for message_id.",
					},
					"include_diff": map[string]interface{}{
						"title":       "Include Diff",
						"type":        "boolean",
						"default":     true,
						"description": "If false, strips unified diff hunks from body_plain while keeping commit log, trailers, and diffstat.",
					},
					"hydrate": map[string]interface{}{
						"title":       "Hydrate",
						"type":        "boolean",
						"default":     false,
						"description": "If true and the email body is not yet cached locally, download it on demand from IMAP using BODY.PEEK[] (does not mark unread mail as read) and cache it in Maildir/SQLite.",
					},
				},
				"required": []string{"message_id"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "get_emailOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "get_message",
			"description": "Find an email by Message-ID (or database ID) and retrieve its metadata and plaintext body (alias for get_email; local cache by default, opt-in hydrate=true for IMAP fetch).",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "get_messageArguments",
				"properties": map[string]interface{}{
					"message_id": map[string]interface{}{
						"title":       "Message Id",
						"type":        "string",
						"description": "Message-ID (with or without angle brackets <...>) or numeric database ID.",
					},
					"id": map[string]interface{}{
						"title":       "Id",
						"type":        "string",
						"description": "Alias for message_id.",
					},
					"include_diff": map[string]interface{}{
						"title":       "Include Diff",
						"type":        "boolean",
						"default":     true,
						"description": "If false, strips unified diff hunks from body_plain while keeping commit log, trailers, and diffstat.",
					},
					"hydrate": map[string]interface{}{
						"title":       "Hydrate",
						"type":        "boolean",
						"default":     false,
						"description": "If true and the email body is not yet cached locally, download it on demand from IMAP using BODY.PEEK[] (does not mark unread mail as read) and cache it in Maildir/SQLite.",
					},
				},
				"required": []string{"message_id"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "get_messageOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "get_thread_context",
			"description": "Retrieve the thread tree for a given message ID using locally cached bodies by default, with optional diff stripping, cross-folder deduplication, and opt-in hydrate=true to fetch uncached bodies from IMAP (BODY.PEEK[], up to 20 per call).",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "get_thread_contextArguments",
				"properties": map[string]interface{}{
					"message_id": map[string]interface{}{"title": "Message Id", "type": "string"},
					"id":         map[string]interface{}{"title": "Id", "type": "string"},
					"include_diff": map[string]interface{}{
						"title":       "Include Diff",
						"type":        "boolean",
						"default":     true,
						"description": "If false, strips unified diff hunks from body_plain while retaining commit messages, trailers, and diffstat.",
					},
					"deduplicate": map[string]interface{}{
						"title":       "Deduplicate",
						"type":        "boolean",
						"default":     true,
						"description": "If true, merges duplicate copies of the same Message-ID across folders, preferring hydrated copies and returning all folders/folder_ids.",
					},
					"hydrate": map[string]interface{}{
						"title":       "Hydrate",
						"type":        "boolean",
						"default":     false,
						"description": "If true, downloads uncached message bodies in the thread on demand from IMAP using BODY.PEEK[] (up to 20 uncached messages per call, preserving unread status).",
					},
				},
				"required": []string{"message_id"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "get_thread_contextOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title": "Result",
						"type":  "array",
						"items": map[string]interface{}{"type": "object", "additionalProperties": true},
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "import_patch_series_b4",
			"description": "Download patch series or thread from lore.kernel.org via b4 and import into local store.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "import_patch_series_b4Arguments",
				"properties": map[string]interface{}{
					"message_id_or_url": map[string]interface{}{"title": "Message Id Or Url", "type": "string"},
				},
				"required": []string{"message_id_or_url"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "import_patch_series_b4Output",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name": "create_review_draft",
			"description": "Convert structured review comments into an LKML quoted reply in the local Drafts folder.\n\n        " +
				"inline_notes format: [{\"file\": \"path/file.c\" (or \"DESCRIPTION\"), \"line_no\": 123, \"comment\": \"Review text...\"}]\n        " +
				"attachments format: array of file path strings or objects {\"path\": \"/path/to/artifact\", \"filename\": \"...\", \"content_type\": \"...\", \"content\": \"...\", \"content_base64\": \"...\"}\n        ",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "create_review_draftArguments",
				"properties": map[string]interface{}{
					"target_message_id": map[string]interface{}{"title": "Target Message Id", "type": "string"},
					"general_feedback":  map[string]interface{}{"title": "General Feedback", "type": "string"},
					"inline_notes": map[string]interface{}{
						"title": "Inline Notes",
						"type":  "array",
						"items": map[string]interface{}{"type": "object", "additionalProperties": true},
					},
					"attachments": map[string]interface{}{
						"title":       "Attachments",
						"type":        "array",
						"description": "Optional MIME attachments to encode into the draft (file path strings or objects with path/file_path, content, or content_base64).",
						"items": map[string]interface{}{
							"anyOf": []map[string]interface{}{
								{"type": "string"},
								{"type": "object", "additionalProperties": true},
							},
						},
					},
				},
				"required": []string{"target_message_id"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "create_review_draftOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name": "write_draft_message",
			"description": "Write a draft email message into the local Maildir Drafts folder for user review, editing, and dispatch.\n\n" +
				"Supports drafting replies to existing messages (auto-deriving To, Cc, Subject, In-Reply-To, References) or composing new standalone messages.\n" +
				"If in_reply_to (or target_message_id) is provided, recipient addresses and subject are automatically derived from the target message if omitted.\n" +
				"Optionally accepts inline_notes to automatically format and merge line-specific review comments into LKML quote format, and attachments to attach MIME-encoded files or artifacts.\n\n" +
				"Args:\n" +
				"  body: Plain-text body of the draft email (or use body_text / general_feedback).\n" +
				"  in_reply_to: Message-ID (or DB ID) of the message being replied to (optional, alias: target_message_id).\n" +
				"  to: Recipient email address(es) (optional if in_reply_to is given, alias: to_addr).\n" +
				"  subject: Subject line (optional if in_reply_to is given).\n" +
				"  cc: CC recipient email address(es) (optional, alias: cc_addr).\n" +
				"  references: References header value (optional, auto-derived if replying).\n" +
				"  inline_notes: Optional array of [{\"file\": \"...\", \"line_no\": 123, \"comment\": \"...\"}] to merge as LKML quotes into the draft.\n" +
				"  attachments: Optional array of MIME attachments. Each item may be a local file path string or an object with {\"path\" (or \"file_path\"), optional \"filename\", optional \"content_type\"} or inline {\"filename\", \"content\" or \"content_base64\", optional \"content_type\"}.\n" +
				"  append_signature: Boolean, whether to append configured ~/.signature (default: false).\n",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "write_draft_messageArguments",
				"properties": map[string]interface{}{
					"body":              map[string]interface{}{"title": "Body", "type": "string"},
					"body_text":         map[string]interface{}{"title": "Body Text", "type": "string"},
					"general_feedback":  map[string]interface{}{"title": "General Feedback", "type": "string"},
					"in_reply_to":       map[string]interface{}{"title": "In Reply To", "type": "string"},
					"target_message_id": map[string]interface{}{"title": "Target Message Id", "type": "string"},
					"reply_to":          map[string]interface{}{"title": "Reply To", "type": "string"},
					"to":                map[string]interface{}{"title": "To", "type": "string"},
					"to_addr":           map[string]interface{}{"title": "To Addr", "type": "string"},
					"subject":           map[string]interface{}{"title": "Subject", "type": "string"},
					"cc":                map[string]interface{}{"title": "Cc", "type": "string"},
					"cc_addr":           map[string]interface{}{"title": "Cc Addr", "type": "string"},
					"references":        map[string]interface{}{"title": "References", "type": "string"},
					"inline_notes": map[string]interface{}{
						"title": "Inline Notes",
						"type":  "array",
						"items": map[string]interface{}{"type": "object", "additionalProperties": true},
					},
					"attachments": map[string]interface{}{
						"title":       "Attachments",
						"type":        "array",
						"description": "Optional MIME attachments to encode into the draft (file path strings or objects with path/file_path, content, or content_base64).",
						"items": map[string]interface{}{
							"anyOf": []map[string]interface{}{
								{"type": "string"},
								{"type": "object", "additionalProperties": true},
							},
						},
					},
					"append_signature": map[string]interface{}{"title": "Append Signature", "type": "boolean", "default": false},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "write_draft_messageOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "write_draft",
			"description": "Write a draft email message into the local Maildir Drafts folder (alias for write_draft_message).",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "write_draftArguments",
				"properties": map[string]interface{}{
					"body":              map[string]interface{}{"title": "Body", "type": "string"},
					"in_reply_to":       map[string]interface{}{"title": "In Reply To", "type": "string"},
					"target_message_id": map[string]interface{}{"title": "Target Message Id", "type": "string"},
					"to":                map[string]interface{}{"title": "To", "type": "string"},
					"subject":           map[string]interface{}{"title": "Subject", "type": "string"},
					"cc":                map[string]interface{}{"title": "Cc", "type": "string"},
					"attachments": map[string]interface{}{
						"title": "Attachments",
						"type":  "array",
						"items": map[string]interface{}{
							"anyOf": []map[string]interface{}{
								{"type": "string"},
								{"type": "object", "additionalProperties": true},
							},
						},
					},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "write_draftOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "save_draft",
			"description": "Save an email draft to the local Drafts folder (alias for write_draft_message).",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "save_draftArguments",
				"properties": map[string]interface{}{
					"body":              map[string]interface{}{"title": "Body", "type": "string"},
					"in_reply_to":       map[string]interface{}{"title": "In Reply To", "type": "string"},
					"target_message_id": map[string]interface{}{"title": "Target Message Id", "type": "string"},
					"to":                map[string]interface{}{"title": "To", "type": "string"},
					"subject":           map[string]interface{}{"title": "Subject", "type": "string"},
					"cc":                map[string]interface{}{"title": "Cc", "type": "string"},
					"attachments": map[string]interface{}{
						"title": "Attachments",
						"type":  "array",
						"items": map[string]interface{}{
							"anyOf": []map[string]interface{}{
								{"type": "string"},
								{"type": "object", "additionalProperties": true},
							},
						},
					},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "save_draftOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "get_patchwork_patch_info",
			"description": "Query Patchwork (patchwork.kernel.org) for a message to check if it's delegated to the user, its state, CI checks, and series info.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "get_patchwork_patch_infoArguments",
				"properties": map[string]interface{}{
					"message_id": map[string]interface{}{"title": "Message Id", "type": "string"},
				},
				"required": []string{"message_id"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "get_patchwork_patch_infoOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "list_my_delegated_patches",
			"description": "List patches currently delegated to the user on Patchwork (patchwork.kernel.org).",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "list_my_delegated_patchesArguments",
				"properties": map[string]interface{}{
					"state":   map[string]interface{}{"title": "State", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
					"project": map[string]interface{}{"title": "Project", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
					"limit":   map[string]interface{}{"title": "Limit", "type": "integer", "default": 20},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "list_my_delegated_patchesOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title": "Result",
						"type":  "array",
						"items": map[string]interface{}{"type": "object", "additionalProperties": true},
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "update_patchwork_patch",
			"description": "Update patch state (e.g. 'under-review', 'accepted', 'changes-requested') or delegate the patch to the current user.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "update_patchwork_patchArguments",
				"properties": map[string]interface{}{
					"patch_id":       map[string]interface{}{"title": "Patch Id", "type": "integer"},
					"state":          map[string]interface{}{"title": "State", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
					"delegate_to_me": map[string]interface{}{"title": "Delegate To Me", "type": "boolean", "default": false},
				},
				"required": []string{"patch_id"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "update_patchwork_patchOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name": "post_review_comment",
			"description": "Post an inline review comment onto a patch message by specifying the target FILE:LINE.\n\n        " +
				"Args:\n            message_id: Message-ID (or database ID) of the target patch email.\n            " +
				"target: Target coordinate in \"FILE:LINE\" format (e.g. \"kernel/trace/ftrace.c:51\"). To comment on lines in the message body / patch description, specify \"DESCRIPTION:LINE\" (e.g. \"DESCRIPTION:12\").\n            " +
				"comment: Review comment text.\n            " +
				"side: Diff side: \"new\" (post-image/additions) or \"old\" (pre-image/deletions). Defaults to \"new\".\n            " +
				"target_message_id: Alias for message_id for backward compatibility.\n        ",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "post_review_commentArguments",
				"properties": map[string]interface{}{
					"message_id":        map[string]interface{}{"title": "Message Id", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
					"target":            map[string]interface{}{"title": "Target", "type": "string", "default": ""},
					"comment":           map[string]interface{}{"title": "Comment", "type": "string", "default": ""},
					"side":              map[string]interface{}{"title": "Side", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": "new"},
					"state":             map[string]interface{}{"title": "State", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
					"target_message_id": map[string]interface{}{"title": "Target Message Id", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "post_review_commentOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "post_diff_comment",
			"description": "Post an inline review comment onto a patch message or description (alias for post_review_comment, supports FILE:LINE and DESCRIPTION:LINE).",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "post_diff_commentArguments",
				"properties": map[string]interface{}{
					"message_id":        map[string]interface{}{"title": "Message Id", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
					"target":            map[string]interface{}{"title": "Target", "type": "string", "default": ""},
					"comment":           map[string]interface{}{"title": "Comment", "type": "string", "default": ""},
					"side":              map[string]interface{}{"title": "Side", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": "new"},
					"target_message_id": map[string]interface{}{"title": "Target Message Id", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "post_diff_commentOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "add_diff_comment",
			"description": "Add an inline review comment onto a patch message or description (alias for post_review_comment, supports FILE:LINE and DESCRIPTION:LINE).",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "add_diff_commentArguments",
				"properties": map[string]interface{}{
					"message_id":        map[string]interface{}{"title": "Message Id", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
					"target":            map[string]interface{}{"title": "Target", "type": "string", "default": ""},
					"comment":           map[string]interface{}{"title": "Comment", "type": "string", "default": ""},
					"side":              map[string]interface{}{"title": "Side", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": "new"},
					"target_message_id": map[string]interface{}{"title": "Target Message Id", "anyOf": []map[string]interface{}{{"type": "string"}, {"type": "null"}}, "default": nil},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "add_diff_commentOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "create_mail_draft",
			"description": "Stage a standalone strict plain-text UTF-8 email draft into Maildir Drafts without sending over SMTP.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "create_mail_draftArguments",
				"properties": map[string]interface{}{
					"to": map[string]interface{}{
						"title":       "To",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"description": "Recipient email addresses ('Name <addr>' or 'addr').",
					},
					"cc": map[string]interface{}{
						"title":       "Cc",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"description": "Optional carbon-copy recipients.",
					},
					"subject": map[string]interface{}{
						"title":       "Subject",
						"type":        "string",
						"description": "Email subject line.",
					},
					"body": map[string]interface{}{
						"title":       "Body",
						"type":        "string",
						"description": "Strict plain-text UTF-8 body (tabs and newlines preserved verbatim).",
					},
					"in_reply_to": map[string]interface{}{
						"title":       "In Reply To",
						"type":        "string",
						"description": "Optional parent Message-ID.",
					},
					"references": map[string]interface{}{
						"title":       "References",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"description": "Optional References Message-ID chain.",
					},
					"extra_headers": map[string]interface{}{
						"title":                "Extra Headers",
						"type":                 "object",
						"additionalProperties": map[string]interface{}{"type": "string"},
						"description":          "Optional allowlisted X-* custom headers.",
					},
					"tags": map[string]interface{}{
						"title":       "Tags",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"description": "Optional UndineD color/custom tags to attach.",
					},
				},
				"required": []string{"to", "subject", "body"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "create_mail_draftOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "stage_patch_series",
			"description": "Stage a threaded multi-email patch series (optional 0/N cover letter + 1/N..N/N patches) into Maildir Drafts and the series draft store without sending over SMTP.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "stage_patch_seriesArguments",
				"properties": map[string]interface{}{
					"series_key": map[string]interface{}{
						"title":       "Series Key",
						"type":        "string",
						"description": "Stable logical key (e.g. 'topic/fprobe-cleanup:v2') for idempotency.",
					},
					"branch": map[string]interface{}{
						"title":       "Branch",
						"type":        "string",
						"description": "Optional source Git branch name.",
					},
					"version": map[string]interface{}{
						"title":       "Version",
						"type":        "integer",
						"default":     1,
						"description": "Series version number.",
					},
					"to": map[string]interface{}{
						"title":       "To",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"description": "Shared To recipients for the series.",
					},
					"cc": map[string]interface{}{
						"title":       "Cc",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"description": "Optional shared Cc recipients for the series.",
					},
					"in_reply_to": map[string]interface{}{
						"title":       "In Reply To",
						"type":        "string",
						"description": "Optional external thread Message-ID.",
					},
					"base_commit": map[string]interface{}{
						"title":       "Base Commit",
						"type":        "string",
						"description": "Optional upstream base commit SHA.",
					},
					"replace_existing": map[string]interface{}{
						"title":       "Replace Existing",
						"type":        "boolean",
						"default":     false,
						"description": "If true and an unsent draft queue with series_key exists, replaces it cleanly.",
					},
					"messages": map[string]interface{}{
						"title": "Messages",
						"type":  "array",
						"items": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"index":           map[string]interface{}{"type": "integer"},
								"is_cover_letter": map[string]interface{}{"type": "boolean", "default": false},
								"subject":         map[string]interface{}{"type": "string"},
								"body":            map[string]interface{}{"type": "string"},
								"commit_sha":      map[string]interface{}{"type": "string"},
								"extra_to":        map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
								"extra_cc":        map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
							},
							"required": []string{"index", "subject", "body"},
						},
						"description": "Ordered array of series messages (0/N cover letter if present, followed by 1/N..N/N).",
					},
				},
				"required": []string{"series_key", "to", "messages"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "stage_patch_seriesOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "export_thread_mbox",
			"description": "Export a local email thread or patch series from Maildir/SQLite as a git-am-ready mbox file.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "export_thread_mboxArguments",
				"properties": map[string]interface{}{
					"message_id": map[string]interface{}{
						"title":       "Message Id",
						"type":        "string",
						"description": "Any Message-ID (or numeric database ID) in the target patch or series thread.",
					},
					"output_path": map[string]interface{}{
						"title":       "Output Path",
						"type":        "string",
						"description": "Optional destination path inside temp/cache directories; if omitted, writes to a temporary file.",
					},
					"patches_only": map[string]interface{}{
						"title":       "Patches Only",
						"type":        "boolean",
						"default":     true,
						"description": "Default true. Filters to patch messages ordered by [PATCH x/N] and attaches collected thread trailers.",
					},
				},
				"required": []string{"message_id"},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "export_thread_mboxOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "update_email_tags",
			"description": "Add, remove, or replace UndineD/IMAP keyword tags (e.g. '$cl_1', '$cl_2', '$cl_3', '$cl_5') on existing emails or threads without sending, moving, or deleting mail.",
			"inputSchema": map[string]interface{}{
				"type":     "object",
				"title":    "update_email_tagsArguments",
				"required": []string{"message_ids"},
				"properties": map[string]interface{}{
					"message_ids": map[string]interface{}{
						"title":       "Message Ids",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"minItems":    1,
						"maxItems":    100,
						"description": "Target Message-IDs (with or without '<...>') or numeric DB IDs.",
					},
					"add_tags": map[string]interface{}{
						"title":       "Add Tags",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"default":     []string{},
						"description": "Tags to add (e.g. ['$cl_1']). Cannot be combined with replace_tags.",
					},
					"remove_tags": map[string]interface{}{
						"title":       "Remove Tags",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"default":     []string{},
						"description": "Tags to remove (e.g. ['$cl_2', '$cl_3', '$cl_5']). Cannot be combined with replace_tags.",
					},
					"replace_tags": map[string]interface{}{
						"title": "Replace Tags",
						"anyOf": []map[string]interface{}{
							{"type": "array", "items": map[string]interface{}{"type": "string"}},
							{"type": "null"},
						},
						"default":     nil,
						"description": "If non-null, replaces the entire user-tag set on target emails. Mutually exclusive with add_tags/remove_tags.",
					},
					"scope": map[string]interface{}{
						"title":       "Scope",
						"type":        "string",
						"enum":        []string{"message", "thread"},
						"default":     "message",
						"description": "'message' updates target Message-IDs; 'thread' expands to all messages in the same thread.",
					},
					"folder": map[string]interface{}{
						"title":       "Folder",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "null"}},
						"default":     nil,
						"description": "Optional concrete folder guard (e.g. 'TODO'). Virtual folders such as 'Replies to Me' cannot be mutated directly; omit 'folder' to update ALL real folder copies sharing the target Message-ID(s).",
					},
					"dry_run": map[string]interface{}{
						"title":       "Dry Run",
						"type":        "boolean",
						"default":     false,
						"description": "If true, validates targets and returns planned before/after tag diffs without mutating state.",
					},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "update_email_tagsOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "list_tags",
			"description": "List configured UndineD color labels and known custom tags, optionally with message counts in a folder.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "list_tagsArguments",
				"properties": map[string]interface{}{
					"folder": map[string]interface{}{
						"title":       "Folder",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "null"}},
						"default":     nil,
						"description": "Optional folder name to scope usage counts (including virtual folder 'Replies to Me').",
					},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "list_tagsOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "get_user_identity",
			"description": "Return the configured user's display name and email addresses/aliases for self-authorship filtering.",
			"inputSchema": map[string]interface{}{
				"type":       "object",
				"title":      "get_user_identityArguments",
				"properties": map[string]interface{}{},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "get_user_identityOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
		{
			"name":        "list_threads",
			"description": "List email threads or patch series in a folder with series-level aggregation, tag filtering, and cursor pagination.",
			"inputSchema": map[string]interface{}{
				"type":  "object",
				"title": "list_threadsArguments",
				"properties": map[string]interface{}{
					"folder": map[string]interface{}{
						"title":       "Folder",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "null"}},
						"default":     nil,
						"description": "Folder name to filter by (e.g. 'TODO', 'INBOX', or virtual folder 'Replies to Me').",
					},
					"limit": map[string]interface{}{
						"title":   "Limit",
						"type":    "integer",
						"default": 30,
						"minimum": 1,
						"maximum": 200,
					},
					"cursor": map[string]interface{}{
						"title":       "Cursor",
						"anyOf":       []map[string]interface{}{{"type": "string"}, {"type": "null"}},
						"default":     nil,
						"description": "Opaque pagination cursor returned by the previous call.",
					},
					"exclude_from": map[string]interface{}{
						"title":       "Exclude From",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"default":     []string{},
						"description": "Email addresses to exclude by thread root author. Special value 'self' expands to configured user emails. Note: in virtual folder 'Replies to Me', every subtree root is authored by 'self', so passing ['self'] excludes all threads (omit 'self' here, or use list_recent_emails with exclude_from=['self'] to list only others' replies).",
					},
					"patches_only": map[string]interface{}{
						"title":       "Patches Only",
						"type":        "boolean",
						"default":     false,
						"description": "If true, include only threads containing at least one patch message in the target folder.",
					},
					"has_tags": map[string]interface{}{
						"title":       "Has Tags",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"default":     []string{},
						"description": "Return only threads that have at least one of these tags.",
					},
					"without_tags": map[string]interface{}{
						"title":       "Without Tags",
						"type":        "array",
						"items":       map[string]interface{}{"type": "string"},
						"default":     []string{},
						"description": "Exclude threads that already have any of these tags (e.g. ['$cl_1', '$cl_2', '$cl_3', '$cl_5'] for untriaged).",
					},
					"sort": map[string]interface{}{
						"title":   "Sort",
						"type":    "string",
						"enum":    []string{"latest_date_desc", "latest_date_asc"},
						"default": "latest_date_desc",
					},
				},
			},
			"outputSchema": map[string]interface{}{
				"type":  "object",
				"title": "list_threadsOutput",
				"properties": map[string]interface{}{
					"result": map[string]interface{}{
						"title":                "Result",
						"type":                 "object",
						"additionalProperties": true,
					},
				},
				"required": []string{"result"},
			},
		},
	}
}
