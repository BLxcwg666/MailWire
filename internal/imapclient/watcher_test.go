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
