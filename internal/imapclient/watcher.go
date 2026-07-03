package imapclient

import (
	"context"
	"crypto/tls"
	"fmt"
	stdhtml "html"
	"io"
	"sort"
	"strings"
	"time"

	"mailwire/internal/config"
	"mailwire/internal/netx"
	"mailwire/internal/store"

	"github.com/emersion/go-imap"
	idle "github.com/emersion/go-imap-idle"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"go.uber.org/zap"
)

const (
	// imapIOTimeout bounds every non-IDLE command (login, select, search,
	// fetch). Without it a half-dead TCP connection makes those reads block
	// forever. IDLE itself must run with no deadline, so it is toggled off
	// around the idle command.
	imapIOTimeout = 60 * time.Second
	// idleShutdownGrace is how long we wait for a stopped IDLE to return before
	// force-closing the socket to unblock it.
	idleShutdownGrace = 5 * time.Second
)

type Mail struct {
	UID         uint32
	MessageID   string
	InReplyTo   string
	ReplyToAddr string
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
	clientConn.Timeout = imapIOTimeout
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
		// IDLE is a long-lived command: it must run without an I/O deadline,
		// otherwise the client aborts it after imapIOTimeout.
		clientConn.Timeout = 0

		idleStop := make(chan struct{})
		idleResult := make(chan error, 1)
		go func() {
			idleResult <- idler.Idle(idleStop)
		}()

		restartTimer := time.NewTimer(restartAfter)
		shouldSync := false
		idleReturned := false
		var idleErr error

		stopped := false
		stopIdle := func() {
			if !stopped {
				close(idleStop)
				stopped = true
			}
		}

		waiting := true
		for waiting {
			select {
			case <-ctx.Done():
				stopIdle()
				restartTimer.Stop()
				// Bound the wait: on a dead connection idle would never return,
				// which used to wedge shutdown (Ctrl+C did nothing).
				w.awaitIdle(clientConn, idleResult)
				return ctx.Err()
			case update := <-updates:
				if isMailboxChange(update) {
					shouldSync = true
					stopIdle()
					waiting = false
				}
			case err := <-idleResult:
				// idle returned on its own; this only happens on a connection
				// error, since we close idleStop everywhere else.
				idleReturned = true
				idleErr = err
				restartTimer.Stop()
				waiting = false
			case <-restartTimer.C:
				stopIdle()
				waiting = false
			}
		}
		restartTimer.Stop()

		if !idleReturned {
			idleErr = w.awaitIdle(clientConn, idleResult)
		}
		if idleErr != nil {
			return fmt.Errorf("imap idle failed: %w", idleErr)
		}

		// Restore the deadline for the fetch/search performed by the sync.
		clientConn.Timeout = imapIOTimeout
		if shouldSync {
			if err := w.syncNewMessages(ctx, clientConn); err != nil {
				return err
			}
		}
	}
}

// awaitIdle collects the result of a stopped IDLE. If the idle goroutine does
// not return within idleShutdownGrace (its read is stuck on a dead socket),
// the connection is force-closed so the read fails and the goroutine exits.
func (w *Watcher) awaitIdle(clientConn *client.Client, idleResult <-chan error) error {
	select {
	case err := <-idleResult:
		return err
	case <-time.After(idleShutdownGrace):
		_ = clientConn.Terminate()
		return <-idleResult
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
			return fmt.Errorf("handle startup mail uid %d: %w", uid, err)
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
			return fmt.Errorf("handle new mail uid %d: %w", uid, err)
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
	if addrs, err := reader.Header.AddressList("Reply-To"); err == nil && len(addrs) > 0 {
		mail.ReplyToAddr = addrs[0].Address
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
			case "", "text/plain":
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
