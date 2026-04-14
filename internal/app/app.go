package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mailwire/internal/config"
	"mailwire/internal/imapclient"
	"mailwire/internal/log"
	"mailwire/internal/smtpclient"
	"mailwire/internal/store"
	"mailwire/internal/telegram"

	"go.uber.org/zap"
)

type App struct {
	cfg       *config.Config
	logger    *zap.Logger
	store     *store.Store
	bot       *telegram.Bot
	senders   map[string]*smtpclient.Client
	upstreams map[string]config.Upstream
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
	errCh := make(chan error, len(a.cfg.Upstreams)+1)
	var wg sync.WaitGroup

	for _, upstream := range a.cfg.Upstreams {
		if !upstream.Enabled || !upstream.IMAP.Enabled {
			continue
		}
		watcher := imapclient.New(
			upstream.Name,
			upstream.IMAP,
			resolveProxy(a.cfg.Proxy, upstream.Proxy),
			a.store,
			func(ctx context.Context, mail imapclient.Mail) error {
				return a.handleIncomingMail(ctx, upstream.Name, upstream.Telegram.ChatID, mail)
			},
			a.logger,
		)

		wg.Add(1)
		go func(w *imapclient.Watcher) {
			defer wg.Done()
			if err := w.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				errCh <- err
			}
		}(watcher)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := a.runTelegramLoop(ctx); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		wg.Wait()
		return ctx.Err()
	case err := <-errCh:
		return err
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
			a.logger.Warn("telegram polling failed", log.Error(err))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
			}
			continue
		}

		for _, update := range updates {
			offset = update.UpdateID + 1
			if err := a.store.SetTelegramOffset(offset); err != nil {
				a.logger.Warn("failed to persist telegram offset", log.Error(err))
			}
			if err := a.handleUpdate(ctx, update); err != nil {
				a.logger.Warn("telegram update handler failed", log.Error(err))
			}
		}
	}
}

func (a *App) handleUpdate(ctx context.Context, update telegram.Update) error {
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

func (a *App) handleSendCommand(ctx context.Context, chatID int64, payload string) error {
	parts := splitCommand(payload, 4)
	if len(parts) != 4 {
		return a.bot.SendMessage(ctx, chatID, "Usage: /send <account> | <to> | <subject> | <body>")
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

	return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Sent via %s to %s", account, parts[1]))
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

	sender, ok := a.senders[ref.Upstream]
	if !ok {
		return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("SMTP is not enabled for account: %s", ref.Upstream))
	}
	if strings.TrimSpace(ref.FromAddr) == "" {
		return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Reference %d has no sender address to reply to", refID))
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
		To:      []string{ref.FromAddr},
		Subject: subject,
		Text:    parts[1],
		Headers: headers,
	}
	if err := sender.Send(message); err != nil {
		return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Reply failed: %v", err))
	}

	return a.bot.SendMessage(ctx, chatID, fmt.Sprintf("Reply sent to %s via %s", ref.FromAddr, ref.Upstream))
}

func (a *App) handleIncomingMail(ctx context.Context, account string, chatID int64, mail imapclient.Mail) error {
	refID, err := a.store.SaveMailRef(store.MailRef{
		Upstream:   account,
		MessageUID: mail.UID,
		MessageID:  mail.MessageID,
		InReplyTo:  mail.InReplyTo,
		References: mail.References,
		FromAddr:   mail.FromAddr,
		FromHeader: mail.FromHeader,
		Subject:    mail.Subject,
		ReceivedAt: mail.ReceivedAt,
	})
	if err != nil {
		return err
	}

	upstream := a.upstreams[account]
	if !upstream.Telegram.NotifyNewMail || chatID == 0 {
		return nil
	}

	var builder strings.Builder
	builder.WriteString(fmt.Sprintf("[#%d] %s\n", refID, account))
	builder.WriteString(fmt.Sprintf("From: %s\n", fallback(mail.FromHeader, "-")))
	builder.WriteString(fmt.Sprintf("Subject: %s\n", fallback(mail.Subject, "(no subject)")))
	builder.WriteString(fmt.Sprintf("Date: %s\n", mail.ReceivedAt.Local().Format("2006-01-02 15:04:05")))
	if len(mail.Attachments) > 0 {
		builder.WriteString(fmt.Sprintf("Attachments: %s\n", strings.Join(mail.Attachments, ", ")))
	}
	builder.WriteString("\n")
	builder.WriteString(mail.Preview)

	return a.bot.SendMessage(ctx, chatID, builder.String())
}

func (a *App) helpText() string {
	return strings.Join([]string{
		"MailWire commands:",
		"/accounts",
		"/send <account> | <to> | <subject> | <body>",
		"/reply <ref-id> | <body>",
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
