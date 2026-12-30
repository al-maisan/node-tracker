// Package engine turns payment claims into verdicts.
package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strings"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// Claim says that one payment happened.
type Claim struct {
	ID       string       `json:"id"`
	ChainID  uint64       `json:"chain_id"`
	Asset    string       `json:"asset"` // "ETH" or a token contract
	TxHash   eth.Hash     `json:"tx_hash"`
	LogIndex *uint64      `json:"log_index,omitempty"` // block-wide; tokens only
	From     *eth.Address `json:"from,omitempty"`
	To       eth.Address  `json:"to"`
	Amount   string       `json:"amount"` // decimal base units

	token  *eth.Address
	amount *big.Int
}

// ethLogAddress emits a Transfer log for every ETH movement from Glamsterdam
// on (EIP-7708). It is not a token, and its logs are not a second payment.
var ethLogAddress = eth.Address(append(bytes.Repeat([]byte{0xff}, 19), 0xfe))

var claimFields = []string{"id", "chain_id", "asset", "tx_hash", "log_index", "from", "to", "amount"}

// ParseClaim reads exactly one JSON claim. Unknown and repeated fields are
// refused, so that two readers can never see two different payments.
func ParseClaim(b []byte) (*Claim, error) {
	if err := checkFields(b); err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var c Claim
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf("malformed claim: %w", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("malformed claim: trailing data")
	}
	return &c, c.validate()
}

func checkFields(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return errors.New("malformed claim: not a JSON object")
	}
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return fmt.Errorf("malformed claim: %w", err)
		}
		// encoding/json matches keys without case and folds some letters
		// ("\u017f" is an s), so only the exact names are let through.
		k, _ := t.(string)
		if !slices.Contains(claimFields, k) || seen[k] {
			return errors.New("malformed claim: unknown or repeated field")
		}
		seen[k] = true
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return fmt.Errorf("malformed claim: %w", err)
		}
		if string(v) == "null" {
			return fmt.Errorf("malformed claim: %s is null", k)
		}
	}
	for _, k := range []string{"chain_id", "asset", "tx_hash", "to", "amount"} {
		if !seen[k] {
			return fmt.Errorf("malformed claim: %s is missing", k)
		}
	}
	return nil
}

func (c *Claim) validate() error {
	if c.Amount == "" || len(c.Amount) > 78 || strings.Trim(c.Amount, "0123456789") != "" || c.Amount[0] == '0' {
		return errors.New("amount must be a positive decimal number of base units")
	}
	c.amount, _ = new(big.Int).SetString(c.Amount, 10)
	if c.amount.BitLen() > 256 {
		return errors.New("amount is too large")
	}
	if c.Asset == "ETH" {
		if c.LogIndex != nil {
			return errors.New("log_index does not belong in an ETH claim")
		}
		return nil
	}
	c.token = new(eth.Address)
	if err := c.token.UnmarshalText([]byte(c.Asset)); err != nil {
		return errors.New(`asset must be "ETH" or a token contract address`)
	}
	if *c.token == ethLogAddress {
		return errors.New(`the ETH log address is not a token; use asset "ETH"`)
	}
	if c.LogIndex == nil {
		return errors.New("log_index is required for a token")
	}
	return nil
}
