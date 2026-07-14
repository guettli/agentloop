package forgeapi_test

import (
	"net/http"
	"testing"

	"github.com/guettli/agentloop/internal/forgeapi"
)

type capObs struct{ calls []forgeapi.CallEvent }

func (c *capObs) RecordCall(e forgeapi.CallEvent)         { c.calls = append(c.calls, e) }
func (c *capObs) RecordRateLimit(forgeapi.RateLimitEvent) {}
func (c *capObs) RecordCache(string, string)              {}

type okRT struct{}

func (okRT) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
}

// issueViaTransport is a named, application-style caller in a package outside
// internal/forgeapi, so callerOp attributes the request to it. Kept un-inlined
// so the frame is always present for the stack walk.
//
//go:noinline
func issueViaTransport(tr *forgeapi.Transport) error {
	req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/foo/bar/issues", nil)
	resp, err := tr.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	return err
}

// TestCallerOpAutoDetection drives the transport from an external package and
// asserts the recorded Op names this file's calling function (issue #620).
func TestCallerOpAutoDetection(t *testing.T) {
	obs := &capObs{}
	tr := &forgeapi.Transport{Next: okRT{}, Observer: obs}
	if err := issueViaTransport(tr); err != nil {
		t.Fatal(err)
	}
	if len(obs.calls) != 1 {
		t.Fatalf("want 1 call, got %d", len(obs.calls))
	}
	if got := obs.calls[0].Op; got != "forgeapi_test.issueViaTransport" {
		t.Fatalf("auto-detected op = %q, want %q", got, "forgeapi_test.issueViaTransport")
	}
}
