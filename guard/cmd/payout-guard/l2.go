package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/l2"
)

type checker interface {
	Check(context.Context, *engine.Claim) engine.Result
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
