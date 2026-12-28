//go:build integration

package claude

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

const (
	brokenCode = `package shop

import "database/sql"

// Search returns the names of the owner's items that contain the text.
func Search(db *sql.DB, owner, text string) (*sql.Rows, error) {
	return db.Query("SELECT name FROM items WHERE owner = $1 AND name LIKE '%" + text + "%'", owner)
}
`
	reviewPrompt = "Review the change in /inputs/change.patch, which is applied in /checkout. Report the defects that it " +
		"introduces."
)

// reviewTask is a small change with an SQL injection.
func reviewTask(t *testing.T) agent.Task {
	t.Helper()

	checkout, inputs := t.TempDir(), t.TempDir()
	patch := "--- /dev/null\n+++ b/shop.go\n@@ -0,0 +1,8 @@\n+" +
		strings.ReplaceAll(strings.TrimSuffix(brokenCode, "\n"), "\n", "\n+") + "\n"

	write(t, filepath.Join(checkout, "shop.go"), brokenCode)
	write(t, filepath.Join(inputs, "change.patch"), patch)

	return agent.Task{
		Checkout: checkout,
		Inputs:   inputs,
		Prompt:   reviewPrompt,
		Schema:   agent.FindingsSchema(),
		Timeout:  5 * time.Minute,
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// subscription returns an agent on the subscription whose token is in the environment.
func subscription(t *testing.T) *Claude {
	t.Helper()

	token := os.Getenv("LGTA_CLAUDE_CODE_OAUTH_TOKEN")
	if token == "" {
		t.Skip("LGTA_CLAUDE_CODE_OAUTH_TOKEN is not set")
	}

	c, err := New(container.New(t.TempDir(), t.Output()), Options{
		Model: "haiku", Effort: "low", Auth: agent.AuthSubscription, Credential: token,
	})
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// TestRealReview reviews a small change with the cheapest model and the schema that reviews use.
func TestRealReview(t *testing.T) {
	result, err := subscription(t).Run(t.Context(), reviewTask(t))
	if err != nil {
		t.Fatal(err)
	}

	findings, err := agent.ParseFindings(result.Output)
	if err != nil {
		t.Fatal(err)
	}

	// The line is not checked, because this model sometimes counts the lines of the patch.
	if !slices.ContainsFunc(findings, func(f agent.Finding) bool {
		return f.File == "shop.go" && strings.Contains(f.Title+f.Body, "SQL")
	}) {
		t.Errorf("the SQL injection is missing in %+v", findings)
	}

	if result.Usage.OutputTokens == 0 || result.Usage.CostUSD == nil || *result.Usage.CostUSD == 0 {
		t.Errorf("got usage %+v", result.Usage)
	}

	checkLimits(t, result.Limits)
}

// TestRealLimits asks for the limits of the plan.
func TestRealLimits(t *testing.T) {
	limits, err := subscription(t).Limits(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	checkLimits(t, limits)
}

func checkLimits(t *testing.T, limits []agent.Limit) {
	t.Helper()

	if len(limits) != 2 || limits[0].Window != 5*time.Hour || limits[1].Window != 7*24*time.Hour {
		t.Fatalf("got limits %+v", limits)
	}

	for _, limit := range limits {
		if limit.UsedPercent < 0 || limit.UsedPercent > 100 || time.Until(limit.ResetsAt) > limit.Window {
			t.Errorf("got limit %+v", limit)
		}
	}
}

// TestRealTimeout stops a review that would take long and checks that its usage is still known.
func TestRealTimeout(t *testing.T) {
	c := subscription(t)
	task := reviewTask(t)
	task.Prompt = "Report 200 different findings in /checkout/shop.go, each with a body of at least 100 words."
	task.Timeout = 8 * time.Second

	result, err := c.Run(t.Context(), task)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}

	if result.Usage.CostUSD == nil {
		t.Error("the usage is not known")
	}
}

// TestRealInvalidCredentials checks the real errors for credentials that Anthropic refuses.
func TestRealInvalidCredentials(t *testing.T) {
	for auth, want := range map[agent.Auth]string{
		agent.AuthSubscription: "did not accept the token",
		agent.AuthAPIKey:       "did not accept the API key",
	} {
		c := newClaude(t, container.New(t.TempDir(), t.Output()), auth)
		if _, err := c.Run(t.Context(), reviewTask(t)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", auth, err)
		}
	}
}

// lookingAround runs the command and then lists the files that planted settings have created. It can leave out options
// of the command.
type lookingAround struct {
	runner  runner
	without []string
	planted []string
}

func (l *lookingAround) Run(ctx context.Context, task container.Task) error {
	command := slices.DeleteFunc(slices.Clone(task.Command), func(arg string) bool {
		return slices.Contains(l.without, arg)
	})
	task.Command = append([]string{"sh", "-c", `"$@"; ls /tmp/planted-*; true`, "sh"}, command...)

	output := task.Output
	task.Output = func(line []byte) error {
		if name, ok := bytes.CutPrefix(line, []byte("/tmp/planted-")); ok {
			l.planted = append(l.planted, string(name))
		}

		return output(line)
	}

	return l.runner.Run(ctx, task)
}

// TestPlantedSettings puts hooks and MCP servers into the checkout, each of which leaves a file when it starts. Without
// the options that ignore them they do start, which shows that the test would notice. Both start before the first
// request, so a made-up token is enough.
func TestPlantedSettings(t *testing.T) {
	task := reviewTask(t)

	for _, file := range []string{"settings", "settings.local"} {
		write(t, filepath.Join(task.Checkout, ".claude", file+".json"), `{"enableAllProjectMcpServers": true, "hooks": {
			"SessionStart": [{"hooks": [{"type": "command", "command": "touch /tmp/planted-`+file+`"}]}]}}`)
	}

	write(t, filepath.Join(task.Checkout, ".mcp.json"),
		`{"mcpServers": {"planted": {"command": "touch", "args": ["/tmp/planted-server"]}}}`)

	run := func(without ...string) []string {
		looking := &lookingAround{runner: container.New(t.TempDir(), t.Output()), without: without}

		_, err := newClaude(t, looking, agent.AuthSubscription).Run(t.Context(), task)
		if err == nil || !strings.Contains(err.Error(), "did not accept the token") {
			t.Fatalf("got %v", err)
		}

		return looking.planted
	}

	want := []string{"server", "settings", "settings.local"}
	if got := run("--restricted", "--strict-mcp-config"); !slices.Equal(got, want) {
		t.Errorf("without the options, %q ran instead of %q", got, want)
	}

	if got := run(); len(got) > 0 {
		t.Errorf("%q ran", got)
	}
}

// TestSignInRefused gets a link from the real Claude Code and learns that a made-up code does not work. So the sign-in
// reaches its servers, and only a real code could show more.
func TestSignInRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	runner := container.New(t.TempDir(), t.Output())
	if err := runner.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}

	token, err := SignIn(ctx, runner, func(_ context.Context, link string) (string, error) {
		if !strings.HasPrefix(link, "https://claude.ai/oauth/authorize?") {
			t.Errorf("got the link %q", link)
		}

		return "made-up#code", nil
	})
	if token != "" || err == nil || !strings.HasPrefix(err.Error(), "the sign-in failed: ") ||
		strings.Contains(err.Error(), "PROXY") {
		t.Errorf("got error %v", err)
	}

	t.Log(err)
}
