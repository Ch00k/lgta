package agent

import (
	"strings"
	"testing"
)

// TestExcerpt shortens texts from a container and removes what a terminal could obey.
func TestExcerpt(t *testing.T) {
	long := "start " + strings.Repeat("x", 2*maxExcerpt) + " end"

	if got := Excerpt("two\nlines \x1b[31mred\x07"); got != "two lines [31mred" {
		t.Errorf("got %q", got)
	}

	if got := Excerpt(" \n"); got != "(nothing)" {
		t.Errorf("got %q for an empty text", got)
	}

	if got := Excerpt(long); !strings.HasPrefix(got, "start x") || !strings.HasSuffix(got, "x...") {
		t.Errorf("got %q, want the beginning", got)
	}

	if got := ExcerptEnd(long); !strings.HasPrefix(got, "...x") || !strings.HasSuffix(got, "x end") {
		t.Errorf("got %q, want the end", got)
	}
}
