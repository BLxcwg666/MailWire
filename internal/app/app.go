package app

import (
	"context"
	"errors"
	"fmt"
	stdhtml "html"
	stdmail "net/mail"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"mailwire/internal/config"
	"mailwire/internal/imapclient"
	"mailwire/internal/log"
	"mailwire/internal/smtpclient"
	"mailwire/internal/store"
	"mailwire/internal/telegram"

	"go.uber.org/zap"
	xhtml "golang.org/x/net/html"
)

const (
	previewCollapsedLines      = 10
	expandMailCallbackPrefix   = "mail:expand:"
	collapseMailCallbackPrefix = "mail:collapse:"
	maxTelegramVisibleRunes    = 3500
	maxSubjectRunes            = 160
	maxAttachmentSummaryRunes  = 200
	maxAttachmentNameRunes     = 48
	maxAttachmentNamesShown    = 3
	telegramSendAttempts       = 3
	telegramSendBackoff        = 2 * time.Second
)

type App struct {
	cfg       *config.Config
	logger    *zap.Logger
	store     *store.Store
	bot       *telegram.Bot
	senders   map[string]*smtpclient.Client
	upstreams map[string]config.Upstream
	startedAt time.Time
}

func New(cfg *config.Config, logger *zap.Logger) (*App, error) {
	stateStore, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		return nil, err
	}

	app := &App{
		cfg:       cfg,
		logger:    logger,
		store:     stateStore,
		bot:       telegram.New(cfg.Telegram.BotToken, cfg.Telegram.AllowedChatIDs, logger),
		senders:   make(map[string]*smtpclient.Client),
		upstreams: make(map[string]config.Upstream, len(cfg.Upstreams)),
	}

	startedAt, err := stateStore.GetOrInitFirstStartupTime(time.Now())
	if err != nil {
		stateStore.Close()
		return nil, err
	}
	app.startedAt = startedAt

	for _, upstream := range cfg.Upstreams {
		app.upstreams[upstream.Name] = upstream
		if upstream.Enabled && upstream.SMTP.Enabled {
			app.senders[upstream.Name] = smtpclient.New(upstream.Name, upstream.SMTP, resolveProxy(cfg.Proxy, upstream.Proxy), logger)
		}
	}

	return app, nil
}

func (a *App) Close() error {
	if a.store == nil {
		return nil
	}
	return a.store.Close()
}

func (a *App) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, len(a.cfg.Upstreams)+1)
	var wg sync.WaitGroup
	reportError := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	for _, upstream := range a.cfg.Upstreams {
		if !upstream.Enabled || !upstream.IMAP.Enabled {
			continue
		}
		watcher := imapclient.New(
			upstream.Name,
			upstream.IMAP,
			resolveProxy(a.cfg.Proxy, upstream.Proxy),
			a.startedAt,
			a.store,
			func(ctx context.Context, mail imapclient.Mail) error {
				return a.handleIncomingMail(ctx, upstream.Name, upstream.Telegram.ChatID, mail)
			},
			a.logger,
		)

		wg.Add(1)
		go func(w *imapclient.Watcher) {
			defer wg.Done()
			if err := w.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				reportError(err)
			}
		}(watcher)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := a.runTelegramLoop(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			reportError(err)
		}
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-ctx.Done():
		cancel()
		<-done
		return ctx.Err()
	case err := <-errCh:
		cancel()
		<-done
		return err
	case <-done:
		return nil
	}
}

func (a *App) runTelegramLoop(ctx context.Context) error {
	offset, err := a.store.GetTelegramOffset()
	if err != nil {
		return err
	}

	timeout := a.cfg.Telegram.PollTimeout.Value()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		updates, err := a.bot.GetUpdates(ctx, offset, timeout)
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return ctx.Err()
			}
			a.logger.Warn("telegram polling failed", log.Error(err))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
			}
			continue
		}

		for _, update := range updates {
			if err := a.handleUpdate(ctx, update); err != nil {
				return fmt.Errorf("handle telegram update %d: %w", update.UpdateID, err)
			}
			offset = update.UpdateID + 1
			if err := a.store.SetTelegramOffset(offset); err != nil {
				return fmt.Errorf("persist telegram offset %d: %w", offset, err)
			}
		}
	}
}

