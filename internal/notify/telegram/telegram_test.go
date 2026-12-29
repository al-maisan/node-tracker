package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/node-tracker/internal/health"
	"github.com/al-maisan/node-tracker/internal/httpx"
	"github.com/al-maisan/node-tracker/internal/notify"
)

const token = "123456:SECRET-token"

func TestNotify(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		body          string
		wantErr       bool
		wantPermanent bool
		wantAfter     time.Duration
	}{
		{"ok", 200, `{"ok":true}`, false, false, 0},
		{"rate limited", 429, `{"ok":false,"description":"Too Many Requests","parameters":{"retry_after":7}}`, true, false, 7 * time.Second},
		{"rate limited by a proxy", 429, `<html>429 Too Many Requests</html>`, true, false, 0},
		{"server error", 502, `bad gateway`, true, false, 0},
		{"bad token", 401, `{"ok":false,"description":"Unauthorized"}`, true, true, 0},
		{"ok false on 200", 200, `{"ok":false}`, true, false, 0},
		{"request timeout", 408, `timeout`, true, false, 0},
		{"not found", 404, `<html>not found</html>`, true, false, 0},
		{"bad request", 400, `{"ok":false,"description":"Bad Request: chat not found"}`, true, true, 0},
		{"blocked", 403, `{"ok":false,"description":"Forbidden: bot was blocked by the user"}`, true, true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/bot"+token+"/sendMessage" {
					t.Errorf("path = %s", r.URL.Path)
				}
				json.NewDecoder(r.Body).Decode(&got)
				w.WriteHeader(tt.status)
				w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			m := notify.Message{Subject: "orendil <lagging>", Body: "a & b"}
			err := New("tg", srv.URL, token, "-100", httpx.NewClient()).Send(context.Background(), m)
			if (err != nil) != tt.wantErr || notify.IsPermanent(err) != tt.wantPermanent {
				t.Fatalf("err = %v (permanent=%v)", err, notify.IsPermanent(err))
			}
			if err != nil && strings.HasPrefix(err.Error(), "telegram:") { // callers add the notifier's name
				t.Fatalf("err = %v, want no prefix", err)
			}
			if ra := (*notify.RetryAfter)(nil); errors.As(err, &ra) != (tt.wantAfter != 0) || (ra != nil && ra.After != tt.wantAfter) {
				t.Fatalf("retry-after: %v", err)
			}
			if got["chat_id"] != "-100" || got["parse_mode"] != "HTML" || got["text"] != "<b>orendil &lt;lagging&gt;</b>\n\na &amp; b" {
				t.Fatalf("payload = %v", got)
			}
		})
	}
}

func TestErrorsNeverLeakToken(t *testing.T) {
	bot := New("tg", "http://127.0.0.1:1", token, "-100", httpx.NewClient())
	err := bot.Send(context.Background(), notify.Message{})
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("err = %v", err)
	}
}

func TestLongMessageIsTruncated(t *testing.T) {
	var text string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		json.NewDecoder(r.Body).Decode(&p)
		text = p["text"].(string)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	// Emoji take 2 UTF-16 units each, which is how Telegram counts.
	m := notify.Message{Subject: "🔴 s", Body: strings.Repeat("🟢x", 3000)}
	if err := New("tg", srv.URL, token, "1", httpx.NewClient()).Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	plain := strings.NewReplacer("<b>", "", "</b>", "").Replace(text)
	if n := utf16Len(plain); n > maxText || n < maxText-1 || !strings.HasSuffix(text, "…") {
		t.Fatalf("utf16 len = %d", n)
	}
}

func TestLongSubjectIsTruncated(t *testing.T) {
	var text string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		json.NewDecoder(r.Body).Decode(&p)
		text = p["text"].(string)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	m := notify.Message{Subject: strings.Repeat("s", 5000), Body: "body"}
	if err := New("tg", srv.URL, token, "1", httpx.NewClient()).Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	want := "<b>" + strings.Repeat("s", maxSubject-1) + "…</b>\n\nbody"
	if text != want {
		t.Fatalf("text = %.80q… (len %d)", text, len(text))
	}
}

func TestCheckToken(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		status     int
		want       string
		wantBad    bool
		wantErr    bool
	}{
		{"valid", `{"ok":true,"result":{"id":1,"is_bot":true,"username":"nt_bot"}}`, 200, "nt_bot", false, false},
		{"rejected", `{"ok":false,"description":"Unauthorized"}`, 401, "", true, true},
		{"malformed token", `{"ok":false,"description":"Not Found"}`, 404, "", true, true},
		{"server error", `bad gateway`, 502, "", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/bot"+token+"/getMe" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tt.status)
				w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			got, err := New("tg", srv.URL, token, "-100", httpx.NewClient()).CheckToken(context.Background())
			if got != tt.want || (err != nil) != tt.wantErr || errors.Is(err, ErrBadToken) != tt.wantBad {
				t.Fatalf("got %q, %v", got, err)
			}
			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("err leaks the token: %v", err)
			}
		})
	}
	if _, err := New("tg", "http://127.0.0.1:1", token, "-100", httpx.NewClient()).CheckToken(context.Background()); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("unreachable: err = %v", err)
	}
}

