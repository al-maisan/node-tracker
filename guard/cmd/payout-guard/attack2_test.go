package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/engine"
)

type stub struct{}

func (stub) Check(_ context.Context, c *engine.Claim) engine.Result {
	return engine.Result{ID: c.ID, Verdict: engine.CannotTell}
}

// Ctrl-C (a cancelled context) must end check while it waits for input.
func TestAttack2CheckIgnoresCancel(t *testing.T) {
	in, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	go func() { _ = checkAll(ctx, stub{}, in, io.Discard, 1); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("check still waits for input 3s after it was asked to stop")
	}
}

// Every line gets an answer, also those after one that is too long.
func TestAttack2LongLineDropsTheRest(t *testing.T) {
	var out bytes.Buffer
	err := checkAll(t.Context(), stub{}, strings.NewReader(strings.Repeat("x", 1<<20+1)+"\n{\"id\":\"later\"}\n"), &out, 1)
	if !strings.Contains(out.String(), `"later"`) {
		t.Errorf("the claim after a long line got no answer (error: %v)", err)
	}
}
