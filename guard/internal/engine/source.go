package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/al-maisan/node-tracker/guard/internal/beacon"
	"github.com/al-maisan/node-tracker/guard/internal/eth"
	"github.com/al-maisan/node-tracker/internal/httpx"
)

const (
	callTimeout = 15 * time.Second
	callLimit   = 25 * time.Second // with retries
	bodyLimit   = 64 << 20
	maxTries    = 4 // on 429 and 5xx
)

// source is one untrusted endpoint. Its URL may hold a key, so only its
// origin is ever shown.
type source struct {
	url, name string
	hc        *http.Client
	slots     chan struct{}
	walk      chan struct{} // held while linking blocks through this source
	following atomic.Bool   // a finality refresh is still running
	batch     atomic.Int64  // calls this source accepts in one request
}

func newSource(raw string, hc *http.Client) (*source, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("bad endpoint %s: want an http(s) URL", httpx.Origin(raw))
	}
	s := &source{url: raw, name: httpx.Origin(raw), hc: hc, slots: make(chan struct{}, 4), walk: make(chan struct{}, 1)}
	s.batch.Store(batchSize)
	return s, nil
}

func (s *source) do(ctx context.Context, method, u string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", errUnavailable, ctx.Err())
	}
	for try := 1; ; try++ {
		status, out, err := s.once(ctx, method, u, body)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errUnavailable, err)
		}
		if status == http.StatusOK {
			return out, nil
		}
		if status != http.StatusTooManyRequests && status < 500 {
			return nil, fmt.Errorf("HTTP status %d", status)
		}
		if try == maxTries {
			return nil, fmt.Errorf("%w: HTTP status %d", errUnavailable, status)
		}
		select {
		case <-time.After(time.Duration(try*try) * 300 * time.Millisecond):
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", errUnavailable, ctx.Err())
		}
	}
}

func (s *source) once(ctx context.Context, method, u string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("malformed request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "payout-guard")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	status, out, err := httpx.Do(s.hc, req, bodyLimit)
	return status, out, plain(err)
}

// plain replaces errors that may quote the reply, which may echo a key.
func plain(err error) error {
	var dns *net.DNSError
	var no syscall.Errno
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.As(err, &dns):
		return errors.New("host name not found")
	case errors.As(err, &no):
		return no
	}
	return errors.New("broken connection or reply")
}

// minObject is less than the average size of a JSON object in any real reply.
const (
	minObject  = 40
	minElement = 60  // of an array element that is not an object: hashes, keys, proof nodes
	minPerNull = 100 // bytes of a real reply for each null in it
)

var errMalformed = errors.New("malformed reply") // never quotes the reply: it may echo a key

// decode refuses replies made of tiny objects, array elements or nulls, which
// would need far more memory than they have bytes.
func decode(b []byte, out any) error {
	if bytes.Count(b, []byte("{")) > 1000+len(b)/minObject || bytes.Count(b, []byte("null")) > 1000+len(b)/minPerNull || elements(b) > 1000+len(b)/minElement || json.Unmarshal(b, out) != nil {
		return errMalformed
	}
	return nil
}

// elements counts the array elements in b that are not objects.
func elements(b []byte) (n int) {
	var open []byte // the brackets around position i
	first := false  // the next value starts an array element
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		case ',':
			first = len(open) > 0 && open[len(open)-1] == '['
			continue
		}
		if first && c != '{' && c != ']' {
			n++
		}
		first = c == '['
		switch c {
		case '[', '{':
			open = append(open, c)
		case ']', '}':
			open = open[:max(0, len(open)-1)]
		case '"':
			for i++; i < len(b) && b[i] != '"'; i++ {
				if b[i] == '\\' {
					i++
				}
			}
		}
	}
	return n
}

// errUnavailable marks trouble in reaching a source, as opposed to evidence
// that is wrong. Only this is worth another try.
var errUnavailable = errors.New("source unavailable")

var errNull = errors.New("the source does not have it")

type rpcReply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

// rateLimited is the RPC error code for a request limit (EIP-1474).
const rateLimited = -32005

func rpcBody(id int, method string, params []any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
}

