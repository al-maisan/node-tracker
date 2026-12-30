package l2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"slices"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// The eth package proves only that something is in a trie. Here the opposite
// matters as much ("this game is not blacklisted"), so this file follows a
// proof to either end. It also holds the few RLP helpers the layer-2 formats need.

func rlpHead(out []byte, base byte, n int) []byte {
	if n < 56 {
		return append(out, base+byte(n))
	}
	size := (bits.Len(uint(n)) + 7) / 8
	out = append(out, base+55+byte(size))
	for i := size - 1; i >= 0; i-- {
		out = append(out, byte(n>>(8*i)))
	}
	return out
}

func putBytes(out, b []byte) []byte {
	if len(b) == 1 && b[0] < 0x80 {
		return append(out, b[0])
	}
	return append(rlpHead(out, 0x80, len(b)), b...)
}

func putUint(out []byte, v uint64) []byte { return putBytes(out, new(big.Int).SetUint64(v).Bytes()) }

func putList(payload []byte) []byte {
	return append(rlpHead(make([]byte, 0, len(payload)+9), 0xc0, len(payload)), payload...)
}

var errProof = errors.New("invalid trie proof")

type item struct {
	content, raw []byte
	list         bool
}

// split reads one canonical RLP item.
func split(b []byte) (it item, rest []byte, err error) {
	if len(b) == 0 {
		return it, nil, errProof
	}
	base, n, off := byte(0x80), 0, 1
	switch t := b[0]; {
	case t < 0x80:
		return item{content: b[:1], raw: b[:1]}, b[1:], nil
	case t >= 0xc0:
		it.list, base = true, 0xc0
	}
	if n = int(b[0] - base); n > 55 {
		size := n - 55
		if size > 4 || len(b) < 1+size || b[1] == 0 {
			return it, nil, errProof
		}
		n = 0
		for _, c := range b[1 : 1+size] {
			n = n<<8 | int(c)
		}
		if n < 56 {
			return it, nil, errProof
		}
		off += size
	}
	if n > len(b)-off {
		return it, nil, errProof
	}
	it.content, it.raw = b[off:off+n], b[:off+n]
	if !it.list && n == 1 && it.content[0] < 0x80 {
		return it, nil, errProof
	}
	return it, b[off+n:], nil
}

