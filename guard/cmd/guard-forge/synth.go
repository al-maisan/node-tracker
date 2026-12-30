package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"time"

	bls "github.com/consensys/gnark-crypto/ecc/bls12-381"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// A synthetic sync committee: 512 seats that all hold secret key 1, so the
// aggregate of n seats signs with key n. The guard checks it like any other.
const (
	synthSlot = 15_990_400 // later than every recorded block
	pubkeyOne = "0x97f1d3a73197d7942695638c4fa9ac0fc3688c4f9774b905a14e3a3f171bac586c55e83ff97a1aeffb3af00adb22c6bb"
)

type h32 = [32]byte

func pair(a, b h32) h32 { return sha256.Sum256(append(append([]byte{}, a[:]...), b[:]...)) }

func leafU64(v uint64) (r h32) { binary.LittleEndian.PutUint64(r[:], v); return r }

// climb is the root that leaf reaches at gindex with the given siblings.
func climb(leaf h32, branch []h32, gindex uint64) h32 {
	for i, s := range branch {
		if gindex>>i&1 == 1 {
			leaf = pair(s, leaf)
		} else {
			leaf = pair(leaf, s)
		}
	}
	return leaf
}

func hexes(b []h32) []string {
	out := make([]string, len(b))
	for i, x := range b {
		out[i] = eth.Hash(x).String()
	}
	return out
}

type beaconHeader struct {
	slot        uint64
	state, body h32
}

func (h beaconHeader) root() h32 {
	z := h32{}
	z2 := pair(z, z)
	return pair(pair(pair(leafU64(h.slot), leafU64(7)), pair(z, h.state)), pair(pair(h.body, z), z2))
}

func (h beaconHeader) json() map[string]any {
	return map[string]any{"slot": fmt.Sprint(h.slot), "proposer_index": "7", "parent_root": eth.Hash{}.String(),
		"state_root": eth.Hash(h.state).String(), "body_root": eth.Hash(h.body).String()}
}

func siblings(gindex uint64) []h32 {
	out := make([]h32, bits.Len64(gindex)-1)
	for i := range out {
		out[i] = sha256.Sum256([]byte{byte(gindex), byte(i)})
	}
	return out
}

const (
	giBlockHash = 812
	giCommittee = 86
	giFinal     = 169
)

// lightHeader is a beacon block that commits to the execution block exec.
func lightHeader(slot uint64, exec, state h32) (beaconHeader, map[string]any) {
	br := siblings(giBlockHash)
	h := beaconHeader{slot, state, climb(exec, br, giBlockHash)}
	return h, map[string]any{"beacon": h.json(), "execution_block_hash": eth.Hash(exec).String(), "execution_branch": hexes(br)}
}

// finalityUpdate builds an update that is consistent in every hash. Only the
// signature tells it from a real one; sign says whether to make a valid one.
func finalityUpdate(fin beaconHeader, finJSON map[string]any, exec h32, attSlot uint64, sign bool) (map[string]any, error) {
	br := siblings(giFinal)
	att, attJSON := lightHeader(attSlot, exec, climb(fin.root(), br, giFinal))
	bitsField := make([]byte, 64)
	for i := range bitsField {
		bitsField[i] = 0xff
	}
	sig := make([]byte, 96)
	sig[0] = 0xc0
	if sign {
		n := beacon.Mainnet()
		var version h32
		for _, f := range n.Forks {
			if f.Epoch <= attSlot/n.SlotsPerEpoch {
				copy(version[:], f.Version)
			}
		}
		d := pair(version, n.GenesisValidatorsRoot)
		dom := h32{7}
		copy(dom[4:], d[:28])
		msg := pair(att.root(), dom)
		p, err := bls.HashToG2(msg[:], []byte("BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_"))
		if err != nil {
			return nil, err
		}
		p.ScalarMultiplication(&p, big.NewInt(512))
		s := p.Bytes()
		sig = s[:]
	}
	return map[string]any{"data": map[string]any{"attested_header": attJSON, "finalized_header": finJSON, "finality_branch": hexes(br),
		"sync_aggregate": map[string]any{"sync_committee_bits": "0x" + hex.EncodeToString(bitsField), "sync_committee_signature": "0x" + hex.EncodeToString(sig)},
		"signature_slot": fmt.Sprint(attSlot + 1)}}, nil
}

type synthChain struct {
	checkpoint        string
	bootstrap, update []byte
	now               time.Time
}

// newSynthChain makes a beacon chain whose finalized execution block is exec.
func newSynthChain(exec h32) (*synthChain, error) {
	key, err := hex.DecodeString(pubkeyOne[2:])
	if err != nil {
		return nil, err
	}
	var b [64]byte
	copy(b[:], key)
	k := h32(sha256.Sum256(b[:]))
	layer := k
	for range 9 {
		layer = pair(layer, layer)
	}
	br := siblings(giCommittee)
	cp, cpJSON := lightHeader(synthSlot, exec, climb(pair(layer, k), br, giCommittee))
	keys := make([]string, 512)
	for i := range keys {
		keys[i] = pubkeyOne
	}
	boot, err := json.Marshal(map[string]any{"data": map[string]any{"header": cpJSON,
		"current_sync_committee":        map[string]any{"pubkeys": keys, "aggregate_pubkey": pubkeyOne},
		"current_sync_committee_branch": hexes(br)}})
	if err != nil {
		return nil, err
	}
	u, err := finalityUpdate(cp, cpJSON, exec, synthSlot+64, true)
	if err != nil {
		return nil, err
	}
	up, err := json.Marshal(u)
	return &synthChain{eth.Hash(cp.root()).String(), boot, up, beacon.Mainnet().SlotTime(synthSlot + 96)}, err
}

// The forger's own encoder of receipts.

func rlpStr(out, b []byte) []byte {
	if len(b) == 1 && b[0] < 0x80 {
		return append(out, b[0])
	}
	return append(rlpLen(out, 0x80, len(b)), b...)
}

func rlpLen(out []byte, base byte, n int) []byte {
	if n < 56 {
		return append(out, base+byte(n))
	}
	l := big.NewInt(int64(n)).Bytes()
	return append(append(out, base+55+byte(len(l))), l...)
}

func rlpWrap(p []byte) []byte { return append(rlpLen(nil, 0xc0, len(p)), p...) }

func unhex(s string) []byte {
	b, err := hex.DecodeString(s[min(2, len(s)):])
	if err != nil {
		return nil
	}
	return b
}

func encodeReceipt(r *rpcReceipt) []byte {
	b := rlpStr(rlpStr(rlpStr(nil, num(r.Status).Bytes()), num(r.Cumulative).Bytes()), unhex(r.Bloom))
	var logs []byte
	for _, l := range r.Logs {
		var ts []byte
		for _, t := range l.Topics {
			ts = rlpStr(ts, unhex(t))
		}
		logs = append(logs, rlpWrap(rlpStr(append(rlpStr(nil, unhex(l.Address)), rlpWrap(ts)...), unhex(l.Data)))...)
	}
	b = rlpWrap(append(b, rlpWrap(logs)...))
	if t := num(r.Type).Uint64(); t != 0 {
		b = append([]byte{byte(t)}, b...)
	}
	return b
}

var errEdit = errors.New("edit does not apply to this block")
