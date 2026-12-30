package beacon

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Header is a light-client header. Up to Fulu servers send the whole
// execution header; from Gloas on only its hash.
type Header struct {
	Beacon    BlockHeader    `json:"beacon"`
	Execution *payloadHeader `json:"execution"`
	BlockHash *Root          `json:"execution_block_hash"`
	Branch    []Root         `json:"execution_branch"`
}

// execHash proves which execution block the beacon block commits to. From
// Gloas on that is the parent payload: the block's own may never appear.
func (h *Header) execHash(n *Network) (Root, error) {
	epoch := n.epoch(uint64(h.Beacon.Slot))
	if epoch < n.deneb {
		return Root{}, errors.New("headers before Deneb are not supported")
	}
	if h.Execution != nil {
		if epoch >= n.gloas || h.BlockHash != nil {
			return Root{}, errors.New("header has the wrong format for its slot")
		}
		r, err := h.Execution.root()
		if err != nil {
			return Root{}, err
		}
		return h.Execution.BlockHash, checkBranch(r, h.Branch, giPayload, h.Beacon.BodyRoot)
	}
	if h.BlockHash == nil {
		return Root{}, errors.New("header names no execution block")
	}
	gi := uint64(giHashDeneb)
	if epoch >= n.gloas {
		gi = giHashGloas
	}
	return *h.BlockHash, checkBranch(*h.BlockHash, h.Branch, gi, h.Beacon.BodyRoot)
}

type Bootstrap struct {
	Header    Header        `json:"header"`
	Committee SyncCommittee `json:"current_sync_committee"`
	Branch    []Root        `json:"current_sync_committee_branch"`
}

// Update is a light_client/updates entry, or a finality update when Next is nil.
type Update struct {
	Attested       Header         `json:"attested_header"`
	Next           *SyncCommittee `json:"next_sync_committee"`
	NextBranch     []Root         `json:"next_sync_committee_branch"`
	Finalized      Header         `json:"finalized_header"`
	FinalityBranch []Root         `json:"finality_branch"`
	Aggregate      SyncAggregate  `json:"sync_aggregate"`
	SignatureSlot  U64            `json:"signature_slot"`
}

// Finality is a finalized beacon block proven by a sync committee.
type Finality struct {
	Slot     uint64 `json:"slot"`
	Root     Root   `json:"beacon_root"`
	ExecHash Root   `json:"execution_hash"`
	Signers  int    `json:"signers"` // of 512; 0 for the checkpoint itself
	SignedAt uint64 `json:"signature_slot"`
}

// ErrConflict means that valid signatures contradict each other. Nothing on
// this chain can be trusted until a human has looked.
var ErrConflict = errors.New("two validly signed finality claims contradict each other")

// ErrUnknownCommittee means the store has not reached the update's period.
var ErrUnknownCommittee = errors.New("sync committee of this period is not known yet")

// ErrExpired means that a newer committee has already taken over. Keys of
// past committees prove nothing: their owners may have left.
var ErrExpired = errors.New("signed by a sync committee whose time is over")

// Store follows finality from a checkpoint. It is safe for concurrent use.
type Store struct {
	net *Network
	now func() time.Time

	mu         sync.RWMutex
	committees map[uint64]*committee
	finals     map[uint64]Finality // by slot
	latest     Finality
	conflict   error
}

func NewStore(n *Network, now func() time.Time) *Store {
	return &Store{net: n, now: now, committees: map[uint64]*committee{}, finals: map[uint64]Finality{}}
}

