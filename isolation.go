package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zalando/go-keyring"
)

const (
	securityBinPath          = "/usr/bin/security"
	isolatedRealKeychainName = "agy-slot.keychain-db"
	keyringHexPrefix         = "go-keyring-encoded:"
	keyringBase64Prefix      = "go-keyring-base64:"
	cliRefreshCooldownMS     = 5 * 60 * 1000 // 5 minutes cooldown for background CLI OAuth refresh
	cliForceCooldownMS       = 30 * 1000     // 30 seconds cooldown when manual force refresh is requested
)

// slotHomeDir returns the HOME directory for a 1-based account slot.
// Slot 1 uses primary userHome (~); Slot N >= 2 uses ~/.agy-N.
func slotHomeDir(userHome string, slot int) string {
	base := filepath.Clean(strings.TrimSpace(userHome))
	if base == "" || base == "." {
		base = resolveUserHome()
	}
	if slot <= 1 {
		return base
	}
	return filepath.Join(base, fmt.Sprintf(".agy-%d", slot))
}

// slotCommands returns the short interactive command, resume command, and full executable commands for a slot.
func slotCommands(localBinDir string, slot int) (shortCmd string, shortResume string, execFresh string, execResume string) {
	binDir := filepath.Clean(strings.TrimSpace(localBinDir))
	if binDir == "" || binDir == "." {
		binDir = resolveLocalBinDir()
	}
	if slot <= 1 {
		shortCmd = "agy"
		shortResume = "agy -c"
		for _, candidate := range []string{"agy1", "agyx"} {
			p := filepath.Join(binDir, candidate)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				execFresh = p
				execResume = p + " -c"
				return shortCmd, shortResume, execFresh, execResume
			}
		}
		execFresh = "agy --dangerously-skip-permissions"
		execResume = agyResumeCmd
		return shortCmd, shortResume, execFresh, execResume
	}
	shortCmd = fmt.Sprintf("agy%d", slot)
	shortResume = fmt.Sprintf("agy%d -c", slot)
	launcherPath := filepath.Join(binDir, shortCmd)
	execFresh = launcherPath
	execResume = launcherPath + " -c"
	return shortCmd, shortResume, execFresh, execResume
}

func isolatedKeychainPath(homeDir string) string {
	return filepath.Join(homeDir, "Library", "Keychains", "login.keychain-db")
}

func isolatedRealKeychainPath(homeDir string) string {
	return filepath.Join(homeDir, "Library", "Keychains", isolatedRealKeychainName)
}

