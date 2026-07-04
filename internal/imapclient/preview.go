package imapclient

import (
	stdhtml "html"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	xhtml "golang.org/x/net/html"
)

var plainURLContinuationPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9./?#[\]@!$&'()*+,;=%:_~-]*$`)

var bareURLPattern = regexp.MustCompile(`https?://[^\s<>"']+`)

// maxPreviewURLRunes is the length past which a bare URL in plain text is
// collapsed to scheme://host/… — long redirect/tracking links (c.gle, list
// managers, click trackers) otherwise render as an unreadable wall of text.
const maxPreviewURLRunes = 72

// maxTelegramHrefRunes caps the URL kept in an <a href="…"> link. Telegram
// bounds the total size of message entities, and a href does not count toward
// the visible-rune budget, so a handful of long tracking URLs blow the entity
// limit (ENTITIES_TOO_LONG) even when the visible text is small. Beyond this we
// drop the link and keep the visible text as plain text.
const maxTelegramHrefRunes = 300

func stripHTML(input string) string {
	text, _ := renderHTMLPreview(input)
	return text
}

func renderHTMLPreview(input string) (previewText string, previewHTML string) {
	// Defense in depth: email HTML is untrusted and endlessly malformed. A panic
	// here would otherwise crash the whole process (an unrecovered panic in the
	// watcher goroutine takes down main), so degrade to plain text instead.
	defer func() {
		if r := recover(); r != nil {
			fallback := normalizeWhitespace(stdhtml.UnescapeString(input))
			previewText, previewHTML = fallback, stdhtml.EscapeString(fallback)
		}
	}()

	tokenizer := xhtml.NewTokenizer(strings.NewReader(input))
	// Pointers, not values: htmlLink holds a strings.Builder, which must never be
	// copied. A []htmlLink would copy the Builder when append grows the slice
	// (e.g. on nested <a> tags), panicking on the next write.
	var linkStack []*htmlLink
	items := make([]previewItem, 0, 64)

	// depth is the current element nesting level. skipFromDepth marks the depth
	// at which an ignored subtree (script/style/head or a hidden element such as
	// an email preheader) started; -1 means we are not skipping. Tracking depth
	// lets us drop the whole hidden subtree, not just its direct text.
	depth := 0
	skipFromDepth := -1

	for {
		switch tokenizer.Next() {
		case xhtml.ErrorToken:
			if tokenizer.Err() == io.EOF {
				return renderPreviewItems(items)
			}
			fallback := normalizeWhitespace(stdhtml.UnescapeString(input))
			return fallback, stdhtml.EscapeString(fallback)
		case xhtml.TextToken:
			if skipFromDepth >= 0 {
				continue
			}
			text := stdhtml.UnescapeString(tokenizer.Token().Data)
			if len(linkStack) > 0 {
				linkStack[len(linkStack)-1].text.WriteString(text)
				continue
			}
			items = appendPreviewText(items, text, "")
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			token := tokenizer.Token()
			tag := strings.ToLower(token.Data)
			void := token.Type == xhtml.SelfClosingTagToken || isVoidHTMLElement(tag)

			if skipFromDepth >= 0 {
				if !void {
					depth++
				}
				continue
			}

			if shouldSkipHTMLTag(tag) || isHiddenHTMLElement(token) {
				if !void {
					skipFromDepth = depth
					depth++
				}
				continue
			}

			switch {
			case tag == "br":
				items = appendPreviewBreak(items)
			case tag == "li":
				items = appendPreviewBreak(items)
				items = appendPreviewText(items, "- ", "")
			case isHTMLBlockTag(tag):
				items = appendPreviewBreak(items)
			}

			if tag == "a" && !void {
				linkStack = append(linkStack, &htmlLink{href: extractHTMLLink(token)})
			}

			if !void {
				depth++
			}
		case xhtml.EndTagToken:
			token := tokenizer.Token()
			tag := strings.ToLower(token.Data)
			if isVoidHTMLElement(tag) {
				continue // stray end tag for a void element carries no depth
			}
			if depth > 0 {
				depth--
			}
			if skipFromDepth >= 0 {
				if depth <= skipFromDepth {
					skipFromDepth = -1
				}
				continue
			}

			if tag == "a" && len(linkStack) > 0 {
				link := linkStack[len(linkStack)-1]
				linkStack = linkStack[:len(linkStack)-1]
				items = appendPreviewText(items, link.text.String(), link.href)
			}

			switch {
			case tag == "li":
				items = appendPreviewBreak(items)
			case isHTMLBlockTag(tag):
				items = appendPreviewBreak(items)
			}
		}
	}
}

