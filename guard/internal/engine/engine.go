package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

const (
	hedgeAfter = 4 * time.Second // then ask the next source as well
	claimLimit = 90 * time.Second
	claimTries = 3
	blocksKept = 128
	// maxCheckpointAge is the weak-subjectivity period after Glamsterdam at
	// today's stake, about 7.1 days, rounded down.
	maxCheckpointAge = 7 * 24 * time.Hour
	staleEpochs      = 4 // finality is normally 2 to 3 epochs old
)

type Config struct {
	Network    *beacon.Network
	Checkpoint beacon.Root // the only thing trusted
	Exec       []string
	Beacon     []string
	Client     *http.Client
	Now        func() time.Time
	Log        func(source, problem string) // nil: discard
}

// Engine answers claims. It is safe for concurrent use.
type Engine struct {
	net        *beacon.Network
	checkpoint beacon.Root
	store      *beacon.Store
	exec       []*source
	beacons    []*source
	now        func() time.Time
	log        func(source, problem string)

	syncMu  sync.Mutex
	synced  time.Time
	syncing *syncRun // nil when none is running

	chain *chain
	gap   atomic.Int64 // see measureGap

	noState pruned

	// Sources that last served a kind of evidence well.
	goodHeader, goodProof, goodWalk, goodReceipts atomic.Pointer[source]

	mu       sync.Mutex
	blocks   map[eth.Hash]*eth.Block // checked against their own hash
	order    []eth.Hash
	fetching map[fetchKey]*fetch
	txs      map[eth.Hash]eth.Hash // to the block; proven final blocks only
	problems map[string]string     // by source, latest
}

type fetchKey struct {
	source *source
	block  eth.Hash
}

type fetch struct {
	users int // callers that still need it; Engine.mu is held to change it
	done  chan struct{}
	block *eth.Block
	err   error
}

func New(c Config) (*Engine, error) {
	if c.Checkpoint == (beacon.Root{}) {
		return nil, errors.New("a trusted checkpoint root is required")
	}
	if len(c.Exec) == 0 || len(c.Beacon) == 0 {
		return nil, errors.New("at least one execution and one beacon endpoint are required")
	}
	e := &Engine{net: c.Network, checkpoint: c.Checkpoint, store: beacon.NewStore(c.Network, c.Now), now: c.Now, log: c.Log,
		chain: newChain(), blocks: map[eth.Hash]*eth.Block{}, fetching: map[fetchKey]*fetch{}, txs: map[eth.Hash]eth.Hash{}, problems: map[string]string{}}
	names := map[string]int{}
	for _, l := range []struct {
		urls []string
		to   *[]*source
	}{{c.Exec, &e.exec}, {c.Beacon, &e.beacons}} {
		for _, u := range l.urls {
			s, err := newSource(u, c.Client)
			if err != nil {
				return nil, err
			}
			if names[s.name]++; names[s.name] > 1 {
				s.name = fmt.Sprintf("%s (%d)", s.name, names[s.name]) // two keys at one provider
			}
			*l.to = append(*l.to, s)
		}
	}
	return e, nil
}

func (e *Engine) note(s *source, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err == nil {
		delete(e.problems, s.name)
		return
	}
	if e.problems[s.name] != err.Error() && e.log != nil {
		e.log(s.name, err.Error())
	}
	e.problems[s.name] = err.Error()
}

// Result is the answer to one claim, with the evidence it rests on.
type Result struct {
	ID        string           `json:"id"`
	Verdict   Verdict          `json:"verdict"`
	Reason    string           `json:"reason"`
	PaymentID string           `json:"payment_id,omitempty"` // the same for every claim of one payment
	Trust     string           `json:"trust,omitempty"`
	Block     *BlockInfo       `json:"block,omitempty"`
	Finality  *beacon.Finality `json:"finality,omitempty"`

	retry bool // a source could not be reached
}

type BlockInfo struct {
	Number uint64   `json:"number"`
	Hash   eth.Hash `json:"hash"`
	Time   uint64   `json:"time"`
	TxPos  int      `json:"transaction_index"`
	Source string   `json:"served_by"`
}

// Check answers one claim. It never returns Proven without a chain of proofs
// from the checkpoint to the payment. Sources that could not be reached are
// asked again; wrong evidence is not.
func (e *Engine) Check(ctx context.Context, c *Claim) Result {
	ctx, cancel := context.WithTimeout(ctx, claimLimit)
	defer cancel()
	for try := 1; ; try++ {
		r := e.checkOnce(ctx, c)
		if r.Verdict != CannotTell || !r.retry || try == claimTries {
			return r
		}
		select {
		case <-time.After(time.Duration(try) * time.Second):
		case <-ctx.Done():
			return r
		}
	}
}

