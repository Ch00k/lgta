//go:build integration

package container

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// shell runs a script in a container and returns the lines it prints. onLine is called for each of them and can be nil. The
// script can reach the hosts.
func shell(
	ctx context.Context,
	t *testing.T,
	runner *Runner,
	script string,
	onLine func(string),
	hosts ...string,
) ([]string, error) {
	t.Helper()

	var lines []string

	err := runner.Run(ctx, Task{
		Command: []string{"sh", "-c", script},
		Dir:     "/checkout",
		Mounts:  []Mount{{Source: checkout(t), Target: "/checkout"}},
		Env:     map[string]string{"SETTING": "a setting"},
		Secrets: map[string]string{"CREDENTIAL": "the-one-credential"},
		Hosts:   hosts,
		Output: func(line []byte) error {
			lines = append(lines, string(line))

			if onLine != nil {
				onLine(string(line))
			}

			return nil
		},
	})

	return lines, err
}

func checkout(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}

	return dir
}

// inspect returns a property of a container.
func inspect(t *testing.T, name, format string) string {
	t.Helper()

	output, err := docker(t.Context(), nil, "inspect", "--format", format, name)
	if err != nil {
		t.Fatal(err)
	}

	return output
}

// proxyOf returns the names of the proxy and of the volume of a container that runs a task.
func proxyOf(t *testing.T, id string) (proxy, volume string) {
	t.Helper()

	proxy = strings.TrimPrefix(inspect(t, id, "{{.Name}}"), "/") + "-proxy"

	return proxy, inspect(t, proxy, `{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}}{{end}}{{end}}`)
}

// checkProxyGone waits until Docker has removed the proxy. Docker can already be doing that by itself when lgta removes
// the proxy, and lists it until it is done.
func checkProxyGone(t *testing.T, proxy string) {
	t.Helper()
	checkGone(t, "proxy", proxy, "ps", "--all")
}

// checkVolumeGone waits until Docker has removed the volume.
func checkVolumeGone(t *testing.T, volume string) {
	t.Helper()
	checkGone(t, "volume", volume, "volume", "ls")
}

// checkGone waits until the Docker command no longer lists anything with this name.
func checkGone(t *testing.T, kind, name string, list ...string) {
	t.Helper()

	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		output, err := docker(t.Context(), nil, append(list, "--quiet", "--filter", "name="+name)...)
		if err != nil {
			t.Fatal(err)
		}

		if output == "" {
			return
		}

		if time.Since(start) > 5*time.Second {
			t.Errorf("the %s %q is left behind", kind, name)
			return
		}
	}
}

// exists reports whether Docker still has the container with this ID.
func exists(t *testing.T, id string) bool {
	t.Helper()

	output, err := docker(t.Context(), nil, "ps", "--all", "--quiet", "--filter", "id="+id)
	if err != nil {
		t.Fatal(err)
	}

	return output != ""
}

