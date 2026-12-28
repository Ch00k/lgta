package review

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/logfile"
)

// TestLog checks that the log says why a reviewer failed, although the review as a whole succeeds.
func TestLog(t *testing.T) {
	dir, _ := newRepo(t)
	p, _ := newPipeline(t, &scriptedAgent{output: output(t)}, &scriptedAgent{err: errors.New("the login has expired")})

	logs := t.TempDir()

	log, err := logfile.Open(t.Context(), logs)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	p.Log = log

	report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
	if err != nil {
		t.Fatal(err)
	}

	report.LogOutcome(log)

	content, err := os.ReadFile(logfile.Path(logs))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"ERROR -  second failed: the login has expired\n",
		"INFO  -  The reviewer second failed: the login has expired\n",
		"INFO  -  Not reviewed: api.gen (linguist-generated).\n",
	} {
		if !strings.Contains(string(content), want) {
			t.Errorf("%q is missing in\n%s", want, content)
		}
	}
}

// TestOnOneLine checks that the log says where a finding is, and that a file name cannot begin a line of its own.
func TestOnOneLine(t *testing.T) {
	for want, finding := range map[string]agent.Finding{
		"major a.go:3: Wrong sum":                     {File: "a.go", StartLine: 3, Title: "Wrong\nsum"},
		"major a.go:3 (before the change): Wrong sum": {File: "a.go", StartLine: 3, Side: agent.SideOld, Title: "Wrong sum"},
		`major "a\nDone": Wrong sum`:                  {File: "a\nDone", Title: "Wrong sum"},
	} {
		finding.Severity = agent.SeverityMajor
		if got := onOneLine(finding); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
