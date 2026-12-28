package update

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Ch00k/lgta/internal/filelock"
	"github.com/Ch00k/lgta/internal/update/releasetest"
)

// program returns a script that says that it is this version of lgta.
func program(version string) []byte {
	return []byte("#!/bin/sh\necho lgta " + version + "\n")
}

// install puts version v0.2.0 into a directory of its own and returns the updater of that lgta.
func install(t *testing.T, server *releasetest.Server) *Updater {
	t.Helper()

	path := filepath.Join(t.TempDir(), "lgta")
	if err := os.WriteFile(path, program("v0.2.0"), 0o700); err != nil { //nolint:gosec // it has to run
		t.Fatal(err)
	}

	return &Updater{
		version: "v0.2.0",
		path:    path,
		system:  runtime.GOOS + "_" + runtime.GOARCH,
		address: server.Address,
		key:     server.Key,
		client:  newClient(),
	}
}

// update looks for a newer release and installs it if there is one.
func update(t *testing.T, u *Updater) (string, error) {
	t.Helper()

	release, err := u.Newer(t.Context())
	if err != nil || release == nil {
		return "", err
	}

	return u.Install(t.Context(), release, func(string) {})
}

// checkInstalled checks which program is installed, and that nothing else is left in its directory.
func checkInstalled(t *testing.T, u *Updater, want []byte) {
	t.Helper()

	got, err := os.ReadFile(u.path)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("got the program %q, %v; want %q", got, err, want)
	}

	entries, err := os.ReadDir(filepath.Dir(u.path))
	if err != nil || len(entries) != 1 {
		t.Errorf("got %v, %v in the directory of lgta", entries, err)
	}
}

// checkError checks that an error has the text.
func checkError(t *testing.T, err error, want string) {
	t.Helper()

	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("got the error %v, want %q", err, want)
	}
}

// TestUpdate installs a newer release. The file keeps its permissions, the requests say nothing about the user, and what
// an update that was killed has left behind is gone.
func TestUpdate(t *testing.T) {
	server := releasetest.New(t)
	server.Publish("v0.10.0", program("v0.10.0"))

	u := install(t, server)
	if err := os.WriteFile(filepath.Join(filepath.Dir(u.path), ".lgta-update"), nil, 0o400); err != nil {
		t.Fatal(err)
	}

	if installed, err := update(t, u); err != nil || installed != "v0.10.0" {
		t.Fatalf("got %q, %v", installed, err)
	}

	checkInstalled(t, u, program("v0.10.0"))

	if info, err := os.Stat(u.path); err != nil || info.Mode() != 0o700 {
		t.Errorf("got %v, %v", info.Mode(), err)
	}

	for _, request := range server.Requests() {
		for name, values := range request.Header {
			switch name {
			case "Accept-Encoding", "Referer":
			case "User-Agent":
				if values[0] != "lgta" {
					t.Errorf("the server learns %s: %q", name, values)
				}
			default:
				t.Errorf("the server learns %s: %q", name, values)
			}
		}
	}
}

// TestNothingNewer checks that neither the same release nor an older one counts, also when the server has it as the
// newest.
func TestNothingNewer(t *testing.T) {
	for _, version := range []string{"v0.2.0", "v0.1.9"} {
		server := releasetest.New(t)
		server.Publish(version, program(version))

		u := install(t, server)
		if installed, err := update(t, u); err != nil || installed != "" {
			t.Errorf("%s: got %q, %v", version, installed, err)
		}

		checkInstalled(t, u, program("v0.2.0"))
	}
}

