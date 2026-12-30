package eth

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

func (h Hash) String() string    { return "0x" + hex.EncodeToString(h[:]) }
func (a Address) String() string { return "0x" + hex.EncodeToString(a[:]) }

func (h Hash) MarshalText() ([]byte, error)     { return []byte(h.String()), nil }
func (a Address) MarshalText() ([]byte, error)  { return []byte(a.String()), nil }
func (h *Hash) UnmarshalText(b []byte) error    { return fixed(h[:], string(b)) }
func (a *Address) UnmarshalText(b []byte) error { return fixed(a[:], string(b)) }

func fixed(dst []byte, s string) error {
	b, err := parseHex(s)
	if err != nil {
		return err
	}
	if len(b) != len(dst) {
		return fmt.Errorf("want %d bytes, got %d", len(dst), len(b))
	}
	copy(dst, b)
	return nil
}

func parseHex(s string) ([]byte, error) {
	if !strings.HasPrefix(s, "0x") {
		return nil, fmt.Errorf("hex value without 0x prefix")
	}
	return hex.DecodeString(s[2:])
}

// Bytes is a 0x-prefixed byte string.
type Bytes []byte

func (b *Bytes) UnmarshalText(t []byte) (err error) { *b, err = parseHex(string(t)); return err }
func (b Bytes) MarshalText() ([]byte, error)        { return []byte("0x" + hex.EncodeToString(b)), nil }

// Uint is a 0x-prefixed quantity.
type Uint uint64

func (u *Uint) UnmarshalText(t []byte) error {
	s, ok := strings.CutPrefix(string(t), "0x")
	if !ok {
		return fmt.Errorf("quantity without 0x prefix")
	}
	v, err := strconv.ParseUint(s, 16, 64)
	*u = Uint(v)
	return err
}

// Big is a 0x-prefixed quantity of at most 256 bits.
type Big struct{ big.Int }

func (b *Big) UnmarshalJSON(j []byte) error {
	var s string
	if err := json.Unmarshal(j, &s); err != nil {
		return err
	}
	h, ok := strings.CutPrefix(s, "0x")
	if !ok || h == "" || len(h) > 64 || strings.ContainsAny(h, "+-_") {
		return fmt.Errorf("malformed quantity")
	}
	if _, ok := b.SetString(h, 16); !ok {
		return fmt.Errorf("malformed quantity")
	}
	return nil
}
