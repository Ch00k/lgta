package agent

import "testing"

// TestSteps checks that a step reads like something that a person would write, and that no input breaks it.
func TestSteps(t *testing.T) {
	for want, got := range map[string]string{
		"Read a/b.go": StepTool("Read", []byte(`{"file_path": "/checkout/a/b.go"}`)),
		"Read /inputs/change.md limit=20 offset=1000000": StepTool("Read",
			[]byte(`{"offset": 1000000, "limit": 20, "file_path": "/inputs/change.md"}`)),
		`Grep func \(r \*Report\) . -n=true glob=*.go`: StepTool("Grep",
			[]byte(`{"path": "/checkout", "glob": "*.go", "-n": true, "pattern": "func \\(r \\*Report\\)"}`)),
		"Grep not JSON":              StepTool("Grep", []byte("not\nJSON")),
		"$ cat a b":                  StepCommand("/bin/bash -lc 'cat a b'"),
		`$ echo "it's" $x`:           StepCommand(`/bin/bash -lc "echo \"it's\" \$x"`),
		"$ grep 'x' a | wc":          StepCommand(`/bin/sh -c 'grep '\''x'\'' a | wc'`),
		`$ "awk '{print "'$1}'"' f"`: StepCommand(`/bin/bash -lc "awk '{print "'$1}'"' f"`),
		"Grep /checkout/a . head_limit=null": StepTool("Grep",
			[]byte(`{"pattern": "/checkout/a", "path": "/checkout/", "head_limit": null}`)),
		"$ make test":          StepCommand("make test"),
		"thinks: First, then.": StepSays("thinks", "First,\nthen."),
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
