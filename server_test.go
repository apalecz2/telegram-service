package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const occID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

type recorded struct {
	path string
	body map[string]any
}

// fake answers from a path-suffix table and records every request.
type fake struct {
	*httptest.Server
	calls   []recorded
	replies map[string]string // path suffix -> "status body"
}

func newFake(t *testing.T, replies map[string]string) *fake {
	f := &fake{replies: replies}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.calls = append(f.calls, recorded{r.URL.Path, body})
		for suffix, reply := range f.replies {
			if strings.HasSuffix(r.URL.Path, suffix) {
				status, text, _ := strings.Cut(reply, " ")
				w.WriteHeader(map[string]int{"200": 200, "404": 404, "409": 409, "500": 500}[status])
				_, _ = io.WriteString(w, text)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fake) paths() []string {
	var out []string
	for _, c := range f.calls {
		out = append(out, c.path[strings.LastIndex(c.path, "/")+1:])
	}
	return out
}

func setup(t *testing.T, naviReplies map[string]string) (*server, *fake, *fake) {
	ok := `200 {"ok":true,"result":{"message_id":7}}`
	tg := newFake(t, map[string]string{
		"/sendMessage": ok, "/answerCallbackQuery": ok, "/editMessageText": ok, "/editMessageReplyMarkup": ok,
	})
	nv := newFake(t, naviReplies)
	api := newTelegram("bot-token", "111")
	api.apiBase = tg.URL
	return &server{
		webhookSecret: "hook", allowedSenderID: "111", apiToken: "tok", api: api,
		navi:      &navi{baseURL: nv.URL, messageURL: nv.URL + "/inbox", token: "tok", client: nv.Client()},
		defaultTZ: time.UTC, log: slog.New(slog.DiscardHandler),
	}, tg, nv
}

func post(s *server, path, header, value, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set(header, value)
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec
}

func hook(s *server, secret, body string) int {
	return post(s, "/webhook/telegram", "X-Telegram-Bot-Api-Secret-Token", secret, body).Code
}

func tap(s *server, data string) int {
	return hook(s, "hook", `{"update_id":1,"callback_query":{"id":"cb","from":{"id":111},"data":"`+data+
		`","message":{"message_id":5,"text":"Vitamins"}}}`)
}

func TestSend(t *testing.T) {
	s, tg, _ := setup(t, nil)
	send := func(token, body string) *httptest.ResponseRecorder {
		return post(s, "/messages", "Authorization", "Bearer "+token, body)
	}

	for name, tc := range map[string]struct {
		token, body string
		want        int
	}{
		"wrong token":    {"nope", `{"body":"x"}`, 401},
		"empty token":    {"", `{"body":"x"}`, 401},
		"empty body":     {"tok", `{"body":" "}`, 400},
		"unknown field":  {"tok", `{"body":"x","extra":1}`, 400},
		"bad priority":   {"tok", `{"body":"x","priority":6}`, 400},
		"bad subject":    {"tok", `{"body":"x","subject_id":"../x"}`, 400},
		"no data":        {"tok", `{"body":"x","buttons":[[{"label":"A"}]]}`, 400},
		"long data":      {"tok", `{"body":"x","buttons":[[{"label":"A","data":"` + strings.Repeat("x", 65) + `"}]]}`, 400},
		"our own prefix": {"tok", `{"body":"x","buttons":[[{"label":"A","data":"n1:complete:x"}]]}`, 400},
		"unknown action": {"tok", `{"body":"x","actions":[{"id":"menu","label":"M"}]}`, 400},
	} {
		if got := send(tc.token, tc.body).Code; got != tc.want {
			t.Errorf("%s: status %d, want %d", name, got, tc.want)
		}
	}
	if len(tg.calls) != 0 {
		t.Fatalf("rejected sends reached Telegram: %v", tg.paths())
	}

	rec := send("tok", `{"body":"Vitamins","priority":1,"subject_id":"`+occID+
		`","actions":[{"id":"complete","label":"Done"},{"id":"snooze","label":"Snooze"}]}`)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"external_id":"7"}` {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	raw, _ := json.Marshal(tg.calls[0].body)
	for _, want := range []string{`"chat_id":"111"`, `"disable_notification":true`, "n1:complete:" + occID, "n1:menu:" + occID} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("sendMessage %s is missing %s", raw, want)
		}
	}

	send("tok", `{"body":"reply","actions":[{"id":"skip","label":"Skip"}]}`)
	if _, has := tg.calls[1].body["reply_markup"]; has {
		t.Error("a message with no subject_id got a keyboard")
	}

	tg.Close()
	if rec := send("tok", `{"body":"x"}`); rec.Code != 502 || strings.Contains(rec.Body.String(), "bot-token") {
		t.Errorf("unreachable Telegram: %d %s", rec.Code, rec.Body)
	}
}

func TestWebhookMessages(t *testing.T) {
	msg := func(from string) string {
		return `{"update_id":42,"message":{"message_id":1,"from":{"id":` + from + `},"text":"hi"}}`
	}
	s, _, nv := setup(t, map[string]string{"/inbox": "200 "})

	if got := hook(s, "wrong", msg("111")); got != 401 {
		t.Errorf("wrong secret: %d", got)
	}
	if got := hook(s, "hook", msg("999")); got != 200 {
		t.Errorf("stranger: %d", got)
	}
	if len(nv.calls) != 0 {
		t.Fatal("an unauthenticated or unlisted message was forwarded")
	}
	if got := hook(s, "hook", msg("111")); got != 200 {
		t.Errorf("accepted: %d", got)
	}
	if b := nv.calls[0].body; b["text"] != "hi" || b["external_id"] != "42" || b["sender_id"] != "111" || b["transport"] != "telegram" {
		t.Errorf("forwarded %v", b)
	}
	nv.replies["/inbox"] = "500 "
	if got := hook(s, "hook", msg("111")); got != 500 {
		t.Errorf("failed forward must make Telegram retry, got %d", got)
	}
}

func TestTaps(t *testing.T) {
	const capMessage = "snooze cap 3 reached"
	edited := []string{"answerCallbackQuery", "editMessageText"}
	answered := []string{"answerCallbackQuery"}

	for name, tc := range map[string]struct {
		data, naviPath, naviReply string
		toast, text               string
		calls                     []string
	}{
		"done": {"n1:complete:" + occID, "/resolve", `200 {"status":"completed","applied":true}`,
			"Marked done.", "Vitamins — done", edited},
		"done twice": {"n1:complete:" + occID, "/resolve", `200 {"status":"completed","applied":false}`,
			"Already done.", "Vitamins — done", edited},
		"conflict": {"n1:skip:" + occID, "/resolve", `409 {"error":"transition_illegal","message":"already completed","current_state":"completed"}`,
			"already completed", "Vitamins — done", edited},
		"cap": {"n1:snooze:" + occID + ":1h", "/snooze", `409 {"error":"snooze_cap_reached","message":"` + capMessage + `","current_state":"missed"}`,
			capMessage + " — marked missed.", "Vitamins — missed", edited},
		"snooze": {"n1:snooze:" + occID + ":tomorrow", "/snooze", `200 {"occurrence":{"starts_at":"2030-01-01T12:00:00Z"},"chain":{"snooze_count":2}}`,
			"Pushed to Tue 21:00, snoozed 2×.", "Vitamins — snoozed to Tue 21:00", edited},
		"gone": {"n1:complete:" + occID, "/resolve", `404 {"error":"not_found","message":"x"}`,
			"That reminder no longer exists.", "", answered},
		"wrong url": {"n1:complete:" + occID, "/resolve", `404 404 page not found`,
			"Something went wrong. Try again.", "", answered},
		"not navi": {"n1:complete:" + occID, "/resolve", `200 <html>login</html>`,
			"Something went wrong. Try again.", "", answered},
	} {
		t.Run(name, func(t *testing.T) {
			s, tg, nv := setup(t, map[string]string{tc.naviPath: tc.naviReply, "/today": `200 {"timezone":"Asia/Tokyo"}`})
			if got := tap(s, tc.data); got != 200 {
				t.Fatalf("status %d", got)
			}
			if !slices.Equal(tg.paths(), tc.calls) {
				t.Fatalf("telegram calls %v, want %v", tg.paths(), tc.calls)
			}
			if got := tg.calls[0].body["text"]; got != tc.toast {
				t.Errorf("toast %q, want %q", got, tc.toast)
			}
			if tc.text != "" && tg.calls[1].body["text"] != tc.text {
				t.Errorf("message %q, want %q", tg.calls[1].body["text"], tc.text)
			}
			if nv.calls[0].body["source"] != "notification" {
				t.Errorf("navi got %v", nv.calls[0].body)
			}
		})
	}
}

func TestNavisOwnButtons(t *testing.T) {
	s, tg, nv := setup(t, map[string]string{"/internal/buttons": `200 {"toast":"Done","body":"Today","buttons":[[{"label":"Undo","data":"w1:u"}]]}`})
	if rec := post(s, "/messages", "Authorization", "Bearer tok", `{"body":"Today","buttons":[[{"label":"Read","data":"w1:t"}]]}`); rec.Code != 200 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	tap(s, "w1:t")
	if !slices.Equal(tg.paths(), []string{"sendMessage", "answerCallbackQuery", "editMessageText"}) {
		t.Fatalf("telegram calls %v", tg.paths())
	}
	sent, _ := json.Marshal(tg.calls[0].body["reply_markup"])
	edited, _ := json.Marshal(tg.calls[2].body["reply_markup"])
	if !strings.Contains(string(sent), "w1:t") || !strings.Contains(string(edited), "w1:u") ||
		tg.calls[1].body["text"] != "Done" || tg.calls[2].body["text"] != "Today" || nv.calls[0].body["data"] != "w1:t" {
		t.Errorf("sent %s, edited %s, calls %v, navi %v", sent, edited, tg.calls, nv.calls)
	}

	nv.replies["/internal/buttons"] = `200 {"toast":"Still going"}`
	tg.calls = nil
	tap(s, "w1:s")
	nv.replies["/internal/buttons"] = "500 "
	tap(s, "w1:s")
	if !slices.Equal(tg.paths(), []string{"answerCallbackQuery", "answerCallbackQuery"}) || tg.calls[1].body["text"] != "Something went wrong. Try again." {
		t.Errorf("telegram calls %v", tg.calls)
	}
}

func TestTapsThatNeverReachNavi(t *testing.T) {
	for _, data := range []string{
		"n1:complete", "n1:delete:" + occID, "n1:complete:nope",
		"n1:complete:" + occID + ":1h", "n1:snooze:" + occID, "n1:menu:" + occID, "n1:back:" + occID,
	} {
		s, tg, nv := setup(t, nil)
		if got := tap(s, data); got != 200 || len(nv.calls) != 0 {
			t.Errorf("%s: status %d, navi calls %v", data, got, nv.calls)
		}
		if swaps := slices.Contains(tg.paths(), "editMessageReplyMarkup"); swaps != (strings.Contains(data, "menu") || strings.Contains(data, "back")) {
			t.Errorf("%s: telegram calls %v", data, tg.paths())
		}
	}
}

func TestMetricsCountDrops(t *testing.T) {
	s, _, _ := setup(t, nil)
	tap(s, "n1:garbage")
	hook(s, "hook", `{"update_id":1,"message":{"from":{"id":999},"text":"hi"}}`)
	hook(s, "hook", `{"update_id":2,"message":{"from":{"id":999},"text":"hi"}}`)

	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, want := range []string{`{reason="allowlist"} 2`, `{reason="callback_decode"} 1`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("metrics missing %s:\n%s", want, rec.Body)
		}
	}
}

func TestEditRefusedFallsBackToMessage(t *testing.T) {
	s, tg, _ := setup(t, map[string]string{"/resolve": `200 {"status":"skipped"}`})
	tg.replies["/editMessageText"] = `200 {"ok":false,"error_code":400,"description":"message can't be edited"}`
	tap(s, "n1:skip:"+occID)
	if last := tg.calls[len(tg.calls)-1]; !strings.HasSuffix(last.path, "/sendMessage") || last.body["text"] != "Vitamins — skipped" {
		t.Errorf("last telegram call %v", last)
	}
}