func (a *App) handleUpdate(ctx context.Context, update telegram.Update) error {
	if update.CallbackQuery != nil {
		return a.handleCallbackQuery(ctx, update.CallbackQuery)
	}
	if update.Message == nil {
		return nil
	}
	chatID := update.Message.Chat.ID
	if !a.bot.IsAllowed(chatID) {
		a.logger.Warn("ignored telegram message from unauthorized chat", log.Int64("chat_id", chatID))
		return nil
	}

	text := strings.TrimSpace(update.Message.Text)
	if text == "" {
		return nil
	}
	if update.Message.ReplyToMessage != nil && !strings.HasPrefix(text, "/") {
		return a.handleTelegramReplyMessage(ctx, chatID, update.Message)
	}

	switch {
	case text == "/start" || text == "/help":
		return a.bot.SendMessage(ctx, chatID, a.helpText())
	case text == "/accounts":
		return a.bot.SendMessage(ctx, chatID, a.accountsText())
	case strings.HasPrefix(text, "/send "):
		return a.handleSendCommand(ctx, chatID, strings.TrimSpace(strings.TrimPrefix(text, "/send ")))
	case strings.HasPrefix(text, "/reply "):
		return a.handleReplyCommand(ctx, chatID, strings.TrimSpace(strings.TrimPrefix(text, "/reply ")))
	default:
		return a.bot.SendMessage(ctx, chatID, a.helpText())
	}
}

func (a *App) handleCallbackQuery(ctx context.Context, query *telegram.CallbackQuery) error {
	if query == nil || query.Message == nil {
		return nil
	}
	chatID := query.Message.Chat.ID
	if !a.bot.IsAllowed(chatID) {
		a.logger.Warn("ignored telegram callback from unauthorized chat", log.Int64("chat_id", chatID))
		return nil
	}

	var err error
	switch {
	case strings.HasPrefix(query.Data, expandMailCallbackPrefix):
		err = a.handleExpandMailCallback(ctx, chatID, query.Message.MessageID, strings.TrimPrefix(query.Data, expandMailCallbackPrefix))
	case strings.HasPrefix(query.Data, collapseMailCallbackPrefix):
		err = a.handleCollapseMailCallback(ctx, chatID, query.Message.MessageID, strings.TrimPrefix(query.Data, collapseMailCallbackPrefix))
	default:
		return a.bot.AnswerCallbackQuery(ctx, query.ID, "Invalid action")
	}

	answer := ""
	if err != nil {
		answer = "Action failed"
	}
	if answerErr := a.bot.AnswerCallbackQuery(ctx, query.ID, answer); answerErr != nil {
		return answerErr
	}
	if err != nil {
		a.logger.Warn("telegram callback handler failed", log.Error(err), log.Int64("chat_id", chatID))
	}
	return nil
}

func (a *App) handleExpandMailCallback(ctx context.Context, chatID int64, messageID int64, rawID string) error {
	ref, refID, err := a.loadMailRefFromCallback(rawID)
	if err != nil {
		return err
	}
	parts, _ := renderExpandedMailNotificationHTMLParts(ref.Upstream, ref.FromHeader, ref.FromAddr, ref.Subject, ref.PreviewHTML, ref.Attachments)
	if len(parts) == 0 {
		return fmt.Errorf("expanded mail content is empty")
	}

	extraMessageID, err := a.store.GetExpandedTelegramMessage(chatID, messageID)
	if err != nil {
		return err
	}
	if len(parts) > 1 {
		extraMessageID, err = a.upsertExpandedMessage(ctx, chatID, messageID, refID, extraMessageID, parts[1])
		if err != nil {
			return err
		}
	} else if err := a.deleteExpandedMessage(ctx, chatID, messageID, extraMessageID); err != nil {
		return err
	}

	collapseCB := fmt.Sprintf("%s%d", collapseMailCallbackPrefix, refID)
	return a.sendHTMLWithLengthFallback(parts[0], func(html string) error {
		return a.bot.EditHTMLMessageWithButton(ctx, chatID, messageID, html, "↑ Less", collapseCB)
	})
}

func (a *App) handleCollapseMailCallback(ctx context.Context, chatID int64, messageID int64, rawID string) error {
	ref, refID, err := a.loadMailRefFromCallback(rawID)
	if err != nil {
		return err
	}
	extraMessageID, err := a.store.GetExpandedTelegramMessage(chatID, messageID)
	if err != nil {
		return err
	}
	if err := a.deleteExpandedMessage(ctx, chatID, messageID, extraMessageID); err != nil {
		return err
	}
	html, truncated := renderCollapsedMailNotificationHTML(ref.Upstream, ref.FromHeader, ref.FromAddr, ref.Subject, ref.PreviewHTML, ref.Attachments, previewCollapsedLines)
	if truncated {
		return a.bot.EditHTMLMessageWithButton(ctx, chatID, messageID, html, "↓ More", fmt.Sprintf("%s%d", expandMailCallbackPrefix, refID))
	}
	return a.bot.EditHTMLMessage(ctx, chatID, messageID, html)
}

