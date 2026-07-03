package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"
)

type Bot struct {
	token   string
	allowed map[int64]struct{}
	client  *http.Client
	logger  *zap.Logger
}

type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

type Message struct {
	MessageID      int64    `json:"message_id"`
	Text           string   `json:"text"`
	Chat           Chat     `json:"chat"`
	From           *User    `json:"from"`
	ReplyToMessage *Message `json:"reply_to_message"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	From    *User    `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

type Chat struct {
	ID int64 `json:"id"`
}

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

type apiResponse[T any] struct {
	OK          bool   `json:"ok"`
	Result      T      `json:"result"`
	Description string `json:"description"`
}

type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineKeyboardButton `json:"inline_keyboard"`
}

type InlineKeyboardButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
}

func New(token string, allowed []int64, logger *zap.Logger) *Bot {
	allowedSet := make(map[int64]struct{}, len(allowed))
	for _, chatID := range allowed {
		allowedSet[chatID] = struct{}{}
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Bot{
		token:   token,
		allowed: allowedSet,
		client:  newHTTPClient(),
		logger:  logger.Named("telegram"),
	}
}

// newHTTPClient builds the Telegram API client. It forces IPv4: the Telegram
// edge is reachable over IPv6, but some routes reset established connections
// mid-stream ("read: connection reset by peer"). Happy-Eyeballs can't recover
// from that because the initial handshake succeeds, so we pin IPv4 instead.
func newHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			switch network {
			case "tcp", "tcp6":
				network = "tcp4"
			}
			return dialer.DialContext(ctx, network, addr)
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Timeout:   40 * time.Second,
		Transport: transport,
	}
}

func (b *Bot) IsAllowed(chatID int64) bool {
	_, ok := b.allowed[chatID]
	return ok
}

func (b *Bot) GetUpdates(ctx context.Context, offset int64, timeout time.Duration) ([]Update, error) {
	query := url.Values{}
	if offset > 0 {
		query.Set("offset", fmt.Sprintf("%d", offset))
	}
	query.Set("timeout", fmt.Sprintf("%d", int(timeout.Seconds())))

	endpoint := b.apiURL("getUpdates") + "?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var payload apiResponse[[]Update]
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if !payload.OK {
		return nil, fmt.Errorf("telegram getUpdates failed: %s", payload.Description)
	}
	return payload.Result, nil
}

func (b *Bot) SendMessage(ctx context.Context, chatID int64, text string) error {
	_, err := b.sendMessage(ctx, chatID, text, "", nil)
	return err
}

func (b *Bot) SendHTMLMessage(ctx context.Context, chatID int64, html string) error {
	_, err := b.sendMessage(ctx, chatID, html, "HTML", nil)
	return err
}

func (b *Bot) SendHTMLMessageResult(ctx context.Context, chatID int64, html string) (Message, error) {
	return b.sendMessage(ctx, chatID, html, "HTML", nil)
}

func (b *Bot) SendHTMLMessageWithButton(ctx context.Context, chatID int64, html string, buttonText string, callbackData string) error {
	_, err := b.SendHTMLMessageWithButtonResult(ctx, chatID, html, buttonText, callbackData)
	return err
}

func (b *Bot) SendHTMLMessageWithButtonResult(ctx context.Context, chatID int64, html string, buttonText string, callbackData string) (Message, error) {
	markup := &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{{{
			Text:         buttonText,
			CallbackData: callbackData,
		}}},
	}
	return b.sendMessage(ctx, chatID, html, "HTML", markup)
}

func (b *Bot) EditHTMLMessage(ctx context.Context, chatID int64, messageID int64, html string) error {
	return b.editHTMLMessage(ctx, chatID, messageID, html, nil)
}

func (b *Bot) EditHTMLMessageWithButton(ctx context.Context, chatID int64, messageID int64, html string, buttonText string, callbackData string) error {
	markup := &InlineKeyboardMarkup{
		InlineKeyboard: [][]InlineKeyboardButton{{{
			Text:         buttonText,
			CallbackData: callbackData,
		}}},
	}
	return b.editHTMLMessage(ctx, chatID, messageID, html, markup)
}

func (b *Bot) editHTMLMessage(ctx context.Context, chatID int64, messageID int64, html string, replyMarkup *InlineKeyboardMarkup) error {
	payload := map[string]interface{}{
		"chat_id":                  chatID,
		"message_id":               messageID,
		"text":                     html,
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	}
	return b.call(ctx, "editMessageText", payload)
}

func (b *Bot) AnswerCallbackQuery(ctx context.Context, callbackQueryID string, text string) error {
	payload := map[string]interface{}{
		"callback_query_id": callbackQueryID,
	}
	if text != "" {
		payload["text"] = text
	}
	return b.call(ctx, "answerCallbackQuery", payload)
}

func (b *Bot) DeleteMessage(ctx context.Context, chatID int64, messageID int64) error {
	payload := map[string]interface{}{
		"chat_id":    chatID,
		"message_id": messageID,
	}
	return b.call(ctx, "deleteMessage", payload)
}

func (b *Bot) sendMessage(ctx context.Context, chatID int64, text string, parseMode string, replyMarkup *InlineKeyboardMarkup) (Message, error) {
	payload := map[string]interface{}{
		"chat_id":                  chatID,
		"text":                     text,
		"disable_web_page_preview": true,
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	}
	var message Message
	err := b.callResult(ctx, "sendMessage", payload, &message)
	return message, err
}

func (b *Bot) call(ctx context.Context, method string, payload map[string]interface{}) error {
	return b.callResult(ctx, method, payload, nil)
}

func (b *Bot) callResult(ctx context.Context, method string, payload map[string]interface{}, out interface{}) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.apiURL(method), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	var payloadResp apiResponse[json.RawMessage]
	if err := json.Unmarshal(respBody, &payloadResp); err != nil {
		return err
	}
	if !payloadResp.OK {
		return fmt.Errorf("telegram %s failed: %s", method, payloadResp.Description)
	}
	if out != nil && len(payloadResp.Result) > 0 {
		if err := json.Unmarshal(payloadResp.Result, out); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) apiURL(method string) string {
	return strings.TrimRight(fmt.Sprintf("https://api.telegram.org/bot%s/%s", b.token, method), "/")
}
