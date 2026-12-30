package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/l2"
)

type checker interface {
	Check(context.Context, *engine.Claim) engine.Result
}

type l2Status interface {
	Status(ctx context.Context, l1 engine.Status) engine.Status
}

// statuses is Ethereum's status, then those of the layer-2 networks by chain id.
func statuses(ctx context.Context, e *engine.Engine, ch checker) []engine.Status {
	out := []engine.Status{e.Status(ctx)}
	b, ok := ch.(byChain)
	if !ok {
		return out
	}
	ids := slices.Sorted(maps.Keys(b.l2))
	out = append(out, make([]engine.Status, len(ids))...)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() { out[i+1] = b.l2[id].(l2Status).Status(ctx, out[0]) })
	}
	wg.Wait()
	return out
}

// l2Flag collects -l2 CHAIN_ID=URL,URL. Set takes anything: the flag package
// prints a value that Set refuses, and it may hold a key.
type l2Flag []string

func (f *l2Flag) String() string { return "" }

func (f *l2Flag) Set(s string) error {
	*f = append(*f, s)
	return nil
}

// chains are the URLs by chain id.
func (f l2Flag) chains() (map[uint64][]string, error) {
	out := map[uint64][]string{}
	for _, s := range f {
		id, urls, ok := strings.Cut(s, "=")
		n, err := strconv.ParseUint(id, 10, 64)
		if !ok || err != nil || len(split(urls)) == 0 {
			return nil, errors.New("-l2: want CHAIN_ID=URL,URL")
		}
		if out[n] != nil {
			return nil, fmt.Errorf("-l2: chain %d is given twice", n)
		}
		out[n] = split(urls)
	}
	return out, nil
}

// byChain sends a claim to the network it is about.
type byChain struct {
	l1 checker
	l2 map[uint64]checker
}

func (b byChain) Check(ctx context.Context, c *engine.Claim) engine.Result {
	if n := b.l2[c.ChainID]; n != nil {
		return n.Check(ctx, c)
	}
	return b.l1.Check(ctx, c)
}

func (f l2Flag) checker(e *engine.Engine, cfg engine.Config) (checker, error) {
	if len(f) == 0 {
		return e, nil
	}
	chains, err := f.chains()
	if err != nil {
		return nil, err
	}
	b := byChain{e, map[uint64]checker{}}
	for id, urls := range chains {
		n, err := l2.New(e, id, urls, cfg.Client, cfg.Now, cfg.Log)
		if err != nil {
			return nil, fmt.Errorf("-l2: %w", err)
		}
		b.l2[id] = n
	}
	return b, nil
}
