package eth

import (
	"errors"
	"fmt"
	"math/big"
)

// Header holds every field of an execution block header, oldest first. The
// optional ones were added by later upgrades, in this order.
type Header struct {
	Hash         Hash    `json:"hash"` // claimed; Check compares it
	ParentHash   Hash    `json:"parentHash"`
	UncleHash    Hash    `json:"sha3Uncles"`
	Miner        Address `json:"miner"`
	StateRoot    Hash    `json:"stateRoot"`
	TxRoot       Hash    `json:"transactionsRoot"`
	ReceiptsRoot Hash    `json:"receiptsRoot"`
	Bloom        Bytes   `json:"logsBloom"`
	Difficulty   Big     `json:"difficulty"`
	Number       Uint    `json:"number"`
	GasLimit     Uint    `json:"gasLimit"`
	GasUsed      Uint    `json:"gasUsed"`
	Time         Uint    `json:"timestamp"`
	Extra        Bytes   `json:"extraData"`
	MixHash      Hash    `json:"mixHash"`
	Nonce        Bytes   `json:"nonce"`

	BaseFee             *Big  `json:"baseFeePerGas"`
	WithdrawalsRoot     *Hash `json:"withdrawalsRoot"`
	BlobGasUsed         *Uint `json:"blobGasUsed"`
	ExcessBlobGas       *Uint `json:"excessBlobGas"`
	ParentBeaconRoot    *Hash `json:"parentBeaconBlockRoot"`
	RequestsHash        *Hash `json:"requestsHash"`
	BlockAccessListHash *Hash `json:"blockAccessListHash"`
	SlotNumber          *Uint `json:"slotNumber"`
}

// ComputeHash hashes the fields. A header with fields unknown to this
// version hashes to something else, so it is refused, never misread.
func (h *Header) ComputeHash() Hash {
	var b []byte
	for _, f := range [][]byte{h.ParentHash[:], h.UncleHash[:], h.Miner[:], h.StateRoot[:], h.TxRoot[:], h.ReceiptsRoot[:], h.Bloom} {
		b = rlpBytes(b, f)
	}
	b = rlpBig(b, &h.Difficulty.Int)
	for _, n := range []Uint{h.Number, h.GasLimit, h.GasUsed, h.Time} {
		b = rlpUint(b, uint64(n))
	}
	b = rlpBytes(b, h.Extra)
	b = rlpBytes(b, h.MixHash[:])
	b = rlpBytes(b, h.Nonce)
	if h.BaseFee != nil {
		b = rlpBig(b, &h.BaseFee.Int)
	}
	hash := func(v *Hash) {
		if v != nil {
			b = rlpBytes(b, v[:])
		}
	}
	num := func(v *Uint) {
		if v != nil {
			b = rlpUint(b, uint64(*v))
		}
	}
	hash(h.WithdrawalsRoot)
	num(h.BlobGasUsed)
	num(h.ExcessBlobGas)
	hash(h.ParentBeaconRoot)
	hash(h.RequestsHash)
	hash(h.BlockAccessListHash)
	num(h.SlotNumber)
	return Keccak(rlpList(b))
}

// Check reports whether the header really hashes to want.
func (h *Header) Check(want Hash) error {
	if got := h.ComputeHash(); got != want {
		return fmt.Errorf("header hashes to %s, not %s", got, want)
	}
	return nil
}

type AccessTuple struct {
	Address     Address `json:"address"`
	StorageKeys []Hash  `json:"storageKeys"`
}

type Authorization struct {
	ChainID Big     `json:"chainId"`
	Address Address `json:"address"`
	Nonce   Uint    `json:"nonce"`
	YParity Uint    `json:"yParity"`
	R       Big     `json:"r"`
	S       Big     `json:"s"`
}

