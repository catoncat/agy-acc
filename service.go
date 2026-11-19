package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func renderLaunchAgentPlist(binPath, homeDir, dataDir, logPath, listenAddr string) string {
	pathEnv := strings.Join([]string{
		filepath.Join(homeDir, ".local", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	}, ":")
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>daemon</string>
		<string>--addr</string>
		<string>%s</string>
	</array>
	<key>WorkingDirectory</key>
	<string>%s</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>HOME</key>
		<string>%s</string>
		<key>AGY_ACC_DATA_DIR</key>
		<string>%s</string>
		<key>PATH</key>
		<string>%s</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, defaultLaunchAgentLabel, xmlEscape(binPath), xmlEscape(listenAddr), xmlEscape(dataDir), xmlEscape(homeDir), xmlEscape(dataDir), xmlEscape(pathEnv), xmlEscape(logPath), xmlEscape(logPath))
}

func xmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

func resolveSelfBinary() string {
	localBin := filepath.Join(resolveLocalBinDir(), "agy-acc")
	if st, err := os.Stat(localBin); err == nil && !st.IsDir() {
		return localBin
	}
	if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
		if realExe, rErr := filepath.EvalSymlinks(exe); rErr == nil {
			return realExe
		}
		return exe
	}
	return localBin
}

func launchdDomain() string {
	return fmt.Sprintf("gui/%d", os.Getuid())
}

func runLaunchctl(args ...string) (string, error) {
	out, err := exec.Command("/bin/launchctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func cmdService(args []string) int {
	if runtime.GOOS != "darwin" {
		fmt.Fprintln(os.Stderr, "agy-acc service manages macOS LaunchAgents; on other platforms run `agy-acc daemon` with your init manager.")
		return 1
	}
	if len(args) == 0 {
		fmt.Println("Usage: agy-acc service <install|uninstall|restart|status|logs>")
		return 1
	}

	sub := strings.ToLower(strings.TrimSpace(args[0]))
	plistPath := resolveLaunchAgentPlistPath()
	domain := launchdDomain()
	target := domain + "/" + defaultLaunchAgentLabel

	switch sub {
	case "install":
		homeDir := resolveUserHome()
		dataDir := resolveDataDir()
		logPath := resolveDaemonLogPath()
		binPath := resolveSelfBinary()
		addr := resolveListenAddr()

		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			fmt.Fprintf(os.Stderr, "Error creating data dir %s: %v\n", dataDir, err)
			return 1
		}
		if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "Error creating LaunchAgents dir: %v\n", err)
			return 1
		}

		plist := renderLaunchAgentPlist(binPath, homeDir, dataDir, logPath, addr)
		if err := writeFileIfChanged(plistPath, []byte(plist), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "Error writing plist %s: %v\n", plistPath, err)
			return 1
		}

		_, _ = runLaunchctl("bootout", target)
		_, _ = runLaunchctl("enable", target)
		if out, err := runLaunchctl("bootstrap", domain, plistPath); err != nil {
			fmt.Fprintf(os.Stderr, "Error loading LaunchAgent: %v (%s)\n", err, out)
			return 1
		}

		// Wait briefly for loopback healthz
		healthy := false
		for i := 0; i < 15; i++ {
			if checkDaemonHealth(1 * time.Second) {
				healthy = true
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		fmt.Printf("Installed & started LaunchAgent %s\n", defaultLaunchAgentLabel)
		fmt.Printf("  Plist:   %s\n", plistPath)
		fmt.Printf("  Binary:  %s\n", binPath)
		fmt.Printf("  Listen:  http://%s\n", addr)
		fmt.Printf("  Log:     %s\n", logPath)
		if healthy {
			fmt.Println("  Health:  OK")
		} else {
			fmt.Println("  Health:  starting (check `agy-acc service logs`)")
		}
		return 0

	case "uninstall":
		if out, err := runLaunchctl("bootout", target); err != nil {
			low := strings.ToLower(out)
			alreadyGone := strings.Contains(low, "could not find service") || strings.Contains(low, "no such process")
			if !alreadyGone {
				fmt.Fprintf(os.Stderr, "Error unloading LaunchAgent %s: %v (%s)\n", defaultLaunchAgentLabel, err, out)
				return 1
			}
		}
		if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "Error removing %s: %v\n", plistPath, err)
			return 1
		}
		fmt.Printf("Stopped and removed LaunchAgent %s (%s)\n", defaultLaunchAgentLabel, plistPath)
		return 0

	case "restart":
		_, _ = runLaunchctl("bootout", target)
		_, _ = runLaunchctl("enable", target)
		if _, err := os.Stat(plistPath); os.IsNotExist(err) {
			return cmdService([]string{"install"})
		}
		if out, err := runLaunchctl("bootstrap", domain, plistPath); err != nil {
			fmt.Fprintf(os.Stderr, "Error restarting LaunchAgent: %v (%s)\n", err, out)
			return 1
		}
		time.Sleep(400 * time.Millisecond)
		if checkDaemonHealth(2 * time.Second) {
			fmt.Printf("Restarted %s — listening on http://%s\n", defaultLaunchAgentLabel, resolveListenAddr())
		} else {
			fmt.Printf("Restarted %s (initializing...)\n", defaultLaunchAgentLabel)
		}
		return 0

	case "status":
		healthy := checkDaemonHealth(2 * time.Second)
		out, err := runLaunchctl("print", target)
		running := err == nil && strings.Contains(out, "state = running")
		fmt.Printf("LaunchAgent: %s\n", defaultLaunchAgentLabel)
		fmt.Printf("  Plist:   %s\n", plistPath)
		if running {
			fmt.Println("  State:   running")
		} else {
			fmt.Println("  State:   stopped / not loaded")
		}
		if healthy {
			fmt.Printf("  Health:  OK (http://%s/healthz)\n", resolveListenAddr())
		} else {
			fmt.Printf("  Health:  unreachable (http://%s/healthz)\n", resolveListenAddr())
		}
		if !running || !healthy {
			return 1
		}
		return 0

	case "logs":
		logPath := resolveDaemonLogPath()
		data, err := os.ReadFile(logPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "No daemon log at %s: %v\n", logPath, err)
			return 1
		}
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		if len(lines) > 40 {
			lines = lines[len(lines)-40:]
		}
		fmt.Println(strings.Join(lines, "\n"))
		return 0

	default:
		fmt.Fprintf(os.Stderr, "Unknown service action %q. Use: install | uninstall | restart | status | logs\n", sub)
		return 1
	}
}