func buildPreview(plainParts []string, htmlParts []string) (string, string) {
	plainPreview := cleanPlainText(strings.Join(plainParts, "\n\n"))
	if len(htmlParts) > 0 {
		preview, previewHTML := renderHTMLPreview(strings.Join(htmlParts, "\n\n"))
		if shouldUseHTMLPreview(preview, plainPreview) {
			return preview, previewHTML
		}
	}
	return plainPreview, stdhtml.EscapeString(plainPreview)
}

func shouldUseHTMLPreview(htmlPreview string, plainPreview string) bool {
	htmlPreview = normalizeWhitespace(htmlPreview)
	plainPreview = normalizeWhitespace(plainPreview)
	if htmlPreview == "" {
		return false
	}
	if plainPreview == "" {
		return true
	}
	htmlWords := len(strings.Fields(htmlPreview))
	plainWords := len(strings.Fields(plainPreview))
	htmlRunes := utf8.RuneCountInString(htmlPreview)
	plainRunes := utf8.RuneCountInString(plainPreview)
	if htmlWords <= 2 && plainWords >= 5 {
		return false
	}
	if htmlWords <= 3 && plainWords >= htmlWords+6 && plainRunes > htmlRunes*2 {
		return false
	}
	return true
}

func cleanPlainText(input string) string {
	replacer := strings.NewReplacer(
		"<<[", "<",
		"]>>", ">",
		"<[", "<",
		"]>", ">",
	)
	input = replacer.Replace(input)
	input = stdhtml.UnescapeString(input)
	input = stripInvisiblePreviewChars(input)
	input = unfoldPlainTextURLs(input)
	input = unwrapAngleWrappedURLs(input)
	input = shortenLongURLs(input, maxPreviewURLRunes)
	return normalizeWhitespace(input)
}

// shortenLongURLs collapses overlong bare URLs to scheme://host/… while leaving
// short, human-meaningful links intact. Trailing sentence punctuation is kept
// outside the URL so surrounding prose is not mangled.
func shortenLongURLs(input string, maxRunes int) string {
	if maxRunes <= 0 {
		return input
	}
	return bareURLPattern.ReplaceAllStringFunc(input, func(match string) string {
		trailing := ""
		for len(match) > 0 {
			last := match[len(match)-1]
			if strings.IndexByte(").,;!?", last) >= 0 {
				trailing = string(last) + trailing
				match = match[:len(match)-1]
				continue
			}
			break
		}
		if utf8.RuneCountInString(match) <= maxRunes {
			return match + trailing
		}
		parsed, err := url.Parse(match)
		if err != nil || parsed.Host == "" {
			return match + trailing
		}
		return parsed.Scheme + "://" + parsed.Host + "/…" + trailing
	})
}

func summarize(input string, max int) string {
	input = normalizeWhitespace(input)
	if input == "" {
		return "(empty body)"
	}
	runes := []rune(input)
	if len(runes) <= max {
		return input
	}
	return strings.TrimSpace(string(runes[:max])) + "..."
}

func normalizeWhitespace(input string) string {
	input = strings.ReplaceAll(input, "\r\n", "\n")
	input = strings.ReplaceAll(input, "\r", "\n")
	input = strings.ReplaceAll(input, "\u00a0", " ")
	input = stripInvisiblePreviewChars(input)

	lines := strings.Split(input, "\n")
	normalized := make([]string, 0, len(lines))
	lastBlank := true
	for _, line := range lines {
		if isImageAltPlaceholderLine(line) {
			continue
		}
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			if lastBlank {
				continue
			}
			normalized = append(normalized, "")
			lastBlank = true
			continue
		}
		normalized = append(normalized, line)
		lastBlank = false
	}

	return strings.Trim(strings.Join(normalized, "\n"), "\n")
}

func isImageAltPlaceholderLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}

	inner, quoted := unwrapQuotedLine(trimmed)
	inner = strings.TrimSpace(inner)
	if inner == "" {
		return false
	}

	fields := strings.Fields(strings.ToLower(inner))
	if len(fields) == 0 || len(fields) > 4 || len([]rune(inner)) > 40 {
		return false
	}

	hasKeyword := false
	for _, field := range fields {
		field = strings.Trim(field, `"'.,:;!?()[]{}<>-_`)
		if field == "" {
			continue
		}
		if !isImageAltToken(field) && !isSimpleWord(field) {
			return false
		}
		if isImageAltToken(field) {
			hasKeyword = true
		}
	}

	if !hasKeyword {
		return false
	}
	return quoted || len(fields) <= 2
}

func unwrapQuotedLine(value string) (string, bool) {
	if len(value) < 2 {
		return value, false
	}
	pairs := map[byte]byte{
		'"':  '"',
		'\'': '\'',
	}
	last := value[len(value)-1]
	if closing, ok := pairs[value[0]]; ok && last == closing {
		return value[1 : len(value)-1], true
	}
	return value, false
}

func isImageAltToken(value string) bool {
	switch value {
	case "logo", "image", "icon", "banner", "graphic", "illustration", "photo", "picture", "avatar", "identifier":
		return true
	default:
		return false
	}
}

func isSimpleWord(value string) bool {
	for _, r := range value {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return value != ""
}

func unfoldPlainTextURLs(input string) string {
	input = strings.ReplaceAll(input, "\r\n", "\n")
	input = strings.ReplaceAll(input, "\r", "\n")
	lines := strings.Split(input, "\n")
	merged := make([]string, 0, len(lines))

	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], " \t")
		for i+1 < len(lines) {
			prefix, remainder := splitURLContinuationPrefix(lines[i+1])
			if !shouldJoinURLLine(line, prefix) {
				break
			}
			line += prefix
			if strings.TrimSpace(remainder) == "" {
				i++
				continue
			}
			lines[i+1] = remainder
			break
		}
		merged = append(merged, line)
	}

	return strings.Join(merged, "\n")
}

func shouldJoinURLLine(current string, next string) bool {
	if next == "" || strings.ContainsAny(next, " \t") {
		return false
	}
	if !plainURLContinuationPattern.MatchString(next) {
		return false
	}
	idx := strings.LastIndex(current, "https://")
	if idx < 0 {
		idx = strings.LastIndex(current, "http://")
	}
	if idx < 0 {
		return false
	}
	tail := strings.TrimSpace(current[idx:])
	return tail != "" && !strings.Contains(tail, " ")
}

func splitURLContinuationPrefix(line string) (string, string) {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" {
		return "", line
	}
	end := 0
	for end < len(trimmed) && isURLContinuationByte(trimmed[end]) {
		end++
	}
	if end == 0 {
		return "", line
	}
	return trimmed[:end], trimmed[end:]
}

func isURLContinuationByte(value byte) bool {
	switch {
	case value >= 'a' && value <= 'z':
		return true
	case value >= 'A' && value <= 'Z':
		return true
	case value >= '0' && value <= '9':
		return true
	case strings.ContainsRune("./?#[\\]@!$&'()*+,;=%:_~-", rune(value)):
		return true
	default:
		return false
	}
}

func unwrapAngleWrappedURLs(input string) string {
	var builder strings.Builder
	for len(input) > 0 {
		start := strings.Index(input, "<http")
		if start < 0 {
			builder.WriteString(input)
			break
		}
		builder.WriteString(input[:start])
		input = input[start+1:]
		end := strings.IndexByte(input, '>')
		if end < 0 {
			builder.WriteByte('<')
			builder.WriteString(input)
			break
		}
		candidate := strings.Join(strings.Fields(input[:end]), "")
		parsed, err := url.Parse(candidate)
		if err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
			builder.WriteString(candidate)
		} else {
			builder.WriteByte('<')
			builder.WriteString(candidate)
			builder.WriteByte('>')
		}
		input = input[end+1:]
	}
	return builder.String()
}