func (e *Engine) checkOnce(ctx context.Context, c *Claim) Result {
	res := Result{ID: c.ID, Verdict: CannotTell}
	if c.amount == nil {
		res.Reason = "the claim was not validated"
		return res
	}
	if c.ChainID != e.net.ChainID {
		res.Reason = fmt.Sprintf("this guard proves chain %d only", e.net.ChainID)
		return res
	}
	if err := e.syncFinality(ctx); err != nil {
		if _, ok := e.store.Latest(); !ok || errors.Is(err, beacon.ErrConflict) {
			res.Reason = err.Error()
			return res
		}
		// What was proven before stays proven.
	}
	out := make(chan Result, len(e.exec))
	started, waiting := 0, 0
	start := func() {
		s := e.exec[started]
		started, waiting = started+1, waiting+1
		go func() { out <- e.ask(ctx, s, c) }()
	}
	start()
	hedge := time.NewTicker(hedgeAfter)
	defer hedge.Stop()
	for waiting > 0 {
		select {
		case r := <-out:
			waiting--
			if r.Verdict == Proven || r.Verdict == False {
				return r
			}
			retry := res.retry || r.retry
			if res.Verdict != NotYet && (r.Verdict == NotYet || res.Reason == "") {
				res = r
			}
			res.retry = retry
			if started < len(e.exec) {
				start()
			}
		case <-hedge.C:
			if started < len(e.exec) {
				start()
			}
		case <-ctx.Done():
			res.Reason = cmp.Or(res.Reason, "no source answered in time")
			return res
		}
	}
	return res
}

// ask judges the claim on evidence from one source.
func (e *Engine) ask(ctx context.Context, s *source, c *Claim) Result {
	res := Result{ID: c.ID, Verdict: CannotTell}
	fail := func(reason string, err error) Result {
		if err != nil {
			reason += ": " + err.Error()
			if !errors.Is(err, errNull) {
				e.note(s, err)
			}
		}
		res.Reason, res.retry = reason, errors.Is(err, errUnavailable)
		return res
	}
	hash, err := e.locate(ctx, s, c.TxHash)
	if err != nil {
		return fail("the transaction was not found", err)
	}
	b, release, err := e.block(ctx, s, hash)
	defer release()
	if err != nil {
		return fail("the block evidence is missing or invalid", err)
	}
	i := -1
	for k, t := range b.Txs {
		if t.ID == c.TxHash {
			i = k
		}
	}
	if i < 0 {
		return fail("the block named by the source does not hold the transaction", nil)
	}
	n := uint64(b.Header.Number)
	if int64(b.Header.Time) > e.now().Add(time.Minute).Unix() || int64(b.Header.Time) < 0 {
		return fail("the source served a block from the future", errors.New("served a block from the future"))
	}
	canon, err := e.canonical(ctx, s, b.Header)
	if err != nil && !errors.Is(err, errAboveFinal) {
		return fail("the block could not be linked to finality", err)
	}
	if err == nil && canon.hash != hash {
		return fail("the source served a block that is not in the finalized chain", errors.New("served a block outside the finalized chain"))
	}
	f := canon.final
	if err != nil {
		f, _ = e.store.Latest()
	} else {
		e.index(b, hash)
	}
	res.Block = &BlockInfo{n, hash, uint64(b.Header.Time), i, s.name}
	res.Finality = &f
	v, reason, id := judge(c, b, i)
	if err != nil {
		if v != Proven {
			res.Reason = "not final yet, and so far it does not match: " + reason
			return res
		}
		res.Verdict, res.Reason = NotYet, fmt.Sprintf("%s shows the payment in block %d, which is not proven yet", s.name, n)
		return res
	}
	res.Verdict, res.Reason, res.PaymentID = v, reason, id
	res.Trust = e.trust(f)
	if v == Proven {
		res.Reason = "the payment is in a finalized block"
	}
	return res
}

// trust says what a verdict rests on, including what it cannot rule out.
func (e *Engine) trust(f beacon.Finality) string {
	t := "your checkpoint"
	if f.Signers > 0 {
		t += fmt.Sprintf(", then BLS signatures of the sync committee (%d of 512 seats; at least 342 required). A lie by these seats is not slashed, and a break of BLS would not be noticed", f.Signers)
	}
	if age := e.checkpointAge(); age > maxCheckpointAge {
		t += fmt.Sprintf(". The checkpoint was %d days old when it was used: validators that have left since then risk nothing by signing a false chain. Use a newer one", int(age.Hours()/24))
	}
	return t
}

// checkpointAge is how old the checkpoint was when the guard began to follow
// finality from it, or a later interruption if that was longer.
func (e *Engine) checkpointAge() time.Duration {
	return time.Duration(e.gap.Load())
}

