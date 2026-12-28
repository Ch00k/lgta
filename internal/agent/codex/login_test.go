package codex

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
	"github.com/Ch00k/lgta/internal/review"
)

// authJSON is a made-up auth.json. The generation is in every token, so that renewed ones differ.
func authJSON(generation, account string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"generation":"` + generation +
		`","https://api.openai.com/auth":{"chatgpt_account_id":"` + account + `","user_id":"u"}}`))

	return `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"session":{"id":"s"},"last_refresh":"2026-12-24T10:00:0` +
		generation + `Z","tokens":{"id_token":"e30.` + payload + `.c2ln","access_token":"access-` + generation +
		`.` + payload + `.c2ln","refresh_token":"refresh-` + generation + `-of-a-login","login_owner_id":"o","account_id":"` + account + `"}}`
}

func newCredentials(t *testing.T, generation string) *credentials {
	t.Helper()

	c, err := parseCredentials([]byte(authJSON(generation, "a")))
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// signInCommand is what errors tell the user to run.
const signInCommand = "lgta login codex --profile work"

// newLogin returns a login of generation 1.
func newLogin(t *testing.T) *Login {
	t.Helper()

	login := NewLogin(filepath.Join(t.TempDir(), "codex"), signInCommand)
	if err := os.Mkdir(login.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	write(t, login.keptPath(), authJSON("1", "a"))

	return login
}

func write(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil { //nolint:gosec // the test's own directories
		t.Fatal(err)
	}
}

// checkKept checks that the login is this generation of the account that newLogin has, that only the user can read it,
// and that no copy is left.
func checkKept(t *testing.T, login *Login, generation string) {
	t.Helper()

	kept, err := login.read()
	if err != nil {
		t.Fatal(err)
	}

	if want := newCredentials(t, generation); string(kept.document()) != string(want.document()) {
		t.Errorf("got login %s, want %s", kept.document(), want.document())
	}

	info, err := os.Stat(login.keptPath())
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode() != 0o600 {
		t.Errorf("the login has mode %s", info.Mode())
	}

	entries, err := os.ReadDir(login.dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if !slices.Contains([]string{"auth.json", "lock"}, entry.Name()) {
			t.Errorf("%s is left behind", entry.Name())
		}
	}
}

// useLogin borrows the login once and calls during with the directory of the copy.
func useLogin(t *testing.T, login *Login, runner *replay, during func(home string)) {
	t.Helper()

	if err := login.lend(t.Context(), runner, func(a access) error {
		during(a.mounts[0].Source)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRenewedLoginIsKept replaces the login during a run, the way Codex does, and checks that it is kept however the
// run ends.
func TestRenewedLoginIsKept(t *testing.T) {
	for name, test := range map[string]struct {
		output string
		err    error
	}{
		"answered":  {string(testdata(t, "review")), nil},
		"failed":    {"", &container.ExitError{Code: 1}},
		"cancelled": {"", context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			runner := &replay{output: map[string][]byte{"exec": []byte(test.output)}, err: test.err}
			runner.onRun = func(home string) {
				content, err := os.ReadFile(filepath.Join(home, "auth.json")) //nolint:gosec // the copy
				if err != nil ||
					!strings.Contains(string(content), "refresh-1") {
					t.Errorf("the run got the login %s, %v", content, err)
				}

				write(t, filepath.Join(home, ".auth-new"), authJSON("2", "a"))

				if err := os.Rename(filepath.Join(home, ".auth-new"), filepath.Join(home, "auth.json")); err != nil {
					t.Error(err)
				}
			}

			c := newCodex(t, runner, agent.AuthSubscription)
			if _, err := c.Run(t.Context(), reviewTask()); (err != nil) != (test.err != nil) {
				t.Errorf("got %v", err)
			}

			checkKept(t, c.options.Login, "2")

			if len(runner.reports) != 0 {
				t.Errorf("got reports %q", runner.reports)
			}
		})
	}
}

// TestHostileCopy leaves in the copy what an agent could write there when the reviewed code misleads it, and checks that
// the login stays as it was and that the copy is gone.
func TestHostileCopy(t *testing.T) {
	later, foreign := authJSON("2", "a"), authJSON("2", "b")
	laterTokens := newCredentials(t, "2")

	foreignTokens, err := parseCredentials([]byte(foreign))
	if err != nil {
		t.Fatal(err)
	}

	replaced := func(content string) func(t *testing.T, path string) {
		return func(t *testing.T, path string) {
			t.Helper()
			write(t, path, content)
		}
	}

	removed := func(create func(path string) error) func(t *testing.T, path string) {
		return func(t *testing.T, path string) {
			t.Helper()

			if err := errors.Join(os.Remove(path), create(path)); err != nil {
				t.Fatal(err)
			}
		}
	}

	outside := filepath.Join(t.TempDir(), "outside")
	write(t, outside, later)

	tests := []struct {
		name   string
		change func(t *testing.T, path string)
		want   string // in the report; empty when there is none
	}{
		{"nothing changed", func(*testing.T, string) {}, ""},
		{"removed", removed(func(string) error { return nil }), ""},
		{"empty", replaced(""), "not in the expected format"},
		{"cut off", replaced(later[:len(later)-5]), "not in the expected format"},
		{"another type", replaced("[]"), "not in the expected format"},
		{"too large", replaced(later + strings.Repeat(" ", maxAuthFile)), "too large"},
		{"another account", replaced(foreign), "another account"},
		{"another account's tokens", replaced(strings.Replace(foreign, `:"b"`, `:"a"`, 1)), "another account"},
		{"another account's access token", replaced(strings.Replace(
			later, laterTokens.token("access_token"), foreignTokens.token("access_token"), 1,
		)), "another account"},
		{"an access token of nobody", replaced(strings.Replace(
			later, laterTokens.token("access_token"), "access-2", 1,
		)), "another account"},
		{"an API key", replaced(`{"auth_mode":"apikey","OPENAI_API_KEY":"k"}`), "no ChatGPT login"},
		{"no account", replaced(strings.Replace(later, `"account_id":"a"`, `"other":""`, 1)), "another account"},
		{"empty token", replaced(strings.Replace(later, "refresh-2-of-a-login", "", 1)), "refresh_token is missing"},
		{
			"token of another type",
			replaced(strings.Replace(later, `"`+laterTokens.token("access_token")+`"`, "5", 1)),
			"access_token is missing",
		},
		{"damaged token", replaced(strings.Replace(later, "e30.", "e30.!", 1)), "id_token is damaged"},
		{"wrong time", replaced(strings.Replace(later, "2026-12-24T", "", 1)), "last_refresh is not a time"},
		{"a link", removed(func(path string) error { return os.Symlink(outside, path) }), "it is a link"},
		{"a directory", removed(func(path string) error { return os.Mkdir(path, 0o700) }), "it is not a file"},
		{"a pipe", removed(func(path string) error { return syscall.Mkfifo(path, 0o600) }), "it is not a file"},
		{"a locked directory", func(t *testing.T, path string) {
			t.Helper()

			locked := filepath.Join(filepath.Dir(path), "locked")
			if err := errors.Join(os.MkdirAll(filepath.Join(locked, "inner"), 0o700), os.Chmod(locked, 0)); err != nil {
				t.Fatal(err)
			}
		}, ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			login, runner := newLogin(t), &replay{}

			useLogin(t, login, runner, func(home string) { test.change(t, filepath.Join(home, "auth.json")) })
			checkKept(t, login, "1")

			if all := strings.Join(
				runner.reports,
				"\n",
			); (all != "") != (test.want != "") ||
				!strings.Contains(all, test.want) {
				t.Errorf("got reports %q, want %q", all, test.want)
			}
		})
	}
}

func distinct(texts []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(texts)))
}

// TestRenewedTokensAreHidden renews the login during a run and checks that the output may repeat neither the tokens it
// started with nor the ones that Codex wrote, also after the agent removes them from the copy, and that a short planted
// one cannot garble the answer.
func TestRenewedTokensAreHidden(t *testing.T) {
	login := newLogin(t)
	first, second := newCredentials(t, "1").secrets(), newCredentials(t, "2").secrets()

	if err := login.lend(t.Context(), &replay{}, func(a access) error {
		copied := filepath.Join(login.copyDir(), "auth.json")

		for _, step := range []struct {
			content string
			want    []string
		}{
			{"", first},
			{strings.Replace(authJSON("2", "a"), second[2], "e", 1), slices.Concat(first, second[:2])},
			{authJSON("2", "a"), slices.Concat(first, second)},
			{"{", slices.Concat(first, second)},
		} {
			write(t, copied, step.content)

			if got := distinct(a.hidden()); !slices.Equal(got, distinct(step.want)) {
				t.Errorf("with the login %s: got %q, want %q", step.content, got, step.want)
			}
		}

		// Made-up logins cannot push out the current one.
		for i := range maxSecrets {
			write(t, copied, authJSON(strconv.Itoa(i%10), strconv.Itoa(i)))
			a.hidden()
		}

		write(t, copied, authJSON("3", "a"))

		for _, secret := range newCredentials(t, "3").secrets() {
			if !slices.Contains(a.hidden(), secret) {
				t.Errorf("%q is not hidden after many others", secret)
			}
		}

		return os.Remove(copied)
	}); err != nil {
		t.Fatal(err)
	}
}

// TestOnlyTokensAreTaken checks that a copy cannot change where Codex sends the tokens or how it signs in.
func TestOnlyTokensAreTaken(t *testing.T) {
	login := newLogin(t)
	planted := strings.NewReplacer(
		`"OPENAI_API_KEY":null`, `"OPENAI_API_KEY":"planted"`,
		`"auth_mode":"chatgpt"`, `"auth_mode":"apikey","bedrock_api_key":{}`,
		`"login_owner_id":"o"`, `"login_owner_id":"o","oauth_provenance":{"issuer":"https://evil.example"}`,
	).Replace(authJSON("2", "a"))

	useLogin(t, login, &replay{}, func(home string) { write(t, filepath.Join(home, "auth.json"), planted) })
	checkKept(t, login, "2")
}

// TestInterruptedRunIsFinished starts a run after lgta was killed during another one, which had renewed the login,
// and checks that the container is stopped before the login is taken from the copy.
func TestInterruptedRunIsFinished(t *testing.T) {
	login := newLogin(t)
	if err := os.Mkdir(login.copyDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(login.copyDir(), "auth.json"), authJSON("2", "a"))

	runner := &replay{}

	useLogin(t, login, runner, func(home string) {
		content, err := os.ReadFile(filepath.Join(home, "auth.json")) //nolint:gosec // the copy
		if err != nil || !strings.Contains(string(content), "refresh-2") {
			t.Errorf("the run got the login %s, %v", content, err)
		}
	})

	checkKept(t, login, "2")

	// Before this run and after it.
	if want := []string{login.mark(), login.mark()}; !slices.Equal(runner.removed, want) {
		t.Errorf("stopped the containers %q, want %q", runner.removed, want)
	}
}

// TestContainerIsLeftBehind checks that the copy stays while its container may still run, so that a login which Codex
// renews later is not lost, and that the next run takes it.
func TestContainerIsLeftBehind(t *testing.T) {
	login := newLogin(t)
	stuck := &replay{removeErr: errors.New("could not remove a container")}

	useLogin(t, login, stuck, func(string) {})

	if len(stuck.reports) != 1 || stuck.reports[0] != "could not remove a container" {
		t.Errorf("got reports %q", stuck.reports)
	}

	write(t, filepath.Join(login.copyDir(), "auth.json"), authJSON("2", "a"))

	if err := login.lend(t.Context(), stuck, func(access) error {
		t.Error("two containers have the login")
		return nil
	}); err == nil {
		t.Error("a run started while the container before may still run")
	}

	useLogin(t, login, &replay{}, func(string) {})
	checkKept(t, login, "2")
}

// TestRunsTakeTurns starts several runs with the same login, as separate processes would, and checks that they do not
// overlap, that each gets the login the one before renewed, and that waiting does not count towards the time limit.
func TestRunsTakeTurns(t *testing.T) {
	const runs = 4

	var (
		login = newLogin(t)
		group sync.WaitGroup
		mutex sync.Mutex // the runs take turns, but the race detector cannot know
		count int
	)

	for range runs {
		group.Go(func() {
			runner := &replay{output: map[string][]byte{"exec": testdata(t, "review")}}
			runner.onRun = func(home string) {
				if !mutex.TryLock() {
					t.Error("two runs have the login")
					return
				}
				defer mutex.Unlock()

				count++

				time.Sleep(50 * time.Millisecond)

				path := filepath.Join(home, "auth.json")

				content, err := os.ReadFile(path) //nolint:gosec // the copy
				if want := newCredentials(
					t,
					strconv.Itoa(count),
				).document(); err != nil ||
					string(content) != string(want) {
					t.Errorf("run %d got the login %s, %v", count, content, err)
				}

				write(t, path, authJSON(strconv.Itoa(count+1), "a"))
			}

			c, err := New(runner, Options{Auth: agent.AuthSubscription, Login: NewLogin(login.dir, signInCommand)})
			if err != nil {
				t.Error(err)
				return
			}

			if _, err := c.Run(t.Context(), reviewTask()); err != nil {
				t.Error(err)
			}

			if left := time.Until(runner.deadlines[0]); left < reviewTask().Timeout-time.Second/2 {
				t.Errorf("the run had only %s", left)
			}
		})
	}

	group.Wait()
	checkKept(t, login, "5")
}

// TestTwoLogins checks that a run on one login neither waits for a run on another, nor stops its container.
func TestTwoLogins(t *testing.T) {
	first, second := newLogin(t), newLogin(t)
	outer, inner := &replay{}, &replay{}

	useLogin(t, first, outer, func(string) {
		useLogin(t, second, inner, func(home string) {
			write(t, filepath.Join(home, "auth.json"), authJSON("2", "a"))
		})
	})

	checkKept(t, first, "1")
	checkKept(t, second, "2")

	if slices.Contains(inner.removed, first.mark()) || slices.Contains(outer.removed, second.mark()) ||
		len(inner.reports)+len(outer.reports) > 0 {
		t.Errorf("stopped the containers %q and %q, reports %q and %q", inner.removed, outer.removed, inner.reports,
			outer.reports)
	}
}

// TestLimitsDuringRun asks for the limits of a plan while a long run has the login. The answer comes after it, because
// without one the plan could be used beyond the configured limit.
func TestLimitsDuringRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const takes = 20 * time.Minute

		login, begun := newLogin(t), time.Now()

		go func() {
			if err := login.lend(t.Context(), &replay{}, func(access) error {
				time.Sleep(takes)
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()

		time.Sleep(time.Second)

		runner := &replay{output: map[string][]byte{"app-server": testdata(t, "limits")}}

		c, err := New(runner, Options{Auth: agent.AuthSubscription, Login: login})
		if err != nil {
			t.Fatal(err)
		}

		limits, err := review.PlanLimits(t.Context(), c)
		if err != nil || len(limits) != 2 || time.Since(begun) < takes {
			t.Fatalf("got the limits %+v and %v after %s", limits, err, time.Since(begun))
		}

		if left := time.Until(runner.deadlines[0]); left != agent.LimitsTimeout {
			t.Errorf("Codex had %s to answer", left)
		}
	})
}

// TestWaitingEnds checks that a run that waits for the login tells the user, and stops waiting when it is cancelled.
func TestWaitingEnds(t *testing.T) {
	login := newLogin(t)

	useLogin(t, login, &replay{}, func(string) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		waiting := &replay{}

		c, err := New(waiting, Options{Auth: agent.AuthSubscription, Login: login})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := c.Run(ctx, reviewTask()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got %v", err)
		}

		if len(waiting.tasks) != 0 || len(waiting.reports) != 1 || !strings.Contains(waiting.reports[0], "Waiting") {
			t.Errorf("got %d tasks and reports %q", len(waiting.tasks), waiting.reports)
		}
	})

	checkKept(t, login, "1")
}

