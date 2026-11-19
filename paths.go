package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	defaultListenAddr       = "127.0.0.1:18991"
	defaultLaunchAgentLabel = "dev.agy-acc.daemon"
)

// resolveUserHome returns the primary user home directory, honoring AGY_ACC_HOME for testing/overrides.
func resolveUserHome() string {
	if env := strings.TrimSpace(os.Getenv("AGY_ACC_HOME")); env != "" {
		return filepath.Clean(env)
	}
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		return filepath.Clean(h)
	}
	if env := strings.TrimSpace(os.Getenv("HOME")); env != "" {
		return filepath.Clean(env)
	}
	return ""
}

func resolveDataDir() string {
	if env := strings.TrimSpace(os.Getenv("AGY_ACC_DATA_DIR")); env != "" {
		return filepath.Clean(env)
	}
	return filepath.Join(resolveUserHome(), ".gemini", "agy-acc")
}

func resolveSlotsFile() string {
	return filepath.Join(resolveDataDir(), "slots.json")
}

func resolveDaemonLogPath() string {
	return filepath.Join(resolveDataDir(), "daemon.log")
}

func resolveLocalBinDir() string {
	if env := strings.TrimSpace(os.Getenv("AGY_ACC_BIN_DIR")); env != "" {
		return filepath.Clean(env)
	}
	return filepath.Join(resolveUserHome(), ".local", "bin")
}

func resolveListenAddr() string {
	if env := strings.TrimSpace(os.Getenv("AGY_ACC_ADDR")); env != "" {
		return env
	}
	return defaultListenAddr
}

func resolveDaemonBaseURL() string {
	addr := resolveListenAddr()
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	return "http://" + addr
}

// resolveAgyBinary discovers the official Antigravity CLI (`agy`) binary.
func resolveAgyBinary() string {
	if env := strings.TrimSpace(os.Getenv("AGY_BIN")); env != "" {
		return filepath.Clean(env)
	}
	candidates := []string{
		filepath.Join(resolveLocalBinDir(), "agy"),
		"/opt/homebrew/bin/agy",
		"/usr/local/bin/agy",
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	if p, err := exec.LookPath("agy"); err == nil && strings.TrimSpace(p) != "" {
		return p
	}
	return filepath.Join(resolveLocalBinDir(), "agy")
}

// resolveRexBinary discovers the optional Rex terminal CLI binary. Returns "" if Rex is not installed.
func resolveRexBinary() string {
	if env := strings.TrimSpace(os.Getenv("REX_BIN")); env != "" {
		if st, err := os.Stat(env); err == nil && !st.IsDir() {
			return filepath.Clean(env)
		}
		return ""
	}
	if p, err := exec.LookPath("rex"); err == nil && strings.TrimSpace(p) != "" {
		return p
	}
	appPath := filepath.Join(
		resolveUserHome(),
		"Library", "Application Support", "com.superlogical.rex",
		"RexServer", "Versions", "Current", "Rex Server.app", "Contents", "MacOS", "rex",
	)
	if st, err := os.Stat(appPath); err == nil && !st.IsDir() {
		return appPath
	}
	return ""
}

func resolveLaunchAgentPlistPath() string {
	return filepath.Join(resolveUserHome(), "Library", "LaunchAgents", defaultLaunchAgentLabel+".plist")
}