// TestRefused offers what must not be installed, and checks that lgta stays as it was.
func TestRefused(t *testing.T) {
	good := program("v0.3.0")
	system := runtime.GOOS + "_" + runtime.GOARCH
	name := "lgta_v0.3.0_" + system
	path := "/download/v0.3.0/" + name

	publishSums := func(server *releasetest.Server, sums string) {
		server.Publish("v0.3.0", good)
		server.PublishSums("v0.3.0", []byte(sums), server.Sign([]byte(sums)))
	}

	tests := map[string]struct {
		publish func(*releasetest.Server)
		want    string
	}{
		"no release": {func(*releasetest.Server) {}, "no release yet"},
		"signed with another key": {func(server *releasetest.Server) {
			sums := []byte(releasetest.Sum(name, good))
			server.PublishSums("v0.3.0", sums, releasetest.New(t).Sign(sums))
		}, "signature of the newest release is wrong"},
		"no signature": {func(server *releasetest.Server) {
			server.PublishSums("v0.3.0", []byte(releasetest.Sum(name, good)), nil)
		}, "signature of the newest release is wrong"},
		"an old release under a new version": {func(server *releasetest.Server) {
			sums := []byte(releasetest.Sum("lgta_v0.1.0_"+system, program("v0.1.0")))
			signature := server.Sign(sums)
			server.PublishSums("v0.3.0", bytes.ReplaceAll(sums, []byte("v0.1.0"), []byte("v0.3.0")), signature)
		}, "signature of the newest release is wrong"},
		"another program": {func(server *releasetest.Server) {
			server.Publish("v0.3.0", good)
			server.Handle(path, releasetest.Bytes(program("v0.3.0 ")))
		}, "is not the file that belongs to lgta v0.3.0"},
		"a program of another version": {func(server *releasetest.Server) {
			server.Publish("v0.3.0", program("v0.1.0"))
		}, `says that it is "v0.1.0"`},
		"a program that does not start": {func(server *releasetest.Server) {
			server.Publish("v0.3.0", []byte("#!/bin/sh\necho no such library >&2\nexit 1\n"))
		}, "v0.3.0 was not installed, because trying it failed: running "},
		"an interrupted download": {func(server *releasetest.Server) {
			server.Publish("v0.3.0", good)
			server.Handle(path, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "1000")
				_, _ = w.Write(good)
			})
		}, "unexpected EOF"},
		"no program for this system": {func(server *releasetest.Server) {
			server.PublishFor("plan9_mips", "v0.3.0", good)
		}, "lgta v0.3.0 is out, but not for this system (" + system + ")"},
		"too long a list": {func(server *releasetest.Server) {
			publishSums(server, strings.Repeat(releasetest.Sum(name, good), 1000))
		}, "larger than 65536 bytes"},
		"two versions": {func(server *releasetest.Server) {
			publishSums(server, releasetest.Sum(name, good)+releasetest.Sum("lgta_v0.4.0_"+system, good))
		}, "names two versions"},
		"only a prerelease": {func(server *releasetest.Server) {
			publishSums(server, releasetest.Sum("lgta_v0.3.0-rc.1_"+system, good))
		}, "names no version"},
		"a broken checksum": {func(server *releasetest.Server) {
			publishSums(server, "abc  "+name+"\n")
		}, "no usable checksum"},
		"a broken server": {func(server *releasetest.Server) {
			server.Handle("/latest/download/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadGateway)
			})
		}, "status 502"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := releasetest.New(t)
			test.publish(server)

			u := install(t, server)
			_, err := update(t, u)
			checkError(t, err, test.want)

			checkInstalled(t, u, program("v0.2.0"))
		})
	}
}

// TestOtherFiles checks that a release can also have packages, whose names are up to the tool that builds them.
func TestOtherFiles(t *testing.T) {
	name := "lgta_v0.3.0_" + runtime.GOOS + "_" + runtime.GOARCH
	server := releasetest.New(t)
	server.Publish("v0.3.0", program("v0.3.0"))

	sums := []byte(releasetest.Sum("lgta_0.3.0_amd64.deb", nil) + releasetest.Sum(name, program("v0.3.0")) +
		releasetest.Sum("completions.tar.gz", nil))
	server.PublishSums("v0.3.0", sums, server.Sign(sums))

	if installed, err := update(t, install(t, server)); err != nil || installed != "v0.3.0" {
		t.Errorf("got %q, %v", installed, err)
	}
}

