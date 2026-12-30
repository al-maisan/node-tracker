// Package testnet builds a small synthetic chain with its own sync
// committees, so that forged and honest light-client data and execution
// evidence can be made offline. For tests only.
package testnet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/bits"
	"net/http"
	"strings"
	"sync"
	"time"

	bls "github.com/consensys/gnark-crypto/ecc/bls12-381"
	"github.com/consensys/gnark-crypto/ecc/bls12-381/fr"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

const (
	SlotsPerEpoch  = 8
	SlotsPerPeriod = 32
	SecondsPerSlot = 12
	ChainID        = 7777
	Genesis        = 946684800 - 1<<20 // before the clock of testing/synctest
	Seats          = 512
)

type obj = map[string]any

// Options describe a chain with one execution block per slot.
type Options struct {
	Slots          uint64
	Electra, Gloas uint64            // fork epochs; Deneb is genesis
	FullHeader     bool              // serve whole execution headers before Gloas
	ForkAt         uint64            // from this slot on, the chain differs
	Salt           byte              // by this much (0: the honest chain)
	Txs            map[uint64][]Tx   // by slot
	History        map[uint64]uint64 // state of block k proves the hash of block v (EIP-2935)
}

// Tx is a plain transfer. ID is set by NewTx.
type Tx struct {
	To    eth.Address
	Value int64
	Nonce uint64
	Fail  bool
	ID    eth.Hash
}

type Block struct {
	Hash   eth.Hash
	Header obj // JSON, without transactions
	Txs    []obj
	Recs   []obj
	proof  obj
}

type beaconBlock struct {
	json        obj
	root        eth.Hash
	state, body map[uint64]eth.Hash
	exec        eth.Hash
	payload     obj
}

// Chain is indexed by slot; execution block numbers equal slots.
type Chain struct {
	Options
	Blocks []*Block
	beacon []beaconBlock
	byHash map[eth.Hash]*Block
	txs    map[eth.Hash]*Block
}

func NetworkJSON(o Options) []byte {
	b, _ := json.Marshal(obj{"name": "testnet", "chain_id": ChainID, "genesis_time": Genesis, "genesis_validators_root": eth.Hash{1},
		"seconds_per_slot": SecondsPerSlot, "slots_per_epoch": SlotsPerEpoch, "epochs_per_sync_committee_period": SlotsPerPeriod / SlotsPerEpoch,
		"forks": []obj{{"name": "deneb", "epoch": 0, "version": "0x04000000"}, {"name": "electra", "epoch": o.Electra, "version": "0x05000000"}, {"name": "gloas", "epoch": o.Gloas, "version": "0x07000000"}}})
	return b
}

// TimeOf is when slot starts.
func TimeOf(slot uint64) time.Time { return time.Unix(int64(Genesis+slot*SecondsPerSlot), 0) }

func Hash2(a, b eth.Hash) eth.Hash { return sha256.Sum256(append(a[:], b[:]...)) }

// Node is the root of the subtree at gindex g of a tree with these nodes and
// zero nodes elsewhere.
func Node(leaves map[uint64]eth.Hash, g uint64) eth.Hash {
	if h, ok := leaves[g]; ok {
		return h
	}
	for l := range leaves {
		if d := bits.Len64(l) - bits.Len64(g); d > 0 && l>>d == g {
			return Hash2(Node(leaves, 2*g), Node(leaves, 2*g+1))
		}
	}
	return eth.Hash{}
}

func Branch(leaves map[uint64]eth.Hash, g uint64) []eth.Hash {
	var out []eth.Hash
	for ; g > 1; g /= 2 {
		out = append(out, Node(leaves, g^1))
	}
	return out
}

func leaf64(v uint64) (h eth.Hash) { binary.LittleEndian.PutUint64(h[:], v); return h }
func dec(v uint64) string          { return fmt.Sprint(v) }
func Hex(v uint64) string          { return fmt.Sprintf("0x%x", v) }
func hexs(b []byte) string         { return "0x" + hex.EncodeToString(b) }

