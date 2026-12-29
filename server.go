package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const maxRequestBytes = 1 << 20

type server struct {
	webhookSecret   string
	allowedSenderID string
	apiToken        string
	api             *telegram
	navi            *navi
	defaultTZ       *time.Location
	log             *slog.Logger

	strangers   atomic.Int64 // updates dropped by the sender allowlist
	undecodable atomic.Int64 // taps whose callback_data did not decode
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("POST /messages", s.handleSend)
	mux.HandleFunc("POST /webhook/telegram", s.handleWebhook)
	return mux
}

// handleMetrics keeps the series name navi exported before the split, so queries still match.
func (s *server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, `# HELP navi_inbound_messages_dropped_total Inbound messages rejected before being recorded, by reason.
# TYPE navi_inbound_messages_dropped_total counter
navi_inbound_messages_dropped_total{reason="allowlist"} %d
navi_inbound_messages_dropped_total{reason="callback_decode"} %d
`, s.strangers.Load(), s.undecodable.Load())
}

// outbound is the body of POST /messages.
type outbound struct {
	Body      string     `json:"body"`
	Actions   []action   `json:"actions"`
	Buttons   [][]button `json:"buttons"`    // rows; they replace actions
	SubjectID string     `json:"subject_id"` // the occurrence the actions act on
	Priority  int        `json:"priority"`   // 1 and 2 deliver silently; 0 is unspecified
}

type action struct {
	ID    string `json:"id"` // complete, snooze or skip
	Label string `json:"label"`
}

// button carries data only navi understands. A tap sends it back to navi, which
// answers with what to show.
type button struct {
	Label string `json:"label"`
	Data  string `json:"data"`
}

// invalid names what is wrong with a message, or returns "". A bad id or action
// would otherwise render a button whose tap can never be decoded.
func (o outbound) invalid() string {
	if strings.TrimSpace(o.Body) == "" {
		return "body must not be empty"
	}
	if o.Priority < 0 || o.Priority > 5 {
		return "priority must be between 1 and 5, or 0 for the default"
	}
	if o.SubjectID != "" && !ulidPattern.MatchString(o.SubjectID) {
		return "subject_id must be a ULID"
	}
	for _, a := range o.Actions {
		if !actionResolves(a.ID) {
			return "action id must be one of complete, snooze, skip"
		}
		if a.Label == "" {
			return "action label must not be empty"
		}
	}
	for _, row := range o.Buttons {
		for _, b := range row {
			if b.Label == "" {
				return "button label must not be empty"
			}
			if b.Data == "" || len(b.Data) > maxCallbackData || strings.HasPrefix(b.Data, codecVersion+":") {
				return "button data must be 1 to 64 bytes and not start with " + codecVersion + ":"
			}
		}
	}
	return ""
}

func (s *server) handleSend(w http.ResponseWriter, r *http.Request) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !secretEqual(token, s.apiToken) {
		s.writeError(w, http.StatusUnauthorized, "unauthorized", "missing or wrong bearer token")
		return
	}
	var msg outbound
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&msg); err != nil {
		s.writeError(w, http.StatusBadRequest, "validation_failed", "request body is not a valid message: "+err.Error())
		return
	}
	if problem := msg.invalid(); problem != "" {
		s.writeError(w, http.StatusBadRequest, "validation_failed", problem)
		return
	}
	id, err := s.api.send(r.Context(), msg)
	if err != nil {
		s.log.Error("send message", "err", err)
		s.writeError(w, http.StatusBadGateway, "telegram_failed", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"external_id": id})
}

// update is the subset of Telegram's Update this service reads.
type update struct {
	UpdateID      int64            `json:"update_id"`
	Message       *tgMessage       `json:"message"`
	CallbackQuery *tgCallbackQuery `json:"callback_query"`
}

type tgMessage struct {
	MessageID int     `json:"message_id"`
	From      *tgUser `json:"from"`
	Text      string  `json:"text"`
}

type tgCallbackQuery struct {
	ID      string     `json:"id"`
	From    *tgUser    `json:"from"`
	Data    string     `json:"data"`
	Message *tgMessage `json:"message"`
}

type tgUser struct {
	ID int64 `json:"id"`
}

func (u update) from() *tgUser {
	switch {
	case u.Message != nil:
		return u.Message.From
	case u.CallbackQuery != nil:
		return u.CallbackQuery.From
	}
	return nil
}

// handleWebhook checks the secret before reading the body, then the sender
// allowlist, then routes a tap or a message.
func (s *server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if !secretEqual(r.Header.Get("X-Telegram-Bot-Api-Secret-Token"), s.webhookSecret) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var upd update
	if err := json.Unmarshal(body, &upd); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	sender := upd.from()
	if sender == nil || strconv.FormatInt(sender.ID, 10) != s.allowedSenderID {
		// Dropped silently: the log names neither the sender nor the content.
		s.log.Warn("inbound dropped", "reason", "allowlist")
		s.strangers.Add(1)
		w.WriteHeader(http.StatusOK)
		return
	}

	switch {
	case upd.CallbackQuery != nil:
		// Always 200: a redelivered tap would only repeat the same outcome.
		s.handleCallback(r.Context(), upd.CallbackQuery)
	case upd.Message != nil:
		err := s.navi.forward(r.Context(), incomingMessage{
			SenderID:   s.allowedSenderID,
			Text:       upd.Message.Text,
			Transport:  "telegram",
			ExternalID: strconv.FormatInt(upd.UpdateID, 10),
			ReceivedAt: time.Now().UTC(),
		})
		if err != nil {
			// Non-2xx makes Telegram redeliver, so the message is not lost.
			s.log.Error("forward message", "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// secretEqual compares in constant time; an empty value never matches.
func secretEqual(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (s *server) writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		s.log.Error("encode response", "status", status, "err", err)
	}
}

func (s *server) writeError(w http.ResponseWriter, status int, code, message string) {
	s.writeJSON(w, status, map[string]string{"error": code, "message": message})
}
