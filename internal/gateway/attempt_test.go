package gateway

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

// Only retry and shed lead to another attempt, and both are proven unbilled: nothing was
// written, or the provider answered with an error status.
func TestClassify(t *testing.T) {
	status := func(code int) *http.Response { return &http.Response{StatusCode: code} }
	broken := errors.New("connection reset")
	for _, tc := range []struct {
		name  string
		wrote bool
		resp  *http.Response
		err   error
		want  class
	}{
		{"dial refused", false, nil, broken, retry},
		{"written, then the connection broke", true, nil, broken, noResponse},
		{"written, then the header timer fired", true, nil, errors.New("context canceled"), noResponse},
		{"2xx", true, status(200), nil, committed},
		{"429", true, status(429), nil, shed},
		{"500", true, status(500), nil, retry},
		{"529", true, status(529), nil, retry},
		{"401", true, status(401), nil, retry},
		{"403", true, status(403), nil, retry},
		{"400", true, status(400), nil, final},
		{"404", true, status(404), nil, final},
		{"413", true, status(413), nil, final},
	} {
		if got := classify(tc.wrote, tc.resp, tc.err); got != tc.want {
			t.Errorf("%s: class %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2096, 1, 1, 0, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"":                              0,
		"7":                             7 * time.Second,
		"3600":                          time.Minute,
		"-5":                            0,
		"soon":                          0,
		"Tue, 01 Jan 2096 00:00:30 GMT": 30 * time.Second,
		"Tue, 31 Dec 2095 23:59:00 GMT": 0,
	} {
		if got := retryAfter(http.Header{"Retry-After": {v}}, now); got != want {
			t.Errorf("Retry-After %q: %v, want %v", v, got, want)
		}
	}
}