// RLP encodes byte strings, uint64 and nested lists.
func RLP(v any) []byte {
	pre := func(base byte, b []byte) []byte {
		if len(b) < 56 {
			return append([]byte{base + byte(len(b))}, b...)
		}
		n := big.NewInt(int64(len(b))).Bytes()
		return append(append([]byte{base + 55 + byte(len(n))}, n...), b...)
	}
	switch v := v.(type) {
	case uint64:
		return RLP(new(big.Int).SetUint64(v).Bytes())
	case []byte:
		if len(v) == 1 && v[0] < 0x80 {
			return v
		}
		return pre(0x80, v)
	case []any:
		var b []byte
		for _, x := range v {
			b = append(b, RLP(x)...)
		}
		return pre(0xc0, b)
	}
	panic("testnet: RLP type")
}

var bloom = make([]byte, 256)

// secp256k1's generator, a valid signature R: any key will do here.
const genX = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"

func NewTx(to eth.Address, value int64, nonce uint64) Tx {
	t := Tx{To: to, Value: value, Nonce: nonce}
	r, _ := hex.DecodeString(genX)
	t.ID = eth.Keccak([]byte{2}, RLP([]any{uint64(ChainID), nonce, uint64(1), uint64(9), uint64(21000), to[:], uint64(value), []byte{}, []any{}, uint64(0), r, uint64(1)}))
	return t
}

func (t Tx) raw() []byte {
	r, _ := hex.DecodeString(genX)
	return append([]byte{2}, RLP([]any{uint64(ChainID), t.Nonce, uint64(1), uint64(9), uint64(21000), t.To[:], uint64(t.Value), []byte{}, []any{}, uint64(0), r, uint64(1)})...)
}

// NewBlock makes a self-consistent execution block.
func NewBlock(number uint64, parent, stateRoot eth.Hash, extra []byte, txs []Tx) *Block {
	b := &Block{Txs: []obj{}, Recs: []obj{}}
	var rawTx, rawRec [][]byte
	for i, t := range txs {
		status := uint64(1)
		if t.Fail {
			status = 0
		}
		gas := uint64(21000 * (i + 1))
		rawTx = append(rawTx, t.raw())
		rawRec = append(rawRec, append([]byte{2}, RLP([]any{status, gas, bloom, []any{}})...))
		b.Txs = append(b.Txs, obj{"type": "0x2", "hash": t.ID, "chainId": Hex(ChainID), "nonce": Hex(t.Nonce), "maxPriorityFeePerGas": "0x1", "maxFeePerGas": "0x9",
			"gas": Hex(21000), "to": t.To, "value": Hex(uint64(t.Value)), "input": "0x", "accessList": []any{}, "v": "0x0", "r": "0x" + genX, "s": "0x1"})
		b.Recs = append(b.Recs, obj{"type": "0x2", "status": Hex(status), "cumulativeGasUsed": Hex(gas), "logsBloom": hexs(bloom), "logs": []any{}, "transactionHash": t.ID})
	}
	txRoot, recRoot := eth.ListRoot(rawTx), eth.ListRoot(rawRec)
	z, gas, ts := eth.Hash{}, uint64(21000*len(txs)), Genesis+number*SecondsPerSlot
	b.Hash = eth.Keccak(RLP([]any{parent[:], z[:], z[:20], stateRoot[:], txRoot[:], recRoot[:], bloom, uint64(0), number, uint64(30e6), gas, ts, extra, z[:], z[:8], uint64(7)}))
	b.Header = obj{"hash": b.Hash, "parentHash": parent, "sha3Uncles": z, "miner": hexs(z[:20]), "stateRoot": stateRoot, "transactionsRoot": txRoot, "receiptsRoot": recRoot,
		"logsBloom": hexs(bloom), "difficulty": "0x0", "number": Hex(number), "gasLimit": Hex(30e6), "gasUsed": Hex(gas), "timestamp": Hex(ts), "extraData": hexs(extra), "mixHash": z, "nonce": hexs(z[:8]), "baseFeePerGas": "0x7"}
	return b
}

