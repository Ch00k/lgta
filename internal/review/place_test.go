package review

import (
	"testing"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/gitrepo"
)

// TestPlace checks where findings end up in a renamed file with two hunks. They show the lines 1 to 4 and 20 to 22 of
// the new version, and 1 to 3 and 19 to 22 of the old one.
func TestPlace(t *testing.T) {
	files := []gitrepo.File{{Path: "new.go", OldPath: "old.go", Hunks: []gitrepo.Hunk{
		{Lines: []gitrepo.Line{{Old: 1, New: 1}, {Old: 2, New: 2}, {New: 3}, {Old: 3, New: 4}}},
		{Lines: []gitrepo.Line{{Old: 19, New: 20}, {Old: 20}, {Old: 21, New: 21}, {Old: 22, New: 22}}},
	}}}

	tests := map[string]struct {
		file       string
		start, end int
		side       agent.Side
		wantStart  int // 0 when the finding has no place
		wantEnd    int
		suggestion bool // whether it is kept
	}{
		"added line":               {"new.go", 3, 3, agent.SideNew, 3, 3, true},
		"unchanged lines":          {"new.go", 1, 4, agent.SideNew, 1, 4, true},
		"deleted line":             {"new.go", 20, 20, agent.SideOld, 20, 20, true},
		"deleted line by old name": {"old.go", 20, 20, agent.SideOld, 20, 20, true},
		"goes on after the hunk":   {"new.go", 3, 9, agent.SideNew, 3, 4, false},
		"starts before the hunk":   {"new.go", 10, 20, agent.SideNew, 20, 20, false},
		"covers two hunks":         {"new.go", 1, 1 << 40, agent.SideNew, 1, 4, false},
		"between the hunks":        {"new.go", 10, 11, agent.SideNew, 0, 0, true},
		"new line by old name":     {"old.go", 3, 3, agent.SideNew, 0, 0, true},
		"without lines":            {"new.go", 0, 0, agent.SideNew, 0, 0, true},
		"another file":             {"other.go", 3, 3, agent.SideNew, 0, 0, true},
	}

	for name, test := range tests {
		finding := agent.Finding{
			File: test.file, StartLine: test.start, EndLine: test.end, Side: test.side, Suggestion: new("x"),
		}

		got, placed := place(finding, files)
		if placed != (test.wantStart > 0) || (got.Suggestion != nil) != test.suggestion {
			t.Errorf("%s: got %+v, %t", name, got, placed)
		}

		if !placed {
			if got != finding {
				t.Errorf("%s: the finding changed to %+v", name, got)
			}

			continue
		}

		if got.File != "new.go" || got.StartLine != test.wantStart || got.EndLine != test.wantEnd {
			t.Errorf("%s: got %s:%d-%d", name, got.File, got.StartLine, got.EndLine)
		}
	}
}

// TestPlaceQuotedPath checks that a finding is placed when it names an unusual path as the list of files shows it.
func TestPlaceQuotedPath(t *testing.T) {
	files := []gitrepo.File{{Path: "a\u00a0b", Hunks: []gitrepo.Hunk{{Lines: []gitrepo.Line{{New: 1}}}}}}

	got, placed := place(agent.Finding{File: `"a\u00a0b"`, StartLine: 1, EndLine: 1, Side: agent.SideNew}, files)
	if !placed || got.File != "a\u00a0b" {
		t.Errorf("got %q, %t", got.File, placed)
	}
}
