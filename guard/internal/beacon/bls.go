package beacon

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math/bits"

	bls "github.com/consensys/gnark-crypto/ecc/bls12-381"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

const committeeSize = 512

// blsDST is the ciphersuite tag of Ethereum consensus signatures.
var blsDST = []byte("BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_")

// SyncCommittee is as served; only its proven root gives it meaning.
type SyncCommittee struct {
	Pubkeys   []eth.Bytes `json:"pubkeys"`
	Aggregate eth.Bytes   `json:"aggregate_pubkey"`
}

func (c *SyncCommittee) root() (Root, error) {
	if len(c.Pubkeys) != committeeSize || len(c.Aggregate) != 48 {
		return Root{}, errors.New("malformed sync committee")
	}
	keyRoot := func(k []byte) Root {
		var b [64]byte
		copy(b[:], k)
		return sha256.Sum256(b[:])
	}
	leaves := make([]Root, committeeSize)
	for i, k := range c.Pubkeys {
		if len(k) != 48 {
			return Root{}, errors.New("malformed sync committee key")
		}
		leaves[i] = keyRoot(k)
	}
	return hash2(merkleize(leaves, 9), keyRoot(c.Aggregate)), nil
}

type committee struct {
	root Root
	keys []bls.G1Affine
}

func (c *SyncCommittee) decode() (*committee, error) {
	root, err := c.root()
	if err != nil {
		return nil, err
	}
	out := &committee{root, make([]bls.G1Affine, committeeSize)}
	for i, k := range c.Pubkeys {
		if _, err := out.keys[i].SetBytes(k); err != nil || out.keys[i].IsInfinity() { // SetBytes checks the subgroup
			return nil, fmt.Errorf("sync committee key %d is invalid", i)
		}
	}
	return out, nil
}

type SyncAggregate struct {
	Bits      eth.Bytes `json:"sync_committee_bits"`
	Signature eth.Bytes `json:"sync_committee_signature"`
}

// verify checks the aggregate signature over the signing root and returns
// how many of the 512 seats signed.
func (c *committee) verify(a *SyncAggregate, msg Root) (int, error) {
	if len(a.Bits) != committeeSize/8 || len(a.Signature) != 96 {
		return 0, errors.New("malformed sync aggregate")
	}
	var sum bls.G1Jac
	n := 0
	for i, b := range a.Bits {
		n += bits.OnesCount8(b)
		for j := range 8 {
			if b>>j&1 == 1 {
				sum.AddMixed(&c.keys[8*i+j])
			}
		}
	}
	if 3*n < 2*committeeSize {
		return n, fmt.Errorf("only %d of %d seats signed, need two thirds", n, committeeSize)
	}
	var sig bls.G2Affine
	if _, err := sig.SetBytes(a.Signature); err != nil || sig.IsInfinity() {
		return n, errors.New("malformed sync committee signature")
	}
	h, err := bls.HashToG2(msg[:], blsDST)
	if err != nil {
		return n, fmt.Errorf("hash to curve: %w", err)
	}
	var key, neg bls.G1Affine
	key.FromJacobian(&sum)
	if key.IsInfinity() {
		return n, errors.New("aggregate key is the point at infinity")
	}
	_, _, g1, _ := bls.Generators()
	neg.Neg(&g1)
	ok, err := bls.PairingCheck([]bls.G1Affine{key, neg}, []bls.G2Affine{h, sig})
	if err != nil {
		return n, fmt.Errorf("pairing: %w", err)
	}
	if !ok {
		return n, errors.New("sync committee signature is invalid")
	}
	return n, nil
}
