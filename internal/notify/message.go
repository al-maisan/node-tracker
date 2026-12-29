package notify

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/al-maisan/node-tracker/internal/explain"
	"github.com/al-maisan/node-tracker/internal/health"
)

var subjects = map[health.State]string{
	health.OK:          "🟢 %s is in sync",
	health.Lagging:     "🔴 %s is lagging",
	health.NodeDown:    "⚫ %s: node unreachable",
	health.NoReference: "🟡 %s: no reference reachable",
}

// still is the subject of a reminder that a bad state holds.
var still = map[health.State]string{
	health.Lagging:     "🔴 %s is still lagging",
	health.NodeDown:    "⚫ %s: node still unreachable",
	health.NoReference: "🟡 %s: still no reference reachable",
}

// was names a previous state in plain words.
var was = map[health.State]string{
	health.OK:          "in sync",
	health.Lagging:     "lagging",
	health.NodeDown:    "node unreachable",
	health.NoReference: "no independent reference answered",
}

// Render turns a state change or reminder into a message.
func Render(e Event) Message {
	subject := subjects[e.To]
	if e.From == e.To {
		subject = still[e.To]
	}
	var b strings.Builder
	if e.To != health.NodeDown {
		fmt.Fprintf(&b, "Node height: %s\n", Num(e.Node))
		fmt.Fprintf(&b, "Network height: %s%s\n", Num(e.Tip), via(e.TipFrom))
		fmt.Fprintf(&b, "Lag: %d blocks\n", e.Lag)
	}
	if e.Err != "" {
		// The plain cause first; the raw error stays as the details.
		plain := explain.Text(e.Err)
		if e.To == health.NoReference {
			plain = explain.References(e.Err)
		}
		if plain != "" {
			fmt.Fprintf(&b, "Error: %s\nDetails: %s\n", plain, e.Err)
		} else {
			fmt.Fprintf(&b, "Error: %s\n", e.Err)
		}
	}
	if e.From == e.To {
		if !e.Since.IsZero() {
			fmt.Fprintf(&b, "Since: %s (%s)\n", stamp(e.Since), span(e.At.Sub(e.Since)))
		}
	} else if w, ok := was[e.From]; ok {
		if !e.Since.IsZero() {
			w += fmt.Sprintf(" since %s (%s)", stamp(e.Since), span(e.At.Sub(e.Since)))
		}
		fmt.Fprintf(&b, "Was: %s\n", w)
	}
	fmt.Fprintf(&b, "At: %s", stamp(e.At))
	return Message{Subject: fmt.Sprintf(subject, e.Target), Body: b.String()}
}

// Row is one target's line in a status report.
type Row struct {
	Target string
	health.Observation
}

// Report renders a status report of all targets, sent regardless of state.
// The summary comes first, so a notifier that cuts long messages loses only
// the last targets.
func Report(at time.Time, rows []Row) Message {
	var b strings.Builder
	bad := 0
	for _, r := range rows {
		fmt.Fprintf(&b, "%s\n", r.Target)
		switch r.State {
		case health.NodeDown:
			bad++
			fmt.Fprintf(&b, "✗ node unreachable: %s\n\n", r.Err)
			continue
		case health.NoReference:
			bad++
			fmt.Fprintf(&b, "Network height: unknown, no independent reference answered: %s\n", r.Err)
		default:
			fmt.Fprintf(&b, "Network height: %s%s\n", Num(r.Tip), via(r.TipFrom))
		}
		mark := "✓"
		if r.State == health.Lagging {
			bad++
		}
		if r.State != health.OK {
			mark = "✗"
		}
		fmt.Fprintf(&b, "%s %s: %s (%d behind)\n\n", mark, r.NodeSource, Num(r.Node), r.Lag)
	}
	summary := "✅ All nodes in sync"
	if bad > 0 {
		summary = fmt.Sprintf("⚠️ %d of %d nodes need attention", bad, len(rows))
	}
	body := fmt.Sprintf("%s\nAt: %s\n\n%s", summary, stamp(at), strings.TrimSuffix(b.String(), "\n\n"))
	return Message{Subject: "🔗 Node sync status", Body: body}
}

// Test is the message sent by `node-tracker test-notify`.
func Test(at time.Time) Message {
	return Message{Subject: "🔔 node-tracker test message", Body: "If you can read this, alerts will reach you.\nAt: " + stamp(at)}
}

// Num formats n with thousands separators: 938266 -> "938,266".
func Num(n uint64) string {
	s := strconv.FormatUint(n, 10)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func via(src string) string {
	if src == "" {
		return ""
	}
	return " (" + src + ")"
}

// span formats d in days, hours and minutes: "1d 2h 5m", "45m".
func span(d time.Duration) string {
	m := int64(max(d, 0) / time.Minute)
	var parts []string
	for _, u := range []struct {
		n    int64
		unit string
	}{{m / 1440, "d"}, {m / 60 % 24, "h"}, {m % 60, "m"}} {
		if u.n > 0 {
			parts = append(parts, strconv.FormatInt(u.n, 10)+u.unit)
		}
	}
	if len(parts) == 0 {
		return "0m"
	}
	return strings.Join(parts, " ")
}

func stamp(t time.Time) string { return t.UTC().Format(time.DateTime + " UTC") }
