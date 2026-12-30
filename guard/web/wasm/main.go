//go:build js && wasm

// The page's verifier: the same engine, fed from recorded evidence.
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"syscall/js"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/replay"
)

var (
	bundle replay.Bundle
	honest *engine.Engine
)

// newEngine reads replies through edit; old, new simulate a node that
// changes text in execution replies.
func newEngine(old, new string) (*engine.Engine, error) {
	p := &replay.Player{Bundle: &bundle}
	if old != "" {
		p.Edit = func(method string, b []byte) []byte {
			if method == "" {
				return b
			}
			return []byte(strings.ReplaceAll(string(b), old, new))
		}
	}
	cfg := engine.Config{Network: beacon.Mainnet(), Exec: []string{"https://recorded-node"}, Beacon: []string{"https://recorded-beacon"},
		Client: &http.Client{Transport: p}, Now: func() time.Time { return bundle.Now }}
	if err := cfg.Checkpoint.UnmarshalText([]byte(bundle.Checkpoint)); err != nil {
		return nil, err
	}
	return engine.New(cfg)
}

func reply(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":"encoding failed"}`
	}
	return string(b)
}

func async(f func() any) any {
	return js.Global().Get("Promise").New(js.FuncOf(func(_ js.Value, a []js.Value) any {
		done := a[0]
		go func() { done.Invoke(f()) }()
		return nil
	}))
}

func main() {
	js.Global().Set("guardLoad", js.FuncOf(func(_ js.Value, a []js.Value) any {
		text := a[0].String()
		return async(func() any {
			err := json.Unmarshal([]byte(text), &bundle)
			if err == nil {
				honest, err = newEngine("", "")
			}
			if err != nil {
				return reply(map[string]string{"error": err.Error()})
			}
			return reply(honest.Status(context.Background()))
		})
	}))
	// guardCheck(claim, old, new): old and new are optional.
	js.Global().Set("guardCheck", js.FuncOf(func(_ js.Value, a []js.Value) any {
		claim, old, new := a[0].String(), a[1].String(), a[2].String()
		return async(func() any {
			c, err := engine.ParseClaim([]byte(claim))
			if err != nil {
				return reply(engine.Result{Verdict: engine.CannotTell, Reason: err.Error()})
			}
			e := honest
			if old != "" {
				if e, err = newEngine(old, new); err != nil {
					return reply(engine.Result{Verdict: engine.CannotTell, Reason: err.Error()})
				}
			}
			return reply(e.Check(context.Background(), c))
		})
	}))
	select {}
}
