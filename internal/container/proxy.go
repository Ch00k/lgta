package container

import (
	"context"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
)

const (
	proxyMemory    = "256m"
	proxyProcesses = "64"
	// proxyStart is how long the proxy has to start, far more than it needs.
	proxyStart = 30 * time.Second

	// proxyDir is where both containers have the directory with the proxy's socket.
	proxyDir    = "/proxy"
	proxySocket = proxyDir + "/socket"
	// proxyPort is where the agent finds the proxy on its loopback address.
	proxyPort = "3128"
)

// The programs run with Node.js, which is in the image. They are passed as arguments, so that a change of them does not
// need another image.
var (
	//go:embed proxy.mjs
	proxyProgram string
	//go:embed forward.mjs
	forwardProgram string
)

// proxyVariables are the names under which programs look for a proxy.
var proxyVariables = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"}

func node(program string, args ...string) []string {
	return append([]string{"node", "--input-type=module", "--eval", program}, args...)
}

// proxy is a container that makes the connections of one task, whose own container has no network. The two share only a
// directory with a socket.
type proxy struct {
	name   string
	client *exec.Cmd // the docker command that is attached to the container
	stdin  io.Closer // ends the proxy
	stderr tailWriter
	// ready is closed by setReady when the proxy can be used.
	ready    chan struct{}
	setReady func()
	ended    chan struct{} // closed when the client has ended

	// What it reported, to be read after ended.
	refused []string
	more    bool // it refused other hosts too
}

// startProxy starts a proxy to these hosts and waits until it can be used.
func (r *Runner) startProxy(ctx context.Context, name, user string, hosts []string) (*proxy, error) {
	started := &proxy{name: name, ready: make(chan struct{}), ended: make(chan struct{})}
	started.setReady = sync.OnceFunc(func() { close(started.ready) })

	if err := started.start(ctx, user, hosts); err != nil {
		r.remove(ctx, name)
		return nil, err
	}

	var err error

	select {
	case <-started.ready:
		return started, nil
	case <-started.ended:
		err = started.failure("did not start")
	case <-time.After(proxyStart):
		err = fmt.Errorf("the proxy for an agent did not start within %s; restart Docker", proxyStart)
	case <-ctx.Done():
		err = ctx.Err()
	}

	r.stopProxy(ctx, started)

	return nil, err
}

func (p *proxy) start(ctx context.Context, user string, hosts []string) error {
	settings, err := json.Marshal(map[string]any{"socket": proxySocket, "hosts": hosts})
	if err != nil {
		return err
	}

	args := append(createOptions(p.name, user, proxyMemory, proxyProcesses), "--mount", socketMount(user))
	args = append(args, limited(ctx, node(proxyProgram, string(settings))...)...)

	// It does not stop when ctx ends, for the reason that Runner.create names.
	if _, err := docker(context.WithoutCancel(ctx), nil, args...); err != nil {
		return fmt.Errorf("creating the proxy for an agent failed: %w", err)
	}

	p.client = command(context.WithoutCancel(ctx), "start", "--attach", "--interactive", p.name)
	p.client.Stdout = &lineWriter{output: p.readLine, stop: func() {}}
	p.client.Stderr = &p.stderr

	// This input closes at the latest when lgta ends, so the proxy never stays longer.
	stdin, err := p.client.StdinPipe()
	if err != nil {
		return fmt.Errorf("connecting to the proxy for an agent: %w", err)
	}

	p.stdin = stdin

	if err := p.client.Start(); err != nil {
		return fmt.Errorf("starting the proxy for an agent: %w", err)
	}

	go func() {
		_ = p.client.Wait() // the error output says more
		close(p.ended)
	}()

	return nil
}

// socketMount is a small volume in memory that belongs to the user. It has no name, so Docker removes it together with
// the last container that has it.
func socketMount(user string) string {
	uid, gid, _ := strings.Cut(user, ":")

	return "type=volume,dst=" + proxyDir + ",volume-opt=type=tmpfs,volume-opt=device=tmpfs," +
		`"volume-opt=o=size=64k,nr_inodes=16,mode=700,uid=` + uid + ",gid=" + gid + `,nosuid,nodev,noexec"`
}