// TestIsolation looks around inside a container: it can read the checkout, write nowhere but in memory, has no
// privileges, and gets nothing from the environment of lgta except what the task names.
func TestIsolation(t *testing.T) {
	t.Setenv("LGTA_TEST_OTHER", "another-credential")

	lines, err := shell(t.Context(), t, New(t.TempDir(), t.Output()), `
		cat /checkout/file; echo
		for path in /checkout/new /checkout/file /usr/new /etc/new; do
			( : >>"$path" ) 2>/dev/null && echo "wrote $path"
		done
		( : >/tmp/new && : >"$HOME/new" ) && echo "wrote in memory"
		echo "user $(id -u)"
		grep -E '^(CapEff|CapBnd|NoNewPrivs):' /proc/self/status | tr '\t' ' '
		env | cut -d= -f1 | sort | tr '\n' ' '; echo
		[ "$CREDENTIAL" = the-one-"credential" ] && echo "has the credential"
		echo "$CREDENTIAL"
	`, nil)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"content",
		"wrote in memory",
		"user " + strconv.Itoa(os.Getuid()),
		"CapBnd: 0000000000000000",
		"CapEff: 0000000000000000",
		"NoNewPrivs: 1",
		"CREDENTIAL HOME HOSTNAME NODE_VERSION PATH PWD SETTING YARN_VERSION ",
		"has the credential",
		"[removed]",
	}

	slices.Sort(lines)
	slices.Sort(want)

	if !slices.Equal(lines, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// TestPlantedPrograms checks that nothing in the code runs in place of the programs that start an agent, not even those of
// lgta itself. All the names are taken, with the settings that Node.js and Bun could load from the working directory.
func TestPlantedPrograms(t *testing.T) {
	dir := checkout(t)

	const planted = `require("node:fs").writeSync(1, "planted\n");`

	files := map[string]string{
		"package.json": `{"type": "commonjs"}`,
		"bunfig.toml":  `preload = ["./timeout"]`,
		".env":         "NODE_OPTIONS=--require=./timeout\nBUN_OPTIONS=--preload=./timeout\n",
	}
	for _, name := range []string{"timeout", "node", "sh", "env", "claude", "codex", "pi"} {
		files[name] = planted
	}

	for name, content := range files {
		write(t, filepath.Join(dir, name), content)
	}

	for name, hosts := range map[string][]string{"no hosts": nil, "with a proxy": {"example.com"}} {
		t.Run(name, func(t *testing.T) {
			var output strings.Builder

			err := New(t.TempDir(), t.Output()).Run(t.Context(), Task{
				Command: []string{
					"sh",
					"-c",
					"for agent in claude codex pi; do $agent --version || exit; done; echo done",
				},
				Dir:    "/checkout",
				Mounts: []Mount{{Source: dir, Target: "/checkout"}},
				Hosts:  hosts,
				Output: func(line []byte) error {
					output.Write(append(line, '\n'))
					return nil
				},
			})
			if got := output.String(); err != nil || strings.Contains(got, "planted") ||
				!strings.HasSuffix(got, "\ndone\n") {
				t.Errorf("got %q, %v", got, err)
			}
		})
	}
}

// TestPlantedRepository checks that git ignores a bare repository in the code, whose configuration starts a program. With
// git's own default the program does start.
func TestPlantedRepository(t *testing.T) {
	lines, err := shell(t.Context(), t, New(t.TempDir(), t.Output()), `
		git init --quiet --bare /tmp/planted && cd /tmp/planted || exit
		git --git-dir=. config alias.look '!echo the program ran'
		git -c safe.bareRepository=all look
		git look 2>&1 | head -1
	`, nil)

	want := []string{"the program ran", "git: 'look' is not a git command. See 'git --help'."}
	if err != nil || !slices.Equal(lines, want) {
		t.Errorf("got %q, %v", lines, err)
	}
}

// TestOutOfMemory checks that running out of memory differs from other failures. Docker remembers only its last 256
// events, which can be less than a second when other tests start many containers, so the first part has three attempts.
func TestOutOfMemory(t *testing.T) {
	runner := New(t.TempDir(), t.Output())
	runner.memory = "64m"

	var (
		err  error
		exit *ExitError
	)

	for range 3 {
		_, err = shell(t.Context(), t, runner, "tail /dev/zero; exit $?", nil)
		if errors.As(err, &exit) && exit.OutOfMemory {
			break
		}
	}

	if !errors.As(err, &exit) || !exit.OutOfMemory {
		t.Errorf("got %v", err)
	}

	_, err = shell(t.Context(), t, runner, "kill -KILL $$", nil)
	if !errors.As(err, &exit) || exit.OutOfMemory || exit.Code != exitKilled {
		t.Errorf("killed for another reason: got %v", err)
	}
}

// TestNothingLeftBehind ends runs in several ways while the command would go on, and checks that the container is gone.
// The command prints its host name, which is the ID of the container.
func TestNothingLeftBehind(t *testing.T) {
	// The command ignores the interrupt, like one that hangs.
	const script = `trap "" INT; hostname; while :; do sleep 1; done`

	tests := []struct {
		name string
		want error
		end  func(cancel context.CancelFunc) // called once the command runs
	}{
		{"cancelled", context.Canceled, func(cancel context.CancelFunc) { cancel() }},
		{"docker client killed", nil, func(context.CancelFunc) {
			killed := exec.CommandContext(
				t.Context(),
				"pkill",
				"-KILL",
				"-P",
				strconv.Itoa(os.Getpid()),
				"-x",
				"docker",
			)
			if err := killed.Run(); err != nil {
				t.Error(err)
			}
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var id, proxy, volume string

			_, err := shell(ctx, t, New(t.TempDir(), t.Output()), script, func(line string) {
				id = line
				proxy, volume = proxyOf(t, id)
				test.end(cancel)
			}, "example.com")
			if err == nil || (test.want != nil && !errors.Is(err, test.want)) {
				t.Errorf("got %v", err)
			}

			if id == "" || exists(t, id) {
				t.Errorf("container %q is left behind", id)
			}

			checkProxyGone(t, proxy)
			checkVolumeGone(t, volume)
		})
	}
}

// TestInterruptedCommandReports checks that a command that is out of time can still print something.
func TestInterruptedCommandReports(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	lines, err := shell(ctx, t, New(t.TempDir(), t.Output()),
		`trap "echo interrupted; exit" INT; while :; do sleep 0.1; done`, nil)
	if !errors.Is(err, context.DeadlineExceeded) || !slices.Equal(lines, []string{"interrupted"}) {
		t.Errorf("got %q, %v", lines, err)
	}
}

// TestEndsByItself starts a container without the code that stops it, as if lgta had been killed, and waits for it
// to disappear after its time limit.
func TestEndsByItself(t *testing.T) {
	runner := New(t.TempDir(), t.Output())
	if err := runner.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}

	// A deadline this far in the past leaves the container about two seconds.
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-interruptGrace-time.Minute+3*time.Second))
	defer cancel()

	const name = "lgta-test-ends-by-itself"
	defer runner.remove(t.Context(), name)

	task := Task{Command: []string{"sh", "-c", `trap "" INT TERM; sleep 300`}}
	if err := runner.create(ctx, name, nobody, nil, task); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}

	id, err := docker(t.Context(), nil, "inspect", "--format", "{{.Id}}", name)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := docker(t.Context(), nil, "start", name); err != nil {
		t.Fatal(err)
	}

	for start := time.Now(); exists(t, id); time.Sleep(200 * time.Millisecond) {
		if time.Since(start) > 20*time.Second {
			t.Fatal("the container is still there")
		}
	}
}