// TestInstalledSince checks what happens when the file is no longer that of the running lgta, as after another
// update.
func TestInstalledSince(t *testing.T) {
	server := releasetest.New(t)
	server.Publish("v0.3.0", program("v0.3.0"))

	for _, test := range []struct{ since, installed, wantError string }{
		{since: "v0.4.0", installed: "v0.4.0"},
		{since: "v0.3.0", installed: "v0.3.0"},
		{since: "v0.2.1", installed: "v0.3.0"},
		{since: "v0.3.0-4-g1234567", wantError: "is a development build (v0.3.0-4-g1234567)"},
	} {
		u := install(t, server)
		if err := os.WriteFile(u.path, program(test.since), 0o700); err != nil { //nolint:gosec // it has to run
			t.Fatal(err)
		}

		installed, err := update(t, u)
		if installed != test.installed {
			t.Errorf("%s: got %q", test.since, installed)
		}

		if test.wantError != "" {
			checkError(t, err, test.wantError)
			checkInstalled(t, u, program(test.since))
		} else if err != nil {
			t.Errorf("%s: %v", test.since, err)
		} else {
			checkInstalled(t, u, program(test.installed))
		}
	}
}

// TestNotWritable checks that the user learns how to update an lgta in a directory of somebody else.
func TestNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write everywhere")
	}

	server := releasetest.New(t)
	server.Publish("v0.3.0", program("v0.3.0"))
	u := install(t, server)
	dir := filepath.Dir(u.path)

	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // a directory needs the permission to enter it
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // as above

	_, err := update(t, u)
	checkError(t, err, "you may not write to "+dir+"; to update lgta, run: sudo "+u.path+" update")
	checkInstalled(t, u, program("v0.2.0"))
}

// TestOwner checks that the new file still belongs to the owner and the group of the old one. Without root, it can only
// give the file to another group of the user.
func TestOwner(t *testing.T) {
	uid, gid := os.Geteuid(), -1

	if uid == 0 {
		uid, gid = 1, 1
	} else {
		groups, err := os.Getgroups()
		if err != nil {
			t.Fatal(err)
		}

		for _, group := range groups {
			if group != os.Getegid() {
				gid = group
			}
		}

		if gid == -1 {
			t.Skip("the user has only one group")
		}
	}

	server := releasetest.New(t)
	server.Publish("v0.3.0", program("v0.3.0"))
	u := install(t, server)

	if err := os.Chown(u.path, uid, gid); err != nil {
		t.Fatal(err)
	}

	if _, err := update(t, u); err != nil {
		t.Fatal(err)
	}

	checkInstalled(t, u, program("v0.3.0"))

	info, err := os.Stat(u.path)
	if err != nil {
		t.Fatal(err)
	}

	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != uid || int(owner.Gid) != gid {
		t.Errorf("got %+v, want user %d and group %d", owner, uid, gid)
	}
}

// TestTwoUpdates starts an update while another one runs. It waits, and then finds the release installed.
func TestTwoUpdates(t *testing.T) {
	server := releasetest.New(t)
	server.Publish("v0.3.0", program("v0.3.0"))
	u := install(t, server)

	unlock, err := filelock.Lock(t.Context(), filepath.Dir(u.path), nil)
	if err != nil {
		t.Fatal(err)
	}

	release, err := u.Newer(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	var progress []string

	installed, err := u.Install(t.Context(), release, func(line string) {
		progress = append(progress, line)

		if err := os.WriteFile(u.path, program("v0.3.0"), 0o700); err != nil { //nolint:gosec // it has to run
			t.Error(err)
		}

		unlock()
	})
	if err != nil || installed != "v0.3.0" {
		t.Errorf("got %q, %v", installed, err)
	}

	if len(progress) != 1 || progress[0] != "Waiting for another update to finish." {
		t.Errorf("got the progress %q", progress)
	}
}

// TestCancelled interrupts an update in the middle of the download.
func TestCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	server := releasetest.New(t)
	server.Publish("v0.3.0", program("v0.3.0"))
	server.Handle("/download/v0.3.0/lgta_v0.3.0_"+runtime.GOOS+"_"+runtime.GOARCH,
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("#!"))
			_ = http.NewResponseController(w).Flush()

			cancel()
			<-r.Context().Done()
		})

	u := install(t, server)

	release, err := u.Newer(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := u.Install(ctx, release, func(string) {}); err == nil || ctx.Err() == nil {
		t.Errorf("got the error %v", err)
	}

	checkInstalled(t, u, program("v0.2.0"))
}

