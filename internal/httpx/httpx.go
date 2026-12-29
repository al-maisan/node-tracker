// Package httpx holds the small HTTP helpers shared by sources and notifiers:
// a hardened client, size-limited bodies and URL redaction for errors.
package httpx

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// UserAgent is sent with every request that sets none. Some services
// (mempool.space) answer Go's default with 429 Too Many Requests. It has no
// version, so third parties don't learn it.
const UserAgent = "node-tracker"

// NewClient returns a client that honours HTTP(S)_PROXY / NO_PROXY
// (including socks5:// for Tor), sends UserAgent and never follows
// redirects, so a reference can't bounce requests elsewhere. Timeouts come
// from the request context.
func NewClient() *http.Client { return newClient(http.ProxyFromEnvironment) }

// NewProxyClient is NewClient, but sends every request through proxy
// (socks5, socks5h, http or https) and ignores the environment.
func NewProxyClient(proxy *url.URL) *http.Client { return newClient(http.ProxyURL(proxy)) }

func newClient(proxy func(*http.Request) (*url.URL, error)) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = proxy
	return &http.Client{
		Transport: userAgent{t},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type userAgent struct{ http.RoundTripper }

func (u userAgent) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("User-Agent") == "" {
		r = r.Clone(r.Context()) // a RoundTripper must not change the request
		r.Header.Set("User-Agent", UserAgent)
	}
	return u.RoundTripper.RoundTrip(r)
}

// Do sends req and returns the status and at most limit bytes of body.
// A larger body is an error if the status is 2xx; otherwise (an error page,
// e.g. 429) the status is returned with no body, so callers report the
// status. Errors never contain the request URL's path,
// query or credentials (a Telegram bot token lives in the path).
func Do(c *http.Client, req *http.Request, limit int64) (status int, body []byte, err error) {
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, Redact(err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read body: %w", Redact(err))
	}
	if int64(len(body)) > limit {
		if resp.StatusCode/100 != 2 {
			return resp.StatusCode, nil, nil
		}
		return resp.StatusCode, nil, fmt.Errorf("response body larger than %d bytes", limit)
	}
	return resp.StatusCode, body, nil
}

// Redact strips everything but scheme and host from a *url.Error's URL.
func Redact(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	return &url.Error{Op: ue.Op, URL: Origin(ue.URL), Err: ue.Err}
}

// Origin returns scheme://host of raw, or "<invalid url>".
func Origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<invalid url>"
	}
	return u.Scheme + "://" + u.Host
}

// JoinURL appends path to base's path and q to its query, keeping base's own
// query. A fragment is dropped: it is never sent. Errors never contain base's
// path or query.
func JoinURL(base, path string, q url.Values) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse base URL: %w", Redact(err))
	}
	u = u.JoinPath(path)
	u.Fragment, u.RawFragment = "", ""
	if len(q) > 0 {
		u.RawQuery = strings.TrimPrefix(u.RawQuery+"&"+q.Encode(), "&")
	}
	return u.String(), nil
}