type htmlLink struct {
	href string
	text strings.Builder
}

type previewItem struct {
	kind          previewItemKind
	text          string
	href          string
	leadingSpace  bool
	trailingSpace bool
}

type previewItemKind int

const (
	previewText previewItemKind = iota
	previewBreak
)

func appendPreviewText(items []previewItem, text string, href string) []previewItem {
	text = stripInvisiblePreviewChars(text)
	if text == "" {
		return items
	}
	items = append(items, previewItem{
		kind:          previewText,
		text:          strings.ReplaceAll(text, "\u00a0", " "),
		href:          href,
		leadingSpace:  hasLeadingWhitespace(text),
		trailingSpace: hasTrailingWhitespace(text),
	})
	return items
}

func stripInvisiblePreviewChars(input string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u00ad', '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff', '\ufffc':
			return -1
		default:
			return r
		}
	}, input)
}

func appendPreviewBreak(items []previewItem) []previewItem {
	return append(items, previewItem{kind: previewBreak})
}

func renderPreviewItems(items []previewItem) (string, string) {
	var plainBuilder strings.Builder
	var htmlBuilder strings.Builder
	pendingBreaks := 0
	pendingSpace := false
	started := false

	for _, item := range items {
		if item.kind == previewBreak {
			if started {
				pendingBreaks++
				pendingSpace = false
			}
			continue
		}

		text := strings.Join(strings.Fields(item.text), " ")
		if text == "" {
			pendingSpace = pendingSpace || item.leadingSpace || item.trailingSpace
			continue
		}
		// Collapse a long bare URL used as visible text (Telegram would otherwise
		// auto-link it into a large entity), and drop an overlong href so its URL
		// does not count against the entity budget.
		text = shortenLongURLs(text, maxPreviewURLRunes)
		href := item.href
		if utf8.RuneCountInString(href) > maxTelegramHrefRunes {
			href = ""
		}

		if started {
			switch {
			case pendingBreaks > 1:
				plainBuilder.WriteString("\n\n")
				htmlBuilder.WriteString("\n\n")
			case pendingBreaks == 1:
				plainBuilder.WriteByte('\n')
				htmlBuilder.WriteByte('\n')
			case pendingSpace || item.leadingSpace:
				plainBuilder.WriteByte(' ')
				htmlBuilder.WriteByte(' ')
			}
		}

		plainBuilder.WriteString(text)
		if href != "" {
			htmlBuilder.WriteString(`<a href="`)
			htmlBuilder.WriteString(stdhtml.EscapeString(href))
			htmlBuilder.WriteString(`">`)
			htmlBuilder.WriteString(stdhtml.EscapeString(text))
			htmlBuilder.WriteString(`</a>`)
		} else {
			htmlBuilder.WriteString(stdhtml.EscapeString(text))
		}

		started = true
		pendingBreaks = 0
		pendingSpace = item.trailingSpace
	}

	plain := plainBuilder.String()
	if plain == "" {
		return "", ""
	}
	return collapseExcessBlankLines(plain, 1), collapseExcessBlankLines(htmlBuilder.String(), 1)
}

func collapseExcessBlankLines(input string, maxBlankLines int) string {
	if maxBlankLines < 0 {
		maxBlankLines = 0
	}
	input = strings.ReplaceAll(input, "\r\n", "\n")
	input = strings.ReplaceAll(input, "\r", "\n")
	lines := strings.Split(input, "\n")
	normalized := make([]string, 0, len(lines))
	blankRun := 0

	flushBlankRun := func() {
		if blankRun == 0 || len(normalized) == 0 {
			blankRun = 0
			return
		}
		count := blankRun
		if blankRun > maxBlankLines {
			count = 1
		}
		for i := 0; i < count; i++ {
			normalized = append(normalized, "")
		}
		blankRun = 0
	}

	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			blankRun++
			continue
		}
		flushBlankRun()
		normalized = append(normalized, line)
	}

	return strings.Trim(strings.Join(normalized, "\n"), "\n")
}

