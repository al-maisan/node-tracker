package eth

import (
	"encoding/hex"
	"testing"
)

func TestKnownRoots(t *testing.T) {
	if got := ListRoot(nil).String(); got != "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421" {
		t.Errorf("empty trie: %s", got)
	}
	if got := hex.EncodeToString(rlpList(append(rlpBytes(nil, []byte("cat")), rlpBytes(nil, []byte("dog"))...))); got != "c88363617483646f67" {
		t.Errorf("list: %s", got)
	}
}

func TestRLPRefusesNonCanonical(t *testing.T) {
	for _, s := range []string{"", "8101", "b801ff", "b90001ff", "c2", "83aabb", "f800", "ffffffffffffffffff"} {
		b, _ := hex.DecodeString(s)
		if _, _, _, _, err := rlpSplit(b); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func FuzzProof(f *testing.F) {
	f.Add([]byte{0xc2, 0x20, 0x01}, []byte{1})
	f.Fuzz(func(t *testing.T, node, key []byte) {
		_, _ = proofValue(Keccak(node), key, [][]byte{node}) // must not panic
	})
}
