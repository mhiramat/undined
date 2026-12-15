package mailid

import (
	"reflect"
	"testing"
)

func TestCleanMsgID(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"<msg-1@kernel.org>", "msg-1@kernel.org"},
		{"  <msg-2@example.com>  ", "msg-2@example.com"},
		{"msg-3@example.com", "msg-3@example.com"},
		{"<msg-4@example.com>\r\n", "msg-4@example.com"},
		{"  ", ""},
		{"<ok@mail.gmail.com>\r\nBcc: attacker@evil.com", ""},
		{"ok@mail.gmail.com\r\nBcc:attacker@evil.com", ""},
		{"ok@mail.gmail.com\nSubject: injected", ""},
		{"<ok@mail.gmail.com\x00>", ""},
		{"<ok\x7f@mail.gmail.com>", ""},
		{"<ok\t@mail.gmail.com>", ""},
		{"<ok @mail.gmail.com>", ""},
		{"<nested<id>@mail.gmail.com>", ""},
		{"<<double@mail.gmail.com>>", ""},
	}
	for _, tc := range tests {
		if got := CleanMsgID(tc.in); got != tc.want {
			t.Errorf("CleanMsgID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if got := ExtractMsgIDs("<ok1@kernel.org> <bad\r\nid@kernel.org> <ok2\x00@kernel.org>"); !reflect.DeepEqual(got, []string{"ok1@kernel.org"}) {
		t.Errorf("ExtractMsgIDs with injection = %v, want [ok1@kernel.org]", got)
	}
}

func TestExtractMsgIDs(t *testing.T) {
	if got := ExtractMsgIDs(""); got != nil {
		t.Errorf("ExtractMsgIDs(\"\") = %v, want nil", got)
	}
	got := ExtractMsgIDs("  <id1@kernel.org> <id2@example.com> ")
	want := []string{"id1@kernel.org", "id2@example.com"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ExtractMsgIDs bracketed = %v, want %v", got, want)
	}

	gotFallback := ExtractMsgIDs("id1@kernel.org   id2@example.com")
	if !reflect.DeepEqual(gotFallback, want) {
		t.Errorf("ExtractMsgIDs fallback = %v, want %v", gotFallback, want)
	}
}

func TestQuoteFormatSplitParseAddressList(t *testing.T) {
	if got, want := QuoteDisplayName("Developer, Kernel"), `"Developer, Kernel"`; got != want {
		t.Errorf("QuoteDisplayName(%q) = %q, want %q", "Developer, Kernel", got, want)
	}
	if got, want := QuoteDisplayName("Kernel Developer"), "Kernel Developer"; got != want {
		t.Errorf("QuoteDisplayName(%q) = %q, want %q", "Kernel Developer", got, want)
	}
	if got, want := FormatAddress("Developer, Kernel", "<dev@example.com>"), `"Developer, Kernel" <dev@example.com>`; got != want {
		t.Errorf("FormatAddress(%q, %q) = %q, want %q", "Developer, Kernel", "<dev@example.com>", got, want)
	}
	if got, want := FormatAddressString("Developer, Kernel <dev@example.com>"), `"Developer, Kernel" <dev@example.com>`; got != want {
		t.Errorf("FormatAddressString(%q) = %q, want %q", "Developer, Kernel <dev@example.com>", got, want)
	}

	header := `Developer, Kernel <dev@example.com>, "Reviewer (LKML)" <rev@kernel.org>, plain@vger.kernel.org`
	parts := SplitAddressList(header)
	if len(parts) != 3 {
		t.Fatalf("SplitAddressList(%q) returned %d parts %v, want 3", header, len(parts), parts)
	}

	parsed, err := ParseAddressList(header)
	if err != nil {
		t.Fatalf("ParseAddressList(%q) failed: %v", header, err)
	}
	if len(parsed) != 3 || parsed[0].Address != "dev@example.com" || parsed[1].Name != "Reviewer (LKML)" {
		t.Errorf("ParseAddressList(%q) = %+v, want 3 entries starting with dev@example.com and Reviewer (LKML)", header, parsed)
	}
}

func TestExtractAddressesAndDecodeHeader(t *testing.T) {
	const encoded = "=?UTF-8?Q?Kernel_Developer?="
	if got, want := DecodeHeader(encoded), "Kernel Developer"; got != want {
		t.Errorf("DecodeHeader(%q) = %q, want %q", encoded, got, want)
	}

	got := ExtractAddresses(
		"Kernel Developer <DEV@example.com>",
		"dev@example.com, Reviewer <rev@kernel.org>",
	)
	want := []ExtractedAddress{
		{Name: "Kernel Developer", Address: "dev@example.com"},
		{Name: "Reviewer", Address: "rev@kernel.org"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ExtractAddresses = %+v, want %+v", got, want)
	}
}

func TestParseLocateQuery(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantKind  string
		wantDBID  int64
		wantMsgID string
		wantNorm  string
		wantExpID bool
	}{
		{
			name:     "empty",
			input:    "   ",
			wantKind: "",
		},
		{
			name:     "plain_numeric_id",
			input:    "42",
			wantKind: LocateKindID,
			wantDBID: 42,
			wantNorm: "42",
		},
		{
			name:      "hash_numeric_id",
			input:     "#108",
			wantKind:  LocateKindID,
			wantDBID:  108,
			wantNorm:  "108",
			wantExpID: true,
		},
		{
			name:      "id_prefix",
			input:     "id: 99",
			wantKind:  LocateKindID,
			wantDBID:  99,
			wantNorm:  "99",
			wantExpID: true,
		},
		{
			name:      "db_id_prefix_with_hash",
			input:     "DB_ID:#77",
			wantKind:  LocateKindID,
			wantDBID:  77,
			wantNorm:  "77",
			wantExpID: true,
		},
		{
			name:     "invalid_explicit_id",
			input:    "id:notanumber",
			wantKind: "",
		},
		{
			name:      "bare_message_id",
			input:     "20260401.abc@kernel.org",
			wantKind:  LocateKindMessageID,
			wantMsgID: "20260401.abc@kernel.org",
			wantNorm:  "20260401.abc@kernel.org",
		},
		{
			name:      "bracketed_message_id",
			input:     "<20260401.abc@kernel.org>",
			wantKind:  LocateKindMessageID,
			wantMsgID: "20260401.abc@kernel.org",
			wantNorm:  "20260401.abc@kernel.org",
		},
		{
			name:      "msgid_prefix_bracketed",
			input:     "msgid:<20260401.abc@kernel.org>",
			wantKind:  LocateKindMessageID,
			wantMsgID: "20260401.abc@kernel.org",
			wantNorm:  "20260401.abc@kernel.org",
		},
		{
			name:      "message_id_prefix",
			input:     "Message-ID: <20260401.def@example.com>",
			wantKind:  LocateKindMessageID,
			wantMsgID: "20260401.def@example.com",
			wantNorm:  "20260401.def@example.com",
		},
		{
			name:      "lore_redirect_url",
			input:     "https://lore.kernel.org/r/20260401.abc@kernel.org",
			wantKind:  LocateKindMessageID,
			wantMsgID: "20260401.abc@kernel.org",
			wantNorm:  "20260401.abc@kernel.org",
		},
		{
			name:      "lore_thread_url_fragment",
			input:     "https://lore.kernel.org/linux-trace-kernel/20260401.abc@kernel.org/T/#u",
			wantKind:  LocateKindMessageID,
			wantMsgID: "20260401.abc@kernel.org",
			wantNorm:  "20260401.abc@kernel.org",
		},
		{
			name:      "lore_percent_encoded_at",
			input:     "https://lore.kernel.org/all/20260401.abc%40kernel.org/raw",
			wantKind:  LocateKindMessageID,
			wantMsgID: "20260401.abc@kernel.org",
			wantNorm:  "20260401.abc@kernel.org",
		},
		{
			name:      "patch_msgid_link_url",
			input:     "https://patch.msgid.link/20260401.xyz@kernel.org",
			wantKind:  LocateKindMessageID,
			wantMsgID: "20260401.xyz@kernel.org",
			wantNorm:  "20260401.xyz@kernel.org",
		},
		{
			name:      "quoted_message_id",
			input:     `"<20260401.quoted@kernel.org>"`,
			wantKind:  LocateKindMessageID,
			wantMsgID: "20260401.quoted@kernel.org",
			wantNorm:  "20260401.quoted@kernel.org",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseLocateQuery(tc.input)
			if got.Kind != tc.wantKind ||
				got.DBID != tc.wantDBID ||
				got.MessageID != tc.wantMsgID ||
				got.Normalized != tc.wantNorm ||
				got.ExplicitID != tc.wantExpID {
				t.Errorf("ParseLocateQuery(%q) = %+v, want kind=%q dbid=%d msgid=%q norm=%q expID=%v",
					tc.input, got, tc.wantKind, tc.wantDBID, tc.wantMsgID, tc.wantNorm, tc.wantExpID)
			}
		})
	}
}
