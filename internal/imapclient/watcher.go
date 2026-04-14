package imapclient

import (
	"context"
	"crypto/tls"
	"fmt"
	stdhtml "html"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"mailwire/internal/config"
	"mailwire/internal/netx"
	"mailwire/internal/store"

	"github.com/emersion/go-imap"
	idle "github.com/emersion/go-imap-idle"
	"github.com/emersion/go-imap/client"
	message "github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"go.uber.org/zap"
	xhtml "golang.org/x/net/html"
)

var plainURLContinuationPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9./?#[\]@!$&'()*+,;=%:_~-]*$`)

type Mail struct {
	UID         uint32
	MessageID   string
	InReplyTo   string
	References  []string
	FromHeader  string
	FromAddr    string
	Subject     string
	ReceivedAt  time.Time
	Preview     string
	PreviewHTML string
	Attachments []string
}

type Handler func(context.Context, Mail) error

type Watcher struct {
	name         string
	cfg          config.IMAPConfig
	proxy        *config.SOCKS5
	startedAfter time.Time
	store        *store.Store
	onMail       Handler
	logger       *zap.Logger
}

func New(name string, cfg config.IMAPConfig, proxy *config.SOCKS5, startedAfter time.Time, st *store.Store, onMail Handler, logger *zap.Logger) *Watcher {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Watcher{
		name:         name,
		cfg:          cfg,
		proxy:        proxy,
		startedAfter: startedAfter.UTC(),
		store:        st,
		onMail:       onMail,
		logger:       logger.Named("imap").With(zap.String("account", name)),
	}
}

func (w *Watcher) Run(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := w.runSession(ctx); err != nil && ctx.Err() == nil {
			w.logger.Warn("imap session ended", zap.Error(err))
		}

		wait := w.cfg.ReconnectDelay.Value()
		if wait <= 0 {
			wait = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (w *Watcher) runSession(ctx context.Context) error {
	clientConn, err := w.connect()
	if err != nil {
		return err
	}
	defer clientConn.Logout() //nolint:errcheck

	updates := make(chan client.Update, 32)
	clientConn.Updates = updates

	if err := clientConn.Login(w.cfg.User, w.cfg.Pass); err != nil {
		return fmt.Errorf("imap login failed: %w", err)
	}
	mailbox, err := clientConn.Select(w.cfg.Folder, false)
	if err != nil {
		return fmt.Errorf("imap select %s failed: %w", w.cfg.Folder, err)
	}

	w.logger.Info("imap connected", zap.String("folder", w.cfg.Folder))
	if err := w.syncStartupMessages(ctx, clientConn, mailbox); err != nil {
		return err
	}

	idler := idle.NewClient(clientConn)
	restartAfter := w.cfg.IdleRestart.Value()
	if restartAfter <= 0 {
		restartAfter = 25 * time.Minute
	}

	for {
		idleStop := make(chan struct{})
		idleResult := make(chan error, 1)
		go func() {
			idleResult <- idler.Idle(idleStop)
		}()

		restartTimer := time.NewTimer(restartAfter)
		shouldSync := false
		idleFinished := false
		var idleErr error

		loopDone := false
		for !loopDone {
			select {
			case <-ctx.Done():
				close(idleStop)
				if !restartTimer.Stop() {
					<-restartTimer.C
				}
				<-idleResult
				return ctx.Err()
			case update := <-updates:
				if update == nil {
					continue
				}
				shouldSync = shouldSync || isMailboxChange(update)
				if shouldSync {
					close(idleStop)
					loopDone = true
				}
			case err := <-idleResult:
				idleFinished = true
				idleErr = err
				if !restartTimer.Stop() {
					<-restartTimer.C
				}
				if err != nil {
					return fmt.Errorf("imap idle failed: %w", err)
				}
				if shouldSync {
					if err := w.syncNewMessages(ctx, clientConn); err != nil {
						return err
					}
				}
				loopDone = true
			case <-restartTimer.C:
				close(idleStop)
				loopDone = true
			}
		}

		if !restartTimer.Stop() {
			select {
			case <-restartTimer.C:
			default:
			}
		}

		if !idleFinished {
			idleErr = <-idleResult
			idleFinished = true
		}
		if idleErr != nil {
			return fmt.Errorf("imap idle failed: %w", idleErr)
		}

		if shouldSync {
			if err := w.syncNewMessages(ctx, clientConn); err != nil {
				return err
			}
		}
	}
}

func (w *Watcher) connect() (*client.Client, error) {
	dialer, err := netx.NewDialer(w.proxy)
	if err != nil {
		return nil, err
	}
	addr := fmt.Sprintf("%s:%d", w.cfg.Host, w.cfg.Port)
	if w.cfg.Secure {
		return client.DialWithDialerTLS(dialer, addr, &tls.Config{ServerName: w.cfg.Host, MinVersion: tls.VersionTLS12})
	}

	conn, err := client.DialWithDialer(dialer, addr)
	if err != nil {
		return nil, err
	}
	supportsStartTLS, err := conn.Support("STARTTLS")
	if err != nil {
		_ = conn.Logout()
		return nil, err
	}
	if !supportsStartTLS {
		return conn, nil
	}
	if err := conn.StartTLS(&tls.Config{ServerName: w.cfg.Host, MinVersion: tls.VersionTLS12}); err != nil {
		_ = conn.Logout()
		return nil, err
	}
	return conn, nil
}

func (w *Watcher) syncStartupMessages(ctx context.Context, c *client.Client, mailbox *imap.MailboxStatus) error {
	lastUID, err := w.store.GetLastUID(w.name)
	if err != nil {
		return err
	}

	maxUID, err := mailboxMaxUID(c, mailbox)
	if err != nil {
		return err
	}
	if maxUID <= lastUID {
		return nil
	}

	criteria := imap.NewSearchCriteria()
	criteria.Uid = new(imap.SeqSet)
	criteria.Uid.AddRange(lastUID+1, maxUID)
	criteria.WithoutFlags = []string{imap.SeenFlag}
	if !w.startedAfter.IsZero() {
		criteria.Since = w.startedAfter
	}

	uids, err := c.UidSearch(criteria)
	if err != nil {
		return fmt.Errorf("imap startup unread uid search failed: %w", err)
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })

	for _, uid := range uids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		mail, err := w.fetchMail(c, uid)
		if err != nil {
			return err
		}
		if !w.startedAfter.IsZero() && mail.ReceivedAt.Before(w.startedAfter) {
			continue
		}
		if err := w.onMail(ctx, mail); err != nil {
			w.logger.Warn("mail handler failed", zap.Uint32("uid", uid), zap.Error(err))
		}
	}

	if err := w.store.SetLastUID(w.name, maxUID); err != nil {
		return err
	}
	return nil
}