func checkDaemonHealth(timeout time.Duration) bool {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(resolveDaemonBaseURL() + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "ok" | "warn" | "fail" | "fixed"
	Detail string `json:"detail"`
}

func cmdDoctor(args []string) int {
	fix := false
	asJSON := false
	for _, a := range args {
		switch a {
		case "--fix":
			fix = true
		case "--json":
			asJSON = true
		}
	}

	var checks []doctorCheck
	hasFailure := false
	addCheck := func(name, status, detail string) {
		if status == "fail" {
			hasFailure = true
		}
		checks = append(checks, doctorCheck{Name: name, Status: status, Detail: detail})
	}

	// 1. Check agy binary
	agyBin := resolveAgyBinary()
	if st, err := os.Stat(agyBin); err == nil && !st.IsDir() {
		addCheck("agy-binary", "ok", agyBin)
	} else {
		addCheck("agy-binary", "fail", fmt.Sprintf("not found at %s (install Antigravity CLI or set AGY_BIN)", agyBin))
	}

	// 2. Check local bin dir in PATH
	localBin := resolveLocalBinDir()
	pathList := filepath.SplitList(os.Getenv("PATH"))
	inPath := false
	for _, p := range pathList {
		if filepath.Clean(p) == filepath.Clean(localBin) {
			inPath = true
			break
		}
	}
	if inPath {
		addCheck("path", "ok", localBin+" is in PATH")
	} else {
		addCheck("path", "warn", fmt.Sprintf("%s is not in PATH (add `export PATH=\"$HOME/.local/bin:$PATH\"`)", localBin))
	}

	// 3. Check daemon health
	if checkDaemonHealth(2 * time.Second) {
		addCheck("daemon", "ok", "listening on "+resolveDaemonBaseURL())
	} else if fix && runtime.GOOS == "darwin" {
		plistPath := resolveLaunchAgentPlistPath()
		domain := launchdDomain()
		target := domain + "/" + defaultLaunchAgentLabel
		_, _ = runLaunchctl("bootout", target)
		_, _ = runLaunchctl("enable", target)
		if _, err := os.Stat(plistPath); os.IsNotExist(err) {
			homeDir := resolveUserHome()
			dataDir := resolveDataDir()
			_ = os.MkdirAll(dataDir, 0o700)
			_ = os.MkdirAll(filepath.Dir(plistPath), 0o755)
			plist := renderLaunchAgentPlist(resolveSelfBinary(), homeDir, dataDir, resolveDaemonLogPath(), resolveListenAddr())
			_ = writeFileIfChanged(plistPath, []byte(plist), 0o644)
		}
		_, bootErr := runLaunchctl("bootstrap", domain, plistPath)
		healthy := false
		if bootErr == nil {
			for i := 0; i < 15; i++ {
				if checkDaemonHealth(1 * time.Second) {
					healthy = true
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
		}
		if healthy {
			addCheck("daemon", "fixed", "restarted LaunchAgent on "+resolveDaemonBaseURL())
		} else {
			addCheck("daemon", "fail", "unreachable on "+resolveDaemonBaseURL()+" (run `agy-acc service install`)")
		}
	} else {
		addCheck("daemon", "warn", "not running on "+resolveDaemonBaseURL()+" (run `agy-acc service install` or `agy-acc daemon`)")
	}

	// 4. Inspect each configured slot's isolated keychain, symlink, and launcher scripts
	homeDir := resolveUserHome()
	mgr := NewManager(resolveSlotsFile())
	mgr.mu.Lock()
	mgr.reloadIfChangedLocked()
	slotsCopy := append([]*AccountSlot(nil), mgr.state.Slots...)
	mgr.mu.Unlock()

	if len(slotsCopy) == 0 {
		addCheck("slots", "warn", "no slots configured yet (run `agy-acc capture` or `agy-acc add`)")
	} else {
		addCheck("slots", "ok", fmt.Sprintf("%d account slot(s) in %s", len(slotsCopy), resolveSlotsFile()))
	}

	for _, s := range slotsCopy {
		if s.Slot <= 0 {
			continue
		}
		if s.Slot == 1 {
			addCheck("slot-1", "ok", fmt.Sprintf("primary home %s (%s)", homeDir, s.Email))
			continue
		}
		isoHome := slotHomeDir(homeDir, s.Slot)
		name := "slot-" + strconv.Itoa(s.Slot)

		realKC := isolatedRealKeychainPath(isoHome)
		loginKC := isolatedKeychainPath(isoHome)
		secPlist := filepath.Join(isoHome, "Library", "Preferences", "com.apple.security.plist")

		needsRepair := false
		var issues []string
		if _, err := os.Lstat(realKC); err != nil {
			needsRepair = true
			issues = append(issues, "missing agy-slot.keychain-db")
		}
		if fi, err := os.Lstat(loginKC); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			needsRepair = true
			issues = append(issues, "login.keychain-db is not symlinked to agy-slot.keychain-db")
		} else if linkTarget, rErr := os.Readlink(loginKC); rErr != nil || linkTarget != isolatedRealKeychainName {
			needsRepair = true
			issues = append(issues, fmt.Sprintf("login.keychain-db points to %q instead of %s", linkTarget, isolatedRealKeychainName))
		}
		if _, err := os.Lstat(secPlist); err == nil {
			needsRepair = true
			issues = append(issues, "stale com.apple.security.plist present")
		}
		if _, err := os.Stat(filepath.Join(localBin, fmt.Sprintf("agy%d", s.Slot))); err != nil {
			needsRepair = true
			issues = append(issues, fmt.Sprintf("missing launcher agy%d", s.Slot))
		}

		if needsRepair && fix {
			if _, err := ensureIsolatedHomeLayout(homeDir, s.Slot); err != nil {
				addCheck(name, "fail", fmt.Sprintf("layout repair failed for %s: %v", isoHome, err))
			} else if err := ensureSlotLauncherScripts(homeDir, localBin, agyBin, s.Slot); err != nil {
				addCheck(name, "fail", fmt.Sprintf("launcher repair failed for %s: %v", isoHome, err))
			} else {
				addCheck(name, "fixed", fmt.Sprintf("repaired %s (%s)", isoHome, strings.Join(issues, ", ")))
			}
		} else if needsRepair {
			addCheck(name, "fail", fmt.Sprintf("%s: %s (run `agy-acc doctor --fix`)", isoHome, strings.Join(issues, "; ")))
		} else {
			if out, err := runSecurityInHome(isoHome, 4*time.Second, "unlock-keychain", "-p", "", realKC); err != nil {
				addCheck(name, "fail", fmt.Sprintf("keychain unlock failed: %s", strings.TrimSpace(string(out))))
			} else {
				addCheck(name, "ok", fmt.Sprintf("%s unlocked & ready (%s)", isoHome, s.Email))
			}
		}
	}

	// 5. Optional Rex integration
	if rexBin := resolveRexBinary(); rexBin != "" {
		addCheck("rex", "ok", "detected at "+rexBin)
	} else {
		addCheck("rex", "ok", "not installed (optional; terminal pane controls auto-hidden)")
	}

	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"ok":     !hasFailure,
			"checks": checks,
		})
		if hasFailure {
			return 1
		}
		return 0
	}

	fmt.Printf("agy-acc doctor (%s)\n\n", appVersion)
	for _, c := range checks {
		badge := "✓"
		switch c.Status {
		case "warn":
			badge = "!"
		case "fail":
			badge = "✗"
		case "fixed":
			badge = "↻"
		}
		fmt.Printf("  [%s] %-12s %s\n", badge, c.Name, c.Detail)
	}
	fmt.Println()
	if hasFailure {
		fmt.Println("Run `agy-acc doctor --fix` to repair failing checks.")
		return 1
	}
	return 0
}
