// Package eth rebuilds Ethereum execution-layer hashes (headers, transaction
// and receipt tries, storage proofs) from untrusted JSON-RPC replies.
// Nothing here trusts a reply: callers compare the result with a proven hash.
package eth

import (
	"errors"
	"math/big"
	"math/bits"
	"slices"

	"golang.org/x/crypto/sha3"
)

type (
	Hash    [32]byte
	Address [20]byte
)

func Keccak(parts ...[]byte) (h Hash) {
	k := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		k.Write(p)
	}
	k.Sum(h[:0])
	return h
}

func lenPrefix(out []byte, short, long byte, n int) []byte {
	if n < 56 {
		return append(out, short+byte(n))
	}
	size := (bits.Len(uint(n)) + 7) / 8
	out = append(out, long+byte(size))
	for i := size - 1; i >= 0; i-- {
		out = append(out, byte(n>>(8*i)))
	}
	return out
}

func rlpBytes(out, b []byte) []byte {
	if len(b) == 1 && b[0] < 0x80 {
		return append(out, b[0])
	}
	return append(lenPrefix(out, 0x80, 0xb7, len(b)), b...)
}

func rlpUint(out []byte, v uint64) []byte {
	var b [8]byte
	n := (bits.Len64(v) + 7) / 8
	for i := 0; i < n; i++ {
		b[i] = byte(v >> (8 * (n - 1 - i)))
	}
	return rlpBytes(out, b[:n])
}

func rlpBig(out []byte, v *big.Int) []byte { return rlpBytes(out, v.Bytes()) }

// rlpList wraps already encoded items in a list header.
func rlpList(payload []byte) []byte {
	var head [9]byte
	return slices.Concat(lenPrefix(head[:0], 0xc0, 0xf7, len(payload)), payload)
}

var errRLP = errors.New("malformed RLP")

// rlpSplit reads one canonical item: its content, whether it is a list, the
// full encoding and the rest.
func rlpSplit(b []byte) (content []byte, list bool, raw, rest []byte, err error) {
	if len(b) == 0 {
		return nil, false, nil, nil, errRLP
	}
	t := b[0]
	if t < 0x80 {
		return b[:1], false, b[:1], b[1:], nil
	}
	base := byte(0x80)
	if t >= 0xc0 {
		list, base = true, 0xc0
	}
	n, off := int(t-base), 1
	if n > 55 {
		size := n - 55
		if size > 4 || len(b) < 1+size || b[1] == 0 {
			return nil, false, nil, nil, errRLP
		}
		n = 0
		for _, c := range b[1 : 1+size] {
			n = n<<8 | int(c)
		}
		if n < 56 {
			return nil, false, nil, nil, errRLP
		}
		off += size
	}
	if n < 0 || n > len(b)-off {
		return nil, false, nil, nil, errRLP
	}
	content = b[off : off+n]
	if !list && n == 1 && content[0] < 0x80 {
		return nil, false, nil, nil, errRLP
	}
	return content, list, b[:off+n], b[off+n:], nil
}

type rlpItem struct {
	content, raw []byte
	list         bool
}

// rlpItems decodes b, which must be exactly one list, into its items.
func rlpItems(b []byte) ([]rlpItem, error) {
	c, list, _, rest, err := rlpSplit(b)
	if err != nil || !list || len(rest) != 0 {
		return nil, errRLP
	}
	var items []rlpItem
	for len(c) > 0 {
		var it rlpItem
		if it.content, it.list, it.raw, c, err = rlpSplit(c); err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, nil
}
