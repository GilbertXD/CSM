package executor

import "testing"

func TestTransientUpstreamDiagnostic(t *testing.T) {
	for message, want := range map[string]bool{
		"gateway: HTTP/2 503":      true,
		"HTTP status: 429":         true,
		"status code=502 (origin)": true,
		"http/1.1 500":             true,
		"status code 504":          true,
		"network is unreachable":   true,
		"HTTP/2 5030":              false,
		"nothttp 503":              false,
		"HTTP 401 after HTTP 503":  false,
		"HTTP 503 invalid API key": false,
		"server saw 503 events":    false,
		"status code 404":          false,
	} {
		if got := IsTransientUpstreamDiagnostic(message); got != want {
			t.Errorf("%q got %v, want %v", message, got, want)
		}
	}
}