// history builds a state whose EIP-2935 contract holds one value.
func history(n uint64, value eth.Hash) (root eth.Hash, proof obj) {
	node := func(key, val []byte) []byte { return RLP([]any{append([]byte{0x20}, key...), val}) }
	var slot eth.Hash
	binary.BigEndian.PutUint64(slot[24:], n%8191)
	k := eth.Keccak(slot[:])
	st := node(k[:], RLP(bytes.TrimLeft(value[:], "\x00")))
	stRoot, code := eth.Keccak(st), eth.Hash{9}
	addr, _ := hex.DecodeString("0000f90827f1c53a10cb7a02335b175320002935")
	k = eth.Keccak(addr)
	acc := node(k[:], RLP([]any{uint64(1), uint64(0), stRoot[:], code[:]}))
	return eth.Keccak(acc), obj{"accountProof": []string{hexs(acc)}, "storageProof": []obj{{"proof": []string{hexs(st)}}}}
}

// New builds the chain.
func New(o Options) *Chain {
	c := &Chain{Options: o, byHash: map[eth.Hash]*Block{}, txs: map[eth.Hash]*Block{}}
	var parent, bparent eth.Hash
	for s := range o.Slots + 1 {
		var extra []byte
		if o.Salt != 0 && s >= o.ForkAt {
			extra = []byte{o.Salt}
		}
		root, proof := eth.Hash{}, obj(nil)
		if t, ok := o.History[s]; ok {
			root, proof = history(t, c.Blocks[t].Hash)
		}
		b := NewBlock(s, parent, root, extra, o.Txs[s])
		b.proof, parent = proof, b.Hash
		c.Blocks, c.byHash[b.Hash] = append(c.Blocks, b), b
		for _, t := range o.Txs[s] {
			c.txs[t.ID] = b
		}
		bb := c.beaconBlock(s, bparent)
		bparent = bb.root
		c.beacon = append(c.beacon, bb)
	}
	return c
}

func pick(o Options, slot, deneb, electra, gloas uint64) uint64 {
	switch e := slot / SlotsPerEpoch; {
	case e >= o.Gloas:
		return gloas
	case e >= o.Electra:
		return electra
	}
	return deneb
}

func finalSlot(slot uint64) uint64 {
	if e := slot / SlotsPerEpoch; e > 2 {
		return (e - 2) * SlotsPerEpoch
	}
	return 0
}