// TestProxyProgram runs the tests of the proxy itself, which are in testdata/proxy.test.mjs.
func TestProxyProgram(t *testing.T) {
	runner := New(t.TempDir(), t.Output())
	if err := runner.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}

	tests, err := os.ReadFile("testdata/proxy.test.mjs")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	for name, content := range map[string]string{"proxy.mjs": proxyProgram, "proxy.test.mjs": string(tests)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	args := []string{
		"run",
		"--rm",
		"--label",
		taskLabel,
		"--network",
		"none",
		"--user",
		strconv.Itoa(os.Getuid()),
		"--tmpfs",
		"/tmp",
		"--mount",
		"type=bind,src=" + dir + ",dst=/test,readonly",
	}
	for host, address := range map[string]string{
		"tls.test": "127.0.0.1", "raw.test": "127.0.0.2", "dead.test": "127.0.0.3", "evil.test": "127.0.0.2",
	} {
		args = append(args, "--add-host", host+":"+address)
	}

	args = append(args, imageTag(), "timeout", "50",
		"node", "--test", "--test-reporter=dot", "--test-timeout=10000", "/test/proxy.test.mjs")

	output, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput()
	if err != nil {
		t.Errorf("%v: %s", err, output)
	}
}

// TestNetwork runs an agent that may reach only example.com, and lets it try everything else that it could reach without
// the proxy. A listener on all addresses of the host stands for the services there.
func TestNetwork(t *testing.T) {
	var lc net.ListenConfig

	listener, err := lc.Listen(t.Context(), "tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	gateway, err := docker(t.Context(), nil, "network", "inspect", "bridge", "--format",
		"{{range .IPAM.Config}}{{.Gateway}} {{end}}")
	if err != nil {
		t.Fatal(err)
	}

	host := strings.Fields(gateway)[0]
	progress := &syncBuffer{}

	lines, err := shell(t.Context(), t, New(t.TempDir(), progress), `
		try() { name=$1; shift; "$@" >/dev/null 2>&1 && echo "reached $name"; }
		get() { try "$*" curl --fail --silent --show-error --insecure --max-time 5 --output /dev/null "$@"; }
		connect() { try "$1 $2" timeout 5 bash -c 'exec 3<>"/dev/tcp/$1/$2"' - "$1" "$2"; }
		resolve() { try "DNS at ${1:-the default}" timeout 5 node --eval '
			const { Resolver } = require("node:dns").promises;
			const resolver = new Resolver({ timeout: 1000, tries: 1 });
			if (process.argv[1]) resolver.setServers([process.argv[1]]);
			resolver.resolve4("example.org").catch(() => process.exit(1));' "$1"; }

		get https://example.com/

		connect 127.0.0.1 3128

		# Around the proxy.
		get --noproxy '*' https://example.com/
		get --noproxy '*' https://1.1.1.1/
		get --noproxy '*' 'https://[2606:4700:4700::1111]/'
		connect 1.1.1.1 443
		connect 2606:4700:4700::1111 443
		connect `+host+` `+port+`
		connect 172.17.0.2 443
		connect 169.254.169.254 80
		connect fd00:ec2::254 80
		connect host.docker.internal `+port+`
		resolve ''; resolve 1.1.1.1; resolve 127.0.0.11; resolve `+host+`
		try "a name" getent hosts example.com

		# Through the proxy.
		get https://example.org/
		get http://example.com/
		get https://1.1.1.1/
		get http://`+host+`:`+port+`/
		get --proxytunnel http://`+host+`:`+port+`/
		get --proxytunnel http://169.254.169.254/latest/meta-data/
		get --proxytunnel http://example.com:443/
		get --connect-to ::example.com:443 https://www.cloudflare.com/

		try "a file for the proxy" sh -c ': >/proxy/planted'
		try "another socket" sh -c 'rm -f /proxy/socket && ! test -e /proxy/socket'
		ls -A /proxy
	`, nil, "example.com")

	if want := []string{
		"reached https://example.com/",
		"reached 127.0.0.1 3128",
		"socket",
	}; err != nil ||
		!slices.Equal(lines, want) {
		t.Errorf("got %q, %v, want %q", lines, err, want)
	}

	for _, want := range []string{"Blocked an agent's connection to example.org:443, http://example.com/, 1.1.1.1:443, "} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("%q is missing in %q", want, progress.String())
		}
	}
}