func (a *App) upsertExpandedMessage(ctx context.Context, chatID int64, primaryMessageID int64, refID int64, extraMessageID int64, html string) (int64, error) {
	if extraMessageID > 0 {
		if err := a.sendHTMLWithLengthFallback(html, func(h string) error {
			return a.bot.EditHTMLMessage(ctx, chatID, extraMessageID, h)
		}); err == nil {
			return extraMessageID, nil
		}
		if err := a.store.DeleteTelegramMessageRef(chatID, extraMessageID); err != nil {
			a.logger.Warn("failed to remove stale expanded telegram message ref", log.Error(err), log.Int64("chat_id", chatID))
		}
		if err := a.store.ClearExpandedTelegramMessage(chatID, primaryMessageID); err != nil {
			return 0, err
		}
		extraMessageID = 0
	}

	var sent telegram.Message
	err := a.sendHTMLWithLengthFallback(html, func(h string) error {
		var e error
		sent, e = a.bot.SendHTMLMessageResult(ctx, chatID, h)
		return e
	})
	if err != nil {
		return 0, err
	}
	if err := a.store.SaveTelegramMessageRef(chatID, sent.MessageID, refID); err != nil {
		return 0, err
	}
	if err := a.store.SetExpandedTelegramMessage(chatID, primaryMessageID, sent.MessageID); err != nil {
		return 0, err
	}
	return sent.MessageID, nil
}

func (a *App) deleteExpandedMessage(ctx context.Context, chatID int64, primaryMessageID int64, extraMessageID int64) error {
	if extraMessageID == 0 {
		return a.store.ClearExpandedTelegramMessage(chatID, primaryMessageID)
	}
	if err := a.bot.DeleteMessage(ctx, chatID, extraMessageID); err != nil && !isIgnorableTelegramDeleteError(err) {
		return err
	}
	if err := a.store.DeleteTelegramMessageRef(chatID, extraMessageID); err != nil {
		return err
	}
	return a.store.ClearExpandedTelegramMessage(chatID, primaryMessageID)
}

// telegramLengthFallbackBudgets are the progressively smaller visible-rune
// limits tried when Telegram rejects a message as too long. Shrinking the
// visible text also drops trailing links, cutting the entity payload.
var telegramLengthFallbackBudgets = []int{2400, 1600, 900, 400}

func isTelegramTooLongError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	return strings.Contains(msg, "TOO_LONG") || strings.Contains(msg, "TOO LONG")
}

// sendHTMLWithLengthFallback runs op(html); if Telegram rejects it as too long
// (MESSAGE_TOO_LONG or ENTITIES_TOO_LONG — the latter from oversized link
// entities that never counted against the visible-rune budget), it re-truncates
// to smaller budgets and retries so the expand never dead-ends on an error.
func (a *App) sendHTMLWithLengthFallback(html string, op func(string) error) error {
	err := op(html)
	if !isTelegramTooLongError(err) {
		return err
	}
	for _, budget := range telegramLengthFallbackBudgets {
		truncated, _ := truncateTelegramHTMLVisibleRunes(html, budget)
		if strings.TrimSpace(truncated) == "" {
			continue
		}
		a.logger.Warn("telegram message too long, retrying with a shorter body", log.Error(err), log.Int64("visible_budget", int64(budget)))
		err = op(truncated)
		if !isTelegramTooLongError(err) {
			return err
		}
	}
	return err
}

func isIgnorableTelegramDeleteError(err error) bool {
	if err == nil {
		return false
	}
	raw := strings.ToLower(err.Error())
	return strings.Contains(raw, "message to delete not found") || strings.Contains(raw, "message can't be deleted")
}

