package l2

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// A synthetic Ethereum state with real proofs. Tests fill it with what the
// real contracts held, change one thing, and see what the guard answers.

type testLeaf struct{ key, val []byte } // key in nibbles

type testTrie struct {
	root  eth.Hash
	nodes map[eth.Hash][]byte
}

func newTrie(m map[eth.Hash][]byte) *testTrie {
	t := &testTrie{emptyRoot, map[eth.Hash][]byte{}}
	var ls []testLeaf
	for k, v := range m {
		h, key := eth.Keccak(k[:]), []byte(nil)
		if len(v) > 0 && v[0] == 0xff { // an account: the key is an address
			h, v = eth.Keccak(k[12:]), v[1:]
		}
		for _, c := range h {
			key = append(key, c>>4, c&15)
		}
		ls = append(ls, testLeaf{key, v})
	}
	if len(ls) == 0 {
		return t
	}
	slices.SortFunc(ls, func(a, b testLeaf) int { return bytes.Compare(a.key, b.key) })
	n := t.build(ls, 0)
	t.root = eth.Keccak(n)
	t.nodes[t.root] = n
	return t
}

func compact(path []byte, flag byte) []byte {
	if len(path)%2 == 1 {
		path = append([]byte{flag + 1}, path...)
	} else {
		path = append([]byte{flag, 0}, path...)
	}
	var out []byte
	for i := 0; i < len(path); i += 2 {
		out = append(out, path[i]<<4|path[i+1])
	}
	return out
}

func (t *testTrie) ref(n []byte) []byte {
	if len(n) < 32 {
		return n
	}
	h := eth.Keccak(n)
	t.nodes[h] = n
	return putBytes(nil, h[:])
}

func (t *testTrie) build(ls []testLeaf, depth int) []byte {
	if len(ls) == 1 {
		return putList(putBytes(putBytes(nil, compact(ls[0].key[depth:], 2)), ls[0].val))
	}
	d := depth
	for a, b := ls[0].key, ls[len(ls)-1].key; a[d] == b[d]; {
		d++
	}
	if d > depth {
		return putList(append(putBytes(nil, compact(ls[0].key[depth:d], 0)), t.ref(t.build(ls, d))...))
	}
	var p []byte
	for n := byte(0); n < 16; n++ {
		end := 0
		for end < len(ls) && ls[end].key[depth] == n {
			end++
		}
		if end == 0 {
			p = append(p, 0x80)
			continue
		}
		p, ls = append(p, t.ref(t.build(ls[:end], depth+1))...), ls[end:]
	}
	return putList(append(p, 0x80))
}

// proof is the way to key, as eth_getProof gives it, present or not.
func (t *testTrie) proof(key eth.Hash) (out []eth.Bytes) {
	var path []byte
	for _, c := range key {
		path = append(path, c>>4, c&15)
	}
	n := t.nodes[t.root]
	if n != nil {
		out = append(out, n)
	}
	for n != nil {
		is, _ := items(n)
		var next item
		if len(is) == 17 {
			next, path = is[path[0]], path[1:]
		} else {
			c := is[0].content
			if c[0]&0x20 != 0 {
				return out
			}
			part := []byte{}
			if c[0]&0x10 != 0 {
				part = append(part, c[0]&15)
			}
			for _, x := range c[1:] {
				part = append(part, x>>4, x&15)
			}
			if !bytes.HasPrefix(path, part) {
				return out
			}
			next, path = is[1], path[len(part):]
		}
		if next.list {
			n = next.raw
			continue
		}
		if len(next.content) != 32 {
			return out
		}
		n = t.nodes[eth.Hash(next.content)]
		out = append(out, n)
	}
	return out
}

type testAccount struct {
	code  eth.Hash
	slots map[eth.Hash]eth.Hash
}

type testState map[eth.Address]*testAccount