// locate asks where the transaction is. The answer is only a hint.
func (e *Engine) locate(ctx context.Context, s *source, tx eth.Hash) (eth.Hash, error) {
	e.mu.Lock()
	h, ok := e.txs[tx]
	e.mu.Unlock()
	if ok {
		return h, nil
	}
	var r struct {
		BlockHash *eth.Hash `json:"blockHash"`
	}
	if err := s.call(ctx, &r, "eth_getTransactionReceipt", tx); err != nil {
		return eth.Hash{}, err
	}
	if r.BlockHash == nil {
		return eth.Hash{}, errNull
	}
	return *r.BlockHash, nil
}

// block returns the content of a block, checked against its own hash only.
// Claims on one block share a fetch per source. The result is kept until its
// last user calls release; index keeps it longer once it is proven final.
func (e *Engine) block(ctx context.Context, s *source, hash eth.Hash) (_ *eth.Block, release func(), _ error) {
	k := fetchKey{s, hash}
	e.mu.Lock()
	if b := e.blocks[hash]; b != nil {
		e.mu.Unlock()
		return b, func() {}, nil
	}
	f := e.fetching[k]
	if f == nil {
		f = &fetch{done: make(chan struct{})}
		e.fetching[k] = f
		go func() { // detached: one caller's deadline must not fail the others
			ctx, cancel := context.WithTimeout(context.Background(), claimLimit)
			defer cancel()
			f.block, f.err = e.fetchBlock(ctx, s, hash)
			e.mu.Lock()
			close(f.done)
			if f.err != nil || f.users == 0 {
				delete(e.fetching, k)
			}
			e.mu.Unlock()
		}()
	}
	f.users++
	e.mu.Unlock()
	release = func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		f.users--
		select {
		case <-f.done:
			if f.users == 0 && e.fetching[k] == f {
				delete(e.fetching, k)
			}
		default: // the fetch cleans up
		}
	}
	select {
	case <-f.done:
		return f.block, release, f.err
	case <-ctx.Done():
		return nil, release, ctx.Err()
	}
}

// keep caches a block; e.mu is held.
func (e *Engine) keep(hash eth.Hash, b *eth.Block) {
	e.blocks[hash] = b
	e.order = append(e.order, hash)
	if len(e.order) <= blocksKept {
		return
	}
	old := e.order[0]
	e.order = e.order[1:]
	for _, t := range e.blocks[old].Txs {
		if e.txs[t.ID] == old {
			delete(e.txs, t.ID)
		}
	}
	delete(e.blocks, old)
}

// index keeps a proven final block and remembers where its transactions are.
func (e *Engine) index(b *eth.Block, hash eth.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.blocks[hash] != nil {
		return
	}
	e.keep(hash, b)
	for _, t := range b.Txs {
		e.txs[t.ID] = hash
	}
}

func (e *Engine) fetchBlock(ctx context.Context, s *source, hash eth.Hash) (*eth.Block, error) {
	var b struct {
		eth.Header
		Txs []*eth.Tx `json:"transactions"`
	}
	if err := s.call(ctx, &b, "eth_getBlockByHash", hash, true); err != nil {
		return nil, err
	}
	if err := b.Header.Check(hash); err != nil {
		return nil, err
	}
	for _, t := range b.Txs {
		if t == nil {
			return nil, errors.New("eth_getBlockByHash: empty transaction")
		}
		err := t.Seal()
		if errors.Is(err, eth.ErrTxType) {
			var raw eth.Bytes
			if err = s.call(ctx, &raw, "eth_getRawTransactionByHash", t.ClaimedID); err == nil {
				t.SealRaw(raw)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	rs, err := anySource(ctx, e, s, &e.goodReceipts, func(ctx context.Context, s *source) ([]*eth.Receipt, error) {
		return fetchReceipts(ctx, s, hash, &b.Header)
	})
	if err != nil {
		return nil, err
	}
	return eth.NewBlock(hash, &b.Header, b.Txs, rs)
}

func fetchReceipts(ctx context.Context, s *source, hash eth.Hash, h *eth.Header) ([]*eth.Receipt, error) {
	var rs []*eth.Receipt
	if err := s.call(ctx, &rs, "eth_getBlockReceipts", hash); err != nil {
		if err2 := s.call(ctx, &rs, "eth_getBlockReceipts", hexUint(uint64(h.Number))); err2 != nil {
			return nil, err
		}
	}
	if slices.Contains(rs, nil) {
		return nil, errors.New("eth_getBlockReceipts: empty entry")
	}
	return rs, eth.CheckReceipts(rs, h.ReceiptsRoot)
}
