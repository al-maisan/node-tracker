// Command guard-record saves the evidence for some claims as a replay bundle.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/guard/internal/replay"
	"github.com/al-maisan/node-tracker/internal/httpx"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "guard-record:", err)
		os.Exit(1)
	}
}

func run() error {
	exec := flag.String("exec", "", "one execution URL")
	bcn := flag.String("beacon", "", "one beacon URL")
	checkpoint := flag.String("checkpoint", "", "trusted beacon block root")
	claims := flag.String("claims", "", "claims file")
	out := flag.String("out", "", "bundle file to write")
	flag.Parse()
	hc := httpx.NewClient()
	rec := &replay.Recorder{Next: hc.Transport, Got: map[string]string{}}
	hc.Transport = rec
	now := time.Now().UTC().Truncate(time.Second)
	cfg := engine.Config{Network: beacon.Mainnet(), Exec: []string{*exec}, Beacon: []string{*bcn}, Client: hc, Now: func() time.Time { return now }}
	if err := cfg.Checkpoint.UnmarshalText([]byte(*checkpoint)); err != nil {
		return fmt.Errorf("-checkpoint: %w", err)
	}
	e, err := engine.New(cfg)
	if err != nil {
		return err
	}
	f, err := os.Open(*claims)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(os.Stdout)
	for sc := bufio.NewScanner(f); sc.Scan(); {
		c, err := engine.ParseClaim(sc.Bytes())
		if err != nil {
			fmt.Fprintln(os.Stderr, "skipped:", err)
			continue
		}
		if err := enc.Encode(e.Check(context.Background(), c)); err != nil {
			return err
		}
	}
	e.Status(context.Background())
	b, err := json.Marshal(replay.Bundle{Now: now, Checkpoint: *checkpoint, Replies: rec.Got})
	if err != nil {
		return err
	}
	return os.WriteFile(*out, b, 0o644)
}
