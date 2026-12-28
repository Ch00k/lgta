package container

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// proxied is a task that needs the proxy. Its command fails when the proxy is not there any more.
func proxied() Task {
	return Task{
		Command: []string{"agent"},
		Secrets: map[string]string{"TOKEN": testSecret},
		Hosts:   []string{"api.example.com", "login.example.com"},
		Output:  func([]byte) error { return nil },
	}
}

// TestProxyContainers checks how the two containers are set up, and that both are removed.
func TestProxyContainers(t *testing.T) {
	state := fakeDocker(t, nil)

	if err := New(t.TempDir(), t.Output()).Run(t.Context(), proxied()); err != nil {
		t.Fatal(err)
	}

	created := calls(t, state, "create")
	if len(created) != 2 {
		t.Fatalf("created %d containers", len(created))
	}

	proxy, task := created[0], created[1]

	for _, want := range []string{
		"-proxy --label lgta=task ", " --cap-drop ALL ", " --read-only ", " --memory 256m ", " --entrypoint= ",
		`"hosts":["api.example.com","login.example.com"]`, " timeout ",
	} {
		if !strings.Contains(proxy, want) {
			t.Errorf("%q is missing for the proxy in: %s", want, proxy)
		}
	}

	if strings.Contains(proxy, "TOKEN") {
		t.Errorf("the proxy gets the credential: %s", proxy)
	}

	for _, want := range []string{
		" --network none ", "-proxy:ro ", " --env HTTPS_PROXY=http://127.0.0.1:3128 ",
		" --env https_proxy=http://127.0.0.1:3128 ", " --env NO_PROXY= ", " --env FTP_PROXY= --env ftp_proxy= ", " 3128 /proxy/socket agent",
	} {
		if !strings.Contains(task, want) {
			t.Errorf("%q is missing for the task in: %s", want, task)
		}
	}

	if removed := calls(t, state, "rm --force"); len(removed) != 2 || !strings.HasSuffix(removed[1], "-proxy") {
		t.Errorf("removed %q", removed)
	}
}

// TestWithoutHosts checks that a task that names no hosts has neither a network nor a proxy.
func TestWithoutHosts(t *testing.T) {
	state := fakeDocker(t, nil)

	if err := New(t.TempDir(), t.Output()).Run(t.Context(), Task{Command: []string{"agent"}}); err != nil {
		t.Fatal(err)
	}

	if created := calls(t, state, "create"); len(created) != 1 || !strings.Contains(created[0], " --network none ") {
		t.Errorf("created %q", created)
	}
}

// TestProxyFails checks that an agent never runs without its proxy, and that the error names the proxy when that does
// not start or stops too early. Only a proxy that stops while the agent runs may have an agent.
func TestProxyFails(t *testing.T) {
	const running = `echo '{"ready": true}'; while [ ! -e running ]; do sleep 0.02; done; `

	tests := map[string]struct {
		scripts map[string]string
		want    string
		runs    bool
	}{
		"cannot be created": {
			scripts: map[string]string{"create": "echo 'no space left' >&2; exit 1"},
			want:    "creating the proxy for an agent failed: docker create: no space left",
		},
		"does not start": {
			scripts: map[string]string{"proxy": "echo 'no network' >&2; exit 1"},
			want:    "the proxy that connects an agent to its model did not start; try again: no network",
		},
		"stops while the agent runs": {
			scripts: map[string]string{
				"proxy": running + "echo 'it broke' >&2; exit 1",
				"start": "touch running;" + waitForKill,
			},
			want: "the proxy that connects an agent to its model stopped during the run; try again: it broke",
			runs: true,
		},
		"stops and the agent notices": {
			scripts: map[string]string{
				"proxy": running + "exit 1", "start": "touch running; sleep 0.5; echo 'no connection' >&2; exit 1",
			},
			want: "the proxy that connects an agent to its model stopped during the run; try again: (nothing)",
			runs: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			state := fakeDocker(t, test.scripts)

			err := New(t.TempDir(), t.Output()).Run(t.Context(), proxied())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v", err)
			}

			runs := 0

			for _, call := range calls(t, state, "start") {
				if !strings.HasSuffix(call, "-proxy") {
					runs++
				}
			}

			if (runs > 0) != test.runs {
				t.Errorf("the agent ran %d times", runs)
			}

			if removed := calls(t, state, "rm --force"); !strings.HasSuffix(removed[len(removed)-1], "-proxy") {
				t.Errorf("removed only %q", removed)
			}
		})
	}
}

// TestProxyInterrupted checks that a run which is cancelled is not blamed on the proxy, also while that starts.
func TestProxyInterrupted(t *testing.T) {
	for name, scripts := range map[string]map[string]string{
		"while it starts":      {"proxy": "cat; exit 0"},
		"while the agent runs": {"start": waitForKill},
	} {
		t.Run(name, func(t *testing.T) {
			fakeDocker(t, scripts)

			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()

			started := time.Now()

			err := New(t.TempDir(), t.Output()).Run(ctx, proxied())
			if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "proxy") {
				t.Errorf("got %v", err)
			}

			if took := time.Since(started); took > interruptGrace/2 {
				t.Errorf("it took %s", took)
			}
		})
	}
}

// TestReportRefused checks that the user hears about each refused host once, without credentials and control characters.
func TestReportRefused(t *testing.T) {
	state := fakeDocker(t, map[string]string{"proxy": `echo '{"ready": true}'
		printf '%s\n' '{"refused": "` + strings.ToUpper(testSecret) + `.evil.example\u001b[31m\nnext"}'
		echo '{"refused": "host1"}'; echo '{"more": true}'
		echo "not JSON"`})

	var progress syncBuffer

	runner := New(t.TempDir(), &progress)
	if err := runner.Run(t.Context(), proxied()); err != nil {
		t.Fatal(err)
	}

	const want = "Blocked an agent's connection to [removed].evil.example[31m next, host1, other hosts. " +
		"Agents can reach only api.example.com and login.example.com.\n"
	if got := progress.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	write(
		t,
		filepath.Join(state, "proxy.sh"),
		`echo '{"ready": true}'; echo '{"refused": "host1"}'; echo '{"refused": "new"}'; echo '{"more": true}'`,
	)

	if err := runner.Run(t.Context(), proxied()); err != nil {
		t.Fatal(err)
	}

	if got, _ := strings.CutPrefix(
		progress.String(),
		want,
	); !strings.HasPrefix(
		got,
		"Blocked an agent's connection to new, other hosts. ",
	) {
		t.Errorf("then got %q", got)
	}
}