// readLine takes in a line that the proxy printed.
func (p *proxy) readLine(line []byte) error {
	var message struct {
		Ready   bool   `json:"ready"`
		Refused string `json:"refused"`
		More    bool   `json:"more"`
	}

	if err := json.Unmarshal(line, &message); err != nil {
		return nil //nolint:nilerr // without the first message, starting fails
	}

	switch {
	case message.Ready:
		p.setReady()
	case message.More:
		p.more = true
	default:
		p.refused = append(p.refused, message.Refused)
	}

	return nil
}

// options returns the options for the container of the agent.
func (p *proxy) options() []string {
	// A socket can be used on a mount that is only readable, and the agent can leave nothing there.
	options := []string{"--volumes-from", p.name + ":ro"}

	// Some programs know only one spelling. The empty ones replace those that Docker takes from the user's settings,
	// which can hold a password.
	for _, name := range proxyVariables {
		setting := name + "=http://127.0.0.1:" + proxyPort
		options = append(options, "--env", setting, "--env", strings.ToLower(name)+setting[len(name):])
	}

	for _, name := range []string{"NO_PROXY", "FTP_PROXY"} {
		options = append(options, "--env", name+"=", "--env", strings.ToLower(name)+"=")
	}

	return options
}

// forwarded returns a command that runs the given one with the proxy on its loopback address.
func (p *proxy) forwarded(command []string) []string {
	return append(node(forwardProgram, proxyPort, proxySocket), command...)
}

// guard calls run with a context that ends when the proxy does. That is then the reason why run failed.
func (p *proxy) guard(ctx context.Context, run func(context.Context) error) error {
	guarded, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		select {
		case <-p.ended:
			cancel()
		case <-guarded.Done():
		}
	}()

	err := run(guarded)

	if ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.As(err, new(*ExitError))) {
		select {
		case <-p.ended:
			return p.failure("stopped during the run")
		default:
		}
	}

	return err
}

func (p *proxy) failure(what string) error {
	return fmt.Errorf("the proxy that connects an agent to its model %s; try again: %s", what,
		agent.ExcerptEnd(p.stderr.String()))
}

// stopProxy stops and removes the proxy.
func (r *Runner) stopProxy(ctx context.Context, p *proxy) {
	_ = p.stdin.Close() // fails when the proxy has already ended
	r.remove(ctx, p.name)

	select {
	case <-p.ended:
	case <-time.After(interruptGrace):
		_ = p.client.Process.Kill()
		<-p.ended
	}
}

// refusals are the refused hosts that the user was told about.
type refusals struct {
	mu    sync.Mutex
	hosts []string
}

// add returns those of the hosts that are new.
func (r *refusals) add(hosts []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	added := slices.DeleteFunc(slices.Clone(hosts), func(host string) bool { return slices.Contains(r.hosts, host) })
	r.hosts = append(r.hosts, added...)

	return added
}

// reportRefused tells the user which hosts the agent did not reach, once for each host. The agent chose these texts.
func (r *Runner) reportRefused(p *proxy, task Task) {
	hosts := make([]string, len(p.refused))
	for i, host := range p.refused {
		for _, secret := range task.secrets() {
			// Programs write the name of a host in lower case.
			host = regexp.MustCompile("(?i)"+regexp.QuoteMeta(secret)).ReplaceAllLiteralString(host, removed)
		}

		// Cut only now, because a part of a credential would not be recognised.
		hosts[i] = agent.Excerpt(host)
	}

	hosts = r.refused.add(hosts)
	if p.more {
		hosts = append(hosts, "other hosts")
	}

	if len(hosts) == 0 {
		return
	}

	r.Report("Blocked an agent's connection to %s. Agents can reach only %s.", strings.Join(hosts, ", "),
		strings.Join(task.Hosts, " and "))
}