func (c *Chain) beaconBlock(s uint64, parent eth.Hash) (b beaconBlock) {
	b.state = map[uint64]eth.Hash{
		pick(c.Options, s, 54, 86, 2945): NewCommittee(s / SlotsPerPeriod).Root(),
		pick(c.Options, s, 55, 87, 2946): NewCommittee(s/SlotsPerPeriod + 1).Root(),
		pick(c.Options, s, 105, 169, 735): func() eth.Hash {
			if f := finalSlot(s); f > 0 {
				return c.beacon[f].root
			}
			return eth.Hash{}
		}(),
	}
	ex := c.Blocks[s]
	if s/SlotsPerEpoch >= c.Gloas { // the bid names its parent payload
		b.exec = ex.Header["parentHash"].(eth.Hash)
		b.body = map[uint64]eth.Hash{2856: b.exec}
	} else {
		b.exec = ex.Hash
		h := ex.Header
		z := eth.Hash{}
		z8 := Hash2(Hash2(Hash2(z, z), Hash2(z, z)), Hash2(Hash2(z, z), Hash2(z, z)))
		ts := Genesis + s*SecondsPerSlot
		b.body = map[uint64]eth.Hash{800: h["parentHash"].(eth.Hash), 802: h["stateRoot"].(eth.Hash), 804: z8, 806: leaf64(s), 807: leaf64(30e6), 809: leaf64(ts),
			810: Hash2(z, z), 811: leaf64(7), 812: ex.Hash, 816: {},
			407: Hash2(z, z), 409: Hash2(z, z), 205: Hash2(Hash2(z, z), Hash2(z, z)), 103: z8}
		b.payload = obj{"parent_hash": h["parentHash"], "fee_recipient": hexs(z[:20]), "state_root": h["stateRoot"], "receipts_root": z, "logs_bloom": hexs(bloom), "prev_randao": z,
			"block_number": dec(s), "gas_limit": dec(30e6), "gas_used": "0", "timestamp": dec(ts), "extra_data": "0x", "base_fee_per_gas": "7", "block_hash": ex.Hash,
			"transactions_root": z, "withdrawals_root": z, "blob_gas_used": "0", "excess_blob_gas": "0"}
	}
	st, body := Node(b.state, 1), Node(b.body, 1)
	b.json = obj{"slot": dec(s), "proposer_index": "3", "parent_root": parent, "state_root": st, "body_root": body}
	b.root = Node(map[uint64]eth.Hash{8: leaf64(s), 9: leaf64(3), 10: parent, 11: st, 12: body, 7: Hash2(eth.Hash{}, eth.Hash{})}, 1)
	return b
}

func (c *Chain) Root(slot uint64) eth.Hash { return c.beacon[slot].root }

// pad normalizes a branch to depth, as Gloas servers do for older data.
func pad(b []eth.Hash, depth int) []eth.Hash {
	return append(make([]eth.Hash, max(0, depth-len(b))), b...)
}

func (c *Chain) header(slot uint64) obj {
	b := c.beacon[slot]
	if c.FullHeader && b.payload != nil {
		return obj{"beacon": b.json, "execution": b.payload, "execution_branch": Branch(b.body, 25)}
	}
	return obj{"beacon": b.json, "execution_block_hash": b.exec, "execution_branch": pad(Branch(b.body, pick(c.Options, slot, 812, 812, 2856)), 11)}
}

func (c *Chain) Bootstrap(slot uint64) obj {
	return obj{"header": c.header(slot), "current_sync_committee": NewCommittee(slot / SlotsPerPeriod).JSON(),
		"current_sync_committee_branch": pad(Branch(c.beacon[slot].state, pick(c.Options, slot, 54, 86, 2945)), 11)}
}

// Update has block att signed in slot sig by the first n seats.
func (c *Chain) Update(att, sig uint64, n int, withNext bool) obj {
	b := c.beacon[att]
	u := obj{"attested_header": c.header(att), "finalized_header": c.header(finalSlot(att)), "signature_slot": dec(sig),
		"finality_branch": pad(Branch(b.state, pick(c.Options, att, 105, 169, 735)), 9),
		"sync_aggregate":  NewCommittee(sig/SlotsPerPeriod).Sign(SigningRoot(c.Options, b.root, sig), n)}
	if withNext {
		u["next_sync_committee"] = NewCommittee(att/SlotsPerPeriod + 1).JSON()
		u["next_sync_committee_branch"] = pad(Branch(b.state, pick(c.Options, att, 55, 87, 2946)), 11)
	}
	return u
}

// SigningRoot is what the committee signs for a block root in slot sig.
func SigningRoot(o Options, root eth.Hash, sig uint64) eth.Hash {
	v := eth.Hash{byte(pick(o, max(sig, 1)-1, 4, 5, 7))}
	d := Hash2(v, eth.Hash{1})
	return Hash2(root, eth.Hash(append([]byte{7, 0, 0, 0}, d[:28]...)))
}

// Committee has 512 seats with known keys.
type Committee struct {
	SK []fr.Element
	PK []bls.G1Affine

	root eth.Hash // cached for the committees of NewCommittee
}

