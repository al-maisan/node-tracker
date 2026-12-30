package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// Evidence of an adversarial review. Each test states what must hold and
// fails while the bug is live.

type attackNet map[string]func(method string, body []byte) string // by host; "" is HTTP 404

func (n attackNet) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	var q struct{ Method string }
	_ = json.Unmarshal(body, &q)
	out, code := n[r.URL.Host](q.Method, body), 200
	if out == "" {
		code = 404
	}
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(out)), Request: r}, nil
}

type attackBlock struct {
	hash            eth.Hash
	header          *eth.Header
	tx              eth.Tx
	sender          eth.Address
	block, receipts string
}

// attackBlockAt makes a consistent block with one signed ETH transfer.
func attackBlockAt(t *testing.T, number uint64, to eth.Address, value int64, extra string) *attackBlock {
	t.Helper()
	b := &attackBlock{}
	var tx string
	for r := 1; ; r++ { // any r on the curve is somebody's signature
		tx = fmt.Sprintf(`{"type":"0x0","nonce":"0x0","gasPrice":"0x1","gas":"0x186a0","to":"%s","value":"0x%x","input":"0x","v":"0x1b","r":"0x%x","s":"0x1"}`, to, value, r)
		b.tx = eth.Tx{}
		if err := json.Unmarshal([]byte(tx), &b.tx); err != nil {
			t.Fatal(err)
		}
		if err := b.tx.Seal(); err != nil {
			t.Fatal(err)
		}
		var err error
		if b.sender, err = b.tx.Sender(); err == nil {
			break
		}
	}
	bloom := strings.Repeat("0", 512)
	// rlp([1, 21000, bloom, []])
	rc := append([]byte{0xf9, 0x01, 0x08, 0x01, 0x82, 0x52, 0x08, 0xb9, 0x01, 0x00}, make([]byte, 256)...)
	rc = append(rc, 0xc0)
	zero := eth.Hash{}
	head := fmt.Sprintf(`"parentHash":"%s","sha3Uncles":"%s","miner":"%s","stateRoot":"%s","transactionsRoot":"%s","receiptsRoot":"%s","logsBloom":"0x%s","difficulty":"0x0","number":"0x%x","gasLimit":"0x1","gasUsed":"0x5208","timestamp":"0x1","extraData":"0x","mixHash":"%s","nonce":"0x0000000000000000"%s`,
		zero, zero, eth.Address{}, zero, eth.ListRoot([][]byte{b.tx.Raw}), eth.ListRoot([][]byte{rc}), bloom, number, zero, extra)
	b.header = new(eth.Header)
	if err := json.Unmarshal([]byte("{"+head+"}"), b.header); err != nil {
		t.Fatal(err)
	}
	b.hash = b.header.ComputeHash()
	b.block = `{"id":1,"result":{` + head + `,"transactions":[` + tx + `]}}`
	b.receipts = `{"id":1,"result":[{"type":"0x0","status":"0x1","cumulativeGasUsed":"0x5208","logsBloom":"0x` + bloom + `","logs":[]}]}`
	return b
}

func (b *attackBlock) serve(method string, _ []byte) string {
	switch method {
	case "eth_getTransactionReceipt":
		return `{"id":1,"result":{"blockHash":"` + b.hash.String() + `"}}`
	case "eth_getBlockByHash":
		return b.block
	case "eth_getBlockReceipts":
		return b.receipts
	}
	return ""
}

