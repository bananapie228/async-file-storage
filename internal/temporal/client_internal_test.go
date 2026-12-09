package temporal

import (
	"net/http"
	"testing"
)

// The real client refuses loopback, so this checks its configuration rather than a download.
func TestNewHTTPClient_LimitsWaitingNotTransferring(t *testing.T) {
	c := NewHTTPClient()
	// An overall Timeout would cut off a slow but valid download long before the request's
	// own timeout, which already bounds the whole batch.
	if c.Timeout != 0 {
		t.Errorf("client Timeout is %v, want none: the request timeout bounds downloads", c.Timeout)
	}
	// A server that accepts and never answers must still free its download slot.
	if tr := c.Transport.(*http.Transport); tr.ResponseHeaderTimeout <= 0 {
		t.Error("no ResponseHeaderTimeout: a server that never answers holds a slot until the batch deadline")
	}
}
