package l2

import (
	"context"
	"sync"
	"time"
)

// flight shares work between claims. The work is detached, so that one
// caller's deadline does not fail the others. Failures are never kept.
type flight[K comparable, V any] struct {
	keep int

	mu    sync.Mutex
	runs  map[K]*run[V]
	order []K // of the results kept
}

type run[V any] struct {
	users  int  // callers that still need it
	pinned bool // kept without users
	done   chan struct{}
	v      V
	err    error
}

func (f *flight[K, V]) do(ctx context.Context, k K, work func(context.Context) (V, error)) (V, error) {
	v, release, err := f.use(ctx, k, true, work)
	release(false)
	return v, err
}

// use is do for results that are not proven yet. One is dropped with its last
// user, unless a user releases it with keep.
func (f *flight[K, V]) use(ctx context.Context, k K, keep bool, work func(context.Context) (V, error)) (_ V, release func(keep bool), _ error) {
	f.mu.Lock()
	r := f.runs[k]
	if r == nil {
		r = &run[V]{done: make(chan struct{})}
		if f.runs == nil {
			f.runs = map[K]*run[V]{}
		}
		f.runs[k] = r
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), claimLimit)
			defer cancel()
			r.v, r.err = work(ctx)
			f.mu.Lock()
			defer f.mu.Unlock()
			close(r.done)
			f.settle(k, r, keep)
		}()
	}
	r.users++
	f.mu.Unlock()
	release = func(keep bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		r.users--
		select {
		case <-r.done:
			f.settle(k, r, keep)
		default: // the work settles it
		}
	}
	select {
	case <-r.done:
		return r.v, release, r.err
	case <-ctx.Done():
		var none V
		return none, release, ctx.Err()
	}
}

// settle keeps or drops finished work; f.mu is held.
func (f *flight[K, V]) settle(k K, r *run[V], keep bool) {
	switch {
	case f.runs[k] != r || r.pinned:
	case r.err == nil && keep:
		r.pinned = true
		if f.order = append(f.order, k); len(f.order) > f.keep {
			delete(f.runs, f.order[0])
			f.order = f.order[1:]
		}
	case r.err != nil || r.users == 0:
		delete(f.runs, k)
	}
}

const claimLimit = 90 * time.Second
