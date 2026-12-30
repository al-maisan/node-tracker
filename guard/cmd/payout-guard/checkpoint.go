package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/internal/httpx"
)

const (
	minServices     = 2 // that must agree on the checkpoint
	maxEpochsApart  = 2 // services move on at slightly different times
	checkpointTries = 5
)

var errDisagree = errors.New("the checkpoint services disagree: do not start before you know which one is wrong")

// agreed asks independent services for the newest finalized checkpoint. At
// least two must name the same one, and none may contradict it. Services that
// do not answer are reported and do not count.
func agreed(ctx context.Context, hc *http.Client, n *beacon.Network, urls []string, pause time.Duration, warn func(service, problem string)) (root beacon.Root, epoch uint64, err error) {
	hosts := map[string]bool{}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return root, 0, fmt.Errorf("bad checkpoint service %s: want an http(s) URL", httpx.Origin(raw))
		}
		if h := strings.ToLower(u.Hostname()); hosts[h] {
			return root, 0, fmt.Errorf("checkpoint service %s is given twice", httpx.Origin(raw))
		} else {
			hosts[h] = true
		}
	}
	if len(urls) < minServices {
		return root, 0, fmt.Errorf("want at least %d checkpoint services, run by different organisations", minServices)
	}
	for try := 1; ; try++ {
		root, epoch, err = agreedOnce(ctx, hc, n, urls, warn)
		if err == nil || errors.Is(err, errDisagree) || try == checkpointTries {
			return root, epoch, err
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return root, 0, ctx.Err()
		}
	}
}

func agreedOnce(ctx context.Context, hc *http.Client, n *beacon.Network, urls []string, warn func(service, problem string)) (beacon.Root, uint64, error) {
	epochs, roots, errs := make([]uint64, len(urls)), make([]beacon.Root, len(urls)), make([]error, len(urls))
	each := func(f func(i int)) {
		var wg sync.WaitGroup
		for i := range urls {
			if errs[i] == nil {
				wg.Go(func() { f(i) })
			}
		}
		wg.Wait()
	}
	each(func(i int) { epochs[i], roots[i], errs[i] = newest(ctx, hc, urls[i]) })
	low, high, any := uint64(0), uint64(0), false
	for i, e := range epochs {
		if errs[i] == nil {
			if !any {
				low, high, any = e, e, true
			}
			low, high = min(low, e), max(high, e)
		}
	}
	if any && high-low > maxEpochsApart {
		return beacon.Root{}, 0, fmt.Errorf("%w (they are %d epochs apart)", errDisagree, high-low)
	}
	each(func(i int) {
		if epochs[i] != low { // compare all at the same epoch
			roots[i], errs[i] = rootAt(ctx, hc, urls[i], low*n.SlotsPerEpoch)
		}
	})
	var root beacon.Root
	agree := 0
	for i := range urls {
		switch {
		case errs[i] != nil:
			warn(httpx.Origin(urls[i]), errs[i].Error())
		case agree > 0 && roots[i] != root:
			return beacon.Root{}, 0, fmt.Errorf("%w (epoch %d)", errDisagree, low)
		default:
			root = roots[i]
			agree++
		}
	}
	if agree < minServices {
		return beacon.Root{}, 0, fmt.Errorf("only %d of %d checkpoint services gave an answer that can be compared; %d must agree", agree, len(urls), minServices)
	}
	return root, low, nil
}

func newest(ctx context.Context, hc *http.Client, base string) (epoch uint64, root beacon.Root, err error) {
	var r struct {
		Data struct {
			Finalized struct {
				Epoch string       `json:"epoch"`
				Root  *beacon.Root `json:"root"`
			} `json:"finalized"`
		} `json:"data"`
	}
	if err := getJSON(ctx, hc, base, "/eth/v1/beacon/states/finalized/finality_checkpoints", &r); err != nil {
		return 0, root, err
	}
	f := r.Data.Finalized
	// The limit keeps the slot number, a product, from overflowing.
	if epoch, err = strconv.ParseUint(f.Epoch, 10, 32); err != nil || f.Root == nil || *f.Root == (beacon.Root{}) {
		return 0, root, errors.New("malformed reply")
	}
	return epoch, *f.Root, nil
}

func rootAt(ctx context.Context, hc *http.Client, base string, slot uint64) (root beacon.Root, err error) {
	var r struct {
		Data struct {
			Root string `json:"root"`
		} `json:"data"`
	}
	if err := getJSON(ctx, hc, base, "/eth/v1/beacon/blocks/"+strconv.FormatUint(slot, 10)+"/root", &r); err != nil {
		return root, err
	}
	// Checkpointz leaves out the 0x here.
	if root.UnmarshalText([]byte("0x"+strings.TrimPrefix(r.Data.Root, "0x"))) != nil || root == (beacon.Root{}) {
		return beacon.Root{}, errors.New("malformed reply")
	}
	return root, nil
}

// getJSON never quotes the reply or the URL in its errors.
func getJSON(ctx context.Context, hc *http.Client, base, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	u, err := httpx.JoinURL(base, path, nil)
	if err != nil {
		return errors.New("bad URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return errors.New("bad URL")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "payout-guard")
	status, b, err := httpx.Do(hc, req, 1<<20)
	switch {
	case err != nil:
		return errors.New("no answer")
	case status != http.StatusOK:
		return fmt.Errorf("HTTP status %d", status)
	case json.Unmarshal(b, out) != nil:
		return errors.New("malformed reply")
	}
	return nil
}
