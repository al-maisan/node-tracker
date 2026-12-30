// Package replay records HTTP replies and plays them back, so that the same
// verifier runs offline in tests and in the browser page.
package replay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Bundle is what one recording session saw.
type Bundle struct {
	Now        time.Time         `json:"now"` // the clock during recording
	Checkpoint string            `json:"checkpoint"`
	Replies    map[string]string `json:"replies"` // request key to body
}

// key names a request without the endpoint's own path and query, which may
// hold an API key.
func key(r *http.Request) (string, error) {
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(r.Body); err != nil {
			return "", err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	k := r.Method + " " + string(body)
	if i := strings.Index(r.URL.Path, "/eth/v1/"); i >= 0 {
		k = r.Method + " " + r.URL.Path[i:]
		for _, p := range []string{"start_period", "count"} {
			if q := r.URL.Query(); q.Has(p) {
				k += " " + p + "=" + q.Get(p)
			}
		}
	}
	return k, nil
}

// Recorder passes requests on and keeps the good replies.
type Recorder struct {
	Next http.RoundTripper
	mu   sync.Mutex
	Got  map[string]string
}

func (rec *Recorder) RoundTrip(r *http.Request) (*http.Response, error) {
	k, err := key(r)
	if err != nil {
		return nil, err
	}
	resp, err := rec.Next.RoundTrip(r)
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	rec.mu.Lock()
	rec.Got[k] = string(b)
	rec.mu.Unlock()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return resp, nil
}

// locate says which recorded block holds tx. The guard uses that as a hint
// only, so it need not have been recorded.
func (p *Player) locate(tx string) string {
	p.once.Do(func() {
		p.blockOf = map[string]string{}
		for k, v := range p.Bundle.Replies {
			var b struct {
				Result struct {
					Hash         string
					Transactions []struct{ Hash string }
				}
			}
			if strings.Contains(k, `"eth_getBlockByHash"`) && json.Unmarshal([]byte(v), &b) == nil {
				for _, t := range b.Result.Transactions {
					p.blockOf[t.Hash] = b.Result.Hash
				}
			}
		}
	})
	if h, ok := p.blockOf[tx]; ok {
		return `{"jsonrpc":"2.0","id":1,"result":{"blockHash":"` + h + `"}}`
	}
	return `{"jsonrpc":"2.0","id":1,"result":null}`
}

// Player answers from a bundle. Edit, if set, may change a reply first; it
// gets the RPC method ("" for beacon requests).
type Player struct {
	Bundle *Bundle
	Edit   func(method string, reply []byte) []byte

	once    sync.Once
	blockOf map[string]string
}

func (p *Player) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	k, err := key(r)
	if err != nil {
		return nil, err
	}
	var q struct {
		Method string
		Params []any
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&q) // a batch has no single method
	}
	s, ok := p.Bundle.Replies[k]
	if q.Method == "eth_getTransactionReceipt" && len(q.Params) == 1 {
		s, ok = p.locate(fmt.Sprint(q.Params[0])), true
	}
	if !ok {
		return nil, errors.New("not in the recording")
	}
	b := []byte(s)
	if p.Edit != nil {
		b = p.Edit(q.Method, b)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
}
