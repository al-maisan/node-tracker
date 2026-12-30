package beacon

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

// dec256 is a decimal uint256 stored as its little-endian SSZ leaf.
type dec256 Root

func (d *dec256) UnmarshalText(b []byte) error {
	v, ok := new(big.Int).SetString(string(b), 10)
	if !ok || v.Sign() < 0 || v.BitLen() > 256 {
		return errors.New("malformed uint256")
	}
	v.FillBytes(d[:])
	for i := range 16 {
		d[i], d[31-i] = d[31-i], d[i]
	}
	return nil
}

type Fork struct {
	Name    string    `json:"name"`
	Epoch   uint64    `json:"epoch"`
	Version eth.Bytes `json:"version"`
}

// Network holds the constants that signatures depend on.
type Network struct {
	Name                  string `json:"name"`
	ChainID               uint64 `json:"chain_id"`
	GenesisTime           uint64 `json:"genesis_time"`
	GenesisValidatorsRoot Root   `json:"genesis_validators_root"`
	SecondsPerSlot        uint64 `json:"seconds_per_slot"`
	SlotsPerEpoch         uint64 `json:"slots_per_epoch"`
	EpochsPerPeriod       uint64 `json:"epochs_per_sync_committee_period"`
	Forks                 []Fork `json:"forks"`

	deneb, electra, gloas uint64
}

const never = ^uint64(0)

// Mainnet, from consensus-specs configs/mainnet.yaml.
func Mainnet() *Network {
	n, err := ParseNetwork([]byte(`{"name":"mainnet","chain_id":1,"genesis_time":1606824023,
"genesis_validators_root":"0x4b363db94e286120d76eb905340fdd4e54bfe9f06bf33ff6cf5ad27f511bfe95",
"seconds_per_slot":12,"slots_per_epoch":32,"epochs_per_sync_committee_period":256,"forks":[
{"name":"phase0","epoch":0,"version":"0x00000000"},{"name":"altair","epoch":74240,"version":"0x01000000"},
{"name":"bellatrix","epoch":144896,"version":"0x02000000"},{"name":"capella","epoch":194048,"version":"0x03000000"},
{"name":"deneb","epoch":269568,"version":"0x04000000"},{"name":"electra","epoch":364032,"version":"0x05000000"},
{"name":"fulu","epoch":411392,"version":"0x06000000"},{"name":"gloas","epoch":505600,"version":"0x07000000"}]}`))
	if err != nil {
		panic(err) // constant input
	}
	return n
}

// ParseNetwork reads and checks a network description.
func ParseNetwork(b []byte) (*Network, error) {
	var n Network
	if err := json.Unmarshal(b, &n); err != nil {
		return nil, fmt.Errorf("network: %w", err)
	}
	if n.ChainID == 0 || n.SecondsPerSlot == 0 || n.SlotsPerEpoch == 0 || n.EpochsPerPeriod == 0 || len(n.Forks) == 0 || n.Forks[0].Epoch != 0 {
		return nil, errors.New("network: a required field is missing")
	}
	n.deneb, n.electra, n.gloas = never, never, never
	for i, f := range n.Forks {
		if len(f.Version) != 4 || (i > 0 && f.Epoch < n.Forks[i-1].Epoch) {
			return nil, fmt.Errorf("network: malformed fork %q", f.Name)
		}
		switch f.Name {
		case "deneb":
			n.deneb = f.Epoch
		case "electra":
			n.electra = f.Epoch
		case "gloas":
			n.gloas = f.Epoch
		}
	}
	return &n, nil
}

func (n *Network) epoch(slot uint64) uint64 { return slot / n.SlotsPerEpoch }

// Period is the sync-committee period of slot.
func (n *Network) Period(slot uint64) uint64 { return n.epoch(slot) / n.EpochsPerPeriod }

// SlotAt is the slot at time t; 0 before genesis.
func (n *Network) SlotAt(t time.Time) uint64 {
	if t.Unix() < int64(n.GenesisTime) {
		return 0
	}
	return (uint64(t.Unix()) - n.GenesisTime) / n.SecondsPerSlot
}

// SlotTime is when slot starts.
func (n *Network) SlotTime(slot uint64) time.Time {
	return time.Unix(int64(n.GenesisTime+slot*n.SecondsPerSlot), 0).UTC()
}

// EpochDuration is the length of one epoch.
func (n *Network) EpochDuration() time.Duration {
	return time.Duration(n.SlotsPerEpoch*n.SecondsPerSlot) * time.Second
}

// domain is the sync-committee signing domain for signatures made in slot.
func (n *Network) domain(signatureSlot uint64) Root {
	e := n.epoch(max(signatureSlot, 1) - 1)
	var v Root
	for _, f := range n.Forks {
		if f.Epoch <= e {
			copy(v[:], f.Version)
		}
	}
	d := hash2(v, n.GenesisValidatorsRoot)
	copy(d[4:], append([]byte(nil), d[:28]...))
	copy(d[:4], []byte{7, 0, 0, 0}) // DOMAIN_SYNC_COMMITTEE
	return d
}

// Positions in the beacon state and block body, frozen by the specification.
const (
	giPayload   = 25
	giHashDeneb = 812  // payload.block_hash
	giHashGloas = 2856 // bid.parent_block_hash
)

func (n *Network) giFinalized(slot uint64) uint64 { return n.pick(slot, 105, 169, 735) }
func (n *Network) giCurrent(slot uint64) uint64   { return n.pick(slot, 54, 86, 2945) }
func (n *Network) giNext(slot uint64) uint64      { return n.pick(slot, 55, 87, 2946) }

func (n *Network) pick(slot, deneb, electra, gloas uint64) uint64 {
	switch e := n.epoch(slot); {
	case e >= n.gloas:
		return gloas
	case e >= n.electra:
		return electra
	}
	return deneb
}
