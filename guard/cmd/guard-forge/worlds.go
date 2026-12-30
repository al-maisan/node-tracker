package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// wire answers the guard's requests in memory.
type wire func(method string, body []byte, path string) []byte // nil: HTTP 404

func (w wire) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(r.Body); err != nil {
			return nil, err
		}
	}
	method := ""
	if i := bytes.Index(body, []byte(`"method":"`)); i >= 0 {
		m := body[i+10:]
		method = string(m[:bytes.IndexByte(m, '"')])
	}
	out, code := w(method, body, r.URL.Path), http.StatusOK
	if out == nil {
		code = http.StatusNotFound
	}
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(out)), Request: r}, nil
}

func newEngine(checkpoint string, w wire, now func() time.Time) (*engine.Engine, error) {
	c := engine.Config{Network: beacon.Mainnet(), Exec: []string{"http://exec.invalid"}, Beacon: []string{"http://beacon.invalid"}, Client: &http.Client{Transport: w}, Now: now}
	if err := c.Checkpoint.UnmarshalText([]byte(checkpoint)); err != nil {
		return nil, err
	}
	return engine.New(c)
}

func result(v []byte) []byte {
	return append(append([]byte(`{"jsonrpc":"2.0","id":1,"result":`), v...), '}')
}

func hint(hash string) []byte { return result([]byte(`{"blockHash":"` + hash + `"}`)) }

// beaconReply serves the light-client part of a synthetic chain.
func (s *synthChain) beaconReply(path string) []byte {
	switch {
	case strings.Contains(path, "/bootstrap/"):
		return s.bootstrap
	case strings.HasSuffix(path, "/finality_update"):
		return s.update
	}
	return nil
}

// world is one warm engine with real payments behind it.
type world struct {
	name  string
	eng   *engine.Engine
	pays  set
	truth *truth
	final bool
}

// rawWorld makes a recorded real block the finalized one of a synthetic
// beacon chain, so its content can be judged without a mainnet checkpoint.
func rawWorld(b *rpcBlock) (*world, error) {
	var h eth.Hash
	if err := h.UnmarshalText([]byte(b.hash)); err != nil {
		return nil, err
	}
	s, err := newSynthChain(h)
	if err != nil {
		return nil, err
	}
	e, err := newEngine(s.checkpoint, func(method string, body []byte, path string) []byte {
		switch method {
		case "eth_getTransactionReceipt":
			return hint(b.hash) // always the block, even for unknown transactions
		case "eth_getBlockByHash":
			return b.blockRaw
		case "eth_getBlockReceipts":
			return b.rcptRaw
		}
		return s.beaconReply(path)
	}, func() time.Time { return s.now })
	if err != nil {
		return nil, err
	}
	w := &world{name: fmt.Sprintf("block %d", b.number), eng: e, truth: newTruth(b), final: true}
	w.pays.pays, w.pays.ghosts = b.payments()
	return w, nil
}

// mini is a small block made of real transactions and receipts.
type mini struct {
	num    uint64
	hash   string
	header map[string]json.RawMessage
	txs    []map[string]json.RawMessage
	rcs    []rpcReceipt
}

func quote(s string) json.RawMessage { return json.RawMessage(`"` + s + `"`) }

func (m *mini) clone() *mini {
	c := *m
	c.header = cloneMap(m.header)
	c.txs = append([]map[string]json.RawMessage(nil), m.txs...)
	c.rcs = append([]rpcReceipt(nil), m.rcs...)
	return &c
}

func cloneMap(m map[string]json.RawMessage) map[string]json.RawMessage {
	c := make(map[string]json.RawMessage, len(m)+2)
	for k, v := range m {
		c[k] = v
	}
	return c
}

func (m *mini) blockJSON(full bool) []byte {
	h := cloneMap(m.header)
	if full {
		t, err := json.Marshal(m.txs)
		if err != nil {
			return nil
		}
		h["transactions"] = t
	}
	b, err := json.Marshal(h)
	if err != nil {
		return nil
	}
	return b
}

