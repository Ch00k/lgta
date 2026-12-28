package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// programVariable makes the test program run as lgta itself.
const programVariable = "LGTA_TEST_PROGRAM"

// TestMain keeps the tests away from the user's own files, also those tests that set nothing up themselves.
func TestMain(m *testing.M) {
	if os.Getenv(programVariable) != "" {
		os.Exit(Main(""))
	}

	home, err := os.MkdirTemp("", "lgta-cli")
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		if err := os.Setenv(name, filepath.Join(home, name)); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	}

	// An error message depends on whether Claude Code started lgta.
	if err := os.Unsetenv("CLAUDECODE"); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	code := m.Run()

	if err := os.RemoveAll(home); err != nil {
		fmt.Println(err)
		code = 1
	}

	os.Exit(code)
}
