package l2

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
	"github.com/al-maisan/node-tracker/guard/internal/replay"
	"github.com/al-maisan/node-tracker/internal/httpx"
)

// fixture is a real session with one Ethereum and one layer-2 endpoint. All
// networks were recorded together: Ethereum's part is in one file.
type fixture struct {
	Now        time.Time         `json:"now,omitzero"`
	Checkpoint string            `json:"checkpoint,omitempty"`
	L1         map[string]string `json:"l1,omitempty"`
	L2         map[string]string `json:"l2,omitempty"`
	Cases      []fixtureCase     `json:"cases,omitempty"`

	chain uint64
}

type fixtureCase struct {
	Name  string          `json:"name"`
	Claim json.RawMessage `json:"claim"`
	Want  engine.Verdict  `json:"want"`
}

var chains = []uint64{10, 130, 8453, 42161}

const ethereum = 1

func path(chain uint64) string { return fmt.Sprintf("testdata/%d.json.gz", chain) }

func load(t testing.TB, chain uint64) *fixture {
	t.Helper()
	fx := &fixture{chain: chain}
	for _, c := range []uint64{ethereum, chain} {
		f, err := os.Open(path(c))
		if err != nil {
			t.Fatal(err)
		}
		z, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(json.NewDecoder(z).Decode(fx), f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return fx
}

func (fx *fixture) save(t testing.TB, chain uint64) {
	t.Helper()
	b, err := json.Marshal(fx)
	if err != nil {
		t.Fatal(err)
	}
	var z bytes.Buffer
	w, _ := gzip.NewWriterLevel(&z, gzip.BestCompression)
	_, err = w.Write(b)
	if err := errors.Join(err, w.Close(), os.WriteFile(path(chain), z.Bytes(), 0o644)); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d: %d bytes", chain, z.Len())
}

type hosts map[string]http.RoundTripper

func (h hosts) RoundTrip(r *http.Request) (*http.Response, error) {
	if rt := h[r.URL.Host]; rt != nil {
		return rt.RoundTrip(r)
	}
	return nil, errors.New("connection refused")
}

func (fx *fixture) l1() *replay.Player { return &replay.Player{Bundle: &replay.Bundle{Replies: fx.L1}} }

// l2 also answers batches cut in another way than the recorded ones: how the
// engine cuts them depends on timing.
func (fx *fixture) l2() *l2Player {
	p := &l2Player{Player: replay.Player{Bundle: &replay.Bundle{Replies: fx.L2}}, headers: map[string]json.RawMessage{}}
	for k, v := range fx.L2 {
		var qs []batchCall
		var rs []struct {
			ID     int
			Result json.RawMessage
		}
		if body, ok := strings.CutPrefix(k, "POST ["); ok && json.Unmarshal([]byte("["+body), &qs) == nil && json.Unmarshal([]byte(v), &rs) == nil {
			for _, r := range rs {
				p.headers[fmt.Sprint(qs[r.ID].Params[0])] = r.Result
			}
		}
	}
	return p
}

type batchCall struct {
	ID     int
	Params []any
}

type l2Player struct {
	replay.Player
	headers map[string]json.RawMessage
}

func (p *l2Player) RoundTrip(r *http.Request) (*http.Response, error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	var qs []batchCall
	if json.Unmarshal(b, &qs) != nil {
		return p.Player.RoundTrip(r)
	}
	var out []map[string]any
	for _, q := range qs {
		h := p.headers[fmt.Sprint(q.Params[0])]
		if h == nil {
			return nil, errors.New("header not in the recording")
		}
		out = append(out, map[string]any{"id": q.ID, "result": h})
	}
	if b, err = json.Marshal(out); err != nil {
		return nil, err
	}
	if p.Edit != nil {
		b = p.Edit("", b)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
}

func network(t testing.TB, fx *fixture, rt hosts, l2 ...string) *Network {
	t.Helper()
	hc, now := &http.Client{Transport: rt}, func() time.Time { return fx.Now }
	c := engine.Config{Network: beacon.Mainnet(), Exec: []string{"http://l1"}, Beacon: []string{"http://b"}, Client: hc, Now: now}
	if err := c.Checkpoint.UnmarshalText([]byte(fx.Checkpoint)); err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(c)
	if err != nil {
		t.Fatal(err)
	}
	if len(l2) == 0 {
		l2 = []string{"http://l2"}
	}
	n, err := New(e, fx.chain, l2, hc, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func check(t testing.TB, n *Network, claim []byte) engine.Result {
	t.Helper()
	c, err := engine.ParseClaim(claim)
	if err != nil {
		t.Fatal(err)
	}
	return n.Check(context.Background(), c)
}

func (fx *fixture) claim(t testing.TB, name string) []byte {
	t.Helper()
	for _, c := range fx.Cases {
		if c.Name == name {
			return c.Claim
		}
	}
	t.Skipf("no recorded %s", name)
	return nil
}

func edit(t testing.TB, claim []byte, key string, v any) []byte {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal(claim, &m); err != nil {
		t.Fatal(err)
	}
	if v == nil {
		delete(m, key)
	} else {
		m[key] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Real deposits, from the checkpoint to the receipt, with real proofs only.
func TestRecorded(t *testing.T) {
	for _, chain := range chains {
		t.Run(fmt.Sprint(chain), func(t *testing.T) {
			fx := load(t, chain)
			n := network(t, fx, hosts{"l1": fx.l1(), "b": fx.l1(), "l2": fx.l2()})
			for _, c := range fx.Cases {
				r := check(t, n, c.Claim)
				if r.Verdict != c.Want {
					t.Errorf("%s: %s (%s), want %s", c.Name, r.Verdict, r.Reason, c.Want)
				}
				if (r.PaymentID != "") != (r.Verdict == engine.Proven) || r.PaymentID != "" && !strings.HasPrefix(r.PaymentID, fmt.Sprintf("%d:0x", chain)) {
					t.Errorf("%s: %s with payment id %q", c.Name, r.Verdict, r.PaymentID)
				}
				if r.Trust == "" || r.Verdict == engine.Proven && !strings.HasPrefix(r.Trust, "WEAKER") {
					t.Errorf("%s: trust %q", c.Name, r.Trust)
				}
			}
			const other = "0x00000000000000000000000000000000000000aa"
			token, plain := fx.claim(t, "token"), fx.claim(t, "eth")
			for name, claim := range map[string][]byte{
				"token amount": edit(t, token, "amount", "123456789012345"), "token to": edit(t, token, "to", other), "token from": edit(t, token, "from", other),
				"token contract": edit(t, token, "asset", other), "token log": edit(t, token, "log_index", 1_000_000),
				"eth amount": edit(t, plain, "amount", "123456789012345"), "eth to": edit(t, plain, "to", other), "eth from": edit(t, plain, "from", other),
				"eth for token": edit(t, edit(t, token, "asset", "ETH"), "log_index", nil),
				"other chain":   edit(t, token, "chain_id", 1), "no such transaction": edit(t, token, "tx_hash", "0x"+strings.Repeat("ab", 32)),
				"recent, wrong amount": edit(t, fx.claim(t, "recent"), "amount", "123456789012345"),
			} {
				if r := check(t, n, claim); r.Verdict != engine.False && r.Verdict != engine.CannotTell {
					t.Errorf("%s: %s", name, r.Verdict)
				}
			}
		})
	}
}

// world is a fixture whose Ethereum state is synthetic but holds what the real
// contracts held, so that single values can be changed.
type world struct {
	*fixture
	header *eth.Header
	state  testState
	game   eth.Address // the one that accepts the "token" case
}

func (w *world) clone() *world {
	h, fx := *w.header, *w.fixture
	fx.L1 = maps.Clone(w.L1)
	c := &world{fixture: &fx, header: &h, state: testState{}, game: w.game}
	for a, x := range w.state {
		c.state[a] = &testAccount{x.code, maps.Clone(x.slots)}
	}
	return c
}

func newWorld(t testing.TB, chain uint64) *world {
	t.Helper()
	w := &world{fixture: load(t, chain), state: testState{}}
	n := network(t, w.fixture, hosts{"l1": w.l1(), "b": w.l1(), "l2": w.l2()})
	h, _, err := n.final(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c := *h
	w.header = &c
	r := check(t, n, w.claim(t, "token"))
	if r.Verdict != engine.Proven {
		t.Fatalf("%s: %s", r.Verdict, r.Reason)
	}
	if _, after, ok := strings.Cut(r.Trust, "dispute game "); ok {
		if err := w.game.UnmarshalText([]byte(after[:42])); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range w.L1 {
		var q struct {
			Method string
			Params []json.RawMessage
		}
		body, ok := strings.CutPrefix(k, "POST ")
		if !ok || json.Unmarshal([]byte(body), &q) != nil || q.Method != "eth_getProof" || string(q.Params[2]) != `"`+quantity(uint64(h.Number))+`"` {
			continue
		}
		var a eth.Address
		var slots []eth.Hash
		if err := errors.Join(json.Unmarshal(q.Params[0], &a), json.Unmarshal(q.Params[1], &slots)); err != nil {
			t.Fatal(err)
		}
		one := &fixture{L1: map[string]string{k: v}}
		e, err := engine.NewReader(beacon.Mainnet(), []string{"http://l1"}, &http.Client{Transport: one.l1()}, func() time.Time { return w.Now }, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := prove(context.Background(), e, new(engine.Preferred), h, a, slots...)
		if err != nil {
			t.Fatal(err)
		}
		for i, s := range slots {
			w.state.set(a, s, got.slots[i])
		}
		w.state[a].code = got.code
	}
	n.fillList(w)
	return w
}

// fillList makes up the list entries that were not recorded, as games of
// another type, and ends the list soon after the game.
func (n *Network) fillList(w *world) {
	if n.kind == arbitrum {
		return
	}
	s := word(slotGameList)
	base, count, created, end := eth.Keccak(s[:]), number32(w.state[n.factory].slots[s]), uint64(0), uint64(0)
	for i := range count {
		e, ok := w.state[n.factory].slots[plus(base, i)]
		if !ok || end != 0 {
			e = eth.Hash{3: 1}
			copy(e[4:12], u64(created))
			w.state.set(n.factory, plus(base, i), e)
		}
		created = entry(e).created()
		if entry(e).address() == w.game {
			end = i + 3
		}
		if end != 0 && i > end {
			w.state.set(n.factory, plus(base, i), eth.Hash{})
		}
	}
	w.state.set(n.factory, s, word(min(end, count)))
}

// quiet is an endpoint for Ethereum that has no other logs than the recorded.
func (fx *fixture) quiet() http.RoundTripper {
	p := fx.l1()
	return roundTrip(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		resp, err := p.RoundTrip(r)
		if err != nil && bytes.Contains(b, []byte(`"eth_getLogs"`)) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id":1,"result":[]}`)), Request: r}, nil
		}
		return resp, err
	})
}

// ask answers claim name on the changed state.
func (w *world) ask(t testing.TB, name string) engine.Result {
	t.Helper()
	srv := w.state.serve(w.quiet())
	n := network(t, w.fixture, hosts{"l1": srv, "b": w.l1(), "l2": w.l2()})
	h := *w.header
	h.StateRoot = srv.accounts.root
	n.final = func(context.Context) (*eth.Header, beacon.Finality, error) {
		return &h, beacon.Finality{ExecHash: h.ComputeHash()}, nil
	}
	return check(t, n, w.claim(t, name))
}

// recode replaces the game's code by one made from changed arguments, under
// which the factory lists it, as if it had been made that way.
func (w *world) recode(t testing.TB, n *Network, change func(args []byte) []byte, relist bool) {
	t.Helper()
	old := w.state[w.game].code
	key, code := "", eth.Bytes(nil)
	for k, v := range w.L1 {
		var r struct{ Result eth.Bytes }
		if strings.Contains(k, `"eth_getCode"`) && json.Unmarshal([]byte(v), &r) == nil && eth.Keccak(r.Result) == old {
			key, code = k, r.Result
		}
	}
	args := change(bytes.Clone(code[cloneArgs : len(code)-2]))
	code = clone(n.gameImpl, args)
	w.L1[key] = fmt.Sprintf(`{"id":1,"result":"%s"}`, func() []byte { b, _ := code.MarshalText(); return b }())
	w.state[w.game].code = eth.Keccak(code)
	if relist {
		claimed, extra, _ := n.decode(args, new(game))
		if extra == nil { // refused by decode: list it all the same
			extra = args[88 : len(args)-len(n.gameArgs)]
		}
		w.state.set(n.factory, inMap(gameUUID(n.gameType, claimed, extra), slotGames), w.entry(n))
	}
}

func (w *world) entry(n *Network) (e eth.Hash) {
	binary.BigEndian.PutUint32(e[:], n.gameType)
	s := w.state[w.game].slots[word(0)]
	copy(e[4:12], s[24:])
	copy(e[12:], w.game[:])
	return e
}

// change sets bytes [from, from+len) of a word, counted from the left.
func (s testState) change(a eth.Address, slot eth.Hash, from int, b ...byte) {
	v := s[a].slots[slot]
	copy(v[from:], b)
	s.set(a, slot, v)
}

func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// Every step on Ethereum, changed one at a time: none may still say PROVEN.
func TestTamperedGames(t *testing.T) {
	for _, chain := range []uint64{10, 130, 8453} {
		n := &Network{spec: specs[chain]}
		superGame := n.kind == superRoot
		slot0 := word(0)
		type tc struct {
			name string
			want engine.Verdict
			do   func(t *testing.T, w *world)
		}
		cases := []tc{
			{"nothing changed", engine.Proven, func(*testing.T, *world) {}},
			{"game open", engine.NotYet, func(_ *testing.T, w *world) {
				w.state.change(w.game, slot0, 15, 0)
				w.state.change(w.game, slot0, 16, u64(0)...)
			}},
			{"game lost", "", func(_ *testing.T, w *world) { w.state.change(w.game, slot0, 15, 1) }},
			{"unknown status", "", func(_ *testing.T, w *world) { w.state.change(w.game, slot0, 15, 3) }},
			{"resolved without a time", "", func(_ *testing.T, w *world) { w.state.change(w.game, slot0, 16, u64(0)...) }},
			{"resolved in the future", "", func(_ *testing.T, w *world) {
				w.state.change(w.game, slot0, 16, u64(uint64(w.header.Time)+1)...)
			}},
			{"not initialized", "", func(_ *testing.T, w *world) { w.state.change(w.game, slot0, 14, 0) }},
			{"another creation time", "", func(_ *testing.T, w *world) { w.state.change(w.game, slot0, 31, w.state[w.game].slots[slot0][31]^1) }},
			{"blacklisted", "", func(_ *testing.T, w *world) { w.state.set(n.registry, inMap(addrWord(w.game), slotBlacklist), word(1)) }},
			{"retired", "", func(_ *testing.T, w *world) {
				w.state.change(n.registry, word(slotRespected), 20, u64(uint64(w.header.Time))...)
			}},
			{"another type is respected now", engine.CannotTell, func(_ *testing.T, w *world) { w.state.change(n.registry, word(slotRespected), 28, 0, 0, 0, 1) }},
			{"not in the factory", "", func(_ *testing.T, w *world) {
				for k, v := range w.state[n.factory].slots {
					if v == w.entry(n) && k != plus(eth.Keccak(func() []byte { s := word(slotGameList); return s[:] }()), 0) && !w.listed(n, k) {
						w.state.set(n.factory, k, eth.Hash{})
					}
				}
			}},
			{"another root in the game's code", "", func(t *testing.T, w *world) {
				w.recode(t, n, func(a []byte) []byte { a[20] ^= 1; return a }, false)
			}},
			{"another game implementation", engine.CannotTell, func(_ *testing.T, w *world) {
				m := *specs[chain]
				m.gameImpl[0] ^= 1
				w.recode(t, &Network{spec: &m}, func(a []byte) []byte { return a }, false)
			}},
			{"another game contract", engine.CannotTell, func(_ *testing.T, w *world) { w.state[w.game].code[0] ^= 1 }},
			{"paused for all", engine.CannotTell, func(_ *testing.T, w *world) { w.pause(n, 0) }},
			{"paused here", engine.CannotTell, func(_ *testing.T, w *world) { w.pause(n, 1) }},
		}
		if superGame {
			cases = append(cases,
				tc{"delay not over", engine.NotYet, func(_ *testing.T, w *world) {
					w.state.change(w.game, slot0, 16, u64(uint64(w.header.Time)-number32(w.state[n.registry].slots[word(slotDelay)]))...)
				}},
				tc{"no delay set", engine.CannotTell, func(_ *testing.T, w *world) { w.state.set(n.registry, word(slotDelay), eth.Hash{}) }},
				tc{"was not respected", "", func(_ *testing.T, w *world) { w.state.set(w.game, word(slotWasRespected), eth.Hash{}) }},
				tc{"another fault proof program", engine.CannotTell, func(t *testing.T, w *world) {
					w.recode(t, n, func(a []byte) []byte { a[len(a)-len(n.gameArgs)] ^= 1; return a }, true)
				}},
				tc{"super root for another chain", "", func(t *testing.T, w *world) {
					w.resuper(t, n, func(p []byte) []byte { w.pair(n, p)[31] ^= 1; return p })
				}},
				tc{"super root names the chain twice", "", func(t *testing.T, w *world) {
					w.resuper(t, n, func(p []byte) []byte { return append(p, w.pair(n, p)...) })
				}},
				tc{"super root of version 2", "", func(t *testing.T, w *world) { w.resuper(t, n, func(p []byte) []byte { p[0] = 2; return p }) }},
				tc{"wrong output root in a good super root", engine.CannotTell, func(t *testing.T, w *world) {
					w.resuper(t, n, func(p []byte) []byte { w.pair(n, p)[40] ^= 1; return p })
				}},
			)
		} else {
			cases = append(cases,
				tc{"was not respected", "", func(_ *testing.T, w *world) { w.state.change(w.game, slot0, 13, 0) }},
				tc{"wrong output roots", engine.CannotTell, func(t *testing.T, w *world) {
					w.recode(t, n, func(a []byte) []byte {
						for i := 84 + 52; i < len(a); i += 32 {
							a[i] ^= 1
						}
						copy(a[20:52], a[len(a)-32:])
						return a
					}, true)
				}},
				tc{"TEE verifier switched off", engine.CannotTell, func(_ *testing.T, w *world) { w.state.set(n.contracts[5].addr, word(0), word(1)) }},
				tc{"ZK verifier switched off", engine.CannotTell, func(_ *testing.T, w *world) { w.state.set(n.contracts[6].addr, word(0), word(1)) }},
			)
		}
		for _, c := range n.contracts {
			cases = append(cases, tc{"code of the " + c.name, engine.CannotTell, func(_ *testing.T, w *world) { w.state[c.addr].code[5] ^= 1 }})
			if c.impl != (eth.Address{}) {
				cases = append(cases, tc{"upgrade of the " + c.name, engine.CannotTell, func(_ *testing.T, w *world) { w.state.change(c.addr, implSlot, 31, c.impl[19]^1) }})
			}
			for _, f := range c.fields {
				if f.want != nil {
					cases = append(cases, tc{"wiring of the " + c.name, engine.CannotTell, func(_ *testing.T, w *world) {
						w.state.change(c.addr, f.slot, 31-f.skip, w.state[c.addr].slots[f.slot][31-f.skip]^1)
					}})
				}
			}
		}
		real := newWorld(t, chain)
		for _, c := range cases {
			t.Run(fmt.Sprintf("%d/%s", chain, c.name), func(t *testing.T) {
				w := real.clone()
				c.do(t, w)
				r := w.ask(t, "token")
				if c.want == "" && (r.Verdict == engine.Proven || r.Verdict == engine.False) || c.want != "" && r.Verdict != c.want {
					t.Errorf("%s (%s), want %s", r.Verdict, r.Reason, c.want)
				}
			})
		}
	}
}

// listed says whether slot k is in the factory's list rather than its mapping.
func (w *world) listed(n *Network, k eth.Hash) bool {
	s := word(slotGameList)
	base, count := eth.Keccak(s[:]), number32(w.state[n.factory].slots[s])
	for i := range count {
		if plus(base, i) == k {
			return true
		}
	}
	return false
}

func (w *world) pause(n *Network, which int) {
	for _, c := range n.contracts {
		if c.name == "superchain config" {
			w.state.set(c.addr, c.fields[which].slot, word(uint64(w.header.Time)-60))
		}
	}
}

// pair is the chain's entry in a super root preimage.
func (w *world) pair(n *Network, p []byte) []byte {
	for q := p[9:]; len(q) > 0; q = q[64:] {
		if eth.Hash(q[:32]) == word(n.chain) {
			return q[:64]
		}
	}
	panic("no such chain")
}

// resuper changes the super root preimage and lists the game under its new hash.
func (w *world) resuper(t testing.TB, n *Network, change func([]byte) []byte) {
	w.recode(t, n, func(a []byte) []byte {
		p := change(bytes.Clone(a[88 : len(a)-len(n.gameArgs)]))
		h := eth.Keccak(p)
		copy(a[20:52], h[:])
		return slices.Concat(a[:88], p, n.gameArgs)
	}, true)
}

func TestTamperedArbitrum(t *testing.T) {
	n := &Network{spec: specs[42161]}
	type tc struct {
		name string
		want engine.Verdict
		do   func(w *world)
	}
	cases := []tc{
		{"nothing changed", engine.Proven, func(*world) {}},
		{"nothing confirmed", engine.NotYet, func(w *world) {
			for k := range w.state[n.outbox].slots {
				if k != word(0) && k != implSlot {
					w.state.set(n.outbox, k, eth.Hash{})
				}
			}
		}},
		{"other blocks confirmed", engine.NotYet, func(w *world) {
			for k := range w.state[n.outbox].slots {
				if k != word(0) && k != implSlot {
					w.state.change(n.outbox, k, 0, 1, 2, 3)
				}
			}
		}},
		{"paused", engine.CannotTell, func(w *world) { w.state.set(arbRollup, word(51), word(1)) }},
	}
	for _, c := range n.contracts {
		cases = append(cases, tc{"code of the " + c.name, engine.CannotTell, func(w *world) { w.state[c.addr].code[5] ^= 1 }},
			tc{"upgrade of the " + c.name, engine.CannotTell, func(w *world) { w.state.change(c.addr, implSlot, 31, c.impl[19]^1) }})
		if c.impl2 != (eth.Address{}) {
			cases = append(cases, tc{"upgrade of the second logic", engine.CannotTell, func(w *world) { w.state.change(c.addr, impl2Slot, 31, c.impl2[19]^1) }})
		}
		for _, f := range c.fields {
			cases = append(cases, tc{"wiring of the " + c.name, engine.CannotTell, func(w *world) {
				w.state.change(c.addr, f.slot, 31-f.skip, w.state[c.addr].slots[f.slot][31-f.skip]^1)
			}})
		}
	}
	real := newWorld(t, 42161)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := real.clone()
			c.do(w)
			if r := w.ask(t, "token"); r.Verdict != c.want {
				t.Errorf("%s (%s), want %s", r.Verdict, r.Reason, c.want)
			}
		})
	}
}

func TestBehind(t *testing.T) {
	g := &game{start: 1000, number: 7000}
	for num, want := range map[uint64]uint64{1: 0, 7000: 0, 7001: 0, 13_000: 0, 13_001: 1, 19_000: 1, 19_001: 2} {
		if got := g.behind(num); got != want {
			t.Errorf("block %d: %d, want %d", num, got, want)
		}
	}
	if (&game{time: 5}).behind(1<<40) != 0 {
		t.Error("a super root game has no steps")
	}
}

// Missing logs are not the same as no confirmation.
func TestNoLogs(t *testing.T) {
	fx := load(t, 42161)
	l1 := fx.l1()
	rt := roundTrip(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil || bytes.Contains(b, []byte(`"eth_getLogs"`)) {
			return nil, errors.New("connection refused")
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		return l1.RoundTrip(r)
	})
	if r := check(t, network(t, fx, hosts{"l1": rt, "b": l1, "l2": fx.l2()}), fx.claim(t, "token")); r.Verdict != engine.CannotTell {
		t.Errorf("%s (%s)", r.Verdict, r.Reason)
	}
}

// A layer-2 node that changes anything is not believed, and does not keep an
// honest one from proving the payment.
func TestLyingNode(t *testing.T) {
	for _, chain := range chains {
		fx := load(t, chain)
		claim := fx.claim(t, "token")
		for name, lie := range map[string]func(method string, b []byte) []byte{
			"receipts": func(m string, b []byte) []byte {
				if m == "eth_getBlockReceipts" {
					return bytes.Replace(b, []byte(`"status":"0x1"`), []byte(`"status":"0x0"`), 1)
				}
				return b
			},
			"no receipts": func(m string, b []byte) []byte {
				if m == "eth_getBlockReceipts" {
					return []byte(`{"id":1,"result":[]}`)
				}
				return b
			},
			"values": func(m string, b []byte) []byte {
				return bytes.ReplaceAll(b, []byte(`"value":"0x0"`), []byte(`"value":"0x1"`))
			},
			"huge": func(m string, b []byte) []byte {
				return append([]byte(`{"id":1,"result":[`), append(bytes.Repeat([]byte("{},"), 1<<20), []byte("{}]}")...)...)
			},
			"state roots": func(m string, b []byte) []byte {
				return bytes.ReplaceAll(b, []byte(`"stateRoot":"0x`), []byte(`"stateRoot":"0x0`))
			},
			"not JSON": func(string, []byte) []byte { return []byte("<html>") },
		} {
			liar := fx.l2()
			liar.Edit = lie
			rt := hosts{"l1": fx.l1(), "b": fx.l1(), "liar": liar, "l2": fx.l2()}
			if r := check(t, network(t, fx, rt, "http://liar"), claim); r.Verdict != engine.CannotTell {
				t.Errorf("%d, %s, liar alone: %s (%s)", chain, name, r.Verdict, r.Reason)
			}
			if r := check(t, network(t, fx, rt, "http://liar", "http://down", "http://l2"), claim); r.Verdict != engine.Proven {
				t.Errorf("%d, %s, with an honest node: %s (%s)", chain, name, r.Verdict, r.Reason)
			}
		}
	}
}

// A self-consistent block that a node made up is never final.
func TestInventedBlock(t *testing.T) {
	for _, chain := range chains {
		fx := load(t, chain)
		claim := fx.claim(t, "token")
		var c struct {
			TxHash eth.Hash `json:"tx_hash"`
		}
		if err := json.Unmarshal(claim, &c); err != nil {
			t.Fatal(err)
		}
		forged := map[string]string{}
		for k, v := range fx.L2 {
			forged[k] = v
		}
		for k, v := range fx.L2 {
			if !strings.Contains(k, `"eth_getBlockByHash"`) || !strings.Contains(k, "true") || !strings.Contains(v, c.TxHash.String()) {
				continue
			}
			var h struct{ Result eth.Header }
			var m map[string]map[string]any
			_ = json.Unmarshal([]byte(v), &m) // some fields are not objects
			if err := json.Unmarshal([]byte(v), &h); err != nil {
				t.Fatal(err)
			}
			old := h.Result.ComputeHash()
			h.Result.Miner[0] ^= 1
			m["result"]["miner"], m["result"]["hash"] = h.Result.Miner, h.Result.ComputeHash()
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			to := h.Result.ComputeHash().String()
			delete(forged, k)
			forged[strings.Replace(k, old.String(), to, 1)] = string(b)
			for k, v := range fx.L2 {
				if strings.Contains(k, `"eth_getBlockReceipts"`) && strings.Contains(k, old.String()) {
					forged[strings.Replace(k, old.String(), to, 1)] = v
				}
			}
		}
		liar := (&fixture{L2: forged}).l2()
		r := check(t, network(t, fx, hosts{"l1": fx.l1(), "b": fx.l1(), "l2": liar}), claim)
		if r.Verdict != engine.CannotTell || !strings.Contains(r.Reason, "accepted") {
			t.Errorf("%d: %s (%s)", chain, r.Verdict, r.Reason)
		}
	}
}

func TestStaleFinality(t *testing.T) {
	fx := load(t, 130)
	fx.Now = fx.Now.Add(2 * maxViewAge)
	if r := check(t, network(t, fx, hosts{"l1": fx.l1(), "b": fx.l1(), "l2": fx.l2()}), fx.claim(t, "token")); r.Verdict != engine.CannotTell {
		t.Errorf("%s (%s)", r.Verdict, r.Reason)
	}
}

func TestNewRefuses(t *testing.T) {
	fx := load(t, 130)
	n := network(t, fx, hosts{})
	for _, chain := range []uint64{0, 1, 11155420} {
		if _, err := New(n.l1, chain, []string{"http://x"}, http.DefaultClient, time.Now, nil); err == nil {
			t.Errorf("chain %d accepted", chain)
		}
	}
	if _, err := New(n.l1, 10, nil, http.DefaultClient, time.Now, nil); err == nil {
		t.Error("no endpoint accepted")
	}
}

// A block with a post-exec transaction (Lagoon) reports gas that the sequencer
// chose. There, "only 21000 gas" must not count as "no code ran".
func TestDepositsAndGas(t *testing.T) {
	from, to := eth.Address{19: 1}, eth.Address{19: 2}
	claim, err := engine.ParseClaim([]byte(fmt.Sprintf(`{"chain_id":10,"asset":"ETH","tx_hash":"0x%064x","to":"%s","from":"%s","amount":"7"}`, 0, to, from)))
	if err != nil {
		t.Fatal(err)
	}
	n := &Network{spec: specs[10]}
	ask := func(typ eth.Uint, status eth.Uint, value int64, gas uint64) engine.Verdict {
		x := &tx{From: &from}
		x.Type, x.To, x.Gas = typ, &to, 21000
		x.Value.SetInt64(value)
		x.Opaque = true
		r := &eth.Receipt{Status: &status, GasUsed: gas}
		b := &block{Block: eth.Block{Header: &eth.Header{}, Txs: []*eth.Tx{&x.Tx}, Receipts: []*eth.Receipt{r}}, txs: []*tx{x}}
		v, _, _ := n.judge(claim, b, 0)
		return v
	}
	for name, c := range map[string]struct {
		got, want engine.Verdict
	}{
		"deposit":               {ask(opDeposit, 1, 7, 21000), engine.Proven},
		"failed deposit":        {ask(opDeposit, 0, 7, 21000), engine.False},
		"unknown type":          {ask(0x79, 1, 7, 21000), engine.CannotTell},
		"post-exec transaction": {ask(opPostExec, 1, 7, 21000), engine.CannotTell},
		"Arbitrum type on OP":   {ask(arbDeposit, 1, 7, 21000), engine.CannotTell},
		"another amount":        {ask(opDeposit, 1, 6, 21000), engine.CannotTell},
	} {
		if c.got != c.want {
			t.Errorf("%s: %s, want %s", name, c.got, c.want)
		}
	}
	// A failed deposit still leaves the minted ETH with its sender.
	x := &tx{From: &to, Mint: new(eth.Big)}
	x.Mint.SetInt64(7)
	x.Type, x.To = opDeposit, &to
	b := &block{Block: eth.Block{Header: &eth.Header{}, Txs: []*eth.Tx{&x.Tx}, Receipts: []*eth.Receipt{{Status: new(eth.Uint)}}}, txs: []*tx{x}}
	if v, _, _ := n.judge(claim, b, 0); v != engine.CannotTell {
		t.Errorf("failed deposit with mint to its sender: %s", v)
	}
	// Real plain transfer, claimed with another amount.
	fx := load(t, 130)
	rn := network(t, fx, hosts{"l1": fx.l1(), "b": fx.l1(), "l2": fx.l2()})
	c, err := engine.ParseClaim(edit(t, fx.claim(t, "eth"), "amount", "1"))
	if err != nil {
		t.Fatal(err)
	}
	r := rn.Check(context.Background(), c)
	if r.Verdict != engine.False {
		t.Fatalf("plain transfer: %s (%s)", r.Verdict, r.Reason)
	}
	for k, v := range rn.blocks.runs {
		if k.hash == r.Block.Hash {
			v.v.Receipts[r.Block.TxPos].GasUsed = gasNotProven
			if got, _, _ := rn.judge(c, v.v, r.Block.TxPos); got != engine.CannotTell {
				t.Errorf("plain transfer, gas not proven: %s", got)
			}
		}
	}
}

func TestTypes(t *testing.T) {
	for _, c := range []struct {
		k    kind
		t    uint64
		want bool
	}{{superRoot, 2, true}, {superRoot, 0x7e, true}, {superRoot, 0x7d, false}, {superRoot, 0x64, false}, {aggregate, 0x79, false}, {arbitrum, 0x64, true}, {arbitrum, 0x67, false}, {arbitrum, 0x78, false}, {arbitrum, 0x7e, false}, {superRoot, 5, false}} {
		if got := c.k.known(c.t); got != c.want {
			t.Errorf("kind %d, type %#x: %v", c.k, c.t, got)
		}
	}
}

// TestRecord makes the fixtures anew: GUARD_RECORD names a JSON file with
// {"10":{"token":{claim},..},..}, GUARD_CHECKPOINT a finalized beacon root and
// GUARD_L1 (a list), GUARD_BEACON and GUARD_L2_<chain> the endpoints.
func TestRecord(t *testing.T) {
	src := os.Getenv("GUARD_RECORD")
	if src == "" {
		t.Skip("only on request")
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	var in map[uint64]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	want := map[string]engine.Verdict{"failed": engine.False, "recent": engine.NotYet}
	base := httpx.NewClient()
	recs := map[string]*replay.Recorder{}
	rt := roundTrip(func(r *http.Request) (*http.Response, error) { return recs[r.URL.Host].RoundTrip(r) })
	rec := func(raw string) *replay.Recorder {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		recs[u.Host] = &replay.Recorder{Next: base.Transport, Got: map[string]string{}}
		return recs[u.Host]
	}
	exec := strings.Split(os.Getenv("GUARD_L1"), ",")
	var l1 []*replay.Recorder
	for _, u := range append(slices.Clone(exec), os.Getenv("GUARD_BEACON")) {
		l1 = append(l1, rec(u))
	}
	now := time.Now().UTC().Truncate(time.Second)
	c := engine.Config{Network: beacon.Mainnet(), Exec: exec, Beacon: []string{os.Getenv("GUARD_BEACON")}, Client: &http.Client{Transport: rt, Timeout: base.Timeout}, Now: func() time.Time { return now }}
	if err := c.Checkpoint.UnmarshalText([]byte(os.Getenv("GUARD_CHECKPOINT"))); err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, chain := range chains {
		fx, u := new(fixture), os.Getenv(fmt.Sprintf("GUARD_L2_%d", chain))
		fx.L2 = rec(u).Got
		var all *Network
		for _, name := range slices.Sorted(maps.Keys(in[chain])) {
			v, claim := engine.Proven, in[chain][name]
			if w, ok := want[name]; ok {
				v = w
			}
			n, err := New(e, chain, []string{u}, c.Client, c.Now, nil)
			if err != nil {
				t.Fatal(err)
			}
			if all == nil {
				all = n
			}
			// Once with what earlier claims left behind, once from nothing.
			for _, n := range []*Network{all, n} {
				if r := check(t, n, claim); r.Verdict != v {
					t.Errorf("%d %s: %s (%s)", chain, name, r.Verdict, r.Reason)
				}
			}
			fx.Cases = append(fx.Cases, fixtureCase{name, claim, v})
		}
		fx.save(t, chain)
	}
	all := map[string]string{}
	for _, r := range l1 {
		for k, v := range r.Got {
			if all[k] == "" || !strings.Contains(v, `"error"`) && !strings.Contains(v, `"result":null`) && !strings.Contains(v, `"result": null`) {
				all[k] = v
			}
		}
	}
	(&fixture{Now: now, Checkpoint: os.Getenv("GUARD_CHECKPOINT"), L1: all}).save(t, ethereum)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
