package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
)

type Action string

const (
	Pay  Action = "pay"
	Hold Action = "hold"
	Stop Action = "stop"
)

// Status is the live answer for the chain.
type Status struct {
	Network     string            `json:"network"`
	Action      Action            `json:"action"`
	Reason      string            `json:"reason"`
	FinalityAge string            `json:"finality_age,omitempty"`
	Finality    *beacon.Finality  `json:"finality,omitempty"`
	Problems    map[string]string `json:"source_problems,omitempty"`
}

// Status refreshes finality and says pay, hold or stop. Pay means that new
// claims can be proven; each payment still needs its own PROVEN.
func (e *Engine) Status(ctx context.Context) (st Status) {
	ctx, cancel := context.WithTimeout(ctx, claimLimit)
	defer cancel()
	st = Status{Network: e.net.Name, Action: Hold}
	syncErr := e.syncFinality(ctx)
	defer func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		st.Problems = make(map[string]string, len(e.problems))
		for k, v := range e.problems {
			st.Problems[k] = v
		}
	}()
	if err := e.store.Conflict(); err != nil {
		st.Action, st.Reason = Stop, err.Error()
		return st
	}
	f, ok := e.store.Latest()
	if !ok {
		st.Reason = syncErr.Error()
		return st
	}
	st.Finality = &f
	age := e.now().Sub(e.net.SlotTime(f.Slot)).Truncate(time.Second)
	st.FinalityAge = age.String()
	served := e.served(ctx, f.ExecHash) // also links finalized blocks, so look for conflicts after it
	if err := e.store.Conflict(); err != nil {
		st.Action, st.Reason = Stop, err.Error()
		return st
	}
	if limit := staleEpochs * e.net.EpochDuration(); age > limit {
		st.Reason = fmt.Sprintf("the newest proven finality is %s old; more than %s is not normal", age, limit)
		return st
	}
	if !served {
		st.Reason = "no execution source serves the finalized block and its link to earlier ones"
		return st
	}
	if gap := e.checkpointAge(); gap > maxCheckpointAge {
		st.Reason = fmt.Sprintf("the checkpoint was %d days old when it was used; restart with a newer one", int(gap.Hours()/24))
		return st
	}
	st.Action, st.Reason = Pay, "finality is fresh and proven, and evidence is available"
	return st
}

// served asks all execution sources at once for the evidence that a new
// proof would need. The first good answer decides.
func (e *Engine) served(ctx context.Context, final eth.Hash) bool {
	ok := make(chan bool, len(e.exec))
	for _, s := range e.exec {
		go func() {
			h, err := e.headerByHash(ctx, s, final)
			if err == nil {
				_, err = e.canonical(ctx, s, h)
			}
			e.note(s, err)
			ok <- err == nil
		}()
	}
	for range e.exec {
		if <-ok {
			return e.store.Conflict() == nil
		}
	}
	return false
}