func (a *App) handleSendCommand(ctx context.Context, chatID int64, payload string) error {
	parts, err := splitArgs(payload)
	if err != nil {
		return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Invalid command: %v", err))
	}
	if len(parts) != 4 {
		return a.bot.SendMessage(ctx, chatID, "Usage: /send <account> <to> <subject> <body>")
	}

	account := parts[0]
	sender, ok := a.senders[account]
	if !ok {
		return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Unknown or smtp-disabled account: %s", account))
	}

	message := smtpclient.Message{
		To:      []string{parts[1]},
		Subject: parts[2],
		Text:    parts[3],
	}
	if err := sender.Send(message); err != nil {
		return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Send failed: %v", err))
	}

	if err := a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Sent via %s to %s", account, parts[1])); err != nil {
		a.logger.Warn("failed to send telegram confirmation for /send", log.Error(err), log.Int64("chat_id", chatID), log.String("account", account))
	}
	return nil
}

func (a *App) handleTelegramReplyMessage(ctx context.Context, chatID int64, message *telegram.Message) error {
	if message == nil || message.ReplyToMessage == nil {
		return nil
	}
	body := strings.TrimSpace(message.Text)
	if body == "" {
		return nil
	}

	ref, err := a.store.GetMailRefByTelegramMessage(chatID, message.ReplyToMessage.MessageID)
	if err != nil {
		return a.bot.SendMessage(ctx, chatID, "This message is not replyable")
	}
	return a.sendReply(ctx, chatID, ref, body)
}

func (a *App) handleReplyCommand(ctx context.Context, chatID int64, payload string) error {
	parts := splitCommand(payload, 2)
	if len(parts) != 2 {
		return a.bot.SendMessage(ctx, chatID, "Usage: /reply <ref-id> | <body>")
	}

	refID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return a.bot.SendMessage(ctx, chatID, "Reply id must be a number")
	}

	ref, err := a.store.GetMailRef(refID)
	if err != nil {
		return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Unknown mail reference: %d", refID))
	}
	return a.sendReply(ctx, chatID, ref, parts[1])
}

func (a *App) sendReply(ctx context.Context, chatID int64, ref store.MailRef, body string) error {
	sender, ok := a.senders[ref.Upstream]
	if !ok {
		return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("SMTP is not enabled for account: %s", ref.Upstream))
	}
	replyToAddr := strings.TrimSpace(ref.ReplyToAddr)
	if replyToAddr == "" {
		replyToAddr = strings.TrimSpace(ref.FromAddr)
	}
	if replyToAddr == "" {
		return a.bot.SendMessage(ctx, chatID, "This mail has no reply target address")
	}

	headers := make(map[string]string)
	if ref.MessageID != "" {
		headers["In-Reply-To"] = ref.MessageID
		references := append([]string{}, ref.References...)
		references = append(references, ref.MessageID)
		headers["References"] = strings.Join(uniqueStrings(references), " ")
	}

	subject := ref.Subject
	if !strings.HasPrefix(strings.ToLower(subject), "re:") {
		subject = "Re: " + subject
	}

	message := smtpclient.Message{
		To:      []string{replyToAddr},
		Subject: subject,
		Text:    body,
		Headers: headers,
	}
	if err := sender.Send(message); err != nil {
		return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Reply failed: %v", err))
	}

	if err := a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Reply sent to %s via %s", replyToAddr, ref.Upstream)); err != nil {
		a.logger.Warn("failed to send telegram confirmation for /reply", log.Error(err), log.Int64("chat_id", chatID), log.String("account", ref.Upstream))
	}
	return nil
}

func (a *App) handleIncomingMail(ctx context.Context, account string, chatID int64, mail imapclient.Mail) error {
	refID, _, err := a.store.SaveMailRef(store.MailRef{
		Upstream:    account,
		MessageUID:  mail.UID,
		MessageID:   mail.MessageID,
		InReplyTo:   mail.InReplyTo,
		ReplyToAddr: mail.ReplyToAddr,
		Attachments: mail.Attachments,
		References:  mail.References,
		FromAddr:    mail.FromAddr,
		FromHeader:  mail.FromHeader,
		Subject:     mail.Subject,
		Preview:     mail.Preview,
		PreviewHTML: mail.PreviewHTML,
		ReceivedAt:  mail.ReceivedAt,
	})
	if err != nil {
		return err
	}

	upstream := a.upstreams[account]
	if !upstream.Telegram.NotifyNewMail || chatID == 0 {
		return nil
	}

	notified, err := a.store.IsMailRefNotified(refID)
	if err != nil {
		return err
	}
	if notified {
		return nil
	}

	html, truncated := renderCollapsedMailNotificationHTML(account, mail.FromHeader, mail.FromAddr, mail.Subject, mail.PreviewHTML, mail.Attachments, previewCollapsedLines)
	sent, err := a.deliverMailNotification(ctx, chatID, html, truncated, refID)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return err
		}
		// A Telegram failure must not wedge the IMAP session: otherwise a network
		// outage — or a single message Telegram keeps rejecting — makes the
		// watcher tear down and re-fetch the same UID forever. Log and advance.
		a.logger.Error("failed to deliver mail notification to telegram, skipping",
			log.Error(err), log.Int64("chat_id", chatID), log.String("account", account), log.Uint32("uid", mail.UID))
		return nil
	}
	if err := a.store.MarkMailRefNotified(refID); err != nil {
		return err
	}
	if err := a.store.SaveTelegramMessageRef(chatID, sent.MessageID, refID); err != nil {
		a.logger.Warn("failed to persist telegram message mapping", log.Error(err), log.Int64("chat_id", chatID), log.String("account", account))
	}
	return nil
}

