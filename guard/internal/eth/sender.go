package eth

import (
	"errors"
	"math/big"

	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

// Sender recovers the signer from the transaction's own signature.
func (t *Tx) Sender() (a Address, err error) {
	if t.Opaque {
		return a, ErrTxType
	}
	msg, err := t.list(false)
	if err != nil {
		return a, err
	}
	par := new(big.Int).Set(&t.V.Int)
	if t.Type == 0 {
		if par.Cmp(big.NewInt(28)) > 0 {
			par.And(par.Sub(par, big.NewInt(35)), big.NewInt(1))
		} else {
			par.Sub(par, big.NewInt(27))
		}
	}
	if !par.IsUint64() || par.Uint64() > 1 || t.R.BitLen() > 256 || t.S.BitLen() > 256 {
		return a, errors.New("malformed signature")
	}
	var sig [65]byte
	sig[0] = 27 + byte(par.Uint64())
	t.R.FillBytes(sig[1:33])
	t.S.FillBytes(sig[33:])
	h := Keccak(msg)
	pub, _, err := ecdsa.RecoverCompact(sig[:], h[:])
	if err != nil {
		return a, errors.New("signature does not recover")
	}
	k := Keccak(pub.SerializeUncompressed()[1:])
	return Address(k[12:]), nil
}
