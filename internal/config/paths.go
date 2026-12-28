package config

import (
	"fmt"
	"os"
	"path/filepath"
)

// Dir returns the directory of the profiles. It may not exist yet.
func Dir() (string, error) {
	return userDir("XDG_CONFIG_HOME", ".config")
}

// CacheDir returns the directory for clones and for the files of a running review. It may not exist yet.
func CacheDir() (string, error) {
	return userDir("XDG_CACHE_HOME", ".cache")
}

// DataDir returns the directory for what has to last, such as logins. It may not exist yet.
func DataDir() (string, error) {
	return userDir("XDG_DATA_HOME", ".local/share")
}

// StateDir returns the directory for the log. It may not exist yet.
func StateDir() (string, error) {
	return userDir("XDG_STATE_HOME", ".local/state")
}

// AuthDir returns the directory for tokens, API keys and logins. It may not exist yet.
func AuthDir() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "auth"), nil
}

// userDir returns lgta's directory below the one that the variable names, or below the fallback in the home
// directory. A relative path in the variable is ignored, as the XDG specification asks.
func userDir(variable, fallback string) (string, error) {
	base := os.Getenv(variable)
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("finding your home directory: %w; set %s", err, variable)
		}

		base = filepath.Join(home, fallback)
	}

	return filepath.Join(base, "lgta"), nil
}