// deliverMailNotification sends the notification to Telegram, retrying transient
// failures with a short backoff. It returns the last error if every attempt fails.
func (a *App) deliverMailNotification(ctx context.Context, chatID int64, html string, truncated bool, refID int64) (telegram.Message, error) {
	send := func() (telegram.Message, error) {
		if truncated {
			return a.bot.SendHTMLMessageWithButtonResult(ctx, chatID, html, "↓ More", fmt.Sprintf("%s%d", expandMailCallbackPrefix, refID))
		}
		return a.bot.SendHTMLMessageResult(ctx, chatID, html)
	}

	var lastErr error
	for attempt := 1; attempt <= telegramSendAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return telegram.Message{}, ctx.Err()
			case <-time.After(time.Duration(attempt-1) * telegramSendBackoff):
			}
		}
		sent, err := send()
		if err == nil {
			return sent, nil
		}
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return telegram.Message{}, err
		}
		lastErr = err
		a.logger.Warn("telegram send failed, retrying",
			log.Error(err), log.Int64("chat_id", chatID), log.Int64("attempt", int64(attempt)))
	}
	return telegram.Message{}, lastErr
}

func (a *App) helpText() string {
	return strings.Join([]string{
		"MailWire commands:",
		"/accounts",
		"/send <account> <to> <subject> <body>",
		"Reply to a mail notification to send an email reply",
		"Quote subject/body when they contain spaces",
	}, "\n")
}

func (a *App) accountsText() string {
	names := make([]string, 0, len(a.upstreams))
	for name := range a.upstreams {
		names = append(names, name)
	}
	sort.Strings(names)

	lines := []string{"Accounts:"}
	for _, name := range names {
		upstream := a.upstreams[name]
		status := []string{}
		if upstream.IMAP.Enabled {
			status = append(status, "imap")
		}
		if upstream.SMTP.Enabled {
			status = append(status, "smtp")
		}
		if !upstream.Enabled {
			status = append(status, "disabled")
		}
		lines = append(lines, fmt.Sprintf("- %s [%s]", name, strings.Join(status, ",")))
	}
	return strings.Join(lines, "\n")
}

func resolveProxy(global config.ProxyConfig, local config.ProxyConfig) *config.SOCKS5 {
	if local.SOCKS5 != nil {
		return local.SOCKS5
	}
	return global.SOCKS5
}

