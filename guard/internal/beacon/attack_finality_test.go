package beacon_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	bls "github.com/consensys/gnark-crypto/ecc/bls12-381"
	"github.com/consensys/gnark-crypto/ecc/bls12-381/fp"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
	tn "github.com/al-maisan/node-tracker/guard/internal/testnet"
)

type obj = map[string]any

// Electra starts in slot 64, Gloas in slot 128.
var forks = tn.Options{Slots: 230, Electra: 8, Gloas: 16}

func recode[T any](t testing.TB, v any) *T {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	out := new(T)
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func store(t testing.TB, c *tn.Chain, checkpoint, now uint64) *beacon.Store {
	t.Helper()
	n, err := beacon.ParseNetwork(tn.NetworkJSON(c.Options))
	if err != nil {
		t.Fatal(err)
	}
	s := beacon.NewStore(n, func() time.Time { return tn.TimeOf(now) })
	if err := s.Bootstrap(c.Root(checkpoint), recode[beacon.Bootstrap](t, c.Bootstrap(checkpoint))); err != nil {
		t.Fatalf("bootstrap at %d: %v", checkpoint, err)
	}
	return s
}

func apply(t testing.TB, s *beacon.Store, u obj) (beacon.Finality, error) {
	t.Helper()
	return s.Apply(recode[beacon.Update](t, u))
}

// follow walks the committees from the checkpoint's period up to period p.
func follow(t testing.TB, s *beacon.Store, c *tn.Chain, p uint64) {
	t.Helper()
	for q := s.NextNeeded() - 1; q < p; q++ {
		if _, err := apply(t, s, c.Update(q*32+24, q*32+25, tn.Seats, true)); err != nil {
			t.Fatalf("update of period %d: %v", q, err)
		}
	}
}

// A committee of a past period has nothing at stake any more. Once finality
// has moved on, its signature must not make new "finalized" blocks.
func TestAttackOldCommitteeRewritesHistory(t *testing.T) {
	honest := tn.New(forks)
	o := forks
	o.ForkAt, o.Salt = 41, 1
	evil := tn.New(o)
	s := store(t, honest, 8, 200)
	follow(t, s, honest, 6)
	if _, err := apply(t, s, honest.Update(199, 200, tn.Seats, false)); err != nil {
		t.Fatal(err)
	}
	f, err := apply(t, s, evil.Update(64, 65, 342, false)) // signed by the committee of period 2; the store is in period 6
	if err == nil {
		t.Errorf("a committee four periods old finalized forged slot %d (execution %s)", f.Slot, f.ExecHash)
	}
	for _, x := range s.Finals() {
		if x.Slot == 48 && x.Root == evil.Root(48) {
			t.Error("the forged block is now an anchor for payments")
		}
	}
}

// Honest data must pass in every format, at both forks and at period ends.
func TestHeldForkBoundaries(t *testing.T) {
	for _, full := range []bool{false, true} {
		o := forks
		o.FullHeader = full
		c := tn.New(o)
		s := store(t, c, 8, 230)
		for att := uint64(24); att < 229; att++ {
			if s.NextNeeded() <= (att+2)/32 {
				follow(t, s, c, (att+2)/32)
			}
			for _, sig := range []uint64{att + 1, att + 2} {
				if _, err := apply(t, s, c.Update(att, sig, 342, false)); err != nil {
					t.Fatalf("full=%v attested %d signed %d: %v", full, att, sig, err)
				}
			}
		}
		for _, cp := range []uint64{1, 31, 32, 63, 64, 127, 128, 129} {
			store(t, c, cp, 230)
		}
	}
}

// A checkpoint late in its period is newer than the finality in that period's
// best update, which must still name the next committee.
func TestHeldLateCheckpoint(t *testing.T) {
	c := tn.New(forks)
	s := store(t, c, 30, 230)
	follow(t, s, c, 6)
	if f, err := apply(t, s, c.Update(199, 200, 342, false)); err != nil || f.Slot != 176 {
		t.Error(f, err)
	}
}

// Forged variants of a valid update are refused and leave the store alone.
func TestHeldMutatedUpdates(t *testing.T) {
	c := tn.New(forks)
	o := forks
	o.ForkAt, o.Salt = 100, 1
	evil := tn.New(o)
	for name, edit := range map[string]func(u obj){
		"341 seats":             func(u obj) { u["sync_aggregate"] = c.Update(150, 151, 341, false)["sync_aggregate"] },
		"signature of a fork":   func(u obj) { u["sync_aggregate"] = evil.Update(150, 151, 512, false)["sync_aggregate"] },
		"other signature slot":  func(u obj) { u["signature_slot"] = "159" }, // same period and fork: harmless
		"next period signature": func(u obj) { u["signature_slot"] = "160" },
		"forged finalized":      func(u obj) { u["finalized_header"] = evil.Update(150, 151, 0, false)["finalized_header"] },
		"finalized = attested":  func(u obj) { u["finalized_header"] = u["attested_header"] },
		"forged attested":       func(u obj) { u["attested_header"] = evil.Update(150, 151, 0, false)["attested_header"] },
		"extra padding": func(u obj) {
			u["finality_branch"] = append(make([]eth.Hash, 1000), u["finality_branch"].([]eth.Hash)...) // harmless
		},
		"nonzero padding": func(u obj) { u["finality_branch"] = append([]eth.Hash{{1}}, u["finality_branch"].([]eth.Hash)...) },
		"short branch":    func(u obj) { u["finality_branch"] = u["finality_branch"].([]eth.Hash)[1:] },
		"no bits":         func(u obj) { u["sync_aggregate"] = obj{"sync_committee_bits": "0x", "sync_committee_signature": "0x"} },
		"infinity signature": func(u obj) {
			u["sync_aggregate"].(obj)["sync_committee_signature"] = "0xc0" + strings.Repeat("00", 95)
		},
		"empty":        func(u obj) { clear(u) },
		"far future":   func(u obj) { u["signature_slot"] = "18446744073709551615" },
		"forged next":  func(u obj) { u["next_sync_committee"] = tn.NewCommittee(99).JSON() },
		"next, no key": func(u obj) { u["next_sync_committee"] = obj{} },
		"execution hash": func(u obj) {
			u["finalized_header"].(obj)["execution_block_hash"] = eth.Hash{7}
		},
	} {
		s := store(t, c, 129, 230)
		u := c.Update(150, 151, tn.Seats, true)
		edit(u)
		f, err := apply(t, s, u)
		harmless := name == "other signature slot" || name == "extra padding"
		if (err == nil) != harmless || (harmless && f.Root != c.Root(128)) {
			t.Errorf("%s: %v %v", name, f, err)
		}
		if s.Conflict() != nil {
			t.Errorf("%s: a lie stopped the chain: %v", name, s.Conflict())
		}
		if f, _ := s.Latest(); !harmless && f.Root != c.Root(129) {
			t.Errorf("%s: a refused update changed the store", name)
		}
	}
}

// bootstrapWith builds a store whose checkpoint names an arbitrary committee.
func bootstrapWith(t *testing.T, k *tn.Committee) (*beacon.Store, error) {
	n, _ := beacon.ParseNetwork(tn.NetworkJSON(forks))
	s := beacon.NewStore(n, func() time.Time { return tn.TimeOf(60) })
	state, body := map[uint64]eth.Hash{54: k.Root()}, map[uint64]eth.Hash{812: {5}}
	h := obj{"slot": "9", "proposer_index": "0", "parent_root": eth.Hash{}, "state_root": tn.Node(state, 1), "body_root": tn.Node(body, 1)}
	b := recode[beacon.Bootstrap](t, obj{"header": obj{"beacon": h, "execution_block_hash": eth.Hash{5}, "execution_branch": tn.Branch(body, 812)},
		"current_sync_committee": k.JSON(), "current_sync_committee_branch": tn.Branch(state, 54)})
	return s, s.Bootstrap(b.Header.Beacon.Root(), b)
}

func TestHeldBLSEdges(t *testing.T) {
	clone := func() *tn.Committee {
		c := tn.NewCommittee(0)
		return &tn.Committee{SK: append(c.SK[:0:0], c.SK...), PK: append(c.PK[:0:0], c.PK...)}
	}
	k := clone()
	k.PK[7] = bls.G1Affine{}
	if _, err := bootstrapWith(t, k); err == nil {
		t.Error("infinity key accepted")
	}
	k = clone()
	for x := uint64(1); ; x++ { // a curve point outside the subgroup
		var p bls.G1Affine
		var y2, four fp.Element
		p.X.SetUint64(x)
		four.SetUint64(4)
		y2.Square(&p.X).Mul(&y2, &p.X).Add(&y2, &four)
		if p.Y.Sqrt(&y2) != nil && !p.IsInSubGroup() {
			k.PK[7] = p
			break
		}
	}
	if _, err := bootstrapWith(t, k); err == nil {
		t.Error("key outside the subgroup accepted")
	}
	k = clone()
	for i := range k.SK { // one validator may hold many seats
		k.SK[i], k.PK[i] = k.SK[i%2], k.PK[i%2]
	}
	s, err := bootstrapWith(t, k)
	if err != nil {
		t.Fatal("duplicate seats:", err)
	}
	c := tn.New(forks)
	u := c.Update(24, 25, 0, false)
	u["sync_aggregate"] = k.Sign(tn.SigningRoot(forks, c.Root(24), 25), 343)
	if _, err := apply(t, s, u); err != nil {
		t.Error("duplicate seats must verify:", err)
	}
	for i := range k.SK { // keys that cancel out
		if i%2 == 1 {
			k.SK[i].Neg(&k.SK[i-1])
			k.PK[i].Neg(&k.PK[i-1])
		}
	}
	if s, err = bootstrapWith(t, k); err != nil {
		t.Fatal(err)
	}
	u["sync_aggregate"] = k.Sign(tn.SigningRoot(forks, c.Root(24), 25), 512)
	if _, err := apply(t, s, u); err == nil {
		t.Error("infinity aggregate accepted")
	}
}

// Signatures that contradict each other in one slot must stop the chain.
func TestHeldConflictSameSlot(t *testing.T) {
	c := tn.New(forks)
	o := forks
	o.ForkAt, o.Salt = 130, 1
	evil := tn.New(o)
	s := store(t, c, 129, 230)
	if _, err := apply(t, s, c.Update(152, 153, 512, false)); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(t, s, evil.Update(152, 153, 342, false)); !errors.Is(err, beacon.ErrConflict) || s.Conflict() == nil {
		t.Error("no conflict:", err)
	}
}

// The Gloas positions, derived from the containers in the specification
// (progressive containers put chunks left and the rest right, in layers of
// 1, 4, 16, 64) and compared with testnet's, which honest data above uses.
func TestHeldGloasPositions(t *testing.T) {
	field := func(root uint64, i uint64) uint64 {
		g, size, depth := 2*root, uint64(1), 0
		for ; i >= size; depth += 2 {
			i, size, g = i-size, 4*size, 2*g+1
		}
		return (2*g)<<depth | i
	}
	for name, v := range map[string][2]uint64{
		"finalized root": {field(1, 20)*2 + 1, 735}, "current": {field(1, 22), 2945}, "next": {field(1, 23), 2946},
		"bid parent hash": {field(field(1, 10)*2, 0), 2856},
	} {
		if v[0] != v[1] {
			t.Errorf("%s: %d, code uses %d", name, v[0], v[1])
		}
	}
}
