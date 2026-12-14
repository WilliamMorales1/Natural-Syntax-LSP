package models

import (
	"os"
	"path/filepath"
	"runtime"
)

const appName = "natural-syntax-ls"

// ConfigDir holds user-edited files: lang/ scripts and models.json. XDG on macOS too, not ~/Library.
func ConfigDir() (string, error) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		d, err := os.UserConfigDir()
		return filepath.Join(d, appName), err
	}
	return xdgDir("XDG_CONFIG_HOME", ".config")
}

// DataDir holds downloaded files too large for the config dir: models/ and lib/. XDG on macOS too; %LOCALAPPDATA% on Windows so they do not roam.
func DataDir() (string, error) {
	switch runtime.GOOS {
	case "windows":
		d, err := os.UserCacheDir() // %LOCALAPPDATA%
		return filepath.Join(d, appName), err
	case "plan9":
		return ConfigDir()
	}
	return xdgDir("XDG_DATA_HOME", filepath.Join(".local", "share"))
}

func xdgDir(env, fallback string) (string, error) {
	// The XDG spec says to ignore relative paths.
	if d := os.Getenv(env); filepath.IsAbs(d) {
		return filepath.Join(d, appName), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, fallback, appName), nil
}