func (r *rpcReply) into(out any) error {
	if r.Error != nil && (r.Error.Code == rateLimited || r.Error.Code == http.StatusTooManyRequests) {
		return fmt.Errorf("%w: rate limit", errUnavailable)
	}
	if r.Error != nil {
		return fmt.Errorf("RPC error %d", r.Error.Code) // the text is the source's own
	}
	if len(r.Result) == 0 || string(r.Result) == "null" {
		return errNull
	}
	return decode(r.Result, out)
}

func (s *source) call(ctx context.Context, out any, method string, params ...any) error {
	body, err := json.Marshal(rpcBody(1, method, params))
	if err != nil {
		return err
	}
	b, err := s.do(ctx, http.MethodPost, s.url, body)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	var r rpcReply
	if err := decode(b, &r); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if err := r.into(out); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

// headers fetches the headers of blocks [from, from+n), in batches as large
// as the source accepts. Some providers allow three calls a batch or fewer.
func (s *source) headers(ctx context.Context, from uint64, n int) ([]*eth.Header, error) {
	var out []*eth.Header
	for len(out) < n {
		size := min(int(s.batch.Load()), n-len(out))
		hs, err := s.headerBatch(ctx, from+uint64(len(out)), size)
		if err != nil {
			if size == 1 || errors.Is(err, errUnavailable) || errors.Is(err, errNull) {
				return nil, err
			}
			s.batch.Store(int64(size / 2))
			continue
		}
		out = append(out, hs...)
	}
	return out, nil
}

func (s *source) headerBatch(ctx context.Context, from uint64, n int) ([]*eth.Header, error) {
	reqs := make([]any, n)
	for i := range reqs {
		reqs[i] = rpcBody(i, "eth_getBlockByNumber", []any{hexUint(from + uint64(i)), false})
	}
	body, err := json.Marshal(reqs)
	if err != nil {
		return nil, err
	}
	b, err := s.do(ctx, http.MethodPost, s.url, body)
	if err != nil {
		return nil, fmt.Errorf("headers: %w", err)
	}
	var rs []rpcReply
	if err := decode(b, &rs); err != nil {
		return nil, fmt.Errorf("headers: %w", err)
	}
	out := make([]*eth.Header, n)
	for _, r := range rs {
		if r.ID < 0 || r.ID >= n {
			return nil, errors.New("headers: malformed reply")
		}
		h := new(eth.Header)
		if err := r.into(h); err != nil {
			return nil, fmt.Errorf("headers: %w", err)
		}
		out[r.ID] = h
	}
	for _, h := range out {
		if h == nil {
			return nil, errors.New("headers: incomplete reply")
		}
	}
	return out, nil
}

func hexUint(v uint64) string { return "0x" + strconv.FormatUint(v, 16) }

func (s *source) get(ctx context.Context, path string, q url.Values, out any) error {
	u, err := httpx.JoinURL(s.url, path, q)
	if err != nil {
		return err
	}
	b, err := s.do(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	return decode(b, out)
}

func (s *source) bootstrap(ctx context.Context, root beacon.Root) (*beacon.Bootstrap, error) {
	var r struct{ Data *beacon.Bootstrap }
	if err := s.get(ctx, "/eth/v1/beacon/light_client/bootstrap/"+root.String(), nil, &r); err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	if r.Data == nil {
		return nil, errors.New("bootstrap: empty reply")
	}
	return r.Data, nil
}

func (s *source) updates(ctx context.Context, period uint64, count int) ([]*beacon.Update, error) {
	var rs []struct{ Data *beacon.Update }
	q := url.Values{"start_period": {strconv.FormatUint(period, 10)}, "count": {strconv.Itoa(count)}}
	if err := s.get(ctx, "/eth/v1/beacon/light_client/updates", q, &rs); err != nil {
		return nil, fmt.Errorf("updates: %w", err)
	}
	if len(rs) > count {
		return nil, errors.New("updates: more entries than asked for")
	}
	var out []*beacon.Update
	for _, r := range rs {
		if r.Data == nil {
			return nil, errors.New("updates: empty entry")
		}
		out = append(out, r.Data)
	}
	return out, nil
}

func (s *source) finality(ctx context.Context) (*beacon.Update, error) {
	var r struct{ Data *beacon.Update }
	if err := s.get(ctx, "/eth/v1/beacon/light_client/finality_update", nil, &r); err != nil {
		return nil, fmt.Errorf("finality update: %w", err)
	}
	if r.Data == nil {
		return nil, errors.New("finality update: empty reply")
	}
	return r.Data, nil
}