// attackEngine has already proven that final is finalized.
func attackEngine(t *testing.T, n attackNet, final *attackBlock, exec ...string) *Engine {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	n["beacon"] = func(string, []byte) string { return "" }
	e, err := New(Config{Network: beacon.Mainnet(), Checkpoint: beacon.Root{1}, Exec: exec, Beacon: []string{"http://beacon"},
		Client: &http.Client{Transport: n}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	e.synced = now
	e.chain.add(final.header, final.hash, beacon.Finality{}, true)
	return e
}

func attackClaim(t *testing.T, tx eth.Hash, to eth.Address, amount int64) *Claim {
	t.Helper()
	c, err := ParseClaim(fmt.Appendf(nil, `{"chain_id":1,"asset":"ETH","tx_hash":"%s","to":"%s","amount":"%d"}`, tx, to, amount))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Go matches JSON keys by Unicode case folding: U+017F (long s) equals "s".
// strings.ToLower leaves it alone, so the repeated-field check misses it and
// the guard proves another payment than the one a strict reader sees.
func TestAttackFoldedKeyHidesSecondPayment(t *testing.T) {
	b := attackBlockAt(t, 100, eth.Address{7}, 5, "")
	e := attackEngine(t, attackNet{"a": b.serve}, b, "http://a")
	never := eth.Hash{0xbb} // the transaction that every strict reader sees
	text := fmt.Sprintf(`{"chain_id":1,"asset":"ETH","tx_hash":"%s","tx_ha`+"\u017f"+`h":"%s","to":"%s","amount":"5"}`, never, b.tx.ID, eth.Address{7})
	c, err := ParseClaim([]byte(text))
	if err != nil {
		return
	}
	r := e.Check(context.Background(), c)
	t.Fatalf("accepted a claim with two transaction hashes; tx_hash is %s, verdict %s for %s", never, r.Verdict, r.PaymentID)
}

// "to": null leaves the zero address in place, so a claim without a recipient
// is proven by any burn or transfer to 0x0.
func TestAttackNullRecipientIsProven(t *testing.T) {
	b := attackBlockAt(t, 100, eth.Address{}, 5, "")
	e := attackEngine(t, attackNet{"a": b.serve}, b, "http://a")
	c, err := ParseClaim(fmt.Appendf(nil, `{"chain_id":1,"asset":"ETH","tx_hash":"%s","to":null,"amount":"5"}`, b.tx.ID))
	if err != nil {
		return
	}
	t.Fatalf("accepted a claim that names no recipient; verdict %s", e.Check(context.Background(), c).Verdict)
}

// From Glamsterdam on (EIP-2780) a call without value starts at 15000 gas, so
// 21000 no longer means that no code ran. go-ethereum's own state transition
// gives exactly 21000 for a contract that sends its balance away
// (JUMPDEST x 998, CALLER, SELFDESTRUCT).
func TestAttackGlamsterdamInternalETHIsFalse(t *testing.T) {
	h := eth.Hash{1}.String()
	contract, payee := eth.Address{0xcc}, eth.Address{0xaa}
	b := attackBlockAt(t, 100, contract, 0, `,"baseFeePerGas":"0x1","withdrawalsRoot":"`+h+`","blobGasUsed":"0x0","excessBlobGas":"0x0","parentBeaconBlockRoot":"`+h+`","requestsHash":"`+h+`","blockAccessListHash":"`+h+`","slotNumber":"0x1"`)
	e := attackEngine(t, attackNet{"a": b.serve}, b, "http://a")
	if r := e.Check(context.Background(), attackClaim(t, b.tx.ID, payee, 777)); r.Verdict == False {
		t.Fatalf("an internal ETH payment that receipts cannot show got FALSE: %s", r.Reason)
	}
}

// The size guard counts "{", but null is an array element without one: 5
// bytes on the wire become a whole eth.Authorization.
func TestAttackNullElementsAmplifyMemory(t *testing.T) {
	good := attackBlockAt(t, 100, eth.Address{7}, 5, "")
	const n = 1 << 20
	evil := `{"id":1,"result":{"transactions":[{"authorizationList":[` + strings.Repeat("null,", n-1) + `null]}]}}`
	e := attackEngine(t, attackNet{"evil": func(m string, b []byte) string {
		if m == "eth_getBlockByHash" {
			return evil
		}
		return good.serve(m, b)
	}}, good, "http://evil")
	c := attackClaim(t, good.tx.ID, eth.Address{7}, 5)
	var a, z runtime.MemStats
	runtime.ReadMemStats(&a)
	e.Check(context.Background(), c)
	runtime.ReadMemStats(&z)
	if per := float64(z.TotalAlloc-a.TotalAlloc) / float64(len(evil)); per > 40 {
		t.Fatalf("a reply of %d bytes made the guard allocate %.0f times its size, so one at the %d MiB limit allocates %.0f GiB", len(evil), per, bodyLimit>>20, per*bodyLimit/(1<<30))
	}
}
