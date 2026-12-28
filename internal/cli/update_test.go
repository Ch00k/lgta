package cli

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// TestUpdateRefused checks the exit code and the message of an lgta that cannot replace itself. The test of the main
// package has one that can.
func TestUpdateRefused(t *testing.T) {
	var stderr bytes.Buffer
	if code := run(t.Context(), "v0.2.0-3-g1234567", []string{"update"}, io.Discard, &stderr); code != exitFailed {
		t.Errorf("got exit code %d", code)
	}

	if want := " is a development build (v0.2.0-3-g1234567)"; !strings.Contains(stderr.String(), want) {
		t.Errorf("got %q, want %q", stderr.String(), want)
	}
}
