// Command payout-guard says whether a payment on Ethereum is proven.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/engine"
	"github.com/al-maisan/node-tracker/internal/httpx"
)

const usage = `payout-guard checks payment claims against Ethereum's own signatures.

  payout-guard check  -exec URL,.. -beacon URL,.. -checkpoint 0xROOT -claims FILE.jsonl
  payout-guard status -exec URL,.. -beacon URL,.. -checkpoint 0xROOT
  payout-guard watch  -exec URL,.. -beacon URL,.. -checkpoint 0xROOT [-every 12s]

Instead of -checkpoint, -checkpoint-from URL,URL,.. asks two or more independent
services, which must agree.
Add -l2 CHAIN_ID=URL,.. (10, 130, 8453, 42161) for layer-2 networks.

It only reports. Do not let it release real money before an outside audit.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "payout-guard:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || (args[0] != "check" && args[0] != "status" && args[0] != "watch") {
		fmt.Fprint(stderr, usage)
		return errors.New("want a command: check, status or watch")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	exec := fs.String("exec", "", "execution JSON-RPC URLs, comma separated")
	beacons := fs.String("beacon", "", "beacon API URLs, comma separated")
	checkpoint := fs.String("checkpoint", "", "trusted finalized beacon block root")
	from := fs.String("checkpoint-from", "", "instead of -checkpoint: URLs of two or more independent checkpoint services that must agree")
	network := fs.String("network", "", "network description file (default: mainnet)")
	claims := fs.String("claims", "-", "claims, one JSON object a line (- is stdin)")
	workers := fs.Int("workers", 8, "claims checked at the same time")
	layer2 := l2Flag{}
	fs.Var(&layer2, "l2", "CHAIN_ID=URL,URL of a layer-2 network to check claims on (repeatable: 10, 130, 8453, 42161)")
	every := fs.Duration("every", 12*time.Second, "how often watch looks (at least 6s)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *every < 6*time.Second {
		return errors.New("-every must be at least 6s")
	}
	if fs.NArg() != 0 || *workers < 1 || *workers > 256 {
		return errors.New("unexpected argument, or workers outside 1 to 256")
	}
	cfg := engine.Config{Network: beacon.Mainnet(), Exec: split(*exec), Beacon: split(*beacons), Client: httpx.NewClient(), Now: time.Now}
	lg := slog.New(slog.NewTextHandler(stderr, nil))
	cfg.Log = func(source, problem string) { lg.Warn("source problem", "source", source, "problem", problem) }
	if *network != "" {
		b, err := os.ReadFile(*network)
		if err != nil {
			return err
		}
		if cfg.Network, err = beacon.ParseNetwork(b); err != nil {
			return err
		}
	}
	if (*checkpoint == "") == (*from == "") {
		return errors.New("want either -checkpoint or -checkpoint-from")
	}
	if *from != "" {
		root, epoch, err := agreed(ctx, cfg.Client, cfg.Network, split(*from), 15*time.Second, func(service, problem string) {
			lg.Warn("checkpoint service problem", "service", service, "problem", problem)
		})
		if err != nil {
			return fmt.Errorf("-checkpoint-from: %w", err)
		}
		lg.Info("checkpoint services agree", "epoch", epoch, "root", root)
		cfg.Checkpoint = root
	} else if err := cfg.Checkpoint.UnmarshalText([]byte(*checkpoint)); err != nil {
		return fmt.Errorf("-checkpoint: %w", err)
	}
	e, err := engine.New(cfg)
	if err != nil {
		return err
	}
	ch, err := layer2.checker(e, cfg)
	if err != nil {
		return err
	}
	if args[0] == "status" {
		enc := json.NewEncoder(stdout)
		for _, st := range statuses(ctx, e, ch) {
			if err := enc.Encode(st); err != nil {
				return err
			}
		}
		return nil
	}
	if err := e.CatchUp(ctx); err != nil {
		lg.Warn("cannot follow finality yet", "problem", err) // each claim tries again
	}
	if args[0] == "watch" {
		return watch(ctx, func() []engine.Status { return statuses(ctx, e, ch) }, stdout, *every)
	}
	in := stdin
	if *claims != "-" {
		f, err := os.Open(*claims)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}
	return checkAll(ctx, ch, in, stdout, *workers)
}

// watch prints a chain's status whenever its answer or the finalized block
// changes, until ctx ends.
func watch(ctx context.Context, look func() []engine.Status, out io.Writer, every time.Duration) error {
	enc := json.NewEncoder(out)
	last := map[string]engine.Status{} // by network
	slot := func(s engine.Status) uint64 {
		if s.Finality == nil {
			return 0
		}
		return s.Finality.Slot
	}
	for t := time.NewTicker(every); ; {
		sts := look()
		if ctx.Err() != nil {
			return nil // asked to stop
		}
		for _, st := range sts {
			old := last[st.Network]
			last[st.Network] = st
			if slot(st) == slot(old) && st.Action == old.Action {
				continue
			}
			line := struct {
				Time time.Time `json:"time"`
				engine.Status
			}{time.Now().UTC().Truncate(time.Second), st}
			if err := enc.Encode(line); err != nil {
				return err
			}
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return nil
		}
	}
}

func split(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
}

// checkAll answers every line, in any order. A bad line gets an answer too.
func checkAll(ctx context.Context, e checker, in io.Reader, out io.Writer, workers int) error {
	lines := make(chan []byte)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var werr error
	enc := json.NewEncoder(out)
	for range workers {
		wg.Go(func() {
			for {
				select {
				case l, ok := <-lines:
					if !ok {
						return
					}
					r := answer(ctx, e, l)
					mu.Lock()
					werr = errors.Join(werr, enc.Encode(r))
					mu.Unlock()
				case <-ctx.Done():
					return
				}
			}
		})
	}
	read := make(chan error, 1)
	go func() { // detached: a read from a terminal or pipe cannot be cancelled
		defer close(lines)
		read <- readLines(ctx, in, lines)
	}()
	var err error
	select {
	case err = <-read:
	case <-ctx.Done():
		err = ctx.Err()
	}
	wg.Wait()
	return errors.Join(werr, err)
}

const lineLimit = 1 << 20

// readLines sends every non-empty line. In place of one that is too long it
// sends a short text, which is refused like any malformed claim.
func readLines(ctx context.Context, in io.Reader, lines chan<- []byte) error {
	r := bufio.NewReaderSize(in, lineLimit)
	for {
		l, err := r.ReadSlice('\n')
		l = bytes.Clone(bytes.TrimSpace(l))
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = r.ReadSlice('\n')
			if !errors.Is(err, bufio.ErrBufferFull) {
				l = []byte("line too long")
			}
		}
		if len(l) > 0 {
			select {
			case lines <- l:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func answer(ctx context.Context, e checker, line []byte) engine.Result {
	c, err := engine.ParseClaim(line)
	if err != nil {
		var id struct{ ID string }
		_ = json.Unmarshal(line, &id) // best effort, to name the refused line
		return engine.Result{ID: id.ID, Verdict: engine.CannotTell, Reason: err.Error()}
	}
	return e.Check(ctx, c)
}