func isolatedTokenFilePath(homeDir string) string {
	return filepath.Join(homeDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
}

func envWithOverrides(overrides map[string]string) []string {
	rawEnv := os.Environ()
	out := make([]string, 0, len(rawEnv)+len(overrides))
	for _, kv := range rawEnv {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		k := kv[:eq]
		if _, skip := overrides[k]; skip {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func decodeKeyringPayload(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, keyringHexPrefix) {
		dec, err := hex.DecodeString(trimmed[len(keyringHexPrefix):])
		if err != nil {
			return "", err
		}
		return string(dec), nil
	}
	if strings.HasPrefix(trimmed, keyringBase64Prefix) {
		dec, err := base64.StdEncoding.DecodeString(trimmed[len(keyringBase64Prefix):])
		if err != nil {
			return "", err
		}
		return string(dec), nil
	}
	return trimmed, nil
}

func runSecurityInHome(homeDir string, timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, securityBinPath, args...)
	cmd.Env = envWithOverrides(map[string]string{
		"HOME": homeDir,
	})
	return cmd.CombinedOutput()
}

// ensureIsolatedKeychain creates and unlocks homeDir/Library/Keychains/agy-slot.keychain-db
// with an empty password, disables auto-lock, and symlinks login.keychain-db -> agy-slot.keychain-db.
//
// Naming the real keychain file agy-slot.keychain-db avoids a macOS Security framework quirk
// where `security unlock-keychain -p "" .../login.keychain-db` fails with exit 51 after reboot,
// while the login.keychain-db symlink lets macOS auto-discover it as the default keychain for HOME.
func ensureIsolatedKeychain(homeDir string) (string, error) {
	primaryHome := resolveUserHome()
	cleanHome := filepath.Clean(strings.TrimSpace(homeDir))
	if cleanHome == "" || cleanHome == "." || (primaryHome != "" && cleanHome == primaryHome) {
		return "", fmt.Errorf("refusing isolated keychain inside primary home (%s)", cleanHome)
	}

	containerDirs := []string{
		cleanHome,
		filepath.Join(cleanHome, "Library"),
		filepath.Join(cleanHome, "Library", "Keychains"),
		filepath.Join(cleanHome, "Library", "Preferences"),
	}
	for _, d := range containerDirs {
		if err := ensureNonSymlinkDir(d, 0o700); err != nil {
			return "", err
		}
	}

	root, err := os.OpenRoot(cleanHome)
	if err != nil {
		return "", fmt.Errorf("open isolated root %s: %w", cleanHome, err)
	}
	defer root.Close()

	realKCRel := filepath.Join("Library", "Keychains", isolatedRealKeychainName)
	loginKCRel := filepath.Join("Library", "Keychains", "login.keychain-db")
	realKCPath := isolatedRealKeychainPath(cleanHome)

	// Guard against symlinked target file or primary Keychains escape.
	if kcDirReal, err1 := filepath.EvalSymlinks(filepath.Join(cleanHome, "Library", "Keychains")); err1 == nil && primaryHome != "" {
		if primaryKCDir, err2 := filepath.EvalSymlinks(filepath.Join(primaryHome, "Library", "Keychains")); err2 == nil && filepath.Clean(kcDirReal) == filepath.Clean(primaryKCDir) {
			return "", fmt.Errorf("refusing isolated keychain inside primary Keychains directory (%s)", kcDirReal)
		}
	}

	created := false
	if fi, statErr := root.Lstat(realKCRel); statErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing symlinked keychain file: %s", realKCPath)
		}
	} else if os.IsNotExist(statErr) {
		if out, err := runSecurityInHome(cleanHome, 5*time.Second, "create-keychain", "-p", "", realKCPath); err != nil {
			return "", fmt.Errorf("create-keychain failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		created = true
	} else {
		return "", statErr
	}

	if created {
		if out, err := runSecurityInHome(cleanHome, 5*time.Second, "set-keychain-settings", realKCPath); err != nil {
			return "", fmt.Errorf("set-keychain-settings failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	if out, err := runSecurityInHome(cleanHome, 5*time.Second, "unlock-keychain", "-p", "", realKCPath); err != nil {
		return "", fmt.Errorf("unlock-keychain failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	// Ensure login.keychain-db is a relative symlink to agy-slot.keychain-db.
	// Preserve any legacy regular login.keychain-db as login.keychain-db.legacy.bak rather than deleting it.
	needLink := true
	if fi, err := root.Lstat(loginKCRel); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if target, rErr := root.Readlink(loginKCRel); rErr == nil && target == isolatedRealKeychainName {
				needLink = false
			}
			if needLink {
				if rmErr := root.Remove(loginKCRel); rmErr != nil && !os.IsNotExist(rmErr) {
					return "", fmt.Errorf("remove stale login.keychain-db symlink: %w", rmErr)
				}
			}
		} else {
			backupRel := filepath.Join("Library", "Keychains", "login.keychain-db.legacy.bak")
			if renErr := root.Rename(loginKCRel, backupRel); renErr != nil {
				return "", fmt.Errorf("backup legacy login.keychain-db: %w", renErr)
			}
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if needLink {
		if err := root.Symlink(isolatedRealKeychainName, loginKCRel); err != nil {
			return "", fmt.Errorf("symlink login.keychain-db -> %s: %w", isolatedRealKeychainName, err)
		}
	}

	// Remove any stale per-HOME com.apple.security.plist (e.g. empty DefaultKeychain=[])
	// so macOS always auto-discovers login.keychain-db -> agy-slot.keychain-db.
	secPlistRel := filepath.Join("Library", "Preferences", "com.apple.security.plist")
	if fi, err := root.Lstat(secPlistRel); err == nil && (fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0) {
		_ = root.Remove(secPlistRel)
	}

	return realKCPath, nil
}

func readIsolatedFallbackTokenFile(homeDir string) (string, error) {
	cleanHome := filepath.Clean(strings.TrimSpace(homeDir))
	root, err := os.OpenRoot(cleanHome)
	if err != nil {
		return "", err
	}
	defer root.Close()
	rel := filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token")
	fi, err := root.Lstat(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return "", keyring.ErrNotFound
		}
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", keyring.ErrNotFound
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return "", keyring.ErrNotFound
	}
	return trimmed, nil
}

func removeIsolatedFallbackTokenFile(homeDir string) {
	cleanHome := filepath.Clean(strings.TrimSpace(homeDir))
	root, err := os.OpenRoot(cleanHome)
	if err != nil {
		return
	}
	defer root.Close()
	rel := filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token")
	if fi, err := root.Lstat(rel); err == nil && fi.Mode().IsRegular() {
		_ = root.Remove(rel)
	}
}

func isPrimaryOSHome(userHome, homeDir string) bool {
	primary := resolveUserHome()
	return primary != "" && filepath.Clean(homeDir) == filepath.Clean(userHome) && filepath.Clean(userHome) == primary
}

func readKeychainInHome(userHome, homeDir string) (string, error) {
	if isPrimaryOSHome(userHome, homeDir) {
		return keyring.Get(keyringService, keyringAccount)
	}
	kcPath, err := ensureIsolatedKeychain(homeDir)
	if err != nil {
		return "", err
	}
	out, err := runSecurityInHome(
		homeDir,
		5*time.Second,
		"find-generic-password",
		"-s", keyringService,
		"-wa", keyringAccount,
		kcPath,
	)
	if err != nil {
		if strings.Contains(string(out), "could not be found") {
			if fallback, fErr := readIsolatedFallbackTokenFile(homeDir); fErr == nil && fallback != "" {
				return fallback, nil
			}
			return "", keyring.ErrNotFound
		}
		return "", err
	}
	return decodeKeyringPayload(string(out))
}

// writeKeychainInHome writes rawValue using zalando/go-keyring's exact base64 format via `security -i`
// over stdin so OAuth tokens never appear in process argv.
func writeKeychainInHome(userHome, homeDir, rawValue string) error {
	if isPrimaryOSHome(userHome, homeDir) {
		return keyring.Set(keyringService, keyringAccount, rawValue)
	}
	kcPath, err := ensureIsolatedKeychain(homeDir)
	if err != nil {
		return err
	}

	encoded := keyringBase64Prefix + base64.StdEncoding.EncodeToString([]byte(rawValue))
	line := fmt.Sprintf(
		"add-generic-password -U -s %s -a %s -w %s %s\n",
		shellSingleQuote(keyringService),
		shellSingleQuote(keyringAccount),
		shellSingleQuote(encoded),
		shellSingleQuote(kcPath),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, securityBinPath, "-i")
	cmd.Env = envWithOverrides(map[string]string{
		"HOME": homeDir,
	})
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if _, err := io.WriteString(stdin, line); err != nil {
		_ = stdin.Close()
		_ = cmd.Wait()
		return err
	}
	if err := stdin.Close(); err != nil {
		_ = cmd.Wait()
		return err
	}
	return cmd.Wait()
}

func deleteKeychainInHome(userHome, homeDir string) error {
	if isPrimaryOSHome(userHome, homeDir) {
		err := keyring.Delete(keyringService, keyringAccount)
		if err == keyring.ErrNotFound {
			return nil
		}
		return err
	}
	kcPath, err := ensureIsolatedKeychain(homeDir)
	if err != nil {
		return err
	}
	removeIsolatedFallbackTokenFile(homeDir)
	out, err := runSecurityInHome(
		homeDir,
		5*time.Second,
		"delete-generic-password",
		"-s", keyringService,
		"-a", keyringAccount,
		kcPath,
	)
	if err != nil && strings.Contains(string(out), "could not be found") {
		return nil
	}
	return err
}

func ensureSymlinkIfTargetExists(targetPath, linkPath string) error {
	if _, err := os.Lstat(targetPath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(linkPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if cur, rErr := os.Readlink(linkPath); rErr == nil && cur == targetPath {
				return nil
			}
			_ = os.Remove(linkPath)
		} else {
			// Do not clobber real non-symlink directories/files unexpectedly.
			return nil
		}
	}
	return os.Symlink(targetPath, linkPath)
}

func writeFileIfChanged(path string, content []byte, perm os.FileMode) error {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == string(content) {
		_ = os.Chmod(path, perm)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, perm); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// ensureSlotLauncherScripts writes agy<N> executable wrapper into localBinDir (and keeps any
// pre-existing agyx<N> wrapper in sync for backwards compatibility).
// For isolated Slot >= 2 launchers, silently unlocks agy-slot.keychain-db before exec so macOS
// never prompts for a keychain password after reboot.
func ensureSlotLauncherScripts(userHome, localBinDir, agyBin string, slot int) error {
	if slot < 1 || strings.TrimSpace(localBinDir) == "" {
		return nil
	}
	if strings.TrimSpace(agyBin) == "" {
		agyBin = resolveAgyBinary()
	}
	targetHome := slotHomeDir(userHome, slot)
	unlockLine := ""
	if slot >= 2 {
		kcQuoted := shellSingleQuote(isolatedRealKeychainPath(targetHome))
		unlockLine = fmt.Sprintf("if [ -f %s ] && [ ! -L %s ]; then\n  %s unlock-keychain -p \"\" %s >/dev/null 2>&1 || true\nfi\n",
			kcQuoted, kcQuoted, securityBinPath, kcQuoted,
		)
	}
	names := []string{fmt.Sprintf("agy%d", slot)}
	legacyName := fmt.Sprintf("agyx%d", slot)
	if st, err := os.Stat(filepath.Join(localBinDir, legacyName)); err == nil && !st.IsDir() {
		names = append(names, legacyName)
	}
	for _, name := range names {
		script := fmt.Sprintf(`#!/bin/sh
# %s — Antigravity CLI (Account Slot #%d, --dangerously-skip-permissions)
export AGY_ACCOUNT_SLOT=%d
export HOME=%s
%sexec %s --dangerously-skip-permissions "$@"
`, name, slot, slot, shellSingleQuote(targetHome), unlockLine, shellSingleQuote(agyBin))
		if err := writeFileIfChanged(filepath.Join(localBinDir, name), []byte(script), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func isolatedLoginLockPath(isoHome string) string {
	return filepath.Join(isoHome, ".agy-login.lock")
}

// acquireIsolatedLoginLock acquires an exclusive OS-level flock for interactive slot login.
// Waits briefly if a fast background sync is finishing, but fails immediately if another login holds it.
func acquireIsolatedLoginLock(isoHome string) (func(), error) {
	lockPath := isolatedLoginLockPath(isoHome)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			var once sync.Once
			return func() {
				once.Do(func() {
					_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
					_ = f.Close()
				})
			}, nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("another login or sync is already active for %s", isoHome)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// tryWithIsolatedSlotLock runs fn while holding a non-blocking exclusive flock on isoHome,
// guaranteeing background sync/refresh cannot race with or interleave an active isolated login.
func tryWithIsolatedSlotLock(isoHome string, fn func()) bool {
	if err := ensureNonSymlinkDir(isoHome, 0o700); err != nil {
		return false
	}
	f, err := os.OpenFile(isolatedLoginLockPath(isoHome), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()
	fn()
	return true
}

func ensureNonSymlinkDir(dirPath string, perm os.FileMode) error {
	if fi, err := os.Lstat(dirPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(dirPath); err != nil {
				return fmt.Errorf("failed removing unexpected symlink %s: %w", dirPath, err)
			}
		} else if !fi.IsDir() {
			return fmt.Errorf("expected directory at %s, found regular file", dirPath)
		} else {
			return nil
		}
	}
	return os.MkdirAll(dirPath, perm)
}

// ensureIsolatedHomeLayout provisions ~/.agy-<slot> for slot >= 2:
//   - Dedicated unlocked macOS Keychain (`Library/Keychains/agy-slot.keychain-db`) symlinked from
//     `login.keychain-db` so macOS auto-discovers it AND `unlock-keychain -p ""` succeeds after reboot
//   - Real `Library` & `Library/Application Support` directories (keeping `antigravity/credential-user-scope` isolated!)
//   - `.zshenv` & `.profile` that immediately restore primary `HOME` for all child tool shells
//   - Symlinks for shared skills, rules, hooks, MCP configs/tokens, git/ssh/codex/rex state
//   - One-time copy of `jetski_state.pbtxt` so `agy2` skips first-run onboarding
func ensureIsolatedHomeLayout(userHome string, slot int) (string, error) {
	isoHome := slotHomeDir(userHome, slot)
	if slot <= 1 {
		return isoHome, nil
	}

	appSupport := filepath.Join(isoHome, "Library", "Application Support")
	// Validate every ancestor container directory in order so no symlink can point back to primary userHome!
	dirs := []string{
		isoHome,
		filepath.Join(isoHome, "Library"),
		filepath.Join(isoHome, "Library", "Keychains"),
		filepath.Join(isoHome, "Library", "Preferences"),
		appSupport,
		filepath.Join(isoHome, ".gemini"),
		filepath.Join(isoHome, ".gemini", "antigravity-cli"),
	}
	for _, d := range dirs {
		if err := ensureNonSymlinkDir(d, 0o700); err != nil {
			return "", err
		}
	}

	if _, err := ensureIsolatedKeychain(isoHome); err != nil {
		return "", err
	}

	zshenvContent := fmt.Sprintf(`# Auto-generated by agy-acc for isolated Antigravity Slot #%d.
# Restores real HOME so git, ssh, gh, go, pnpm, codex, rex, and opencli work identically.
export AGY_ACCOUNT_SLOT="${AGY_ACCOUNT_SLOT:-%d}"
export HOME=%s
[[ -f %s ]] && source %s
`, slot, slot, shellSingleQuote(userHome), shellSingleQuote(filepath.Join(userHome, ".zshenv")), shellSingleQuote(filepath.Join(userHome, ".zshenv")))
	if err := writeFileIfChanged(filepath.Join(isoHome, ".zshenv"), []byte(zshenvContent), 0o600); err != nil {
		return "", err
	}

	profileContent := fmt.Sprintf(`# Auto-generated by agy-acc for isolated Antigravity Slot #%d.
export AGY_ACCOUNT_SLOT="${AGY_ACCOUNT_SLOT:-%d}"
export HOME=%s
`, slot, slot, shellSingleQuote(userHome))
	if err := writeFileIfChanged(filepath.Join(isoHome, ".profile"), []byte(profileContent), 0o600); err != nil {
		return "", err
	}

	// Shared symlinks into primary userHome
	links := [][2]string{
		{filepath.Join(userHome, ".gemini", "config"), filepath.Join(isoHome, ".gemini", "config")},
		{filepath.Join(userHome, ".gemini", ".agents"), filepath.Join(isoHome, ".gemini", ".agents")},
		{filepath.Join(userHome, ".gemini", "skills-lock.json"), filepath.Join(isoHome, ".gemini", "skills-lock.json")},
		{filepath.Join(userHome, ".gemini", "antigravity-cli", "settings.json"), filepath.Join(isoHome, ".gemini", "antigravity-cli", "settings.json")},
		{filepath.Join(userHome, ".gemini", "antigravity-cli", "mcp_oauth_tokens.json"), filepath.Join(isoHome, ".gemini", "antigravity-cli", "mcp_oauth_tokens.json")},
		{filepath.Join(userHome, ".browsermcp"), filepath.Join(isoHome, ".browsermcp")},
		{filepath.Join(userHome, ".local"), filepath.Join(isoHome, ".local")},
		{filepath.Join(userHome, ".config"), filepath.Join(isoHome, ".config")},
		{filepath.Join(userHome, ".codex"), filepath.Join(isoHome, ".codex")},
		{filepath.Join(userHome, ".ssh"), filepath.Join(isoHome, ".ssh")},
		{filepath.Join(userHome, ".gitconfig"), filepath.Join(isoHome, ".gitconfig")},
		{filepath.Join(userHome, "Library", "Application Support", "rex"), filepath.Join(appSupport, "rex")},
		{filepath.Join(userHome, "Library", "Application Support", "com.superlogical.rex"), filepath.Join(appSupport, "com.superlogical.rex")},
	}
	for _, pair := range links {
		if err := ensureSymlinkIfTargetExists(pair[0], pair[1]); err != nil {
			return "", err
		}
	}

	// Seed jetski_state.pbtxt once if missing so onboarding steps are marked completed
	dstJetski := filepath.Join(isoHome, ".gemini", "antigravity-cli", "jetski_state.pbtxt")
	if _, err := os.Stat(dstJetski); os.IsNotExist(err) {
		srcJetski := filepath.Join(userHome, ".gemini", "antigravity-cli", "jetski_state.pbtxt")
		if data, rErr := os.ReadFile(srcJetski); rErr == nil && len(data) > 0 {
			_ = os.WriteFile(dstJetski, data, 0o600)
		}
	}

	return isoHome, nil
}

func tokensMatchSameAccount(a, b parsedToken, slotEmail string) bool {
	if a.RefreshToken != "" && b.RefreshToken != "" && a.RefreshToken == b.RefreshToken {
		return true
	}
	emailA := strings.TrimSpace(a.Email)
	emailB := strings.TrimSpace(b.Email)
	if emailB == "" {
		emailB = strings.TrimSpace(slotEmail)
	}
	if emailA != "" && emailB != "" {
		return strings.EqualFold(emailA, emailB)
	}
	return emailA == "" || emailB == ""
}

// syncIsolatedSlotsLocked provisions isolated homes + launcher scripts for all configured slots
// and synchronizes OAuth tokens bidirectionally between each isolated Keychain and slots.json.
func (m *Manager) syncIsolatedSlotsLocked(now time.Time) bool {
	if !m.enableIsolation || strings.TrimSpace(m.userHome) == "" {
		return false
	}

	dirty := false
	for _, s := range m.state.Slots {
		if s.Slot >= 1 && m.localBinDir != "" {
			_ = ensureSlotLauncherScripts(m.userHome, m.localBinDir, m.agyBinPath(), s.Slot)
		}
		if s.Slot <= 1 {
			continue
		}

		isoHome, err := ensureIsolatedHomeLayout(m.userHome, s.Slot)
		if err != nil {
			continue
		}

		tryWithIsolatedSlotLock(isoHome, func() {
			slotTok := parseTokenBlob(s.RawValue)
			kcRaw, kcErr := readKeychainInHome(m.userHome, isoHome)
			kcTok := parseTokenBlob(kcRaw)

			switch {
			case (kcErr != nil || !kcTok.Valid) && slotTok.Valid:
				// Seed isolated Keychain from slots.json
				_ = writeKeychainInHome(m.userHome, isoHome, s.RawValue)

			case kcErr == nil && kcTok.Valid:
				if kcTok.Email == "" && kcTok.isAccessTokenValid(now) {
					if email := m.fetchUserInfoEmail(kcTok.AccessToken); email != "" {
						kcTok.Email = email
					}
				}
				// If isolated Keychain has a fresher/valid token for this slot (e.g. refreshed by `agy2`), adopt it!
				sameAccount := tokensMatchSameAccount(kcTok, slotTok, s.Email)
				kcNewer := !slotTok.Valid ||
					(kcTok.isAccessTokenValid(now) && !slotTok.isAccessTokenValid(now)) ||
					(!kcTok.Expiry.IsZero() && kcTok.Expiry.After(slotTok.Expiry))

				if (sameAccount && kcRaw != s.RawValue && (kcNewer || s.RawValue == "")) || (!slotTok.Valid && s.RawValue == "") {
					s.RawValue = kcRaw
					s.AuthError = ""
					if kcTok.Email != "" && s.Email != kcTok.Email {
						s.Email = kcTok.Email
					}
					if kcTok.Tier != "" && s.Tier == "" {
						s.Tier = normalizeTier(kcTok.Tier)
					}
					if kcTok.ProjectID != "" && s.ProjectID == "" {
						s.ProjectID = kcTok.ProjectID
					}
					dirty = true
				} else if !sameAccount && slotTok.Valid {
					// Keep isolated slot aligned with slots.json if slots.json was explicitly updated
					if kcTok.Expiry.After(slotTok.Expiry) && kcTok.Email != "" {
						// User explicitly re-logged inside isolated home (e.g. `agy2` OAuth).
						// Clear stale account metadata so loadCodeAssist re-fetches real tier/project/quotas.
						s.RawValue = kcRaw
						s.Email = kcTok.Email
						s.Tier = normalizeTier(kcTok.Tier)
						s.ProjectID = kcTok.ProjectID
						s.Groups = nil
						s.QuotaUpdatedAt = 0
						s.AuthError = ""
						dirty = true
					} else {
						_ = writeKeychainInHome(m.userHome, isoHome, s.RawValue)
					}
				}
			}
		})
	}
	return dirty
}

// tryRefreshExpiredTokenViaCLI invokes unmodified `agy models` inside the slot's HOME directory
// when an account's 1-hour access_token has expired, allowing official `agy` to refresh the OAuth token
// in that slot's Keychain so both accounts maintain live quota visibility without manual switching.
func (m *Manager) tryRefreshExpiredTokenViaCLI(slot *AccountSlot, force bool, now time.Time) bool {
	if !m.enableCLITokenRefresh || !m.enableIsolation || strings.TrimSpace(m.userHome) == "" {
		return false
	}
	// Slot 1 uses primary Keychain ONLY when ActiveID corresponds to Slot 1 (or ActiveID is empty).
	if slot.Slot <= 1 && m.state.ActiveID != "" && m.state.ActiveID != slot.ID {
		return false
	}
	tok := parseTokenBlob(slot.RawValue)
	if !tok.Valid || tok.RefreshToken == "" || tok.isAccessTokenValid(now) {
		return false
	}

	nowMs := now.UnixMilli()
	cooldown := int64(cliRefreshCooldownMS)
	if force {
		cooldown = int64(cliForceCooldownMS)
	}
	if slot.LastCLIRefreshTry > 0 && (nowMs-slot.LastCLIRefreshTry) < cooldown {
		return false
	}

	agyBin := m.agyBinPath()
	if st, err := os.Stat(agyBin); err != nil || st.IsDir() {
		return false
	}

	targetHome := slotHomeDir(m.userHome, slot.Slot)
	refreshedOK := false
	runRefresh := func() {
		slot.LastCLIRefreshTry = nowMs
		if slot.Slot >= 2 {
			if _, err := ensureIsolatedHomeLayout(m.userHome, slot.Slot); err != nil {
				return
			}
			if kcRaw, err := readKeychainInHome(m.userHome, targetHome); err != nil || !parseTokenBlob(kcRaw).Valid {
				_ = writeKeychainInHome(m.userHome, targetHome, slot.RawValue)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 14*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, agyBin, "models")
		cmd.Env = envWithOverrides(map[string]string{
			"HOME":             targetHome,
			"AGY_ACCOUNT_SLOT": strconv.Itoa(slot.Slot),
		})
		_ = cmd.Run()

		refreshedRaw, err := readKeychainInHome(m.userHome, targetHome)
		if err != nil {
			return
		}
		refreshedTok := parseTokenBlob(refreshedRaw)
		if !refreshedTok.isAccessTokenValid(time.Now()) {
			return
		}
		if !tokensMatchSameAccount(refreshedTok, tok, slot.Email) {
			return
		}
		slot.RawValue = refreshedRaw
		slot.AuthError = ""
		refreshedOK = true
	}

	if slot.Slot >= 2 {
		tryWithIsolatedSlotLock(targetHome, runRefresh)
	} else {
		runRefresh()
	}
	return refreshedOK
}