// signIn is the output of "codex login --device-auth", in colour.
const signIn = "\nWelcome to Codex\n1. Open this link\n   \x1b[94mhttps://auth.openai.com/codex/device\x1b[0m\n"

// TestSignIn signs in without an earlier login, over one of another account, and over a broken one.
func TestSignIn(t *testing.T) {
	for name, earlier := range map[string]string{
		"first": "", "another account": authJSON("1", "b"), "broken": "{",
	} {
		t.Run(name, func(t *testing.T) {
			login := NewLogin(filepath.Join(t.TempDir(), "not", "there", "yet"), signInCommand)

			if earlier != "" {
				login = newLogin(t)
				write(t, login.keptPath(), earlier)
			}

			runner := &replay{output: map[string][]byte{"login": []byte(signIn)}}
			runner.onRun = func(home string) {
				if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
					t.Errorf("the sign-in starts with %v, %v", entries, err)
				}

				write(t, filepath.Join(home, "auth.json"), authJSON("3", "a"))
			}

			var shown []string

			if err := login.SignIn(t.Context(), runner, func(line string) { shown = append(shown, line) }); err != nil {
				t.Fatal(err)
			}

			checkKept(t, login, "3")

			if text := strings.Join(shown, "\n"); !strings.Contains(text, "security settings of ChatGPT") ||
				!strings.Contains(text, "\n   https://auth.openai.com/codex/device") {
				t.Errorf("showed %q", text)
			}

			if command := strings.Join(
				runner.tasks[0].Command,
				" ",
			); !strings.HasPrefix(
				command,
				"codex login --device-auth ",
			) {
				t.Errorf("got command %s", command)
			}
		})
	}
}

// TestSignInFails checks that an earlier login stays when a sign-in does not give a new one.
func TestSignInFails(t *testing.T) {
	tests := []struct {
		name string
		left string // the login that the sign-in leaves behind
		err  error
		want string
	}{
		{"cancelled", authJSON("2", "a"), context.Canceled, "context canceled"},
		{
			"refused",
			"",
			&container.ExitError{Code: 1, Stderr: "Error logging in: device auth timed out after 15 minutes"},
			"the sign-in failed: Error logging in: device auth timed out",
		},
		{"no login", "", nil, "left no login behind"},
		{"unusable login", `{"OPENAI_API_KEY":"k"}`, nil, "no ChatGPT login"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			login, runner := newLogin(t), &replay{err: test.err}
			runner.onRun = func(home string) {
				if test.left != "" {
					write(t, filepath.Join(home, "auth.json"), test.left)
				}
			}

			err := login.SignIn(t.Context(), runner, func(string) {})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v, want %q", err, test.want)
			}

			checkKept(t, login, "1")
		})
	}
}
