package eth

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
)

type leaf struct{ key, val []byte } // key in nibbles

func nibbles(b []byte) []byte {
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, c>>4, c&15)
	}
	return out
}

func hexPrefix(key []byte, isLeaf bool) []byte {
	flag := byte(0)
	if isLeaf {
		flag = 2
	}
	if len(key)%2 == 1 {
		key = append([]byte{flag + 1}, key...)
	} else {
		key = append([]byte{flag, 0}, key...)
	}
	out := make([]byte, len(key)/2)
	for i := range out {
		out[i] = key[2*i]<<4 | key[2*i+1]
	}
	return out
}

// ref is how a parent stores a node: itself if short, else its hash.
func ref(node []byte) []byte {
	if len(node) < 32 {
		return node
	}
	h := Keccak(node)
	return rlpBytes(nil, h[:])
}

func buildNode(ls []leaf, depth int) []byte {
	if len(ls) == 1 {
		return rlpList(rlpBytes(rlpBytes(nil, hexPrefix(ls[0].key[depth:], true)), ls[0].val))
	}
	first, last := ls[0].key, ls[len(ls)-1].key // sorted: they share the common prefix
	common := depth
	for common < len(first) && common < len(last) && first[common] == last[common] {
		common++
	}
	if common > depth {
		return rlpList(append(rlpBytes(nil, hexPrefix(first[depth:common], false)), ref(buildNode(ls, common))...))
	}
	var payload, val []byte
	if len(ls[0].key) == depth {
		val, ls = ls[0].val, ls[1:]
	}
	for n := byte(0); n < 16; n++ {
		end := 0
		for end < len(ls) && ls[end].key[depth] == n {
			end++
		}
		if end == 0 {
			payload = append(payload, 0x80)
			continue
		}
		payload = append(payload, ref(buildNode(ls[:end], depth+1))...)
		ls = ls[end:]
	}
	return rlpList(rlpBytes(payload, val))
}

// ListRoot is the root of the trie that maps rlp(i) to items[i].
func ListRoot(items [][]byte) Hash {
	if len(items) == 0 {
		return Keccak([]byte{0x80})
	}
	ls := make([]leaf, len(items))
	for i, v := range items {
		ls[i] = leaf{nibbles(rlpUint(nil, uint64(i))), v}
	}
	slices.SortFunc(ls, func(a, b leaf) int { return bytes.Compare(a.key, b.key) })
	return Keccak(buildNode(ls, 0))
}

var errProof = errors.New("invalid trie proof")

// proofValue follows a Merkle proof from root to key and returns the value.
// Only inclusion is supported: an absent key is an error.
func proofValue(root Hash, key []byte, proof [][]byte) ([]byte, error) {
	path := nibbles(key)
	if len(proof) == 0 || Keccak(proof[0]) != root {
		return nil, errProof
	}
	node := proof[0]
	proof = proof[1:]
	for range 130 { // two steps a nibble at most
		items, err := rlpItems(node)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errProof, err)
		}
		var next rlpItem
		switch len(items) {
		case 17:
			if len(path) == 0 {
				return nil, errProof
			}
			next, path = items[path[0]], path[1:]
		case 2:
			enc := nibbles(items[0].content)
			if items[0].list || len(enc) < 2 || enc[0] > 3 || (enc[0]&1 == 0 && enc[1] != 0) {
				return nil, errProof
			}
			part := enc[2-enc[0]&1:]
			if !bytes.HasPrefix(path, part) {
				return nil, errProof
			}
			path = path[len(part):]
			if enc[0] >= 2 {
				if len(path) != 0 || items[1].list {
					return nil, errProof
				}
				return items[1].content, nil
			}
			next = items[1]
		default:
			return nil, errProof
		}
		if next.list { // embedded node
			node = next.raw
			continue
		}
		if len(next.content) != 32 || len(proof) == 0 || Keccak(proof[0]) != Hash(next.content) {
			return nil, errProof
		}
		node, proof = proof[0], proof[1:]
	}
	return nil, errProof
}

// StorageValue proves the 32-byte value in slot of account under stateRoot.
func StorageValue(stateRoot Hash, account Address, slot Hash, accountProof, storageProof [][]byte) (v Hash, err error) {
	k := Keccak(account[:])
	acc, err := proofValue(stateRoot, k[:], accountProof)
	if err != nil {
		return v, fmt.Errorf("account: %w", err)
	}
	f, err := rlpItems(acc)
	if err != nil || len(f) != 4 || len(f[2].content) != 32 {
		return v, errProof
	}
	k = Keccak(slot[:])
	raw, err := proofValue(Hash(f[2].content), k[:], storageProof)
	if err != nil {
		return v, fmt.Errorf("storage: %w", err)
	}
	b, list, _, rest, err := rlpSplit(raw)
	if err != nil || list || len(rest) != 0 || len(b) > 32 {
		return v, errProof
	}
	copy(v[32-len(b):], b)
	return v, nil
}