// Bootstrap starts from the trusted checkpoint root.
func (s *Store) Bootstrap(checkpoint Root, b *Bootstrap) error {
	slot := uint64(b.Header.Beacon.Slot)
	if b.Header.Beacon.Root() != checkpoint {
		return errors.New("bootstrap header is not the checkpoint")
	}
	if slot > s.net.SlotAt(s.now()) {
		return errors.New("checkpoint is in the future")
	}
	exec, err := b.Header.execHash(s.net)
	if err != nil {
		return fmt.Errorf("checkpoint execution hash: %w", err)
	}
	c, err := b.Committee.decode()
	if err != nil {
		return err
	}
	if err := checkBranch(c.root, b.Branch, s.net.giCurrent(slot), b.Header.Beacon.StateRoot); err != nil {
		return fmt.Errorf("checkpoint committee: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.finals) > 0 {
		return nil // another source was faster
	}
	return s.accept(Finality{Slot: slot, Root: checkpoint, ExecHash: exec}, s.net.Period(slot), c)
}

// Apply verifies an update and records what it proves.
func (s *Store) Apply(u *Update) (Finality, error) {
	fail := func(err error) (Finality, error) { return Finality{}, err }
	sig, att, fin := uint64(u.SignatureSlot), uint64(u.Attested.Beacon.Slot), uint64(u.Finalized.Beacon.Slot)
	if sig > s.net.SlotAt(s.now()) {
		return fail(errors.New("signature slot is in the future"))
	}
	if sig <= att || att < fin || fin == 0 {
		return fail(errors.New("slots are out of order"))
	}
	s.mu.RLock()
	c, conflict := s.committees[s.net.Period(sig)], s.conflict
	expired := s.net.Period(sig) < s.net.Period(s.latest.Slot)
	s.mu.RUnlock()
	if conflict != nil {
		return fail(conflict)
	}
	if expired {
		return fail(ErrExpired)
	}
	if c == nil {
		return fail(ErrUnknownCommittee)
	}
	finRoot := u.Finalized.Beacon.Root()
	if err := checkBranch(finRoot, u.FinalityBranch, s.net.giFinalized(att), u.Attested.Beacon.StateRoot); err != nil {
		return fail(fmt.Errorf("finalized header: %w", err))
	}
	if _, err := u.Attested.execHash(s.net); err != nil {
		return fail(fmt.Errorf("attested execution hash: %w", err))
	}
	exec, err := u.Finalized.execHash(s.net)
	if err != nil {
		return fail(fmt.Errorf("finalized execution hash: %w", err))
	}
	signers, err := c.verify(&u.Aggregate, hash2(u.Attested.Beacon.Root(), s.net.domain(sig)))
	if err != nil {
		return fail(err)
	}
	// The next committee is fixed for a whole period, so it is final once a
	// finalized block of the same period exists.
	var next *committee
	if u.Next != nil && s.net.Period(fin) == s.net.Period(att) {
		if next, err = u.Next.decode(); err != nil {
			return fail(err)
		}
		if err := checkBranch(next.root, u.NextBranch, s.net.giNext(att), u.Attested.Beacon.StateRoot); err != nil {
			return fail(fmt.Errorf("next committee: %w", err))
		}
	}
	f := Finality{Slot: fin, Root: finRoot, ExecHash: exec, Signers: signers, SignedAt: sig}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.net.Period(sig) < s.net.Period(s.latest.Slot) { // moved on meanwhile
		return Finality{}, ErrExpired
	}
	return f, s.accept(f, s.net.Period(att)+1, next)
}

// accept records proven facts; s.mu is held.
func (s *Store) accept(f Finality, period uint64, c *committee) error {
	if s.conflict != nil {
		return s.conflict
	}
	if old, ok := s.finals[f.Slot]; ok && old.Root != f.Root {
		s.conflict = fmt.Errorf("%w: slot %d is %s and %s", ErrConflict, f.Slot, old.Root, f.Root)
		return s.conflict
	}
	if c != nil {
		if old := s.committees[period]; old != nil && old.root != c.root {
			s.conflict = fmt.Errorf("%w: period %d has two committees", ErrConflict, period)
			return s.conflict
		}
		s.committees[period] = c
	}
	if old, ok := s.finals[f.Slot]; !ok || f.Signers > old.Signers {
		s.finals[f.Slot] = f
	}
	if f.Slot >= s.latest.Slot {
		s.latest = s.finals[f.Slot]
		for p := range s.committees {
			if p < s.net.Period(s.latest.Slot) {
				delete(s.committees, p)
			}
		}
	}
	return nil
}

// Latest is the newest finalized block; ok is false before Bootstrap.
func (s *Store) Latest() (f Finality, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.latest, len(s.finals) > 0
}

// Finals returns every proven finalized block.
func (s *Store) Finals() []Finality {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Finality, 0, len(s.finals))
	for _, f := range s.finals {
		out = append(out, f)
	}
	return out
}

// Contradict records a contradiction that the caller has proven.
func (s *Store) Contradict(what string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conflict == nil {
		s.conflict = fmt.Errorf("%w: %s", ErrConflict, what)
	}
	return s.conflict
}

// Conflict is non-nil once valid signatures have contradicted each other.
func (s *Store) Conflict() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.conflict
}

// NextNeeded is the first period without a known committee.
func (s *Store) NextNeeded() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var p uint64
	for k := range s.committees {
		p = max(p, k+1)
	}
	return p
}
