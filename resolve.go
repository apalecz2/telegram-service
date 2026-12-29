package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// apiTimeout bounds each outgoing step of a tap.
const apiTimeout = 10 * time.Second

// callbackReply is what a tap turned into: a toast, and a suffix folded into the
// original message (empty leaves the message alone).
type callbackReply struct {
	toast  string
	alert  bool // a dialog to dismiss instead of a banner that fades
	suffix string
}

// handleCallback turns one button tap into a call to navi. Failures become a log
// line and a toast, because the webhook answers Telegram 200 either way.
func (s *server) handleCallback(ctx context.Context, q *tgCallbackQuery) {
	// Detached: once navi has committed, the user still needs the answer even if
	// Telegram has stopped waiting for the webhook response.
	ctx = context.WithoutCancel(ctx)

	if q.Data != "" && !strings.HasPrefix(q.Data, codecVersion+":") {
		s.passTap(ctx, q)
		return
	}
	cb, ok := decodeCallback(q.Data)
	if !ok {
		s.log.Warn("inbound dropped", "reason", "callback_decode")
		s.undecodable.Add(1)
		s.answer(ctx, q, callbackReply{toast: "This button is no longer valid."})
		return
	}
	if !actionResolves(cb.Action) {
		s.swapKeyboard(ctx, q, cb)
		return
	}

	var reply callbackReply
	switch cb.Action {
	case actionComplete:
		reply = s.resolve(ctx, cb.OccurrenceID, "completed")
	case actionSkip:
		reply = s.resolve(ctx, cb.OccurrenceID, "skipped")
	case actionSnooze:
		reply = s.snooze(ctx, cb.OccurrenceID, cb.Arg)
	}

	// Answer before editing: Telegram wants the spinner cleared within seconds.
	s.answer(ctx, q, reply)
	if reply.suffix != "" {
		s.fold(ctx, q, reply.suffix)
	}
}

// passTap hands a tap on one of navi's own buttons to navi and shows its answer.
func (s *server) passTap(ctx context.Context, q *tgCallbackQuery) {
	got, err := s.navi.tap(ctx, q.Data)
	if err != nil {
		s.log.Error("pass tap", "err", err)
		s.answer(ctx, q, callbackReply{toast: "Something went wrong. Try again."})
		return
	}
	s.answer(ctx, q, callbackReply{toast: got.Toast})
	if got.Body == "" || q.Message == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	msg := outbound{Body: got.Body, Buttons: got.Buttons}
	if err := s.api.editMessageText(ctx, q.Message.MessageID, msg.Body, keyboardFor(msg)); err != nil {
		// Mostly "message is not modified", after the same button twice. The toast
		// has already said what happened.
		s.log.Warn("edit message after a tap", "err", err)
	}
}

func (s *server) resolve(ctx context.Context, id, status string) callbackReply {
	got, err := s.navi.resolve(ctx, id, status)
	if err != nil {
		return s.failure(err, id)
	}
	word := outcomeWord(got.Status)
	if !got.Applied {
		return callbackReply{toast: "Already " + word + ".", suffix: " — " + word}
	}
	return callbackReply{toast: "Marked " + word + ".", suffix: " — " + word}
}

func (s *server) snooze(ctx context.Context, id, delta string) callbackReply {
	res, err := s.navi.snooze(ctx, id, delta)
	if err != nil {
		return s.failure(err, id)
	}
	zone, err := s.navi.deviceZone(ctx)
	if err != nil {
		s.log.Warn("device zone unavailable, using DEFAULT_TZ", "err", err)
		zone = s.defaultTZ
	}

	when := localTime(res.Occurrence.StartsAt, zone, time.Now())
	toast := "Pushed to " + when + "."
	if res.Chain.SnoozeCount > 1 {
		toast = fmt.Sprintf("Pushed to %s, snoozed %d×.", when, res.Chain.SnoozeCount)
	}
	return callbackReply{toast: toast, suffix: " — snoozed to " + when}
}

func (s *server) failure(err error, id string) callbackReply {
	var ne *naviError
	if errors.As(err, &ne) {
		switch ne.Code {
		case "transition_illegal":
			return callbackReply{toast: ne.Message, suffix: " — " + outcomeWord(ne.CurrentState)}
		case "snooze_cap_reached":
			// navi did write here: the chain is now resolved as missed.
			word := outcomeWord(ne.CurrentState)
			return callbackReply{toast: ne.Message + " — marked " + word + ".", alert: true, suffix: " — " + word}
		case "not_found":
			return callbackReply{toast: "That reminder no longer exists."}
		case "validation_failed":
			return callbackReply{toast: ne.Message}
		}
	}
	s.log.Error("resolve tap", "occurrence", id, "err", err)
	return callbackReply{toast: "Something went wrong. Try again."}
}

// swapKeyboard opens or closes the snooze presets and never calls navi.
func (s *server) swapKeyboard(ctx context.Context, q *tgCallbackQuery, cb callback) {
	s.answer(ctx, q, callbackReply{})
	if q.Message == nil {
		return
	}
	kb := actionKeyboard(cb.OccurrenceID)
	if cb.Action == actionMenu {
		kb = snoozeKeyboard(cb.OccurrenceID)
	}
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	if err := s.api.editMessageReplyMarkup(ctx, q.Message.MessageID, kb); err != nil {
		s.log.Error("swap keyboard", "occurrence", cb.OccurrenceID, "err", err)
	}
}

func (s *server) answer(ctx context.Context, q *tgCallbackQuery, reply callbackReply) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	if err := s.api.answerCallbackQuery(ctx, q.ID, reply.toast, reply.alert); err != nil {
		s.log.Error("answer callback query", "err", err)
	}
}

// fold rewrites the original message with the outcome. If the edit is refused
// (message too old or deleted), the outcome goes out as its own message.
func (s *server) fold(ctx context.Context, q *tgCallbackQuery, suffix string) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()

	text := suffix
	if q.Message != nil {
		text = q.Message.Text + suffix
		err := s.api.editMessageText(ctx, q.Message.MessageID, text, nil)
		if err == nil {
			return
		}
		s.log.Warn("edit message, falling back to a confirmation", "err", err)
	}
	if _, err := s.api.send(ctx, outbound{Body: text}); err != nil {
		s.log.Error("send confirmation", "err", err)
	}
}

func outcomeWord(status string) string {
	if status == "completed" {
		return "done"
	}
	return status
}

// localTime names the weekday unless the instant is today, so "09:00" is never ambiguous.
func localTime(at time.Time, loc *time.Location, now time.Time) string {
	local := at.In(loc)
	if local.Format(time.DateOnly) == now.In(loc).Format(time.DateOnly) {
		return local.Format("15:04")
	}
	return local.Format("Mon 15:04")
}
