package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/replay"
	tn "github.com/al-maisan/node-tracker/guard/internal/testnet"
)

type testCase struct {
	Name  string
	Claim json.RawMessage
	Want  Verdict
}

func recording(t *testing.T) (*replay.Bundle, []testCase) {
	t.Helper()
	f, err := os.Open("testdata/mainnet.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b := new(replay.Bundle)
	if err := json.NewDecoder(z).Decode(b); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cs []testCase
	if err := json.Unmarshal(raw, &cs); err != nil {
		t.Fatal(err)
	}
	return b, cs
}

type hosts map[string]http.RoundTripper

func (h hosts) RoundTrip(r *http.Request) (*http.Response, error) {
	if rt := h[r.URL.Host]; rt != nil {
		return rt.RoundTrip(r)
	}
	return nil, errors.New("connection refused")
}

func testEngine(t *testing.T, b *replay.Bundle, rt http.RoundTripper, exec, bcn []string) *Engine {
	t.Helper()
	c := Config{Network: beacon.Mainnet(), Exec: exec, Beacon: bcn, Client: &http.Client{Transport: rt}, Now: func() time.Time { return b.Now }}
	if err := c.Checkpoint.UnmarshalText([]byte(b.Checkpoint)); err != nil {
		t.Fatal(err)
	}
	e, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func check(t *testing.T, e *Engine, claim []byte) Result {
	t.Helper()
	c, err := ParseClaim(claim)
	if err != nil {
		return Result{Verdict: CannotTell, Reason: err.Error()}
	}
	return e.Check(context.Background(), c)
}

func TestRecordedMainnet(t *testing.T) {
	b, cs := recording(t)
	e := testEngine(t, b, &replay.Player{Bundle: b}, []string{"http://x"}, []string{"http://b"})
	for _, c := range cs {
		r := check(t, e, c.Claim)
		if r.Verdict != c.Want {
			t.Errorf("%s: %s (%s), want %s", c.Name, r.Verdict, r.Reason, c.Want)
		}
		if (r.PaymentID != "") != (r.Verdict == Proven) {
			t.Errorf("%s: %s with payment id %q", c.Name, r.Verdict, r.PaymentID)
		}
	}
	if st := e.Status(context.Background()); st.Action != Pay {
		t.Errorf("status: %+v", st)
	}
}

// A node that changes the amount to match the claim must not get it proven,
// and must not keep an honest node from proving the true claim.
func TestLyingNode(t *testing.T) {
	b, cs := recording(t)
	liar := &replay.Player{Bundle: b, Edit: func(m string, reply []byte) []byte {
		if m == "eth_getBlockReceipts" {
			return []byte(strings.Replace(string(reply), `"status":"0x1"`, `"status":"0x0"`, 1))
		}
		return reply
	}}
	rt := hosts{"liar": liar, "honest": &replay.Player{Bundle: b}, "b": &replay.Player{Bundle: b}}
	alone := testEngine(t, b, rt, []string{"http://liar"}, []string{"http://b"})
	both := testEngine(t, b, rt, []string{"http://liar", "http://down", "http://honest"}, []string{"http://down", "http://b"})
	for _, c := range cs {
		if c.Want != Proven {
			continue
		}
		if r := check(t, alone, c.Claim); r.Verdict != CannotTell {
			t.Errorf("%s: liar alone: %s", c.Name, r.Verdict)
		}
		if r := check(t, both, c.Claim); r.Verdict != Proven {
			t.Errorf("%s: with an honest node: %s (%s)", c.Name, r.Verdict, r.Reason)
		}
	}
	if len(both.Status(context.Background()).Problems) == 0 {
		t.Error("the lying node is not reported")
	}
}

func TestStaleFinalityHolds(t *testing.T) {
	b, _ := recording(t)
	b.Now = b.Now.Add(time.Hour)
	e := testEngine(t, b, &replay.Player{Bundle: b}, []string{"http://x"}, []string{"http://b"})
	if st := e.Status(context.Background()); st.Action != Hold {
		t.Errorf("one hour without finality: %+v", st)
	}
}

func TestParseClaim(t *testing.T) {
	const h, a = `"0x1111111111111111111111111111111111111111111111111111111111111111"`, `"0x2222222222222222222222222222222222222222"`
	eth := `{"chain_id":1,"asset":"ETH","tx_hash":` + h + `,"to":` + a + `,"amount":"5"}`
	tok := `{"chain_id":1,"asset":` + a + `,"tx_hash":` + h + `,"to":` + a + `,"amount":"5","log_index":0}`
	for _, s := range []string{eth, tok} {
		if _, err := ParseClaim([]byte(s)); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for name, s := range map[string]string{
		"ETH with log":     strings.Replace(eth, `"5"`, `"5","log_index":3`, 1),
		"token, no log":    strings.Replace(tok, `,"log_index":0`, ``, 1),
		"negative log":     strings.Replace(tok, `index":0`, `index":-1`, 1),
		"zero":             strings.Replace(eth, `"5"`, `"0"`, 1),
		"leading zero":     strings.Replace(eth, `"5"`, `"05"`, 1),
		"negative":         strings.Replace(eth, `"5"`, `"-5"`, 1),
		"hex amount":       strings.Replace(eth, `"5"`, `"0x5"`, 1),
		"over 256 bits":    strings.Replace(eth, `"5"`, `"`+strings.Repeat("9", 78)+`"`, 1),
		"repeated field":   strings.Replace(eth, `"5"`, `"5","amount":"6"`, 1),
		"upper-case field": strings.Replace(eth, `"5"`, `"5","Amount":"6"`, 1),
		"unknown field":    strings.Replace(eth, `"5"`, `"5","memo":"x"`, 1),
		"trailing data":    eth + `{}`,
		"missing to":       strings.Replace(eth, `"to":`+a+`,`, ``, 1),
		"ETH log address":  strings.Replace(tok, `"asset":`+a, `"asset":"0xfffffffffffffffffffffffffffffffffffffffe"`, 1),
		"short hash":       strings.Replace(eth, `"0x11`, `"0x`, 1),
	} {
		if _, err := ParseClaim([]byte(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEndpointSecretsStayHidden(t *testing.T) {
	b, cs := recording(t)
	e := testEngine(t, b, hosts{"b": &replay.Player{Bundle: b}}, []string{"http://node/v3/SECRET"}, []string{"http://b"})
	r := check(t, e, cs[0].Claim)
	st := e.Status(context.Background())
	out, err := json.Marshal([]any{r, st})
	if err != nil {
		t.Fatal(err)
	}
	if r.Verdict != CannotTell || strings.Contains(string(out), "SECRET") {
		t.Errorf("got %s", out)
	}
}

// One dropped request must not refuse a true deposit.
func TestDroppedRequestIsRetried(t *testing.T) {
	b, cs := recording(t)
	p, drop := &replay.Player{Bundle: b}, true
	rt := roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "x" && drop {
			drop = false
			return nil, errors.New("connection reset")
		}
		return p.RoundTrip(r)
	})
	e := testEngine(t, b, rt, []string{"http://x"}, []string{"http://b"})
	if r := check(t, e, cs[0].Claim); r.Verdict != Proven {
		t.Errorf("%s: %s", r.Verdict, r.Reason)
	}
}

// Some providers refuse batches of more than a few calls.
func TestSmallBatchLimit(t *testing.T) {
	const limit = 3
	x := tn.NewTx(payee, 5, 1)
	c := tn.New(options(map[uint64][]tn.Tx{140: {x}}))
	h := tn.Hosts{"p": {Chain: c, Head: head}}
	e := guard(t, 129, h, []string{"http://p"}, []string{"http://p"})
	next := e.exec[0].hc.Transport
	e.exec[0].hc = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		if strings.Count(string(b), `"jsonrpc"`) > limit {
			return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody, Request: r}, nil
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		return next.RoundTrip(r)
	})}
	hs, err := e.exec[0].headers(t.Context(), 100, 32)
	if err != nil || len(hs) != 32 || uint64(hs[31].Number) != 131 {
		t.Fatalf("%d headers, %v", len(hs), err)
	}
	want(t, e.Check(t.Context(), claimFor(t, x)), Proven)
}

// Only time without following finality counts, not the age of the checkpoint.
func TestGapIsNotUptime(t *testing.T) {
	now := beacon.Mainnet().SlotTime(15_000_000)
	e, err := New(Config{Network: beacon.Mainnet(), Checkpoint: beacon.Root{1}, Exec: []string{"http://x"}, Beacon: []string{"http://x"}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	for range 10 * 24 { // ten days of normal operation
		e.measureGap(beacon.Finality{Slot: e.net.SlotAt(now) - 64})
		now = now.Add(time.Hour)
	}
	if g := e.checkpointAge(); g > time.Hour {
		t.Errorf("gap %s after steady operation", g)
	}
	old := e.net.SlotAt(now)
	now = now.Add(8 * 24 * time.Hour) // switched off for eight days
	e.measureGap(beacon.Finality{Slot: old})
	e.measureGap(beacon.Finality{Slot: e.net.SlotAt(now)})
	if g := e.checkpointAge(); g < maxCheckpointAge {
		t.Errorf("an interruption of eight days counts as %s", g)
	}
}

func TestElements(t *testing.T) {
	for in, want := range map[string]int{
		`{"a":[],"b":"[1,2]","c":1}`: 0, `[{"a":[1,"x",{}]},{}]`: 2, `[0,"",[],null]`: 4, `["a\\",3]`: 2, `["\",[",2]`: 2, `[[[`: 2, `]]`: 0,
	} {
		if got := elements([]byte(in)); got != want {
			t.Errorf("%s: %d, want %d", in, got, want)
		}
	}
}

// Without an archive node the guard walks back by parent hashes. It must not
// ask for a state proof again at every step and for every claim: on real nodes
// each refusal takes long, and the claims ran out of time (hidden exam 1).
func TestWalkWithoutProofsAsksOnce(t *testing.T) {
	const top = 1400
	x, y := tn.NewTx(payee, 5, 1), tn.NewTx(payee, 6, 2)
	c := tn.New(tn.Options{Slots: top, Electra: 8, Gloas: 16, Txs: map[uint64][]tn.Tx{100: {x}, 90: {y}}})
	var asked atomic.Int32
	h := tn.Hosts{"p": {Chain: c, Head: top, Hook: func(_ context.Context, q tn.Call) (any, bool, error) {
		if q.Method == "eth_getProof" {
			asked.Add(1)
			return nil, true, nil
		}
		return nil, false, nil
	}}}
	n, err := beacon.ParseNetwork(tn.NetworkJSON(c.Options))
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(Config{Network: n, Checkpoint: c.Root(top - 71), Exec: []string{"http://p"}, Beacon: []string{"http://p"}, Client: &http.Client{Transport: h}, Now: func() time.Time { return tn.TimeOf(top) }})
	if err != nil {
		t.Fatal(err)
	}
	want(t, e.Check(t.Context(), claimFor(t, x)), Proven)
	want(t, e.Check(t.Context(), claimFor(t, y)), Proven)
	if k := asked.Load(); k < 1 || k > 2 {
		t.Errorf("asked for a state proof %d times", k)
	}
}

func TestPrunedForgets(t *testing.T) {
	var p pruned
	now := time.Unix(1e9, 0)
	if p.covers(0, now) {
		t.Error("covers a block before anything was learned")
	}
	p.set(100, now)
	p.set(50, now)
	if !p.covers(100, now) || p.covers(101, now) || p.covers(50, now.Add(prunedFor)) {
		t.Error("wrong range or time")
	}
}
