package main

import (
	"context"
	"testing"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
)

func TestL2Flag(t *testing.T) {
	if m, err := (l2Flag{"10=http://a,http://b", "8453=http://c"}).chains(); err != nil || len(m[10]) != 2 || len(m[8453]) != 1 {
		t.Fatalf("%v, %v", m, err)
	}
	for _, bad := range []string{"", "10", "10=", "x=http://a", "-1=http://a", "10=http://c"} {
		if _, err := (l2Flag{"10=http://a", bad}).chains(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

type named string

func (n named) Check(context.Context, *engine.Claim) engine.Result {
	return engine.Result{Reason: string(n)}
}

func TestClaimsGoToTheirChain(t *testing.T) {
	b := byChain{named("l1"), map[uint64]checker{10: named("op")}}
	for chain, want := range map[uint64]string{1: "l1", 10: "op", 8453: "l1"} {
		if got := b.Check(context.Background(), &engine.Claim{ChainID: chain}).Reason; got != want {
			t.Errorf("chain %d went to %s", chain, got)
		}
	}
}
