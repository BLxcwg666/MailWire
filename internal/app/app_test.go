package app

import (
	"strings"
	"testing"
)

func TestFormatSenderParts(t *testing.T) {
	tests := []struct {
		name       string
		fromHeader string
		fromAddr   string
		wantName   string
		wantAddr   string
	}{
		{
			name:       "name and address",
			fromHeader: "Alice Example <alice@example.com>",
			fromAddr:   "alice@example.com",
			wantName:   "Alice Example",
			wantAddr:   "alice@example.com",
		},
		{
			name:       "address only",
			fromHeader: "bob@example.com",
			fromAddr:   "bob@example.com",
			wantName:   "bob@example.com",
			wantAddr:   "bob@example.com",
		},
		{
			name:       "header fallback",
			fromHeader: "Notifications Team",
			fromAddr:   "notify@example.com",
			wantName:   "Notifications Team",
			wantAddr:   "notify@example.com",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotAddr := formatSenderParts(tc.fromHeader, tc.fromAddr)
			if gotName != tc.wantName || gotAddr != tc.wantAddr {
				t.Fatalf("formatSenderParts() = (%q, %q), want (%q, %q)", gotName, gotAddr, tc.wantName, tc.wantAddr)
			}
		})
	}
}

func TestCollapseTelegramHTMLLines(t *testing.T) {
	input := strings.Join([]string{
		"<b>line1</b>",
		"line2",
		`<a href="https://example.com">line3</a>`,
		"line4",
	}, "\n")

	got, truncated := collapseTelegramHTMLLines(input, 3)
	want := strings.Join([]string{
		"<b>line1</b>",
		"line2",
		`<a href="https://example.com">line3</a>`,
	}, "\n")
	if !truncated {
		t.Fatal("collapseTelegramHTMLLines() should report truncation")
	}
	if got != want {
		t.Fatalf("collapseTelegramHTMLLines() = %q, want %q", got, want)
	}
}

func TestRenderMailNotificationHTMLOrder(t *testing.T) {
	got := renderMailNotificationHTML("Gmail", "Alice Example <alice@example.com>", "alice@example.com", "Subject", "Body", nil)
	wantParts := []string{
		"🎯 <b>Gmail</b>",
		"✉️ <b>Alice Example</b> <i>&lt;alice@example.com&gt;</i>",
		"Subject",
		"Body",
	}
	last := -1
	for _, part := range wantParts {
		idx := strings.Index(got, part)
		if idx < 0 {
			t.Fatalf("renderMailNotificationHTML() missing %q in %q", part, got)
		}
		if idx <= last {
			t.Fatalf("renderMailNotificationHTML() order incorrect for %q in %q", part, got)
		}
		last = idx
	}
}

func TestRenderCollapsedMailNotificationHTMLCountsHeaderLines(t *testing.T) {
	body := strings.Join([]string{
		"body1",
		"body2",
		"body3",
		"body4",
	}, "\n")

	got, truncated := renderCollapsedMailNotificationHTML("Gmail", "Alice Example <alice@example.com>", "alice@example.com", "Subject", body, nil, 5)
	if !truncated {
		t.Fatal("renderCollapsedMailNotificationHTML() should report truncation")
	}
	if strings.Contains(got, "body2") {
		t.Fatalf("renderCollapsedMailNotificationHTML() should count header lines in limit, got %q", got)
	}
	wantParts := []string{
		"🎯 <b>Gmail</b>",
		"✉️ <b>Alice Example</b> <i>&lt;alice@example.com&gt;</i>",
		"Subject",
		"body1",
	}
	for _, part := range wantParts {
		if !strings.Contains(got, part) {
			t.Fatalf("renderCollapsedMailNotificationHTML() missing %q in %q", part, got)
		}
	}
}

func TestRenderMailNotificationHTMLShowsAttachmentSummary(t *testing.T) {
	got := renderMailNotificationHTML("Gmail", "Alice Example <alice@example.com>", "alice@example.com", "Subject", "Body", []string{"one.pdf", "two.png", "three.txt", "four.zip"})
	if !strings.Contains(got, "📎 one.pdf, two.png, three.txt, +1 more") {
		t.Fatalf("renderMailNotificationHTML() attachment summary missing, got %q", got)
	}
}

func TestTruncateTelegramHTMLVisibleRunesPreservesMarkup(t *testing.T) {
	got, truncated := truncateTelegramHTMLVisibleRunes("<b>hello world</b>", 8)
	if !truncated {
		t.Fatal("truncateTelegramHTMLVisibleRunes() should report truncation")
	}
	if got != "<b>hello...</b>" {
		t.Fatalf("truncateTelegramHTMLVisibleRunes() = %q, want %q", got, "<b>hello...</b>")
	}
}

func TestSplitTelegramHTMLVisibleRunesIntoTwoMessages(t *testing.T) {
	parts, truncated := splitTelegramHTMLVisibleRunes("<b>abcdefghij</b>", 6, 2)
	if truncated {
		t.Fatal("splitTelegramHTMLVisibleRunes() should not truncate")
	}
	if len(parts) != 2 {
		t.Fatalf("len(parts) = %d, want 2", len(parts))
	}
	if parts[0] != "<b>abcdef</b>" {
		t.Fatalf("parts[0] = %q", parts[0])
	}
	if parts[1] != "<b>ghij</b>" {
		t.Fatalf("parts[1] = %q", parts[1])
	}
}

func TestSplitTelegramHTMLVisibleRunesTruncatesLastPart(t *testing.T) {
	parts, truncated := splitTelegramHTMLVisibleRunes("<i>abcdefghijklmnop</i>", 5, 2)
	if !truncated {
		t.Fatal("splitTelegramHTMLVisibleRunes() should report truncation")
	}
	if len(parts) != 2 {
		t.Fatalf("len(parts) = %d, want 2", len(parts))
	}
	if parts[1] != "<i>fg...</i>" {
		t.Fatalf("parts[1] = %q, want %q", parts[1], "<i>fg...</i>")
	}
}

func TestSplitArgs(t *testing.T) {
	got, err := splitArgs(`Gmail user@example.com "hello world" 'body with spaces'`)
	if err != nil {
		t.Fatalf("splitArgs() error = %v", err)
	}
	want := []string{"Gmail", "user@example.com", "hello world", "body with spaces"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("splitArgs() = %q, want %q", got, want)
	}
}

func TestSplitArgsRejectsUnterminatedQuote(t *testing.T) {
	_, err := splitArgs(`Gmail user@example.com "oops`)
	if err == nil {
		t.Fatal("splitArgs() should fail on unterminated quote")
	}
}