var (
	cmu        sync.Mutex
	committees = map[uint64]*Committee{}
)

// NewCommittee is the committee of a period; the same on every chain.
func NewCommittee(period uint64) *Committee {
	cmu.Lock()
	defer cmu.Unlock()
	if c := committees[period]; c != nil {
		return c
	}
	c := &Committee{SK: make([]fr.Element, Seats)}
	for i := range c.SK {
		h := sha256.Sum256(fmt.Appendf(nil, "testnet %d %d", period, i))
		c.SK[i].SetBytes(h[:])
	}
	_, _, g1, _ := bls.Generators()
	c.PK = bls.BatchScalarMultiplicationG1(&g1, c.SK)
	c.root = c.Root()
	committees[period] = c
	return c
}

func (c *Committee) keys() [][]byte {
	out := make([][]byte, len(c.PK))
	for i := range c.PK {
		b := c.PK[i].Bytes()
		out[i] = b[:]
	}
	return out
}

func (c *Committee) Root() eth.Hash {
	if c.root != (eth.Hash{}) {
		return c.root
	}
	level := make([]eth.Hash, 0, Seats)
	for _, k := range c.keys() {
		level = append(level, keyRoot(k))
	}
	for len(level) > 1 {
		for i := range len(level) / 2 {
			level[i] = Hash2(level[2*i], level[2*i+1])
		}
		level = level[:len(level)/2]
	}
	return Hash2(level[0], keyRoot(c.keys()[0]))
}

func keyRoot(k []byte) eth.Hash { return sha256.Sum256(append(bytes.Clone(k), make([]byte, 16)...)) }

func (c *Committee) JSON() obj {
	var ks []string
	for _, k := range c.keys() {
		ks = append(ks, hexs(k))
	}
	return obj{"pubkeys": ks, "aggregate_pubkey": ks[0]}
}

// Sign signs with the first n seats.
func (c *Committee) Sign(msg eth.Hash, n int) obj {
	h, err := bls.HashToG2(msg[:], []byte("BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_"))
	if err != nil {
		panic(err)
	}
	var sum fr.Element
	set := make([]byte, Seats/8)
	for i := range n {
		sum.Add(&sum, &c.SK[i])
		set[i/8] |= 1 << (i % 8)
	}
	var sig bls.G2Affine
	sig.ScalarMultiplication(&h, sum.BigInt(new(big.Int)))
	b := sig.Bytes()
	return obj{"sync_committee_bits": hexs(set), "sync_committee_signature": hexs(b[:])}
}

// Call is one JSON-RPC call; for beacon requests Method is the last path
// element ("updates", "finality_update") or "bootstrap".
type Call struct {
	Method string
	Params []any
	Path   string
}

// ErrStatus makes a hook answer with an HTTP status.
type ErrStatus int

func (e ErrStatus) Error() string { return fmt.Sprint("status ", int(e)) }

// Server is one endpoint in memory. It honestly serves Chain up to slot Head;
// Hook may answer first (handled = true) or wait and pass.
type Server struct {
	*Chain
	Head uint64
	Hook func(ctx context.Context, c Call) (reply any, handled bool, err error)
}

// Hosts routes requests to servers by host name.
type Hosts map[string]*Server