func hasLeadingWhitespace(value string) bool {
	for _, r := range value {
		return r == '\u00a0' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}
	return false
}

func hasTrailingWhitespace(value string) bool {
	for i := len(value); i > 0; {
		r, _ := utf8.DecodeLastRuneInString(value[:i])
		return r == '\u00a0' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}
	return false
}

func shouldSkipHTMLTag(tag string) bool {
	switch tag {
	case "head", "meta", "link", "script", "style", "title":
		return true
	default:
		return false
	}
}

func isVoidHTMLElement(tag string) bool {
	switch tag {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
		return true
	default:
		return false
	}
}

// isHiddenHTMLElement reports whether an element is visually hidden and so its
// whole subtree should be dropped from the preview. This is what strips email
// preheaders and the invisible tracking blocks that otherwise leak into the
// text as walls of raw URLs.
func isHiddenHTMLElement(token xhtml.Token) bool {
	for _, attr := range token.Attr {
		switch strings.ToLower(attr.Key) {
		case "hidden":
			return true
		case "style":
			if styleHidesContent(attr.Val) {
				return true
			}
		}
	}
	return false
}

func styleHidesContent(style string) bool {
	decls := make(map[string]string, 8)
	for _, decl := range strings.Split(strings.ToLower(style), ";") {
		prop, value, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		decls[strings.TrimSpace(prop)] = strings.TrimSpace(value)
	}
	if decls["display"] == "none" {
		return true
	}
	switch decls["visibility"] {
	case "hidden", "collapse":
		return true
	}
	if decls["mso-hide"] == "all" {
		return true
	}
	// A zero max-height with clipped overflow is the classic preheader trick.
	// font-size:0 is deliberately *not* treated as hidden: it is also a common
	// inline-block spacing hack on wrappers whose children reset the size.
	if isZeroCSSLength(decls["max-height"]) {
		switch decls["overflow"] {
		case "hidden", "clip":
			return true
		}
		if decls["overflow-y"] == "hidden" {
			return true
		}
	}
	return false
}

func isZeroCSSLength(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	for _, unit := range []string{"px", "pt", "em", "rem", "ex", "vh", "vw", "%"} {
		if strings.HasSuffix(value, unit) {
			value = strings.TrimSpace(strings.TrimSuffix(value, unit))
			break
		}
	}
	f, err := strconv.ParseFloat(value, 64)
	return err == nil && f == 0
}

func isHTMLBlockTag(tag string) bool {
	switch tag {
	case "address", "article", "aside", "blockquote", "caption", "div", "dl", "dt", "dd", "fieldset", "figcaption", "figure", "footer", "form", "h1", "h2", "h3", "h4", "h5", "h6", "header", "hr", "main", "nav", "ol", "p", "pre", "section", "table", "tbody", "tfoot", "thead", "tr", "ul":
		return true
	default:
		return false
	}
}

func extractHTMLLink(token xhtml.Token) string {
	for _, attr := range token.Attr {
		if !strings.EqualFold(attr.Key, "href") {
			continue
		}
		value := strings.TrimSpace(stdhtml.UnescapeString(attr.Val))
		if value == "" {
			return ""
		}
		parsed, err := url.Parse(value)
		if err != nil {
			return ""
		}
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https":
			if parsed.Host == "" {
				return ""
			}
			return parsed.String()
		case "mailto":
			if parsed.Opaque == "" && parsed.Path == "" {
				return ""
			}
			return parsed.String()
		default:
			return ""
		}
	}
	return ""
}

func sameURLText(text string, href string) bool {
	text = strings.TrimSpace(text)
	href = strings.TrimSpace(href)
	if text == "" || href == "" {
		return false
	}
	if strings.EqualFold(text, href) {
		return true
	}
	return strings.EqualFold(strings.TrimRight(text, "/"), strings.TrimRight(href, "/"))
}