func splitCommand(input string, count int) []string {
	parts := strings.SplitN(input, "|", count)
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func splitArgs(input string) ([]string, error) {
	var args []string
	var current strings.Builder
	var quote rune
	escaped := false

	flush := func() {
		if current.Len() == 0 {
			return
		}
		args = append(args, current.String())
		current.Reset()
	}

	for _, r := range input {
		switch {
		case escaped:
			current.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				current.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			flush()
		default:
			current.WriteRune(r)
		}
	}
	if escaped {
		return nil, fmt.Errorf("unfinished escape")
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote")
	}
	flush()
	return args, nil
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func fallback(value string, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func formatSenderParts(fromHeader string, fromAddr string) (string, string) {
	fromHeader = strings.TrimSpace(fromHeader)
	fromAddr = strings.TrimSpace(fromAddr)

	if fromHeader != "" {
		if addr, err := stdmail.ParseAddress(fromHeader); err == nil {
			name := strings.TrimSpace(addr.Name)
			email := strings.TrimSpace(addr.Address)
			if name == "" {
				name = fallback(email, fromHeader)
			}
			if email == "" {
				email = fromAddr
			}
			return name, email
		}
	}

	if fromAddr != "" {
		if trimmed := strings.TrimSpace(strings.TrimSuffix(fromHeader, "<"+fromAddr+">")); trimmed != "" {
			return trimmed, fromAddr
		}
		return fromAddr, fromAddr
	}

	return fallback(fromHeader, "-"), ""
}

func renderMailNotificationHTML(account string, fromHeader string, fromAddr string, subject string, bodyHTML string, attachments []string) string {
	truncated, _ := truncateTelegramHTMLVisibleRunes(renderMailNotificationHTMLRaw(account, fromHeader, fromAddr, subject, bodyHTML, attachments), maxTelegramVisibleRunes)
	return truncated
}

func renderMailNotificationHTMLRaw(account string, fromHeader string, fromAddr string, subject string, bodyHTML string, attachments []string) string {
	var builder strings.Builder
	builder.WriteString("🎯 <b>")
	builder.WriteString(stdhtml.EscapeString(account))
	builder.WriteString("</b>\n")

	senderName, senderAddr := formatSenderParts(fromHeader, fromAddr)
	builder.WriteString("✉️ <b>")
	builder.WriteString(stdhtml.EscapeString(senderName))
	builder.WriteString("</b>")
	if senderAddr != "" {
		builder.WriteString(" <i>&lt;")
		builder.WriteString(stdhtml.EscapeString(senderAddr))
		builder.WriteString("&gt;</i>")
	}

	builder.WriteString("\n")
	builder.WriteString(stdhtml.EscapeString(truncateRunes(fallback(subject, "(no subject)"), maxSubjectRunes)))
	if attachmentSummary := formatAttachmentSummary(attachments); attachmentSummary != "" {
		builder.WriteString("\n📎 ")
		builder.WriteString(stdhtml.EscapeString(attachmentSummary))
	}
	if strings.TrimSpace(bodyHTML) != "" {
		builder.WriteString("\n\n")
		builder.WriteString(bodyHTML)
	}
	return builder.String()
}

func renderCollapsedMailNotificationHTML(account string, fromHeader string, fromAddr string, subject string, bodyHTML string, attachments []string, maxLines int) (string, bool) {
	fullHTML := renderMailNotificationHTMLRaw(account, fromHeader, fromAddr, subject, bodyHTML, attachments)
	collapsedHTML, truncated := collapseTelegramHTMLLines(fullHTML, maxLines)
	collapsedHTML, overflow := truncateTelegramHTMLVisibleRunes(collapsedHTML, maxTelegramVisibleRunes)
	return collapsedHTML, truncated || overflow
}

func renderExpandedMailNotificationHTMLParts(account string, fromHeader string, fromAddr string, subject string, bodyHTML string, attachments []string) ([]string, bool) {
	fullHTML := renderMailNotificationHTMLRaw(account, fromHeader, fromAddr, subject, bodyHTML, attachments)
	return splitTelegramHTMLVisibleRunes(fullHTML, maxTelegramVisibleRunes, 2)
}

func truncateTelegramHTMLVisibleRunes(input string, maxVisibleRunes int) (string, bool) {
	if maxVisibleRunes <= 0 || strings.TrimSpace(input) == "" {
		return "", strings.TrimSpace(input) != ""
	}
	if telegramHTMLVisibleRuneCount(input) <= maxVisibleRunes {
		return input, false
	}
	visibleLimit := maxVisibleRunes
	suffix := ""
	if maxVisibleRunes > 3 {
		visibleLimit = maxVisibleRunes - 3
		suffix = "..."
	}

	tokenizer := xhtml.NewTokenizer(strings.NewReader(input))
	var builder strings.Builder
	visibleRunes := 0
	openTags := make([]string, 0, 8)

	closeOpenTags := func() {
		for i := len(openTags) - 1; i >= 0; i-- {
			builder.WriteString("</")
			builder.WriteString(openTags[i])
			builder.WriteString(">")
		}
	}
	finish := func(truncated bool) (string, bool) {
		closeOpenTags()
		return strings.Trim(builder.String(), "\n"), truncated
	}

	for {
		switch tokenizer.Next() {
		case xhtml.ErrorToken:
			return finish(false)
		case xhtml.TextToken:
			text := tokenizer.Token().Data
			for _, r := range text {
				if visibleRunes >= visibleLimit {
					if suffix != "" {
						builder.WriteString(stdhtml.EscapeString(suffix))
					}
					return finish(true)
				}
				builder.WriteString(stdhtml.EscapeString(string(r)))
				visibleRunes++
			}
		case xhtml.StartTagToken:
			token := tokenizer.Token()
			builder.WriteString(token.String())
			if !isTelegramHTMLVoidTag(token.Data) {
				openTags = append(openTags, strings.ToLower(token.Data))
			}
		case xhtml.EndTagToken:
			token := tokenizer.Token()
			builder.WriteString(token.String())
			tag := strings.ToLower(token.Data)
			if len(openTags) > 0 && openTags[len(openTags)-1] == tag {
				openTags = openTags[:len(openTags)-1]
				continue
			}
			for i := len(openTags) - 1; i >= 0; i-- {
				if openTags[i] == tag {
					openTags = append(openTags[:i], openTags[i+1:]...)
					break
				}
			}
		case xhtml.SelfClosingTagToken:
			builder.WriteString(tokenizer.Token().String())
		}
	}
}

func telegramHTMLVisibleRuneCount(input string) int {
	tokenizer := xhtml.NewTokenizer(strings.NewReader(input))
	count := 0
	for {
		switch tokenizer.Next() {
		case xhtml.ErrorToken:
			return count
		case xhtml.TextToken:
			count += utf8.RuneCountInString(tokenizer.Token().Data)
		}
	}
}

type telegramOpenTag struct {
	name  string
	start string
}

func splitTelegramHTMLVisibleRunes(input string, maxVisibleRunes int, maxParts int) ([]string, bool) {
	if maxVisibleRunes <= 0 || maxParts <= 0 || strings.TrimSpace(input) == "" {
		return nil, strings.TrimSpace(input) != ""
	}
	totalVisibleRunes := telegramHTMLVisibleRuneCount(input)
	if totalVisibleRunes <= maxVisibleRunes {
		return []string{input}, false
	}

	truncated := totalVisibleRunes > maxVisibleRunes*maxParts
	limits := make([]int, maxParts)
	for i := range limits {
		limits[i] = maxVisibleRunes
	}
	if truncated && limits[maxParts-1] > 3 {
		limits[maxParts-1] -= 3
	}

	tokenizer := xhtml.NewTokenizer(strings.NewReader(input))
	builders := make([]strings.Builder, maxParts)
	started := make([]bool, maxParts)
	parts := make([]string, 0, maxParts)
	openTags := make([]telegramOpenTag, 0, 8)
	currentPart := 0
	visibleRunes := 0

	ensurePrefix := func(index int) {
		if started[index] {
			return
		}
		for _, tag := range openTags {
			builders[index].WriteString(tag.start)
		}
		started[index] = true
	}
	closeWithOpenTags := func(index int) {
		for i := len(openTags) - 1; i >= 0; i-- {
			builders[index].WriteString("</")
			builders[index].WriteString(openTags[i].name)
			builders[index].WriteString(">")
		}
	}
	flushCurrentPart := func() {
		if currentPart >= len(builders) {
			return
		}
		closeWithOpenTags(currentPart)
		part := strings.Trim(builders[currentPart].String(), "\n")
		if part != "" {
			parts = append(parts, part)
		}
	}
	advancePart := func() bool {
		flushCurrentPart()
		currentPart++
		visibleRunes = 0
		return currentPart < maxParts
	}
	finishTruncated := func() ([]string, bool) {
		if truncated {
			ensurePrefix(currentPart)
			builders[currentPart].WriteString(stdhtml.EscapeString("..."))
		}
		flushCurrentPart()
		return parts, truncated
	}

	for {
		switch tokenizer.Next() {
		case xhtml.ErrorToken:
			flushCurrentPart()
			return parts, false
		case xhtml.TextToken:
			text := tokenizer.Token().Data
			for _, r := range text {
				if visibleRunes >= limits[currentPart] {
					if currentPart == maxParts-1 {
						return finishTruncated()
					}
					if !advancePart() {
						return finishTruncated()
					}
				}
				ensurePrefix(currentPart)
				builders[currentPart].WriteString(stdhtml.EscapeString(string(r)))
				visibleRunes++
			}
		case xhtml.StartTagToken:
			token := tokenizer.Token()
			ensurePrefix(currentPart)
			builders[currentPart].WriteString(token.String())
			if !isTelegramHTMLVoidTag(token.Data) {
				openTags = append(openTags, telegramOpenTag{name: strings.ToLower(token.Data), start: token.String()})
			}
		case xhtml.EndTagToken:
			token := tokenizer.Token()
			ensurePrefix(currentPart)
			builders[currentPart].WriteString(token.String())
			tag := strings.ToLower(token.Data)
			if len(openTags) > 0 && openTags[len(openTags)-1].name == tag {
				openTags = openTags[:len(openTags)-1]
				continue
			}
			for i := len(openTags) - 1; i >= 0; i-- {
				if openTags[i].name == tag {
					openTags = append(openTags[:i], openTags[i+1:]...)
					break
				}
			}
		case xhtml.SelfClosingTagToken:
			ensurePrefix(currentPart)
			builders[currentPart].WriteString(tokenizer.Token().String())
		}
	}
}

func truncateRunes(value string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(strings.TrimSpace(value))
	if len(runes) <= max {
		return string(runes)
	}
	if max <= 3 {
		return string(runes[:max])
	}
	return strings.TrimSpace(string(runes[:max-3])) + "..."
}

func formatAttachmentSummary(attachments []string) string {
	if len(attachments) == 0 {
		return ""
	}
	parts := make([]string, 0, maxAttachmentNamesShown+1)
	for i, attachment := range attachments {
		if i >= maxAttachmentNamesShown {
			break
		}
		attachment = truncateRunes(strings.TrimSpace(attachment), maxAttachmentNameRunes)
		if attachment != "" {
			parts = append(parts, attachment)
		}
	}
	if extra := len(attachments) - len(parts); extra > 0 {
		parts = append(parts, fmt.Sprintf("+%d more", extra))
	}
	return truncateRunes(strings.Join(parts, ", "), maxAttachmentSummaryRunes)
}

func collapseTelegramHTMLLines(input string, maxLines int) (string, bool) {
	if maxLines <= 0 || strings.TrimSpace(input) == "" {
		return "", strings.TrimSpace(input) != ""
	}

	tokenizer := xhtml.NewTokenizer(strings.NewReader(input))
	var builder strings.Builder
	lines := 1
	openTags := make([]string, 0, 8)
	truncated := false

	closeOpenTags := func() {
		for i := len(openTags) - 1; i >= 0; i-- {
			builder.WriteString("</")
			builder.WriteString(openTags[i])
			builder.WriteString(">")
		}
	}

	for {
		typeToken := tokenizer.Next()
		switch typeToken {
		case xhtml.ErrorToken:
			closeOpenTags()
			return strings.Trim(builder.String(), "\n"), truncated
		case xhtml.TextToken:
			text := tokenizer.Token().Data
			for _, r := range text {
				if r == '\n' {
					if lines >= maxLines {
						truncated = true
						closeOpenTags()
						return strings.Trim(builder.String(), "\n"), true
					}
					builder.WriteRune(r)
					lines++
					continue
				}
				builder.WriteString(stdhtml.EscapeString(string(r)))
			}
		case xhtml.StartTagToken:
			token := tokenizer.Token()
			builder.WriteString(token.String())
			if !isTelegramHTMLVoidTag(token.Data) {
				openTags = append(openTags, strings.ToLower(token.Data))
			}
		case xhtml.EndTagToken:
			token := tokenizer.Token()
			builder.WriteString(token.String())
			tag := strings.ToLower(token.Data)
			if len(openTags) > 0 && openTags[len(openTags)-1] == tag {
				openTags = openTags[:len(openTags)-1]
				continue
			}
			for i := len(openTags) - 1; i >= 0; i-- {
				if openTags[i] == tag {
					openTags = append(openTags[:i], openTags[i+1:]...)
					break
				}
			}
		case xhtml.SelfClosingTagToken:
			builder.WriteString(tokenizer.Token().String())
		}
	}
}

func isTelegramHTMLVoidTag(tag string) bool {
	switch strings.ToLower(tag) {
	case "br":
		return true
	default:
		return false
	}
}

func (a *App) loadMailRefFromCallback(rawID string) (store.MailRef, int64, error) {
	refID, err := strconv.ParseInt(strings.TrimSpace(rawID), 10, 64)
	if err != nil {
		return store.MailRef{}, 0, fmt.Errorf("parse mail callback id %q: %w", rawID, err)
	}
	ref, err := a.store.GetMailRef(refID)
	if err != nil {
		return store.MailRef{}, 0, fmt.Errorf("load mail ref %d: %w", refID, err)
	}
	return ref, refID, nil
}