func (w *Watcher) syncNewMessages(ctx context.Context, c *client.Client) error {
	lastUID, err := w.store.GetLastUID(w.name)
	if err != nil {
		return err
	}

	criteria := imap.NewSearchCriteria()
	criteria.Uid = new(imap.SeqSet)
	criteria.Uid.AddRange(lastUID+1, 0)

	uids, err := c.UidSearch(criteria)
	if err != nil {
		return fmt.Errorf("imap uid search failed: %w", err)
	}
	if len(uids) == 0 {
		return nil
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })

	for _, uid := range uids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		mail, err := w.fetchMail(c, uid)
		if err != nil {
			return err
		}
		if err := w.onMail(ctx, mail); err != nil {
			w.logger.Warn("mail handler failed", zap.Uint32("uid", uid), zap.Error(err))
		}
		if err := w.store.SetLastUID(w.name, uid); err != nil {
			return err
		}
	}

	return nil
}

func mailboxMaxUID(c *client.Client, mailbox *imap.MailboxStatus) (uint32, error) {
	if mailbox != nil && mailbox.UidNext > 0 {
		return mailbox.UidNext - 1, nil
	}

	criteria := imap.NewSearchCriteria()
	criteria.Uid = new(imap.SeqSet)
	criteria.Uid.AddRange(1, 0)
	uids, err := c.UidSearch(criteria)
	if err != nil {
		return 0, fmt.Errorf("imap max uid search failed: %w", err)
	}
	var maxUID uint32
	for _, uid := range uids {
		if uid > maxUID {
			maxUID = uid
		}
	}
	return maxUID, nil
}

