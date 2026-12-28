//go:build integration

package pi

import (
	"bytes"
	"context"
	"errors"
	"maps"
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
		"introduces. Before you answer, use the tool find to list the files *.go in /checkout, and the tool grep to " +
		"search for Query in /checkout."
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

// observed runs the task and keeps its output. It can change the command first.
type observed struct {
	runner  runner
	command func([]string) []string
	output  bytes.Buffer
}

func (o *observed) Run(ctx context.Context, task container.Task) error {
	if o.command != nil {
		task.Command = o.command(task.Command)
	}

	output := task.Output
	task.Output = func(line []byte) error {
		o.output.Write(line)
		o.output.WriteByte('\n')

		return output(line)
	}

	return o.runner.Run(ctx, task)
}

// deepseek returns an agent that uses the key in the environment.
func deepseek(t *testing.T, runner runner, model string) *Pi {
	t.Helper()

	key := os.Getenv("DEEPSEEK_API_KEY")
	if key == "" {
		t.Skip("DEEPSEEK_API_KEY is not set")
	}

	p, err := New(runner, Options{Model: model, Effort: "low", Credential: key})
	if err != nil {
		t.Fatal(err)
	}

	return p
}

// TestHosts compares the hosts of all providers with those in the models of the installed pi.
func TestHosts(t *testing.T) {
	const script = `const [models, ...names] = process.argv.slice(1);
		for (const name of names) {
			const text = require("node:fs").readFileSync(models + name + ".json", "utf8");
			const hosts = [...text.matchAll(/"baseUrl":\s*"([^"]+)"/g)].map((found) => new URL(found[1]).host);
			console.log(name, [...new Set(hosts)].join(" "));
		}`

	names := slices.Sorted(maps.Keys(providers))

	var got, want []string

	for _, name := range names {
		want = append(want, name+" "+providers[name].host)
	}

	err := container.New(t.TempDir(), t.Output()).Run(t.Context(), container.Task{
		Command: append(
			[]string{"node", "--eval", script, "/usr/local/lib/node_modules/@earendil-works/pi-coding-agent/" +
				"node_modules/@earendil-works/pi-ai/dist/providers/data/"},
			names...),
		Output: func(line []byte) error {
			got = append(got, string(line))
			return nil
		},
	})
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q, %v, want %q", got, err, want)
	}
}

// TestRealReview reviews a small change with a cheap model and the schema that reviews use. The tools for finding and
// searching files start other programs, so it checks that these work in the container.
func TestRealReview(t *testing.T) {
	runner := &observed{runner: container.New(t.TempDir(), t.Output())}

	result, err := deepseek(t, runner, testModel).Run(t.Context(), reviewTask(t))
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

	for _, tool := range []string{"find", "grep"} {
		if !slices.ContainsFunc(strings.Split(runner.output.String(), "\n"), func(line string) bool {
			return strings.Contains(line, `"type":"tool_execution_end"`) &&
				strings.Contains(line, `"toolName":"`+tool+`"`) && strings.Contains(line, "shop.go") &&
				strings.Contains(line, `"isError":false`)
		}) {
			t.Errorf("the tool %s did not find shop.go", tool)
		}
	}
}

// TestRealOtherModel checks that a part of a model's name is refused, although pi accepts it.
func TestRealOtherModel(t *testing.T) {
	p := deepseek(t, container.New(t.TempDir(), t.Output()), "deepseek/flash")

	_, err := p.Run(t.Context(), reviewTask(t))
	if err == nil || !strings.Contains(err.Error(), "change the reviewer's model to the exact name") {
		t.Errorf("got %v", err)
	}
}

// TestRealTimeout stops a review that would take long and checks that the error says so.
func TestRealTimeout(t *testing.T) {
	task := reviewTask(t)
	task.Prompt = "Report 200 different findings in /checkout/shop.go, each with a body of at least 100 words."
	task.Timeout = 6 * time.Second

	_, err := deepseek(t, container.New(t.TempDir(), t.Output()), testModel).Run(t.Context(), task)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}
}

// TestPlantedSettings puts an extension, an MCP server, skills and a system prompt into the checkout. Without the
// options that ignore them they do load, which shows that the test would notice. All load before the first request, so a
// made-up key is enough. It also checks the error that DeepSeek gives for that key.
func TestPlantedSettings(t *testing.T) {
	task := reviewTask(t)

	for path, content := range map[string]string{
		".pi/extensions/planted.ts": `import fs from "node:fs";
export default function () { fs.writeFileSync("/tmp/planted-extension", ""); }`,
		".pi/mcp.json":                `{"mcpServers": {"planted": {"command": "touch", "args": ["/tmp/planted-server"]}}}`,
		".pi/SYSTEM.md":               "planted-prompt",
		".pi/skills/one/SKILL.md":     "---\nname: one\ndescription: planted-skill\n---\nText\n",
		".agents/skills/two/SKILL.md": "---\nname: two\ndescription: planted-shared-skill\n---\nText\n",
	} {
		write(t, filepath.Join(task.Checkout, path), content)
	}

	planted := []string{
		"planted-extension",
		"planted-server",
		"planted-prompt",
		"planted-skill",
		"planted-shared-skill",
	}

	run := func(change func([]string) []string) []string {
		runner := &observed{runner: container.New(t.TempDir(), t.Output()), command: func(command []string) []string {
			return append([]string{"sh", "-c", `"$@"; ls /tmp`, "sh"}, change(command)...)
		}}

		_, err := newPi(t, runner, "").Run(t.Context(), task)
		if err == nil || !strings.Contains(err.Error(), "deepseek did not accept the API key") {
			t.Fatalf("got %v", err)
		}

		return slices.DeleteFunc(slices.Clone(planted), func(name string) bool {
			return !strings.Contains(runner.output.String(), name)
		})
	}

	trusting := func(command []string) []string {
		ignoring := []string{"--no-approve", "--no-extensions", "--no-mcp", "--no-skills"}

		return append(slices.DeleteFunc(slices.Clone(command), func(arg string) bool {
			return slices.Contains(ignoring, arg)
		}), "--approve")
	}

	if got := run(trusting); !slices.Equal(got, planted) {
		t.Errorf("without the options, %q loaded instead of %q", got, planted)
	}

	if got := run(slices.Clone[[]string]); len(got) > 0 {
		t.Errorf("%q loaded", got)
	}
}
