package main

import (
	"regexp"
	"strings"
)

// callback_data is framed as n1:<action>:<occurrence-id>[:<delta>], identical to
// navi's own adapter, so buttons already in the chat keep working after a cutover.
// The longest payload is 45 bytes against Telegram's limit of 64.
const codecVersion = "n1"

const maxCallbackData = 64 // bytes, Telegram's limit

const (
	actionComplete = "complete"
	actionSnooze   = "snooze"
	actionSkip     = "skip"

	// menu and back only swap the keyboard; they never resolve anything.
	actionMenu = "menu"
	actionBack = "back"
)

// ulidPattern also makes an id safe to place in a URL path.
var ulidPattern = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}$`)

// snoozeDeltas mirrors navi's schedule.Deltas and their labels.
var snoozeDeltas = []struct{ delta, label string }{
	{"10m", "10 min"},
	{"1h", "1 hour"},
	{"tonight", "Tonight"},
	{"tomorrow", "Tomorrow"},
}

func actionResolves(action string) bool {
	return action == actionComplete || action == actionSnooze || action == actionSkip
}

func encodeCallback(action, occurrenceID, arg string) string {
	data := codecVersion + ":" + action + ":" + occurrenceID
	if arg != "" {
		data += ":" + arg
	}
	return data
}

type callback struct {
	Action       string
	OccurrenceID string
	Arg          string
}

// decodeCallback reports false for anything encodeCallback did not write. The
// delta is not checked: navi owns that set and rejects an unknown one.
func decodeCallback(data string) (callback, bool) {
	parts := strings.Split(data, ":")
	if len(parts) < 3 || len(parts) > 4 || parts[0] != codecVersion {
		return callback{}, false
	}
	cb := callback{Action: parts[1], OccurrenceID: parts[2]}
	if len(parts) == 4 {
		cb.Arg = parts[3]
	}
	if !actionResolves(cb.Action) && cb.Action != actionMenu && cb.Action != actionBack {
		return callback{}, false
	}
	if !ulidPattern.MatchString(cb.OccurrenceID) {
		return callback{}, false
	}
	if (cb.Action == actionSnooze) != (cb.Arg != "") {
		return callback{}, false
	}
	return cb, true
}

type inlineKeyboard struct {
	InlineKeyboard [][]inlineButton `json:"inline_keyboard"`
}

type inlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

// keyboardFor returns nil when the message has no buttons, and no subject to act on
// or no actions.
func keyboardFor(msg outbound) *inlineKeyboard {
	if len(msg.Buttons) > 0 {
		kb := &inlineKeyboard{}
		for _, row := range msg.Buttons {
			var out []inlineButton
			for _, b := range row {
				out = append(out, inlineButton{Text: b.Label, CallbackData: b.Data})
			}
			kb.InlineKeyboard = append(kb.InlineKeyboard, out)
		}
		return kb
	}
	if msg.SubjectID == "" || len(msg.Actions) == 0 {
		return nil
	}
	row := make([]inlineButton, 0, len(msg.Actions))
	for _, a := range msg.Actions {
		id := a.ID
		if id == actionSnooze {
			id = actionMenu // the first tap opens the presets
		}
		row = append(row, inlineButton{Text: a.Label, CallbackData: encodeCallback(id, msg.SubjectID, "")})
	}
	return &inlineKeyboard{InlineKeyboard: [][]inlineButton{row}}
}

// actionKeyboard is what Back returns to; its labels match navi's scheduler.
func actionKeyboard(occurrenceID string) *inlineKeyboard {
	return keyboardFor(outbound{SubjectID: occurrenceID, Actions: []action{
		{ID: actionComplete, Label: "Done"},
		{ID: actionSnooze, Label: "Snooze"},
		{ID: actionSkip, Label: "Skip"},
	}})
}

func snoozeKeyboard(occurrenceID string) *inlineKeyboard {
	presets := make([]inlineButton, 0, len(snoozeDeltas))
	for _, d := range snoozeDeltas {
		presets = append(presets, inlineButton{Text: d.label, CallbackData: encodeCallback(actionSnooze, occurrenceID, d.delta)})
	}
	back := []inlineButton{{Text: "‹ Back", CallbackData: encodeCallback(actionBack, occurrenceID, "")}}
	return &inlineKeyboard{InlineKeyboard: [][]inlineButton{presets, back}}
}