func TestUpdates(t *testing.T) {
	var query string
	status, body := 200, `{"ok":true,"result":[{"update_id":7,"message":{"text":"/start abc","chat":{"id":42,"type":"private","username":"me"}}},{"update_id":8,"my_chat_member":{}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+token+"/getUpdates" {
			t.Errorf("path = %s", r.URL.Path)
		}
		query = r.URL.RawQuery
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	bot := New("tg", srv.URL, token, "", httpx.NewClient())

	us, err := bot.Updates(context.Background(), 7, 30*time.Second)
	if err != nil || query != "offset=7&timeout=30" || len(us) != 2 ||
		us[0] != (Update{ID: 7, Text: "/start abc", Chat: Chat{ID: 42, Type: "private", Username: "me"}}) || us[1] != (Update{ID: 8}) {
		t.Fatalf("Updates = %+v, %v (query %q)", us, err, query)
	}
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{409, `{"ok":false,"description":"Conflict: can't use getUpdates method while webhook is active"}`, ErrConflict},
		{401, `{"ok":false}`, ErrBadToken},
		{200, `junk`, nil},
	} {
		status, body = tc.status, tc.body
		_, err := bot.Updates(context.Background(), 0, 0)
		if err == nil || tc.want != nil && !errors.Is(err, tc.want) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("HTTP %d: err = %v, want %v", tc.status, err, tc.want)
		}
	}
}

func TestBaseWithQueryOrFragment(t *testing.T) {
	for _, suffix := range []string{"/api?x=1", "/api?x=1#frag"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := strings.TrimPrefix(r.URL.Path, "/api/bot"+token+"/")
			q := r.URL.Query()
			if method == r.URL.Path || q.Get("x") != "1" || method == "getUpdates" && q.Get("offset") != "5" {
				t.Errorf("%s: request = %s", suffix, r.URL)
			}
			switch method {
			case "getMe":
				w.Write([]byte(`{"ok":true,"result":{"username":"b"}}`))
			case "getUpdates":
				w.Write([]byte(`{"ok":true,"result":[]}`))
			default:
				w.Write([]byte(`{"ok":true}`))
			}
		}))
		bot := New("tg", srv.URL+suffix, token, "1", httpx.NewClient())
		ctx := context.Background()
		if err := bot.Send(ctx, notify.Message{Subject: "s"}); err != nil {
			t.Errorf("%s: Send: %v", suffix, err)
		}
		if _, err := bot.CheckToken(ctx); err != nil {
			t.Errorf("%s: CheckToken: %v", suffix, err)
		}
		if _, err := bot.Updates(ctx, 5, 0); err != nil {
			t.Errorf("%s: Updates: %v", suffix, err)
		}
		srv.Close()
	}
}

// A report too long for one message keeps its summary (issue #134).
func TestLongReportKeepsSummary(t *testing.T) {
	var text string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		json.NewDecoder(r.Body).Decode(&p)
		text = p["text"].(string)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	at := time.Date(2026, 11, 1, 13, 5, 0, 0, time.UTC)
	many := make([]notify.Row, 100)
	for i := range many {
		many[i] = notify.Row{Target: fmt.Sprintf("node-%03d", i), Observation: health.Observation{State: health.OK, NodeSource: "bitcoind:127.0.0.1:8332", Node: 938266, Tip: 938266, TipFrom: "esplora:mempool.space"}}
	}
	longErr := make([]notify.Row, 30)
	for i := range longErr {
		longErr[i] = notify.Row{Target: fmt.Sprintf("node-%03d", i), Observation: health.Observation{State: health.NodeDown, Err: strings.Repeat("e", health.MaxErrLen)}}
	}
	for name, tt := range map[string]struct {
		rows    []notify.Row
		summary string
	}{
		"100 targets":     {many, "✅ All nodes in sync"},
		"long error rows": {longErr, "⚠️ 30 of 30 nodes need attention"},
	} {
		if err := New("tg", srv.URL, token, "1", httpx.NewClient()).Send(context.Background(), notify.Report(at, tt.rows)); err != nil {
			t.Fatal(err)
		}
		if want := "\n\n" + tt.summary + "\nAt: 2026-11-01 13:05:00 UTC\n\n"; !strings.Contains(text, want) || !strings.HasSuffix(text, "…") {
			t.Errorf("%s: text %.120q… must keep %q and end with …", name, text, want)
		}
	}
}
