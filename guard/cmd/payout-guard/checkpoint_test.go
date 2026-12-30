package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
)

// service answers like Checkpointz: its newest epoch, and roots by slot.
type service struct {
	newest uint64
	roots  map[uint64]string // by epoch, without 0x
	raw    string            // the reply to everything, if set
}

func (s service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var slot uint64
	switch _, err := fmt.Sscanf(r.URL.Path, "/eth/v1/beacon/blocks/%d/root", &slot); {
	case s.raw != "":
		fmt.Fprint(w, s.raw)
	case strings.HasSuffix(r.URL.Path, "/states/finalized/finality_checkpoints"):
		fmt.Fprintf(w, `{"data":{"finalized":{"epoch":"%d","root":"0x%s"}}}`, s.newest, s.roots[s.newest])
	case err == nil && s.roots[slot/32] != "":
		fmt.Fprintf(w, `{"data":{"root":"%s"}}`, s.roots[slot/32])
	default:
		http.NotFound(w, r)
	}
}

func TestAgreed(t *testing.T) {
	a, b, bad := strings.Repeat("aa", 32), strings.Repeat("bb", 32), strings.Repeat("ee", 32)
	good := service{newest: 101, roots: map[uint64]string{100: a, 101: b}}
	behind := service{newest: 100, roots: map[uint64]string{100: a}}
	ahead := service{newest: 101, roots: map[uint64]string{101: b}} // knows no older one
	liar := service{newest: 101, roots: map[uint64]string{100: bad, 101: bad}}
	far := service{newest: 5000, roots: map[uint64]string{5000: bad}}
	old := service{newest: 50, roots: map[uint64]string{50: a}}
	broken := service{raw: `{"data":{"finalized":{"epoch":"101"}}}`}
	zero := service{newest: 101, roots: map[uint64]string{101: strings.Repeat("00", 32)}}
	for name, c := range map[string]struct {
		services []service
		want     string // root, or none
		disagree bool
	}{
		"two agree":                   {[]service{good, good}, b, false},
		"one is an epoch behind":      {[]service{good, behind}, a, false},
		"two agree, one is broken":    {[]service{good, broken, good}, b, false},
		"one lies":                    {[]service{good, liar}, "", true},
		"one of three lies":           {[]service{good, good, liar}, "", true},
		"a liar next to a slower one": {[]service{behind, liar}, "", true},
		"one is far ahead":            {[]service{good, good, far}, "", true},
		"one is far behind":           {[]service{good, good, old}, "", true},
		"only one answers":            {[]service{good, broken}, "", false},
		"nobody answers":              {[]service{broken, broken}, "", false},
		"zero roots":                  {[]service{zero, zero}, "", false},
		"cannot be compared":          {[]service{ahead, behind}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			var urls []string
			for i, s := range c.services {
				srv := httptest.NewServer(s)
				defer srv.Close()
				// Different names for this machine, as if they were different hosts.
				urls = append(urls, strings.Replace(srv.URL, "127.0.0.1", fmt.Sprintf("127.0.0.%d", i+1), 1))
			}
			hc := &http.Client{Transport: toLoopback{}}
			root, epoch, err := agreed(t.Context(), hc, beacon.Mainnet(), urls, time.Millisecond, func(string, string) {})
			switch {
			case c.want != "" && (err != nil || root.String() != "0x"+c.want):
				t.Errorf("got %s at epoch %d, %v", root, epoch, err)
			case c.want == "" && (err == nil || root != beacon.Root{}):
				t.Errorf("accepted %s", root)
			case errors.Is(err, errDisagree) != c.disagree:
				t.Errorf("wrong kind of error: %v", err)
			}
		})
	}
}

type toLoopback struct{}

func (toLoopback) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Host = "127.0.0.1:" + r.URL.Port()
	return http.DefaultTransport.RoundTrip(r)
}

func TestAgreedRefusesBadLists(t *testing.T) {
	for name, urls := range map[string][]string{
		"none":       nil,
		"one":        {"https://a.example"},
		"same twice": {"https://a.example/SECRETKEY", "https://A.example:443/x"},
		"no URL":     {"https://a.example", "SECRETKEY"},
	} {
		_, _, err := agreed(context.Background(), http.DefaultClient, beacon.Mainnet(), urls, 0, func(string, string) {})
		if err == nil || strings.Contains(err.Error(), "SECRETKEY") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