type Tx struct {
	Type       Uint            `json:"type"`
	ClaimedID  Hash            `json:"hash"` // claimed; use ID
	ChainID    *Big            `json:"chainId"`
	Nonce      Uint            `json:"nonce"`
	GasPrice   *Big            `json:"gasPrice"`
	TipCap     *Big            `json:"maxPriorityFeePerGas"`
	FeeCap     *Big            `json:"maxFeePerGas"`
	Gas        Uint            `json:"gas"`
	To         *Address        `json:"to"`
	Value      Big             `json:"value"`
	Input      Bytes           `json:"input"`
	AccessList []AccessTuple   `json:"accessList"`
	BlobFeeCap *Big            `json:"maxFeePerBlobGas"`
	BlobHashes []Hash          `json:"blobVersionedHashes"`
	AuthList   []Authorization `json:"authorizationList"`
	V          Big             `json:"v"`
	R          Big             `json:"r"`
	S          Big             `json:"s"`

	Raw    []byte `json:"-"` // consensus encoding
	ID     Hash   `json:"-"` // keccak(Raw)
	Opaque bool   `json:"-"` // a type this version cannot read; only Raw is known
}

var (
	// ErrTxType marks a transaction type unknown to this version.
	ErrTxType = errors.New("unknown transaction type")
	errField  = errors.New("transaction lacks a field of its type")
)

func (t *Tx) list(sign bool) ([]byte, error) {
	var b []byte
	to := func() {
		if t.To == nil {
			b = append(b, 0x80)
		} else {
			b = rlpBytes(b, t.To[:])
		}
	}
	sig := func() {
		if sign {
			b = rlpBig(rlpBig(rlpBig(b, &t.V.Int), &t.R.Int), &t.S.Int)
		}
	}
	if t.Type == 0 {
		if t.GasPrice == nil {
			return nil, errField
		}
		b = rlpUint(rlpBig(rlpUint(b, uint64(t.Nonce)), &t.GasPrice.Int), uint64(t.Gas))
		to()
		b = rlpBytes(rlpBig(b, &t.Value.Int), t.Input)
		if !sign && t.V.Cmp(big.NewInt(28)) > 0 { // EIP-155
			id := new(big.Int).Rsh(new(big.Int).Sub(&t.V.Int, big.NewInt(35)), 1)
			b = append(rlpBig(b, id), 0x80, 0x80)
		}
		sig()
		return rlpList(b), nil
	}
	if t.Type > 4 {
		return nil, ErrTxType
	}
	if t.ChainID == nil {
		return nil, errField
	}
	b = rlpUint(rlpBig(b, &t.ChainID.Int), uint64(t.Nonce))
	if t.Type == 1 {
		if t.GasPrice == nil {
			return nil, errField
		}
		b = rlpBig(b, &t.GasPrice.Int)
	} else {
		if t.TipCap == nil || t.FeeCap == nil {
			return nil, errField
		}
		b = rlpBig(rlpBig(b, &t.TipCap.Int), &t.FeeCap.Int)
	}
	b = rlpUint(b, uint64(t.Gas))
	to()
	b = rlpBytes(rlpBig(b, &t.Value.Int), t.Input)
	var al []byte
	for _, e := range t.AccessList {
		var keys []byte
		for _, k := range e.StorageKeys {
			keys = rlpBytes(keys, k[:])
		}
		al = append(al, rlpList(append(rlpBytes(nil, e.Address[:]), rlpList(keys)...))...)
	}
	b = append(b, rlpList(al)...)
	switch t.Type {
	case 3:
		if t.BlobFeeCap == nil || t.To == nil {
			return nil, errField
		}
		var hs []byte
		for _, h := range t.BlobHashes {
			hs = rlpBytes(hs, h[:])
		}
		b = append(rlpBig(b, &t.BlobFeeCap.Int), rlpList(hs)...)
	case 4:
		if t.To == nil {
			return nil, errField
		}
		var as []byte
		for i := range t.AuthList {
			a := &t.AuthList[i]
			e := rlpUint(rlpBytes(rlpBig(nil, &a.ChainID.Int), a.Address[:]), uint64(a.Nonce))
			e = rlpBig(rlpBig(rlpUint(e, uint64(a.YParity)), &a.R.Int), &a.S.Int)
			as = append(as, rlpList(e)...)
		}
		b = append(b, rlpList(as)...)
	}
	sig()
	return append([]byte{byte(t.Type)}, rlpList(b)...), nil
}

