package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/gittest"
)

// TestAwaitedWithoutHistory checks that a review that waited for that of another machine shows it, also when the database
// cannot be opened.
func TestAwaitedWithoutHistory(t *testing.T) {
	status := func(state string) []string {
		return []string{fmt.Sprintf(`{"id": 1, "context": "lgta", "state": %q, "created_at": %q}`,
			state, time.Now().Format(time.RFC3339))}
	}

	github := &postingGitHub{state: "open", hasStatuses: true, statuses: status("pending")}
	configPath, address := setUpReviewOn(t, github)
	github.onStatuses = func() {
		github.statuses = status("success")
		github.reviewed = fmt.Sprintf("<!-- lgta review head=%s base=%s round=1 result=done findings=2 -->",
			gittest.Run(t, "", "", "rev-parse", "work"), gittest.Run(t, "", "", "rev-parse", "main"))
	}

	dataDir := filepath.Join(filepath.Dir(configPath), "lgta")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dataDir, "lgta.db"), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := run(
		t.Context(),
		"",
		[]string{"review", address, "--profile", configPath},
		&stdout,
		&stderr,
	); code != exitOK {
		t.Errorf("got exit code %d", code)
	}

	checkOutput(t, "stdout", stdout.String(), ": 2 findings\nRound 1 of 3: https://github.com/r\n")

	if !strings.Contains(stderr.String(), "Cannot read the saved reviews: ") {
		t.Errorf("got on stderr\n%s", stderr.String())
	}
}