func (w *Watcher) fetchMail(c *client.Client, uid uint32) (Mail, error) {
	seqSet := new(imap.SeqSet)
	seqSet.AddNum(uid)
	bodySection := &imap.BodySectionName{Peek: true}
	items := []imap.FetchItem{imap.FetchEnvelope, imap.FetchUid, imap.FetchInternalDate, bodySection.FetchItem()}
	messageCh := make(chan *imap.Message, 1)

	err := c.UidFetch(seqSet, items, messageCh)
	if err != nil {
		return Mail{}, fmt.Errorf("imap uid fetch %d failed: %w", uid, err)
	}

	msg := <-messageCh
	if msg == nil {
		return Mail{}, fmt.Errorf("imap uid fetch %d returned no message", uid)
	}

	mail := Mail{UID: uid, ReceivedAt: msg.InternalDate}
	if msg.Envelope != nil {
		mail.Subject = msg.Envelope.Subject
		mail.FromHeader, mail.FromAddr = formatEnvelopeAddress(msg.Envelope.From)
		if !msg.Envelope.Date.IsZero() {
			mail.ReceivedAt = msg.Envelope.Date
		}
	}

	body := msg.GetBody(bodySection)
	if body == nil {
		return mail, nil
	}

	reader, err := gomail.CreateReader(body)
	if err != nil {
		if reader == nil || !message.IsUnknownCharset(err) {
			return mail, fmt.Errorf("parse mail body for uid %d: %w", uid, err)
		}
		w.logger.Warn("mail body has unsupported charset, continuing with partial decode", zap.Uint32("uid", uid), zap.Error(err))
	}

	if subject, err := reader.Header.Subject(); err == nil && subject != "" {
		mail.Subject = subject
	}
	if messageID, err := reader.Header.MessageID(); err == nil {
		mail.MessageID = messageID
	}
	if refs, err := reader.Header.MsgIDList("In-Reply-To"); err == nil && len(refs) > 0 {
		mail.InReplyTo = refs[0]
	}
	if refs, err := reader.Header.MsgIDList("References"); err == nil && len(refs) > 0 {
		mail.References = refs
	}
	if addrs, err := reader.Header.AddressList("From"); err == nil && len(addrs) > 0 {
		mail.FromHeader = formatAddressList(addrs)
		mail.FromAddr = addrs[0].Address
	}
	if date, err := reader.Header.Date(); err == nil {
		mail.ReceivedAt = date
	}

	var plainParts []string
	var htmlParts []string
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			if part == nil || !message.IsUnknownCharset(err) {
				return mail, fmt.Errorf("read mail part for uid %d: %w", uid, err)
			}
			w.logger.Warn("mail part has unsupported charset, continuing with partial decode", zap.Uint32("uid", uid), zap.Error(err))
		}

		switch header := part.Header.(type) {
		case *gomail.InlineHeader:
			data, err := io.ReadAll(part.Body)
			if err != nil {
				return mail, fmt.Errorf("read inline part for uid %d: %w", uid, err)
			}
			contentType, _, _ := header.ContentType()
			switch strings.ToLower(contentType) {
			case "text/html":
				htmlParts = append(htmlParts, string(data))
			default:
				plainParts = append(plainParts, string(data))
			}
		case *gomail.AttachmentHeader:
			filename, err := header.Filename()
			if err == nil && strings.TrimSpace(filename) != "" {
				mail.Attachments = append(mail.Attachments, filename)
			}
		}
	}

	preview, previewHTML := buildPreview(plainParts, htmlParts)
	mail.Preview = preview
	if previewHTML != "" {
		mail.PreviewHTML = previewHTML
	} else {
		mail.PreviewHTML = stdhtml.EscapeString(preview)
	}
	return mail, nil
}

func isMailboxChange(update client.Update) bool {
	switch update.(type) {
	case *client.MailboxUpdate, *client.MessageUpdate:
		return true
	default:
		return false
	}
}

func formatEnvelopeAddress(addrs []*imap.Address) (string, string) {
	if len(addrs) == 0 {
		return "-", ""
	}
	addr := addrs[0]
	email := addr.MailboxName + "@" + addr.HostName
	name := strings.TrimSpace(addr.PersonalName)
	if name == "" {
		return email, email
	}
	return fmt.Sprintf("%s <%s>", name, email), email
}

func formatAddressList(addrs []*gomail.Address) string {
	parts := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		if addr == nil {
			continue
		}
		if addr.Name != "" {
			parts = append(parts, fmt.Sprintf("%s <%s>", addr.Name, addr.Address))
		} else {
			parts = append(parts, addr.Address)
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

func stripHTML(input string) string {
	text, _ := renderHTMLPreview(input)
	return text
}

func renderHTMLPreview(input string) (string, string) {
	tokenizer := xhtml.NewTokenizer(strings.NewReader(input))
	var linkStack []htmlLink
	skipDepth := 0
	items := make([]previewItem, 0, 64)

	for {
		switch tokenizer.Next() {
		case xhtml.ErrorToken:
			if tokenizer.Err() == io.EOF {
				return renderPreviewItems(items)
			}
			fallback := normalizeWhitespace(stdhtml.UnescapeString(input))
			return fallback, stdhtml.EscapeString(fallback)
		case xhtml.TextToken:
			if skipDepth > 0 {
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

			if shouldSkipHTMLTag(tag) {
				if token.Type == xhtml.StartTagToken {
					skipDepth++
				}
				continue
			}
			if skipDepth > 0 {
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

			if tag == "a" {
				linkStack = append(linkStack, htmlLink{href: extractHTMLLink(token)})
			}
		case xhtml.EndTagToken:
			token := tokenizer.Token()
			tag := strings.ToLower(token.Data)

			if shouldSkipHTMLTag(tag) {
				if skipDepth > 0 {
					skipDepth--
				}
				continue
			}
			if skipDepth > 0 {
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
	if len(htmlParts) > 0 {
		preview, previewHTML := renderHTMLPreview(strings.Join(htmlParts, "\n\n"))
		if preview != "" {
			return preview, previewHTML
		}
	}
	preview := cleanPlainText(strings.Join(plainParts, "\n\n"))
	return preview, stdhtml.EscapeString(preview)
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
	return normalizeWhitespace(input)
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
		if item.href != "" {
			htmlBuilder.WriteString(`<a href="`)
			htmlBuilder.WriteString(stdhtml.EscapeString(item.href))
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
