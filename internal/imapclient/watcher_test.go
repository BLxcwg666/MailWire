package imapclient

import (
	"strings"
	"testing"
)

func TestStripHTMLPreservesOrderAndLinks(t *testing.T) {
	html := `<div><p>Hello <a href="https://example.com/path?q=1">world</a></p><p>Next line</p></div>`
	got := stripHTML(html)
	want := "Hello world\n\nNext line"
	if got != want {
		t.Fatalf("stripHTML() = %q, want %q", got, want)
	}
}

func TestStripHTMLSkipsHiddenTagsAndDuplicateURLs(t *testing.T) {
	html := `<style>.x{display:none}</style><p><a href="https://example.com/">https://example.com/</a></p><script>alert(1)</script>`
	got := stripHTML(html)
	want := "https://example.com/"
	if got != want {
		t.Fatalf("stripHTML() = %q, want %q", got, want)
	}
}

func TestStripHTMLSkipsHiddenSubtrees(t *testing.T) {
	cases := map[string]string{
		"display none":     `<div style="display:none">Preheader junk</div><p>Real body</p>`,
		"visibility":       `<span style="visibility:hidden">hidden</span><p>Real body</p>`,
		"hidden attribute": `<div hidden>hidden</div><p>Real body</p>`,
		"mso-hide":         `<div style="mso-hide:all">hidden</div><p>Real body</p>`,
		"preheader clip":   `<div style="max-height:0;overflow:hidden">hidden</div><p>Real body</p>`,
		"nested inside hidden": `<div style="display:none">Welcome to Firebase` +
			`<a href="https://c.gle/AOPyDKTv86l7AJx3rFiTFqbW">https://c.gle/AOPyDKTv86l7AJx3rFiTFqbW</a></div><p>Real body</p>`,
	}
	for name, html := range cases {
		t.Run(name, func(t *testing.T) {
			got := stripHTML(html)
			if got != "Real body" {
				t.Fatalf("stripHTML() = %q, want %q", got, "Real body")
			}
		})
	}
}

func TestStripHTMLExtractsBodyAfterVoidHeadTags(t *testing.T) {
	// <meta>/<link> are void (no end tag). A previous bug treated them as the
	// start of a skipped subtree, so the skip state never cleared and the entire
	// body was dropped — HTML-only mail (no text/plain part) arrived with an
	// empty body. Guard the full <head> + void-tag shape seen in real mail.
	html := `<!DOCTYPE html><html><head>` +
		`<meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width">` +
		`<link rel="preconnect" href="https://fonts.example">` +
		`<style>.x{color:red}</style>` +
		`<title>ignored</title></head>` +
		`<body><p>Your one time code is below.</p><p>LD0RVM</p></body></html>`
	got := stripHTML(html)
	want := "Your one time code is below.\n\nLD0RVM"
	if got != want {
		t.Fatalf("stripHTML() = %q, want %q", got, want)
	}
}

func TestStripHTMLHandlesNestedAnchors(t *testing.T) {
	// Nested <a> tags used to panic: the link stack stored strings.Builder by
	// value, so append copied a written-to Builder when the stack grew, and the
	// next write tripped its copy check. Real Google mail nests anchors, which is
	// what surfaced this. Must render without panicking.
	html := `<p><a href="https://a.example/1">Alpha<a href="https://b.example/2">Beta</a>Gamma</a></p>`
	got := stripHTML(html)
	for _, want := range []string{"Alpha", "Beta", "Gamma"} {
		if !strings.Contains(got, want) {
			t.Fatalf("stripHTML() = %q, want it to contain %q", got, want)
		}
	}
}

func TestStripHTMLDropsOverlongHref(t *testing.T) {
	// A tracking href longer than the cap must be dropped (it does not count
	// against the visible-rune budget and would otherwise blow Telegram's entity
	// limit), while the visible label survives as plain text.
	longURL := "https://c.gle/" + strings.Repeat("A", 400)
	_, gotHTML := renderHTMLPreview(`<p><a href="` + longURL + `">Get started now</a></p>`)
	if strings.Contains(gotHTML, "<a ") {
		t.Fatalf("expected overlong href to be dropped, got %q", gotHTML)
	}
	if !strings.Contains(gotHTML, "Get started now") {
		t.Fatalf("expected visible label to survive, got %q", gotHTML)
	}

	// A normal-length href is kept.
	_, keptHTML := renderHTMLPreview(`<p><a href="https://example.com/x">Link</a></p>`)
	if !strings.Contains(keptHTML, `<a href="https://example.com/x">`) {
		t.Fatalf("expected short href to be kept, got %q", keptHTML)
	}
}

func TestStripHTMLKeepsFontSizeZeroWrappers(t *testing.T) {
	// font-size:0 is a spacing hack, not a hide: children reset the size, so the
	// content must survive.
	html := `<div style="font-size:0"><span style="font-size:14px">Visible text</span></div>`
	got := stripHTML(html)
	if got != "Visible text" {
		t.Fatalf("stripHTML() = %q, want %q", got, "Visible text")
	}
}