// items decodes exactly one list.
func items(b []byte) ([]item, error) {
	l, rest, err := split(b)
	if err != nil || !l.list || len(rest) != 0 {
		return nil, errProof
	}
	var out []item
	for c := l.content; len(c) > 0; {
		var it item
		if it, c, err = split(c); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, nil
}

var emptyRoot = eth.Keccak([]byte{0x80})

// lookup follows a proof from root to key. It returns nil if the proof shows
// that the key is absent; anything that proves neither is an error.
func lookup(root eth.Hash, key []byte, proof []eth.Bytes) ([]byte, error) {
	if root == emptyRoot {
		return nil, nil
	}
	var path []byte
	for _, c := range key {
		path = append(path, c>>4, c&15)
	}
	if len(proof) == 0 || eth.Keccak(proof[0]) != root {
		return nil, errProof
	}
	node, proof := []byte(proof[0]), proof[1:]
	for range 130 { // two steps a nibble at most
		is, err := items(node)
		if err != nil {
			return nil, err
		}
		var next item
		switch len(is) {
		case 17:
			if len(path) == 0 {
				return nil, errProof // keys here all have one length
			}
			next, path = is[path[0]], path[1:]
			if !next.list && len(next.content) == 0 {
				return nil, nil // nothing below this nibble
			}
		case 2:
			c := is[0].content
			if is[0].list || len(c) == 0 || c[0]>>4 > 3 || (c[0]&0x10 == 0 && c[0]&15 != 0) {
				return nil, errProof
			}
			var part []byte
			if c[0]&0x10 != 0 {
				part = append(part, c[0]&15)
			}
			for _, x := range c[1:] {
				part = append(part, x>>4, x&15)
			}
			leaf := c[0]&0x20 != 0
			if leaf && len(part) != len(path) || !leaf && (len(part) == 0 || len(part) >= len(path)) {
				return nil, errProof
			}
			if !bytes.HasPrefix(path, part) {
				return nil, nil // another key sits where this one would be
			}
			if leaf {
				if is[1].list || len(is[1].content) == 0 {
					return nil, errProof
				}
				return is[1].content, nil
			}
			next, path = is[1], path[len(part):]
		default:
			return nil, errProof
		}
		if next.list { // embedded node
			node = next.raw
			continue
		}
		if len(next.content) != 32 || len(proof) == 0 || eth.Keccak(proof[0]) != eth.Hash(next.content) {
			return nil, errProof
		}
		node, proof = proof[0], proof[1:]
	}
	return nil, errProof
}

// account is what one state root says about one contract.
type account struct {
	code  eth.Hash
	slots []eth.Hash // in the order asked for; zero if unset
}

// prove reads slots of a contract in the state of h, from any source.
func prove(ctx context.Context, e *engine.Engine, good *engine.Preferred, h *eth.Header, addr eth.Address, slots ...eth.Hash) (account, error) {
	return engine.Fetch(ctx, e, good, func(ctx context.Context, s *engine.Source) (a account, err error) {
		var p struct {
			AccountProof []eth.Bytes `json:"accountProof"`
			StorageProof []struct {
				Proof []eth.Bytes `json:"proof"`
			} `json:"storageProof"`
		}
		if err := s.Call(ctx, &p, "eth_getProof", addr, slices.Clone(slots), quantity(uint64(h.Number))); err != nil {
			return a, err
		}
		if len(p.StorageProof) != len(slots) {
			return a, errors.New("eth_getProof: malformed reply")
		}
		k := eth.Keccak(addr[:])
		raw, err := lookup(h.StateRoot, k[:], p.AccountProof)
		if err != nil {
			return a, fmt.Errorf("account %s: %w", addr, err)
		}
		if raw == nil {
			return a, fmt.Errorf("there is no contract at %s", addr)
		}
		f, err := items(raw)
		if err != nil || len(f) != 4 || len(f[2].content) != 32 || len(f[3].content) != 32 {
			return a, errProof
		}
		a.code = eth.Hash(f[3].content)
		for i, slot := range slots {
			k := eth.Keccak(slot[:])
			raw, err := lookup(eth.Hash(f[2].content), k[:], p.StorageProof[i].Proof)
			if err != nil {
				return a, fmt.Errorf("storage of %s: %w", addr, err)
			}
			var v eth.Hash
			if raw != nil {
				it, rest, err := split(raw)
				if err != nil || it.list || len(rest) != 0 || len(it.content) > 32 {
					return a, errProof
				}
				copy(v[32-len(it.content):], it.content)
			}
			a.slots = append(a.slots, v)
		}
		return a, nil
	})
}

// word is a number as a storage key or value.
func word(v uint64) (h eth.Hash) {
	new(big.Int).SetUint64(v).FillBytes(h[:])
	return h
}

// plus is slot h+n.
func plus(h eth.Hash, n uint64) (out eth.Hash) {
	v := new(big.Int).SetBytes(h[:])
	v.Add(v, new(big.Int).SetUint64(n))
	v.SetBit(v, 256, 0)
	v.FillBytes(out[:])
	return out
}

func addrWord(a eth.Address) (h eth.Hash) { copy(h[12:], a[:]); return h }

// inMap is the slot of key in the mapping at slot.
func inMap(key eth.Hash, slot uint64) eth.Hash { s := word(slot); return eth.Keccak(key[:], s[:]) }

// ERC-1967 and Arbitrum's second logic contract: keccak(name) - 1.
func named(name string) eth.Hash {
	h := eth.Keccak([]byte(name))
	v := new(big.Int).SetBytes(h[:])
	v.Sub(v, big.NewInt(1)).FillBytes(h[:])
	return h
}

var (
	implSlot  = named("eip1967.proxy.implementation")
	impl2Slot = named("eip1967.proxy.implementation.secondary")
)

func quantity(v uint64) string { return fmt.Sprintf("0x%x", v) }