func (s testState) set(a eth.Address, slot, v eth.Hash) {
	if s[a] == nil {
		s[a] = &testAccount{slots: map[eth.Hash]eth.Hash{}}
	}
	s[a].slots[slot] = v
}

// server answers eth_getProof from the state and passes the rest on.
type stateServer struct {
	accounts *testTrie
	storage  map[eth.Address]*testTrie
	next     http.RoundTripper
}

func (s testState) serve(next http.RoundTripper) *stateServer {
	out := &stateServer{storage: map[eth.Address]*testTrie{}, next: next}
	acc := map[eth.Hash][]byte{}
	for a, x := range s {
		vals := map[eth.Hash][]byte{}
		for k, v := range x.slots {
			if v != (eth.Hash{}) {
				vals[k] = putBytes(nil, bytes.TrimLeft(v[:], "\x00"))
			}
		}
		st := newTrie(vals)
		out.storage[a] = st
		acc[addrWord(a)] = append([]byte{0xff}, putList(putBytes(putBytes(putUint(putUint(nil, 1), 0), st.root[:]), x.code[:]))...)
	}
	out.accounts = newTrie(acc)
	return out
}

func (s *stateServer) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	var q struct {
		ID     int
		Method string
		Params []json.RawMessage
	}
	if json.Unmarshal(body, &q) != nil || q.Method != "eth_getProof" {
		r.Body = io.NopCloser(bytes.NewReader(body))
		return s.next.RoundTrip(r)
	}
	var a eth.Address
	var slots []eth.Hash
	if err := errors.Join(json.Unmarshal(q.Params[0], &a), json.Unmarshal(q.Params[1], &slots)); err != nil {
		return nil, err
	}
	type sp struct {
		Proof []eth.Bytes `json:"proof"`
	}
	res := struct {
		AccountProof []eth.Bytes `json:"accountProof"`
		StorageProof []sp        `json:"storageProof"`
	}{s.accounts.proof(eth.Keccak(a[:])), []sp{}}
	st := s.storage[a]
	if st == nil {
		st = newTrie(nil)
	}
	for _, k := range slots {
		res.StorageProof = append(res.StorageProof, sp{st.proof(eth.Keccak(k[:]))})
	}
	out, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": res})
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(out)), Request: r}, err
}

func TestLookup(t *testing.T) {
	for _, size := range []int{0, 1, 2, 3, 17, 300} {
		m := map[eth.Hash][]byte{}
		for i := range size {
			m[word(uint64(i))] = putUint(nil, uint64(i+1))
		}
		tr := newTrie(m)
		for i := range uint64(size + 200) {
			s := word(i)
			k := eth.Keccak(s[:])
			p := tr.proof(k)
			v, err := lookup(tr.root, k[:], p)
			if err != nil || !bytes.Equal(v, m[s]) {
				t.Fatalf("size %d, key %d: %x, %v", size, i, v, err)
			}
			// No part of a proof may be left out or replaced to turn a yes into a no.
			for j := range p {
				if v, err := lookup(tr.root, k[:], append(slices.Clone(p[:j]), p[j+1:]...)); err == nil && !bytes.Equal(v, m[s]) {
					t.Fatalf("size %d, key %d: proof without node %d says %x", size, i, j, v)
				}
				for b := range p[j] {
					q := slices.Clone(p)
					q[j] = bytes.Clone(p[j])
					q[j][b] ^= 1
					if v, err := lookup(tr.root, k[:], q); err == nil && !bytes.Equal(v, m[s]) {
						t.Fatalf("size %d, key %d: changed node %d says %x", size, i, j, v)
					}
				}
			}
		}
	}
}

func FuzzLookup(f *testing.F) {
	f.Add([]byte{0xc2, 0x20, 0x01}, []byte{1})
	f.Fuzz(func(t *testing.T, node, key []byte) {
		_, _ = lookup(eth.Keccak(node), key, []eth.Bytes{node}) // must not panic
	})
}