func TestCleanPlainTextShortensLongTrackingURLs(t *testing.T) {
	longURL := "https://c.gle/AOPyDKTv86l7AJx3rFiTFqbW-9LYmBzlmkAhnPiW0q4ClpTffLADGHs0yHAiOL20HYHvOVR0x9mBSH6bx"

	// Inline within prose.
	if got, want := cleanPlainText("Welcome "+longURL+" done"), "Welcome https://c.gle/… done"; got != want {
		t.Fatalf("inline: cleanPlainText() = %q, want %q", got, want)
	}

	// Standalone line, as seen in real marketing mail (blank-line separated).
	input := "Welcome to Firebase\n\n" + longURL + "\n\nHi there"
	want := "Welcome to Firebase\n\nhttps://c.gle/…\n\nHi there"
	if got := cleanPlainText(input); got != want {
		t.Fatalf("standalone: cleanPlainText() = %q, want %q", got, want)
	}
}

func TestCleanPlainTextKeepsShortURLs(t *testing.T) {
	input := "See https://example.com/path?q=1 for details."
	got := cleanPlainText(input)
	want := "See https://example.com/path?q=1 for details."
	if got != want {
		t.Fatalf("cleanPlainText() = %q, want %q", got, want)
	}
}

func TestBuildPreviewPrefersHTMLWhenAvailable(t *testing.T) {
	plain := []string{"Click here: <https://example.com/very/long\npath?q=1>"}
	html := []string{`<p><a href="https://example.com/very/long/path?q=1">点这里</a> 查看详情</p>`}
	gotText, gotHTML := buildPreview(plain, html)
	wantText := "点这里 查看详情"
	wantHTML := `<a href="https://example.com/very/long/path?q=1">点这里</a> 查看详情`
	if gotText != wantText {
		t.Fatalf("buildPreview() text = %q, want %q", gotText, wantText)
	}
	if gotHTML != wantHTML {
		t.Fatalf("buildPreview() html = %q, want %q", gotHTML, wantHTML)
	}
}

func TestBuildPreviewFallsBackToPlainWhenHTMLIsThin(t *testing.T) {
	plain := []string{"Your verification code is 123456 and expires in 10 minutes."}
	html := []string{`<div><a href="https://example.com/verify">Verify</a></div>`}
	gotText, gotHTML := buildPreview(plain, html)
	if gotText != "Your verification code is 123456 and expires in 10 minutes." {
		t.Fatalf("buildPreview() text = %q", gotText)
	}
	if gotHTML != "Your verification code is 123456 and expires in 10 minutes." {
		t.Fatalf("buildPreview() html = %q", gotHTML)
	}
}

func TestCleanPlainTextUnwrapsWrappedURLs(t *testing.T) {
	input := "请访问 <<[https://example.com/path?\nfoo=1&bar=2]>> 获取详情"
	got := cleanPlainText(input)
	want := "请访问 https://example.com/path?foo=1&bar=2 获取详情"
	if got != want {
		t.Fatalf("cleanPlainText() = %q, want %q", got, want)
	}
}

func TestCleanPlainTextUnescapesHTMLEntities(t *testing.T) {
	input := "Here&#39;s a plan &amp; details"
	got := cleanPlainText(input)
	want := "Here's a plan & details"
	if got != want {
		t.Fatalf("cleanPlainText() = %q, want %q", got, want)
	}
}

func TestStripHTMLUnescapesEntities(t *testing.T) {
	html := `<p>Here&#39;s a plan &amp; details</p>`
	got := stripHTML(html)
	want := "Here's a plan & details"
	if got != want {
		t.Fatalf("stripHTML() = %q, want %q", got, want)
	}
}

func TestNormalizeWhitespaceFiltersImageAltPlaceholderLines(t *testing.T) {
	input := strings.Join([]string{
		`"Oracle Logo"`,
		`"Identifier Logo"`,
		`"image"`,
		"OCI Arm Computing",
	}, "\n\n")
	got := normalizeWhitespace(input)
	want := "OCI Arm Computing"
	if got != want {
		t.Fatalf("normalizeWhitespace() = %q, want %q", got, want)
	}
}

func TestNormalizeWhitespaceStripsInvisiblePreviewChars(t *testing.T) {
	input := "Top\n\u200b\u200d\ufffc\nBottom"
	got := normalizeWhitespace(input)
	want := "Top\n\nBottom"
	if got != want {
		t.Fatalf("normalizeWhitespace() = %q, want %q", got, want)
	}
}

func TestCollapseExcessBlankLines(t *testing.T) {
	input := "first\n\n\n\n\nsecond"
	got := collapseExcessBlankLines(input, 1)
	want := "first\n\nsecond"
	if got != want {
		t.Fatalf("collapseExcessBlankLines() = %q, want %q", got, want)
	}
}
