package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"unicode/utf16"
)

// Telegram's own ceilings, in UTF-16 code units.
const (
	maxBodyLength  = 4096
	maxToastLength = 200
)

// telegram is the Bot API client: one bot, one chat.
type telegram struct {
	botToken string
	chatID   string
	apiBase  string // replaced by tests
	client   *http.Client
}

func newTelegram(botToken, chatID string) *telegram {
	return &telegram{
		botToken: botToken,
		chatID:   chatID,
		apiBase:  "https://api.telegram.org",
		client:   &http.Client{},
	}
}

type sendMessageRequest struct {
	ChatID              string          `json:"chat_id"`
	Text                string          `json:"text"`
	DisableNotification bool            `json:"disable_notification,omitempty"`
	ReplyMarkup         *inlineKeyboard `json:"reply_markup,omitempty"`
}

// editMessageTextRequest without a reply_markup makes Telegram drop the keyboard: a
// resolved reminder has nothing left to tap.
type editMessageTextRequest struct {
	ChatID      string          `json:"chat_id"`
	MessageID   int             `json:"message_id"`
	Text        string          `json:"text"`
	ReplyMarkup *inlineKeyboard `json:"reply_markup,omitempty"`
}

type editMessageReplyMarkupRequest struct {
	ChatID      string          `json:"chat_id"`
	MessageID   int             `json:"message_id"`
	ReplyMarkup *inlineKeyboard `json:"reply_markup,omitempty"`
}

type answerCallbackQueryRequest struct {
	CallbackQueryID string `json:"callback_query_id"`
	Text            string `json:"text,omitempty"`
	ShowAlert       bool   `json:"show_alert,omitempty"`
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Result      json.RawMessage `json:"result"`
}

// call performs one Bot API method. Success is the envelope's ok flag, not the
// HTTP status. result may be nil.
func (t *telegram) call(ctx context.Context, method string, payload, result any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("telegram: encode %s: %w", method, err)
	}

	endpoint := fmt.Sprintf("%s/bot%s/%s", t.apiBase, t.botToken, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("telegram: build %s request: %w", method, withoutURL(err))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("telegram: %s: %w", method, withoutURL(err))
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("telegram: read %s response: %w", method, err)
	}
	var out apiResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return fmt.Errorf("telegram: decode %s response (status %d): %w", method, resp.StatusCode, err)
	}
	if !out.OK {
		return fmt.Errorf("telegram: %s: api error %d: %s", method, out.ErrorCode, out.Description)
	}
	if result != nil {
		if err := json.Unmarshal(out.Result, result); err != nil {
			return fmt.Errorf("telegram: decode %s result: %w", method, err)
		}
	}
	return nil
}

// withoutURL drops the URL net/http puts in its errors, because it contains the bot token.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// send makes one attempt; retrying is the caller's decision.
func (t *telegram) send(ctx context.Context, msg outbound) (string, error) {
	var result struct {
		MessageID int `json:"message_id"`
	}
	err := t.call(ctx, "sendMessage", sendMessageRequest{
		ChatID:              t.chatID,
		Text:                truncateUTF16(msg.Body, maxBodyLength),
		DisableNotification: msg.Priority == 1 || msg.Priority == 2,
		ReplyMarkup:         keyboardFor(msg),
	}, &result)
	if err != nil {
		return "", err
	}
	return strconv.Itoa(result.MessageID), nil
}

func (t *telegram) answerCallbackQuery(ctx context.Context, callbackID, text string, alert bool) error {
	return t.call(ctx, "answerCallbackQuery", answerCallbackQueryRequest{
		CallbackQueryID: callbackID,
		Text:            truncateUTF16(text, maxToastLength),
		ShowAlert:       alert,
	}, nil)
}

func (t *telegram) editMessageText(ctx context.Context, messageID int, text string, kb *inlineKeyboard) error {
	return t.call(ctx, "editMessageText", editMessageTextRequest{
		ChatID:      t.chatID,
		MessageID:   messageID,
		Text:        truncateUTF16(text, maxBodyLength),
		ReplyMarkup: kb,
	}, nil)
}

func (t *telegram) editMessageReplyMarkup(ctx context.Context, messageID int, kb *inlineKeyboard) error {
	return t.call(ctx, "editMessageReplyMarkup", editMessageReplyMarkupRequest{
		ChatID:      t.chatID,
		MessageID:   messageID,
		ReplyMarkup: kb,
	}, nil)
}

func truncateUTF16(s string, max int) string {
	units := utf16.Encode([]rune(s))
	if len(units) <= max {
		return s
	}
	return string(utf16.Decode(units[:max]))
}
