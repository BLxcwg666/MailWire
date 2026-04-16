package smtpclient

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"mime"
	"net"
	stdmail "net/mail"
	"net/smtp"
	"sort"
	"strings"
	"time"

	"mailwire/internal/config"
	"mailwire/internal/netx"

	"go.uber.org/zap"
)

type Message struct {
	To      []string
	Subject string
	Text    string
	Headers map[string]string
}

type Client struct {
	account string
	cfg     config.SMTPConfig
	proxy   *config.SOCKS5
	logger  *zap.Logger
}

func New(account string, cfg config.SMTPConfig, proxy *config.SOCKS5, logger *zap.Logger) *Client {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Client{
		account: account,
		cfg:     cfg,
		proxy:   proxy,
		logger:  logger.Named("smtp").With(zap.String("account", account)),
	}
}

func (c *Client) Send(msg Message) error {
	if !c.cfg.Enabled {
		return fmt.Errorf("smtp is disabled for account %q", c.account)
	}

	host := strings.TrimSpace(c.cfg.Host)
	if host == "" {
		return fmt.Errorf("smtp host is required")
	}
	port := c.cfg.Port
	if port == 0 {
		if c.cfg.Secure {
			port = 465
		} else {
			port = 587
		}
	}

	fromHeader := strings.TrimSpace(c.cfg.From)
	if fromHeader == "" {
		fromHeader = strings.TrimSpace(c.cfg.User)
	}
	if fromHeader == "" {
		return fmt.Errorf("smtp from address is required")
	}

	recipients := normalizeRecipients(msg.To)
	if len(recipients) == 0 {
		return fmt.Errorf("at least one recipient is required")
	}

	addr := fmt.Sprintf("%s:%d", host, port)
	body := buildMessageBytes(fromHeader, recipients, msg, c.cfg.ReplyTo)
	conn, err := c.dial(addr, host)
	if err != nil {
		return c.friendlyError(err, host, port)
	}

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return c.friendlyError(err, host, port)
	}
	defer client.Close()

	if !c.cfg.Secure {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
				return c.friendlyError(err, host, port)
			}
		}
	}

	if strings.TrimSpace(c.cfg.User) != "" {
		if ok, _ := client.Extension("AUTH"); !ok {
			return fmt.Errorf("smtp server does not advertise AUTH")
		}
		auth := smtp.PlainAuth("", c.cfg.User, c.cfg.Pass, host)
		if err := client.Auth(auth); err != nil {
			return c.friendlyError(err, host, port)
		}
	}

	if err := client.Mail(envelopeAddress(fromHeader)); err != nil {
		return c.friendlyError(err, host, port)
	}
	for _, recipient := range recipients {
		if err := client.Rcpt(recipient); err != nil {
			return c.friendlyError(err, host, port)
		}
	}

	wc, err := client.Data()
	if err != nil {
		return c.friendlyError(err, host, port)
	}
	if _, err := wc.Write(body); err != nil {
		_ = wc.Close()
		return c.friendlyError(err, host, port)
	}
	if err := wc.Close(); err != nil {
		return c.friendlyError(err, host, port)
	}
	if err := client.Quit(); err != nil {
		return c.friendlyError(err, host, port)
	}

	c.logger.Info("smtp message sent", zap.Strings("to", recipients), zap.String("subject", msg.Subject))
	return nil
}

func (c *Client) dial(addr, host string) (net.Conn, error) {
	dialer, err := netx.NewDialer(c.proxy)
	if err != nil {
		return nil, err
	}
	conn, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	if !c.cfg.Secure {
		return conn, nil
	}
	tlsConn := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	if err := tlsConn.Handshake(); err != nil {
		conn.Close()
		return nil, err
	}
	return tlsConn, nil
}

func buildMessageBytes(from string, to []string, msg Message, replyTo string) []byte {
	var body bytes.Buffer
	writeHeader := func(key, value string) {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
			return
		}
		body.WriteString(fmt.Sprintf("%s: %s\r\n", key, value))
	}

	writeHeader("MIME-Version", "1.0")
	writeHeader("From", formatAddressHeader(from))
	writeHeader("To", formatAddressListHeader(to))
	writeHeader("Subject", encodeHeaderValue(msg.Subject))
	writeHeader("Date", time.Now().Format(time.RFC1123Z))
	if replyTo != "" {
		writeHeader("Reply-To", formatAddressHeader(replyTo))
	}
	headerKeys := make([]string, 0, len(msg.Headers))
	for key := range msg.Headers {
		headerKeys = append(headerKeys, key)
	}
	sort.Strings(headerKeys)
	for _, key := range headerKeys {
		writeHeader(key, encodeHeaderValue(msg.Headers[key]))
	}
	writeHeader("Content-Type", "text/plain; charset=UTF-8")
	writeHeader("Content-Transfer-Encoding", "8bit")
	body.WriteString("\r\n")
	body.WriteString(msg.Text)
	return body.Bytes()
}

func formatAddressHeader(raw string) string {
	raw = sanitizeHeaderValue(raw)
	if raw == "" {
		return ""
	}
	if addr, err := stdmail.ParseAddress(raw); err == nil {
		return addr.String()
	}
	return raw
}

func formatAddressListHeader(values []string) string {
	formatted := make([]string, 0, len(values))
	for _, value := range values {
		if headerValue := formatAddressHeader(value); headerValue != "" {
			formatted = append(formatted, headerValue)
		}
	}
	return strings.Join(formatted, ", ")
}

func encodeHeaderValue(value string) string {
	value = sanitizeHeaderValue(value)
	if value == "" {
		return ""
	}
	if isASCIIHeaderValue(value) {
		return value
	}
	return mime.QEncoding.Encode("utf-8", value)
}

func sanitizeHeaderValue(value string) string {
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return strings.Join(strings.Fields(value), " ")
}

func isASCIIHeaderValue(value string) bool {
	for _, r := range value {
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}

func normalizeRecipients(input []string) []string {
	recipients := make([]string, 0, len(input))
	for _, item := range input {
		for _, part := range strings.Split(item, ",") {
			if value := strings.TrimSpace(part); value != "" {
				recipients = append(recipients, value)
			}
		}
	}
	return recipients
}

func envelopeAddress(raw string) string {
	if addr, err := stdmail.ParseAddress(strings.TrimSpace(raw)); err == nil && addr.Address != "" {
		return addr.Address
	}
	return strings.TrimSpace(raw)
}

func (c *Client) friendlyError(err error, host string, port int) error {
	if err == nil {
		return nil
	}
	raw := strings.ToLower(err.Error())
	switch {
	case strings.Contains(raw, "first record does not look like a tls handshake"):
		return fmt.Errorf("smtp tls handshake failed; check port %d and secure=%t", port, c.cfg.Secure)
	case strings.Contains(raw, "authentication failed") || strings.Contains(raw, "535"):
		return fmt.Errorf("smtp auth failed for %s:%d", host, port)
	case strings.Contains(raw, "connection refused"):
		return fmt.Errorf("smtp connection refused for %s:%d", host, port)
	case strings.Contains(raw, "timeout"):
		return fmt.Errorf("smtp connection timeout for %s:%d", host, port)
	default:
		return err
	}
}
