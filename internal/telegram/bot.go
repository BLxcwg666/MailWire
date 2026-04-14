package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message"`
}

type Message struct {
	MessageID int64  `json:"message_id"`
	Text      string `json:"text"`
	Chat      Chat   `json:"chat"`
	From      *User  `json:"from"`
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
		client:  &http.Client{Timeout: 40 * time.Second},
		logger:  logger.Named("telegram"),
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
	payload := map[string]interface{}{
		"chat_id": chatID,
		"text":    text,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.apiURL("sendMessage"), bytes.NewReader(body))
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
		return fmt.Errorf("telegram sendMessage failed: %s", payloadResp.Description)
	}
	return nil
}

func (b *Bot) apiURL(method string) string {
	return strings.TrimRight(fmt.Sprintf("https://api.telegram.org/bot%s/%s", b.token, method), "/")
}
