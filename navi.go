package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const maxNaviResponse = 4 << 20

// navi is the HTTP client for the upstream app, which owns every transition rule.
type navi struct {
	baseURL    string
	messageURL string
	token      string
	client     *http.Client
}

// naviError is navi's JSON error envelope. Callers branch on Code rather than the
// HTTP status, so a 404 from a wrong NAVI_URL is not read as a missing occurrence.
type naviError struct {
	Code         string `json:"error"`
	Message      string `json:"message"`
	CurrentState string `json:"current_state"`
}

func (e *naviError) Error() string { return "navi: " + e.Code + ": " + e.Message }

type snoozeResult struct {
	Occurrence struct {
		StartsAt time.Time `json:"starts_at"`
	} `json:"occurrence"`
	Chain struct {
		SnoozeCount int `json:"snooze_count"`
	} `json:"chain"`
}

// incomingMessage is what MESSAGE_URL receives. ExternalID is Telegram's update
// id, which is the receiver's deduplication key.
type incomingMessage struct {
	SenderID   string    `json:"sender_id"`
	Text       string    `json:"text"`
	Transport  string    `json:"transport"`
	ExternalID string    `json:"external_id"`
	ReceivedAt time.Time `json:"received_at"`
}

type resolveResult struct {
	Status  string `json:"status"`
	Applied bool   `json:"applied"` // false: it was already in this state
}

func (n *navi) resolve(ctx context.Context, id, status string) (resolveResult, error) {
	var out resolveResult
	err := n.do(ctx, http.MethodPost, n.baseURL+"/api/occurrences/"+id+"/resolve",
		map[string]string{"status": status, "source": "notification"}, &out)
	if err == nil && out.Status == "" {
		err = fmt.Errorf("navi: resolve response carried no status")
	}
	return out, err
}

func (n *navi) snooze(ctx context.Context, id, delta string) (snoozeResult, error) {
	var out snoozeResult
	err := n.do(ctx, http.MethodPost, n.baseURL+"/api/occurrences/"+id+"/snooze",
		map[string]string{"delta": delta, "source": "notification"}, &out)
	if err == nil && out.Occurrence.StartsAt.IsZero() {
		err = fmt.Errorf("navi: snooze response carried no starts_at")
	}
	return out, err
}

// deviceZone is the zone the user's device is in, which navi reports on /api/today.
func (n *navi) deviceZone(ctx context.Context) (*time.Location, error) {
	var out struct {
		Timezone string `json:"timezone"`
	}
	if err := n.do(ctx, http.MethodGet, n.baseURL+"/api/today", nil, &out); err != nil {
		return nil, err
	}
	if out.Timezone == "" {
		return nil, fmt.Errorf("navi: today response carried no timezone")
	}
	return time.LoadLocation(out.Timezone)
}

// tapReply is what to show after a tap on one of navi's own buttons. An empty body
// leaves the message alone; otherwise body and buttons replace what it shows.
type tapReply struct {
	Toast   string     `json:"toast"`
	Body    string     `json:"body"`
	Buttons [][]button `json:"buttons"`
}

func (n *navi) tap(ctx context.Context, data string) (tapReply, error) {
	var out tapReply
	err := n.do(ctx, http.MethodPost, n.baseURL+"/internal/buttons", map[string]string{"data": data}, &out)
	return out, err
}

func (n *navi) forward(ctx context.Context, msg incomingMessage) error {
	return n.do(ctx, http.MethodPost, n.messageURL, msg, nil)
}

// do sends one JSON request. A nil out ignores the response body.
func (n *navi) do(ctx context.Context, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("navi: encode request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return fmt.Errorf("navi: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+n.token)

	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("navi: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxNaviResponse))
	if err != nil {
		return fmt.Errorf("navi: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var ne naviError
		if json.Unmarshal(data, &ne) == nil && ne.Code != "" {
			return &ne
		}
		return fmt.Errorf("navi: %s %s: unexpected status %d", method, req.URL.Path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("navi: decode response: %w", err)
	}
	return nil
}
