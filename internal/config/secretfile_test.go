package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestSecretFile saves a secret in place of an empty file and reads it as a reviewer does. Another one does not replace it.
func TestSecretFile(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	_, file, err := Files{}.SecretFiles("deepseek", "key", "work")
	if err != nil {
		t.Fatal(err)
	}

	if file.Name != "work-deepseek-key" || file.Exists() {
		t.Errorf("got the name %q, or a file that is not there", file.Name)
	}

	if err := os.MkdirAll(filepath.Dir(file.Path()), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file.Path(), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := file.Save("first"); err != nil {
		t.Fatal(err)
	}

	if err := file.Save("second"); err == nil || !strings.Contains(err.Error(), "created in the meantime") {
		t.Errorf("over another secret: got error %v", err)
	}

	got, err := (&Reviewer{Name: "x", KeyFile: file.Name}).Credential(t.Context(), &SecretCommands{})
	if err != nil || got != "first" || !file.Exists() {
		t.Errorf("got %q and error %v", got, err)
	}

	for path, want := range map[string]os.FileMode{file.Path(): 0o600, filepath.Dir(file.Path()): os.ModeDir | 0o700} {
		if info, err := os.Stat(path); err != nil || info.Mode() != want {
			t.Errorf("%s: got %v and error %v, want the mode %v", path, info, err, want)
		}
	}

	if entries, err := os.ReadDir(filepath.Dir(file.Path())); err != nil || len(entries) != 1 {
		t.Errorf("got %v and error %v, want only the file", entries, err)
	}
}

// TestSecretFileFails checks that each failure says what to do, and that a secret in the place of the name is not shown.
func TestSecretFileFails(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)

	dir := filepath.Join(data, "lgta", "auth")
	if err := os.MkdirAll(filepath.Join(dir, "dir-token"), 0o700); err != nil {
		t.Fatal(err)
	}

	for name, content := range map[string]string{"empty-token": "\n", "open-token": "s3cret", "two-token": "s3cret s3cret"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Chmod(filepath.Join(dir, "open-token"), 0o640); err != nil { //nolint:gosec // what the test is about
		t.Fatal(err)
	}

	save := func(name string) string { return `run "lgta token ` + name + `"` }

	for name, want := range map[string][]string{
		"github-token": {filepath.Join(dir, "github-token") + " (forges.x.token_file) does not exist", save("github-token")},
		"empty-token":  {"is empty", save("empty-token")},
		"open-token":   {"is open to other users", "chmod 600"},
		"dir-token":    {"is not a file"},
		"two-token":    {"forges.x.token_file gives several words or lines"},
		"ghp_s3cret":   {"the file in " + dir + " that forges.x.token_file names does not exist; check the name", save("NAME")},
	} {
		value, err := (&Forge{Name: "x", TokenFile: name}).Token(t.Context())
		if value != "" || err == nil {
			t.Errorf("%s: got %q and error %v", name, value, err)
			continue
		}

		for _, text := range want {
			if !strings.Contains(err.Error(), text) {
				t.Errorf("%s: got %q, want %q in it", name, err, text)
			}
		}

		if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: the error shows a secret: %v", name, err)
		}
	}
}

// TestSecretFiles checks that a new secret never gets the file of another one, and that the newest comes first.
// Without the first, the others are still found. The names start with that of the profile.
func TestSecretFiles(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	var want []string

	for _, name := range []string{"my-work-github-token", "my-work-github-2-token", "my-work-github-3-token"} {
		used, free, err := Files{}.SecretFiles("github", "token", "My_Work")
		if err != nil || free.Name != name {
			t.Fatalf("got %q and error %v, want %q", free.Name, err, name)
		}

		var got []string
		for _, file := range used {
			got = append(got, file.Name)
		}

		if !slices.Equal(got, want) {
			t.Errorf("got the used files %q, want %q", got, want)
		}

		if err := free.Save("s3cret"); err != nil {
			t.Fatal(err)
		}

		saved := time.Now().Add(time.Duration(len(want)) * time.Hour)
		if err := os.Chtimes(free.Path(), saved, saved); err != nil {
			t.Fatal(err)
		}

		want = slices.Insert(want, 0, name)
	}

	first, _, err := Files{}.SecretFiles("github", "token", "My_Work")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(first[2].Path()); err != nil {
		t.Fatal(err)
	}

	if used, free, err := (Files{}).SecretFiles(
		"github",
		"token",
		"My_Work",
	); err != nil || len(used) != 2 ||
		free.Name != "my-work-github-token" {
		t.Errorf("got the used files %v, the free one %q and error %v", used, free.Name, err)
	}
}

// TestSecretFilesOfOthers checks that a file that a profile names is neither free nor offered, whether anything is in it
// or not, and that the files of other profiles are not offered.
func TestSecretFilesOfOthers(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	files := Files{All: []*Config{
		{
			Name:      "a",
			Reviewers: map[string]*Reviewer{"a": {TokenFile: "work-claude-token"}, "b": {KeyFile: "work-b-key"}},
		},
		{Name: "b", Forges: map[string]*Forge{"a": {TokenFile: "work-github-token"}}},
	}}

	check := func(state string) {
		t.Helper()

		for name, kind := range map[string]string{"claude": "token", "b": "key", "github": "token"} {
			saved, free, err := files.SecretFiles(name, kind, "work")
			if want := "work-" + name + "-2-" + kind; err != nil || len(saved) != 0 || free.Name != want {
				t.Errorf("%s: got %v, %+v and error %v, want %q", state, saved, free, err, want)
			}
		}
	}

	check("not saved yet")

	for name, kind := range map[string]string{"claude": "token", "b": "key", "github": "token"} {
		_, file, err := Files{}.SecretFiles(name, kind, "work")
		if err != nil {
			t.Fatal(err)
		}

		if err := file.Save("s3cret"); err != nil {
			t.Fatal(err)
		}
	}

	check("saved")

	saved, free, err := Files{}.SecretFiles("claude", "token", "personal")
	if err != nil || len(saved) != 0 || free.Name != "personal-claude-token" {
		t.Errorf("for another profile: got %v, %+v and error %v", saved, free, err)
	}
}
