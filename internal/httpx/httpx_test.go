package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/small":
			w.Write([]byte("hello"))
		case "/big":
			w.Write([]byte(strings.Repeat("x", 1000)))
		case "/big429":
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(strings.Repeat("x", 1000)))
		case "/ua":
			w.Write([]byte(r.UserAgent()))
		case "/redirect":
			http.Redirect(w, r, "/small", http.StatusFound)
		case "/slow":
			time.Sleep(200 * time.Millisecond)
		}
	}))
	defer srv.Close()
	c := NewClient()
	get := func(ctx context.Context, path string) (int, []byte, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		return Do(c, req, 100)
	}

	if st, b, err := get(context.Background(), "/small"); err != nil || st != 200 || string(b) != "hello" {
		t.Errorf("small: %d %q %v", st, b, err)
	}
	if _, _, err := get(context.Background(), "/big"); err == nil {
		t.Error("big: want size error")
	}
	if st, b, err := get(context.Background(), "/big429"); err != nil || st != http.StatusTooManyRequests || b != nil {
		t.Errorf("big error page: want the status, no body, no error: %d %q %v", st, b, err)
	}
	if _, b, err := get(context.Background(), "/ua"); err != nil || string(b) != UserAgent {
		t.Errorf("user agent = %q %v, want %q", b, err, UserAgent)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/ua", nil)
	req.Header.Set("User-Agent", "own")
	if _, b, err := Do(c, req, 100); err != nil || string(b) != "own" || req.Header.Get("User-Agent") != "own" {
		t.Errorf("own user agent: %q %v", b, err)
	}
	if st, _, err := get(context.Background(), "/redirect"); err != nil || st != http.StatusFound {
		t.Errorf("redirect must not be followed: %d %v", st, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := get(ctx, "/slow"); err == nil {
		t.Error("slow: want timeout")
	}
}

// A proxy client sends everything through its proxy, with the same
// hardening; NewClient does not use it.
func TestNewProxyClient(t *testing.T) {
	var mu sync.Mutex
	var got []string
	seen := func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(got, " ") }
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.URL.String()) // a proxy gets the absolute URL
		mu.Unlock()
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/small", http.StatusFound)
		case "/big":
			w.Write([]byte(strings.Repeat("x", 1000)))
		default:
			w.Write([]byte("via proxy"))
		}
	}))
	defer proxy.Close()
	u, _ := url.Parse(proxy.URL)
	c := NewProxyClient(u)
	get := func(path string) (int, []byte, error) {
		req, _ := http.NewRequest(http.MethodGet, "http://node.invalid:8332"+path, nil)
		return Do(c, req, 100)
	}
	if st, b, err := get("/small"); err != nil || st != 200 || string(b) != "via proxy" {
		t.Fatalf("small: %d %q %v", st, b, err)
	}
	if st, _, err := get("/redirect"); err != nil || st != http.StatusFound {
		t.Errorf("redirect must not be followed: %d %v", st, err)
	}
	if _, _, err := get("/big"); err == nil {
		t.Error("big: want size error")
	}
	want := "http://node.invalid:8332/small http://node.invalid:8332/redirect http://node.invalid:8332/big"
	if seen() != want {
		t.Errorf("proxy got %q, want %q", seen(), want)
	}

	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer direct.Close()
	req, _ := http.NewRequest(http.MethodGet, direct.URL, nil)
	if _, _, err := Do(NewClient(), req, 100); err != nil || seen() != want {
		t.Errorf("NewClient must not use the proxy: %v, proxy saw %q", err, seen())
	}
}

func TestRedactHidesPathAndCredentials(t *testing.T) {
	c := NewClient()
	req, _ := http.NewRequest(http.MethodGet, "http://user:pw@127.0.0.1:1/botSECRET/sendMessage?x=SECRET", nil)
	_, _, err := Do(c, req, 10)
	if err == nil {
		t.Fatal("want connection error")
	}
	for _, s := range []string{"SECRET", "pw", "user"} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("error leaks %q: %v", s, err)
		}
	}
	if !strings.Contains(err.Error(), "http://127.0.0.1:1") {
		t.Errorf("error should keep the origin: %v", err)
	}
}

func TestOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://mempool.space/api":    "https://mempool.space",
		"http://u:p@10.0.0.1:8332/x?y": "http://10.0.0.1:8332",
		"::bad":                        "<invalid url>",
		"relative/path":                "<invalid url>",
	} {
		if got := Origin(in); got != want {
			t.Errorf("Origin(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestJoinURL(t *testing.T) {
	q := url.Values{"offset": {"1"}}
	for _, tt := range []struct {
		base string
		q    url.Values
		want string
	}{
		{"https://mempool.space/api", nil, "https://mempool.space/api/blocks/tip/height"},
		{"https://mempool.space/api/", nil, "https://mempool.space/api/blocks/tip/height"},
		{"http://h/api?token=abc", nil, "http://h/api/blocks/tip/height?token=abc"},
		{"http://h/api#frag", nil, "http://h/api/blocks/tip/height"},
		{"http://h/api?token=abc#frag", q, "http://h/api/blocks/tip/height?token=abc&offset=1"},
		{"http://h", q, "http://h/blocks/tip/height?offset=1"},
	} {
		got, err := JoinURL(tt.base, "blocks/tip/height", tt.q)
		if err != nil || got != tt.want {
			t.Errorf("JoinURL(%q) = %q, %v; want %q", tt.base, got, err, tt.want)
		}
	}
	if _, err := JoinURL("http://h/%zz?token=SECRET", "x", nil); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("bad base: err = %v", err)
	}
}
