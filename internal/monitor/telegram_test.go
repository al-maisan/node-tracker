package monitor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/al-maisan/node-tracker/internal/health"
	"github.com/al-maisan/node-tracker/internal/httpx"
	"github.com/al-maisan/node-tracker/internal/notify"
	"github.com/al-maisan/node-tracker/internal/notify/telegram"
	"github.com/al-maisan/node-tracker/internal/state"
)

// A transient 408 for one alert followed by a 200 for the next must not
// drop the first one (issue #129).
func TestDeliverKeepsAlertAfterTelegramTimeout(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusRequestTimeout)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	var tick int
	m := newMonitor(&tick, nil)
	m.Notifiers = map[string]notify.Notifier{"tg": telegram.New("tg", srv.URL, "1:t", "1", httpx.NewClient())}
	d := &state.Data{}
	d.Enqueue(notify.Event{Target: "a", To: health.Lagging}, []string{"tg"}, 10)
	d.Enqueue(notify.Event{Target: "b", To: health.Lagging}, []string{"tg"}, 10)

	if pending := m.Deliver(context.Background(), d); pending != 2 {
		t.Fatalf("after 408: pending = %d, want 2", pending)
	}
	if pending := m.Deliver(context.Background(), d); pending != 0 || calls.Load() != 3 {
		t.Fatalf("pending = %d, calls = %d, want 0 and 3", pending, calls.Load())
	}
}