// Seal computes Raw and ID from the fields.
func (t *Tx) Seal() error {
	raw, err := t.list(true)
	if err != nil {
		return err
	}
	t.Raw, t.ID = raw, Keccak(raw)
	return nil
}

// SealRaw takes the consensus encoding of a type this version cannot read.
func (t *Tx) SealRaw(raw []byte) {
	*t = Tx{Type: t.Type, Raw: raw, ID: Keccak(raw), Opaque: true}
}

// Created is the address of the contract a creation transaction makes.
func (t *Tx) Created(sender Address) Address {
	h := Keccak(rlpList(rlpUint(rlpBytes(nil, sender[:]), uint64(t.Nonce))))
	return Address(h[12:])
}

type Log struct {
	Address Address `json:"address"`
	Topics  []Hash  `json:"topics"`
	Data    Bytes   `json:"data"`
}

type Receipt struct {
	Type          Uint   `json:"type"`
	Status        *Uint  `json:"status"`
	Root          *Bytes `json:"root"` // before Byzantium; refused
	CumulativeGas Uint   `json:"cumulativeGasUsed"`
	Bloom         Bytes  `json:"logsBloom"`
	Logs          []Log  `json:"logs"`

	GasUsed  uint64 `json:"-"` // derived from the proven cumulative values
	FirstLog int    `json:"-"` // block-wide index of Logs[0], counted here
}

func (r *Receipt) encode() ([]byte, error) {
	if r.Status == nil || *r.Status > 1 || r.Type > 0x7f || len(r.Bloom) != 256 {
		return nil, errors.New("malformed receipt")
	}
	b := rlpUint(nil, uint64(*r.Status))
	b = rlpBytes(rlpUint(b, uint64(r.CumulativeGas)), r.Bloom)
	var logs []byte
	for _, l := range r.Logs {
		var ts []byte
		for _, t := range l.Topics {
			ts = rlpBytes(ts, t[:])
		}
		logs = append(logs, rlpList(rlpBytes(append(rlpBytes(nil, l.Address[:]), rlpList(ts)...), l.Data))...)
	}
	b = rlpList(append(b, rlpList(logs)...))
	if r.Type != 0 {
		b = append([]byte{byte(r.Type)}, b...)
	}
	return b, nil
}

// CheckReceipts rebuilds the receipts trie and compares its root.
func CheckReceipts(rs []*Receipt, root Hash) error {
	enc := make([][]byte, len(rs))
	for i, r := range rs {
		b, err := r.encode()
		if err != nil {
			return fmt.Errorf("receipt %d: %w", i, err)
		}
		enc[i] = b
	}
	if ListRoot(enc) != root {
		return errors.New("receipts do not match the header's receipts root")
	}
	return nil
}

// Block is a block whose content has been checked against its own hash.
type Block struct {
	Header   *Header
	Txs      []*Tx
	Receipts []*Receipt
}

// NewBlock recomputes the header hash and both tries. Whatever it returns is
// exactly what want commits to. txs must be sealed.
func NewBlock(want Hash, h *Header, txs []*Tx, rs []*Receipt) (*Block, error) {
	if err := h.Check(want); err != nil {
		return nil, err
	}
	if len(txs) != len(rs) {
		return nil, fmt.Errorf("%d transactions but %d receipts", len(txs), len(rs))
	}
	enc := make([][]byte, len(txs))
	for i, t := range txs {
		enc[i] = t.Raw
	}
	if ListRoot(enc) != h.TxRoot {
		return nil, errors.New("transactions do not match the header's transactions root")
	}
	if err := CheckReceipts(rs, h.ReceiptsRoot); err != nil {
		return nil, err
	}
	gas, logs := uint64(0), 0
	for i, r := range rs {
		if uint64(r.CumulativeGas) < gas || r.Type != txs[i].Type {
			return nil, fmt.Errorf("receipt %d does not fit its transaction", i)
		}
		r.GasUsed, gas = uint64(r.CumulativeGas)-gas, uint64(r.CumulativeGas)
		r.FirstLog, logs = logs, logs+len(r.Logs)
	}
	return &Block{h, txs, rs}, nil
}