func (m *mini) receiptsJSON() []byte { b, _ := json.Marshal(m.rcs); return b }

// reseal recomputes both roots and the header hash after an edit.
func (m *mini) reseal() error {
	enc := make([][]byte, len(m.txs))
	for i, t := range m.txs {
		b, err := json.Marshal(t)
		if err != nil {
			return err
		}
		var x eth.Tx
		if err := json.Unmarshal(b, &x); err != nil {
			return errEdit
		}
		if err := x.Seal(); err != nil {
			return errEdit
		}
		enc[i] = x.Raw
		m.txs[i] = cloneMap(t)
		m.txs[i]["hash"] = quote(x.ID.String())
	}
	m.header["transactionsRoot"] = quote(eth.ListRoot(enc).String())
	enc = make([][]byte, len(m.rcs))
	for i := range m.rcs {
		enc[i] = encodeReceipt(&m.rcs[i])
	}
	m.header["receiptsRoot"] = quote(eth.ListRoot(enc).String())
	return m.rehash()
}

func (m *mini) rehash() error {
	var h eth.Header
	if err := json.Unmarshal(m.blockJSON(false), &h); err != nil {
		return errEdit
	}
	m.hash = h.ComputeHash().String()
	m.header["hash"] = quote(m.hash)
	return nil
}

func (m *mini) asBlock() (*rpcBlock, error) {
	return parseBlock(result(m.blockJSON(true)), result(m.receiptsJSON()))
}

const firstMini = 20_000_000

// miniChain links n small blocks; the last one is final.
func miniChain(r interface{ IntN(int) int }, src []*rpcBlock, n int) ([]*mini, error) {
	out := make([]*mini, 0, n)
	parent := eth.Hash{1}.String()
	for tries := 0; len(out) < n; tries++ {
		if tries > 1000*n {
			return nil, errors.New("not enough small transactions in the recordings")
		}
		b := src[r.IntN(len(src))]
		m := &mini{num: firstMini + uint64(len(out)), header: cloneMap(b.header)}
		for _, k := range []string{"uncles", "withdrawals", "size"} {
			delete(m.header, k)
		}
		var gas, log uint64
		used := map[int]bool{}
		for want, k := 1+r.IntN(4), 0; k < 60 && len(m.txs) < want; k++ {
			i := r.IntN(len(b.txs))
			rc := b.receipts[i]
			size := len(b.txJSON[i])
			for _, l := range rc.Logs {
				size += len(l.Data) + 400
			}
			if used[i] || size > 4000 || (len(rc.Logs) == 0 && num(b.txs[i].Value).Sign() == 0) {
				continue
			}
			used[i] = true
			t := map[string]json.RawMessage{}
			if err := json.Unmarshal(b.txJSON[i], &t); err != nil {
				return nil, err
			}
			gas += num(rc.GasUsed).Uint64()
			rc.Cumulative = fmt.Sprintf("0x%x", gas)
			rc.Logs = append([]rpcLog(nil), rc.Logs...)
			for j := range rc.Logs {
				rc.Logs[j].LogIndex = fmt.Sprintf("0x%x", log)
				log++
			}
			m.txs, m.rcs = append(m.txs, t), append(m.rcs, rc)
		}
		if len(m.txs) == 0 {
			continue
		}
		m.header["number"] = quote(fmt.Sprintf("0x%x", m.num))
		m.header["parentHash"] = quote(parent)
		m.header["gasUsed"] = quote(fmt.Sprintf("0x%x", gas))
		if err := m.reseal(); err != nil {
			return nil, err
		}
		mb, err := m.asBlock()
		if err != nil {
			return nil, err
		}
		if ps, _ := mb.payments(); len(ps) == 0 {
			continue // nothing to forge from
		}
		parent = m.hash
		out = append(out, m)
	}
	return out, nil
}