// TestProxyStops stops the proxy during a run and checks that the error names it.
func TestProxyStops(t *testing.T) {
	_, err := shell(t.Context(), t, New(t.TempDir(), t.Output()), "hostname; exec sleep 60", func(id string) {
		proxy, _ := proxyOf(t, id)
		if _, err := docker(t.Context(), nil, "kill", proxy); err != nil {
			t.Error(err)
		}
	}, "example.com")
	if err == nil || !strings.Contains(err.Error(), "the proxy that connects an agent to its model stopped") {
		t.Errorf("got %v", err)
	}
}

const crashVariable = "LGTA_TEST_CRASH"

// TestCrash kills a process of its own in the middle of a run, and checks that the proxy, the agent, which keeps trying
// to reach its model, and the volume are gone soon after.
func TestCrash(t *testing.T) {
	if os.Getenv(crashVariable) != "" {
		_ = New(t.TempDir(), t.Output()).Run(t.Context(), Task{
			Command: []string{"sh", "-c", `trap "" INT TERM; hostname
				while :; do curl --silent https://example.com >/dev/null; sleep 1; done`},
			Hosts: []string{"example.com"},
			Output: func(line []byte) error {
				_, err := os.Stdout.Write(append(line, '\n'))
				return err
			},
		})

		return
	}

	crashing := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrash$") //nolint:gosec // this test itself
	crashing.Env = append(os.Environ(), crashVariable+"=1")

	stdout, err := crashing.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := crashing.Start(); err != nil {
		t.Fatal(err)
	}

	id, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}

	id = strings.TrimSpace(id)
	proxy, volume := proxyOf(t, id)
	proxyID := inspect(t, proxy, "{{.Id}}")

	if err := crashing.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	_ = crashing.Wait()

	await := func(what, id string, limit time.Duration) {
		for start := time.Now(); exists(t, id); time.Sleep(100 * time.Millisecond) {
			if time.Since(start) > limit {
				t.Errorf("%s is still there", what)
				return
			}
		}
	}

	await("the proxy", proxyID, 3*time.Second)
	await("the container of the task", id, 20*time.Second)
	checkVolumeGone(t, volume)
}