// TestTimeLimit checks that a server that does not answer is given up.
func TestTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &Updater{address: "https://example.com", client: &http.Client{Transport: silence{}}}

		started := time.Now()
		_, err := u.Newer(t.Context())
		checkError(t, err, "downloading https://example.com/latest/download/checksums.txt: it took longer than 30s; ")

		if waited := time.Since(started); waited != sumsTime {
			t.Errorf("waited %s", waited)
		}
	})
}

// TestNoConnection checks that a time limit of the network counts as a failure while the download still has time.
func TestNoConnection(t *testing.T) {
	u := &Updater{address: "https://example.com", client: &http.Client{Transport: unreachable{}}}

	_, err := u.Newer(t.Context())
	checkError(t, err, "checksums.txt: dial tcp: "+context.DeadlineExceeded.Error()+"; nothing was changed")
}

// unreachable is a server that does not accept a connection in time.
type unreachable struct{}

func (unreachable) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
}

// TestSlowProgram checks that the error of a program that is stopped says why.
func TestSlowProgram(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lgta")
	script := []byte("#!/bin/sh\nexec sleep 60\n")
	if err := os.WriteFile(path, script, 0o700); err != nil { //nolint:gosec // it has to run
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if _, err := versionOf(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got the error %v", err)
	}
}

// silence is a server that does not answer.
type silence struct{}

func (silence) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// TestRedirects checks that a redirect cannot lead away from HTTPS, and that they end.
func TestRedirects(t *testing.T) {
	target := ""
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}))
	t.Cleanup(server.Close)

	plain := releasetest.New(t)
	plain.Publish("v0.3.0", program("v0.3.0"))

	u := install(t, plain)
	u.address = server.URL
	u.client.Transport = server.Client().Transport

	target = plain.Address + "/latest/download/checksums.txt"
	_, err := update(t, u)
	checkError(t, err, "the redirect is not to https")

	target = server.URL
	_, err = update(t, u)
	checkError(t, err, "too many redirects")

	if requests := plain.Requests(); len(requests) != 0 {
		t.Errorf("got %d requests without HTTPS", len(requests))
	}
}

// TestCannotUpdate checks what an lgta says that cannot replace itself.
func TestCannotUpdate(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))

	for _, test := range []struct{ path, version, key, want string }{
		{"/opt/homebrew/Cellar/lgta/0.2.0/bin/lgta", "v0.2.0", key, "run: brew upgrade lgta"},
		{"/usr/local/lib/node_modules/lgta/bin/lgta", "v0.2.0", key, "run: npm install -g lgta@latest"},
		{"/usr/bin/lgta", "v0.2.0", key, "use the package manager that installed it"},
		{"/home/ada/bin/lgta", "v0.2.0-3-g1234567", key, "is a development build (v0.2.0-3-g1234567)"},
		{"/home/ada/bin/lgta", "v0.2.0-dirty", key, "is a development build (v0.2.0-dirty)"},
		{"/home/ada/bin/lgta", "1234567", key, "is a development build (1234567)"},
		{"/home/ada/bin/lgta", "v1234567", key, "is a development build (v1234567)"},
		{"/home/ada/bin/lgta", "", key, "is a development build (without a version)"},
		{"/home/ada/bin/lgta", "v0.2.0", "", "built with a broken key"},
		{"/home/ada/bin/lgta", "v0.2.0", key[:20], "built with a broken key"},
	} {
		t.Run(test.want, func(t *testing.T) {
			useKey(t, test.key)

			_, err := newUpdater(test.version, test.path)
			checkError(t, err, test.want)
		})
	}

	useKey(t, key)

	for _, path := range []string{"/usr/local/bin/lgta", "/home/ada/bin/lgta"} {
		if u, err := newUpdater("v0.2.0", path); err != nil || u.Path() != path {
			t.Errorf("%s: got %v", path, err)
		}
	}
}

// useKey sets the key that the linker sets otherwise.
func useKey(t *testing.T, key string) {
	t.Helper()

	before := publicKey
	publicKey = key

	t.Cleanup(func() { publicKey = before })
}
