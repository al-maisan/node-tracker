package replay

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type okTransport struct{}

func (okTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
}

// Providers put the API key in the URL path or query. The recorder uses both
// as the reply's key, so a published bundle gives the API key away.
func TestAttackRecorderKeepsAPIKey(t *testing.T) {
	rec := &Recorder{Next: okTransport{}, Got: map[string]string{}}
	r, err := http.NewRequest(http.MethodPost, "https://rpc.example/v3/SECRETKEY?apikey=SECRETKEY", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rec.RoundTrip(r); err != nil {
		t.Fatal(err)
	}
	for k := range rec.Got {
		if strings.Contains(k, "SECRETKEY") {
			t.Fatalf("the bundle would hold the endpoint's API key: %q", k)
		}
	}
}