func (hs Hosts) RoundTrip(r *http.Request) (*http.Response, error) {
	s := hs[r.URL.Hostname()]
	if s == nil {
		return nil, errors.New("no such host")
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	b, err := s.serve(r.Context(), r, body)
	status := http.StatusOK
	if st := ErrStatus(0); errors.As(err, &st) {
		status, err = int(st), nil
	}
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
}

func (s *Server) serve(ctx context.Context, r *http.Request, body []byte) ([]byte, error) {
	if r.Method == http.MethodGet {
		p := strings.Split(r.URL.Path, "/")
		c := Call{Method: p[len(p)-1], Path: r.URL.RequestURI()}
		if len(p) > 1 && p[len(p)-2] == "bootstrap" {
			c = Call{Method: "bootstrap", Params: []any{p[len(p)-1]}, Path: c.Path}
		} else if q := r.URL.Query(); q.Has("start_period") {
			c.Params = []any{q.Get("start_period"), q.Get("count")}
		}
		v, err := s.answer(ctx, c)
		if err != nil {
			return nil, err
		}
		return json.Marshal(v)
	}
	type req struct {
		ID     int
		Method string
		Params []any
	}
	one := func(q req) (obj, error) {
		v, err := s.answer(ctx, Call{Method: q.Method, Params: q.Params, Path: r.URL.RequestURI()})
		return obj{"id": q.ID, "result": v}, err
	}
	if len(body) > 0 && body[0] == '[' {
		var qs []req
		_ = json.Unmarshal(body, &qs)
		var out []obj
		for _, q := range qs {
			v, err := one(q)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return json.Marshal(out)
	}
	var q req
	_ = json.Unmarshal(body, &q)
	v, err := one(q)
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

func (s *Server) answer(ctx context.Context, c Call) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.Hook != nil {
		if v, ok, err := s.Hook(ctx, c); ok || err != nil {
			return v, err
		}
	}
	return s.Honest(c)
}

// Honest is the true answer.
func (s *Server) Honest(c Call) (any, error) {
	find := func() *Block {
		k := fmt.Sprint(c.Params[0])
		var h eth.Hash
		if h.UnmarshalText([]byte(k)) == nil {
			return s.byHash[h]
		}
		var n uint64
		if _, err := fmt.Sscanf(k, "0x%x", &n); err != nil || n >= uint64(len(s.Blocks)) {
			return nil
		}
		return s.Blocks[n]
	}
	switch c.Method {
	case "bootstrap":
		for i, b := range s.beacon {
			if b.root.String() == c.Params[0] {
				return obj{"data": s.Bootstrap(uint64(i))}, nil
			}
		}
		return nil, ErrStatus(http.StatusNotFound)
	case "updates":
		var from, n uint64
		fmt.Sscan(fmt.Sprint(c.Params[0]), &from)
		fmt.Sscan(fmt.Sprint(c.Params[1]), &n)
		out := []obj{}
		for p := from; p < from+n; p++ {
			if att := p*SlotsPerPeriod + 3*SlotsPerEpoch; att+1 <= s.Head { // finalizes the first epoch of p
				out = append(out, obj{"data": s.Update(att, att+1, Seats, true)})
			}
		}
		return out, nil
	case "finality_update":
		return obj{"data": s.Update(s.Head-1, s.Head, Seats, false)}, nil
	case "eth_getTransactionReceipt":
		id, _ := c.Params[0].(string)
		for h, b := range s.txs {
			if h.String() == id {
				return obj{"blockHash": b.Hash}, nil
			}
		}
		return nil, nil
	case "eth_getBlockByHash", "eth_getBlockByNumber":
		if b := find(); b != nil {
			return b.JSON(c.Params[1] == true), nil
		}
		return nil, nil
	case "eth_getBlockReceipts":
		if b := find(); b != nil {
			return b.Recs, nil
		}
		return nil, nil
	case "eth_getProof":
		var n uint64
		fmt.Sscanf(fmt.Sprint(c.Params[2]), "0x%x", &n)
		if n < uint64(len(s.Blocks)) && s.Blocks[n].proof != nil {
			return s.Blocks[n].proof, nil
		}
		return obj{"accountProof": []string{}, "storageProof": []obj{{"proof": []string{}}}}, nil
	}
	return nil, errors.New("unknown method " + c.Method)
}

// JSON is the block as eth_getBlockByHash serves it.
func (b *Block) JSON(full bool) obj {
	out := obj{}
	for k, v := range b.Header {
		out[k] = v
	}
	if full {
		out["transactions"] = b.Txs
	}
	return out
}
