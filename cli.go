package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zalando/go-keyring"
)

func daemonURL(path string) string {
	return resolveDaemonBaseURL() + path
}

func callDaemon(method, path string, reqBody any, timeout time.Duration) (*StatusResponse, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, daemonURL(path), bodyReader)
	if err != nil {
		return nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errObj) == nil && errObj.Error != "" {
			return nil, fmt.Errorf("%s", errObj.Error)
		}
		return nil, fmt.Errorf("daemon returned HTTP %d", resp.StatusCode)
	}
	var st StatusResponse
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func formatResetCountdown(resetAt *int64, nowMs int64) string {
	if resetAt == nil {
		return "Quota available"
	}
	diffMs := *resetAt - nowMs
	if diffMs <= 0 {
		return "Quota available"
	}
	totalMins := int(math.Ceil(float64(diffMs) / 60000.0))
	hours := totalMins / 60
	mins := totalMins % 60
	if hours > 0 {
		return fmt.Sprintf("Refreshes in %dh %dm", hours, mins)
	}
	return fmt.Sprintf("Refreshes in %dm", mins)
}

func renderBar(pct float64, width int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := int(math.Round((pct / 100.0) * float64(width)))
	if pct > 0 && filled == 0 {
		filled = 1
	}
	if filled > width {
		filled = width
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

func printStatusReport(st StatusResponse) {
	nowMs := time.Now().UnixMilli()
	autoRex := "ON"
	if !st.AutoReloadRex {
		autoRex = "OFF"
	}

	fmt.Printf("Antigravity Account Switcher (mode: %s · auto-reload Rex: %s · resume: %s)\n", st.Mode, autoRex, st.ResumeHint)
	if len(st.RexPanes) == 0 {
		fmt.Printf("Rex agy panes: 0 detected\n")
	} else {
		fmt.Printf("Rex agy panes: %d detected\n", len(st.RexPanes))
		for _, p := range st.RexPanes {
			proj := p.Project
			if proj == "" {
				proj = projectFromCWD(p.CWD, p.SessionLabel)
			}
			stateTxt := "idle"
			if p.Busy {
				if p.BusyReason != "" {
					stateTxt = "busy: " + p.BusyReason
				} else {
					stateTxt = "busy"
				}
			}
			slotTxt := ""
			if p.AccountSlot > 0 {
				slotTxt = fmt.Sprintf(" #%d", p.AccountSlot)
			}
			fmt.Printf("  • [%s%s · %s] %s (pid %d) %s\n", proj, slotTxt, stateTxt, p.BlockID, p.PID, p.CWD)
		}
	}
	fmt.Println()

	if len(st.Accounts) == 0 {
		fmt.Println("No accounts configured yet.")
		fmt.Println("  Run `agy` to sign in, or `agy-acc add` to add an account slot.")
		return
	}

	for idx, acc := range st.Accounts {
		if idx > 0 {
			fmt.Println()
		}
		cmdHint := acc.Command
		if cmdHint == "" {
			if acc.Slot <= 1 {
				cmdHint = "agy"
			} else {
				cmdHint = fmt.Sprintf("agy%d", acc.Slot)
			}
		}
		activeTag := ""
		if acc.Live {
			activeTag = fmt.Sprintf(" [LIVE · %s]", cmdHint)
		} else if acc.Active {
			activeTag = " [ACTIVE]"
		}
		tierTag := ""
		if acc.Tier != "" {
			tierTag = fmt.Sprintf(" [%s]", acc.Tier)
		}
		emailDisp := acc.Email
		if emailDisp == "" {
			emailDisp = "(unknown email)"
		}
		fmt.Printf("Slot #%d%s  %s%s  —  %s\n", acc.Slot, activeTag, emailDisp, tierTag, acc.Label)
		if acc.AuthError != "" {
			fmt.Printf("  Note: %s\n", acc.AuthError)
		}
		if len(acc.Groups) == 0 {
			fmt.Println("  (Quota not yet fetched — switch to this account to refresh)")
			continue
		}
		for _, g := range acc.Groups {
			fmt.Printf("  %s\n", g.DisplayName)
			for _, b := range g.Buckets {
				bar := renderBar(b.RemainingPercent, 20)
				resetTxt := formatResetCountdown(b.ResetAt, nowMs)
				if b.Disabled {
					resetTxt = "Disabled"
				}
				fmt.Printf("    %-28s [%s] %6.2f%%  (%s)\n", b.DisplayName, bar, b.RemainingPercent, resetTxt)
			}
		}
	}

	if len(st.Accounts) == 1 {
		fmt.Println("\nTip: Run `agy-acc add` in a terminal to sign into a 2nd Google account.")
	}
}

func cmdStatus(args []string) int {
	refresh := false
	asJSON := false
	for _, a := range args {
		switch a {
		case "-r", "--refresh", "refresh":
			refresh = true
		case "--json", "-j":
			asJSON = true
		}
	}

	path := "/__agy/status"
	if refresh {
		path += "?refresh=1"
	}
	st, err := callDaemon(http.MethodGet, path, nil, 20*time.Second)
	if err != nil {
		mgr := NewManager(resolveSlotsFile())
		localSt, _ := mgr.GetStatus(refresh)
		st = &localSt
	}

	if asJSON {
		b, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	printStatusReport(*st)
	return 0
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func collectDefaultExcludes(extra []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	// Never reload the Rex terminal block from which agy-acc CLI itself was invoked
	if selfBlock := detectCurrentRexBlock(); selfBlock != "" {
		add(selfBlock)
	}
	for _, e := range extra {
		add(e)
	}
	return out
}

func cmdUse(args []string) int {
	var target string
	shouldReload := false
	force := false
	blockID := ""
	var extraExcludes []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--no-rex":
			shouldReload = false
		case a == "--reload-rex" || a == "--rex":
			shouldReload = true
		case a == "--force" || a == "-f":
			force = true
		case a == "--block" && i+1 < len(args):
			i++
			blockID = strings.TrimSpace(args[i])
			if blockID != "" {
				shouldReload = true
			}
		case strings.HasPrefix(a, "--block="):
			blockID = strings.TrimSpace(strings.TrimPrefix(a, "--block="))
			if blockID != "" {
				shouldReload = true
			}
		case a == "--exclude-block" && i+1 < len(args):
			i++
			extraExcludes = append(extraExcludes, args[i])
		case strings.HasPrefix(a, "--exclude-block="):
			extraExcludes = append(extraExcludes, strings.TrimPrefix(a, "--exclude-block="))
		case strings.HasPrefix(a, "-"):
			fmt.Fprintf(os.Stderr, "Unknown flag: %s\n", a)
			return 1
		default:
			if target == "" {
				target = a
			}
		}
	}

	if target == "" {
		fmt.Fprintln(os.Stderr, "Usage: agy-acc use <slot> [--reload-rex] [--block <blockId>] [--force] [--exclude-block <blockId>]")
		return 1
	}

	excludes := collectDefaultExcludes(extraExcludes)
	req := map[string]any{
		"id":            target,
		"reloadRex":     shouldReload,
		"excludeBlocks": excludes,
		"force":         force,
	}
	if blockID != "" {
		req["blockId"] = blockID
	}

	st, err := callDaemon(http.MethodPost, "/__agy/switch", req, 25*time.Second)
	if err != nil {
		// Fallback to direct switch if daemon is offline
		mgr := NewManager(resolveSlotsFile())
		_, doReload, swErr := mgr.SwitchSlot(target, &shouldReload)
		if swErr != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", swErr)
			return 1
		}
		reloaded := 0
		skipped := 0
		if doReload {
			reloaded, skipped = reloadAgyRexPanes(ReloadRexOptions{
				BlockID:       blockID,
				ExcludeBlocks: excludes,
				Force:         force,
				AccountSlot:   mgr.ActiveSlotNum(),
			})
		}
		localSt, _ := mgr.GetStatus(false)
		localSt.ReloadedPanes = &reloaded
		localSt.SkippedBusy = &skipped
		st = &localSt
	}

	var activeAcc *AccountView
	for i := range st.Accounts {
		if st.Accounts[i].ID == st.ActiveID {
			activeAcc = &st.Accounts[i]
			break
		}
	}
	if activeAcc != nil {
		tierTxt := ""
		if activeAcc.Tier != "" {
			tierTxt = " [" + activeAcc.Tier + "]"
		}
		fmt.Printf("Switched Keychain to Slot #%d: %s%s (%s)\n", activeAcc.Slot, activeAcc.Email, tierTxt, activeAcc.Label)
	} else {
		fmt.Printf("Switched Keychain to Slot #%s\n", st.ActiveID)
	}

	resumeCmd := st.ResumeHint
	if resumeCmd == "" {
		resumeCmd = agyResumeCmd
	}
	skipped := 0
	if st.SkippedBusy != nil {
		skipped = *st.SkippedBusy
	}
	if st.ReloadedPanes != nil && *st.ReloadedPanes > 0 {
		if skipped > 0 {
			fmt.Printf("Reloaded %d idle Rex agy pane(s) via `%s` (skipped %d busy pane(s)).\n", *st.ReloadedPanes, resumeCmd, skipped)
		} else {
			fmt.Printf("Reloaded %d Rex agy pane(s) via `%s`.\n", *st.ReloadedPanes, resumeCmd)
		}
	} else if !shouldReload {
		fmt.Printf("Open terminals left untouched. Run `%s` in a terminal or pass `--reload-rex` to restart idle panes.\n", resumeCmd)
	} else if skipped > 0 {
		fmt.Printf("Reloaded 0 Rex panes (skipped %d busy pane(s); pass `--force` to override).\n", skipped)
	} else {
		fmt.Printf("No matching idle Rex agy panes needed reload (resume command: `%s`).\n", resumeCmd)
	}
	return 0
}

func cmdAddOrLogin(isLoginAlias bool, args []string) int {
	preferredSlot := 0
	label := ""

	if isLoginAlias && len(args) > 0 && isDigitsOnly(args[0]) {
		n, _ := strconv.Atoi(args[0])
		preferredSlot = n
		if len(args) > 1 {
			label = strings.TrimSpace(strings.Join(args[1:], " "))
		}
	} else if len(args) > 0 {
		label = strings.TrimSpace(strings.Join(args, " "))
	}

	// 1. Ensure current Keychain account is safely synced to slots.json first
	if _, err := callDaemon(http.MethodGet, "/__agy/status", nil, 15*time.Second); err != nil {
		mgr := NewManager(resolveSlotsFile())
		_, _ = mgr.GetStatus(false)
	}

	userHome := resolveUserHome()
	agyBin := resolveAgyBinary()
	localMgr := NewManager(resolveSlotsFile())
	targetSlot := localMgr.NextAvailableSlot(preferredSlot)
	targetHome := slotHomeDir(userHome, targetSlot)

	// Isolated login path for Slot >= 2: NEVER touches Slot #1's primary macOS Keychain!
	if targetSlot >= 2 {
		if _, err := ensureIsolatedHomeLayout(userHome, targetSlot); err != nil {
			fmt.Fprintf(os.Stderr, "Error preparing isolated home %s: %v\n", targetHome, err)
			return 1
		}
		unlockLogin, lockErr := acquireIsolatedLoginLock(targetHome)
		if lockErr != nil {
			fmt.Fprintf(os.Stderr, "Error locking isolated home %s: %v\n", targetHome, lockErr)
			return 1
		}
		defer unlockLogin()

		backupRaw, backupErr := readKeychainInHome(userHome, targetHome)
		hadBackup := backupErr == nil && parseTokenBlob(backupRaw).Valid

		restoreIsolated := func() bool {
			cur, err := readKeychainInHome(userHome, targetHome)
			if err == nil && parseTokenBlob(cur).Valid {
				return false
			}
			// Only restore when Keychain entry is genuinely absent; never overwrite a new sign-in on transient/signal errors.
			if err != keyring.ErrNotFound && !(err == nil && !parseTokenBlob(cur).Valid) {
				return false
			}
			if hadBackup {
				_ = writeKeychainInHome(userHome, targetHome, backupRaw)
				return true
			}
			return false
		}

		intCh := make(chan os.Signal, 2)
		signal.Notify(intCh, os.Interrupt)
		defer signal.Stop(intCh)

		termCh := make(chan os.Signal, 2)
		signal.Notify(termCh, syscall.SIGTERM, syscall.SIGHUP)
		defer signal.Stop(termCh)

		if err := deleteKeychainInHome(userHome, targetHome); err != nil {
			fmt.Fprintf(os.Stderr, "Error clearing existing Slot #%d Keychain entry: %v\n", targetSlot, err)
			return 1
		}

		fmt.Printf("Launching Antigravity (`agy`) in isolated Slot #%d (%s) for Google OAuth sign-in...\n", targetSlot, targetHome)
		fmt.Println("  1. Complete sign-in with your Google account in the browser.")
		fmt.Println("  2. `agy-acc` will automatically detect sign-in, close the temporary `agy`, and save the slot.")
		fmt.Println("  (Slot #1's primary Keychain is completely untouched.)")
		fmt.Println()

		cmd := exec.Command(agyBin)
		cmd.Env = envWithOverrides(map[string]string{
			"HOME":             targetHome,
			"AGY_ACCOUNT_SLOT": strconv.Itoa(targetSlot),
		})
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		newRaw, newErr := runAgyUntilSignedIn(cmd, func() (string, error) {
			return readKeychainInHome(userHome, targetHome)
		}, termCh)
		if newErr != nil || !parseTokenBlob(newRaw).Valid {
			if restoreIsolated() {
				fmt.Printf("\nNo new sign-in detected — restored previous Slot #%d Keychain session.\n", targetSlot)
			} else {
				fmt.Println("\nNo new sign-in detected.")
			}
			return 1
		}
		unlockLogin()

		req := map[string]any{
			"sourceSlot": targetSlot,
			"slot":       targetSlot,
			"label":      label,
		}
		st, err := callDaemon(http.MethodPost, "/__agy/capture", req, 25*time.Second)
		if err != nil {
			mgr := NewManager(resolveSlotsFile())
			_, localSt, capErr := mgr.CaptureKeyringFromSlotHome(targetSlot, targetSlot, label)
			if capErr != nil {
				fmt.Fprintf(os.Stderr, "\nError capturing slot: %v\n", capErr)
				return 1
			}
			st = &localSt
		}

		fmt.Printf("\nCaptured Slot #%d (launch anytime with `agy%d`):\n", targetSlot, targetSlot)
		printStatusReport(*st)
		return 0
	}

	// Primary Slot #1 login path: back up current Keychain item in memory
	backupRaw, backupErr := keyring.Get(keyringService, keyringAccount)
	hadBackup := backupErr == nil && strings.TrimSpace(backupRaw) != ""

	restoreIfNeeded := func() bool {
		cur, err := keyring.Get(keyringService, keyringAccount)
		if err == nil && parseTokenBlob(cur).Valid {
			return false
		}
		if err != keyring.ErrNotFound && !(err == nil && !parseTokenBlob(cur).Valid) {
			return false
		}
		if hadBackup {
			_ = keyring.Set(keyringService, keyringAccount, backupRaw)
			return true
		}
		return false
	}

	intCh := make(chan os.Signal, 2)
	signal.Notify(intCh, os.Interrupt)
	defer signal.Stop(intCh)

	termCh := make(chan os.Signal, 2)
	signal.Notify(termCh, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(termCh)

	if err := keyring.Delete(keyringService, keyringAccount); err != nil && err != keyring.ErrNotFound {
		fmt.Fprintf(os.Stderr, "Error clearing existing Keychain entry: %v\n", err)
		return 1
	}

	fmt.Println("Launching Antigravity (`agy`) for Slot #1 Google OAuth sign-in...")
	fmt.Println("  1. Complete sign-in with your Google account in the browser.")
	fmt.Println("  2. `agy-acc` will automatically detect sign-in, close the temporary `agy`, and save the slot.")
	fmt.Println("  (Cancelling without signing in will automatically restore your previous account.)")
	fmt.Println()

	cmd := exec.Command(agyBin)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	newRaw, newErr := runAgyUntilSignedIn(cmd, func() (string, error) {
		return keyring.Get(keyringService, keyringAccount)
	}, termCh)
	if newErr != nil || !parseTokenBlob(newRaw).Valid {
		if restoreIfNeeded() {
			_, _ = callDaemon(http.MethodGet, "/__agy/status", nil, 10*time.Second)
			fmt.Println("\nNo new sign-in detected — restored previous Keychain session.")
		} else {
			fmt.Println("\nNo new sign-in detected.")
		}
		return 1
	}

	req := map[string]any{
		"slot":  1,
		"label": label,
	}
	st, err := callDaemon(http.MethodPost, "/__agy/capture", req, 25*time.Second)
	if err != nil {
		mgr := NewManager(resolveSlotsFile())
		_, localSt, capErr := mgr.CaptureCurrentKeyring(1, label)
		if capErr != nil {
			fmt.Fprintf(os.Stderr, "\nError capturing slot: %v\n", capErr)
			return 1
		}
		st = &localSt
	}

	fmt.Println("\nCaptured account into agy-acc slots:")
	printStatusReport(*st)
	return 0
}

// runAgyUntilSignedIn runs `agy` interactively for Google OAuth sign-in and polls checkToken
// every 500ms. As soon as a valid token is written to the slot Keychain, it waits briefly for
// `agy` to finish flushing auth metadata, then terminates the temporary `agy` process cleanly
// so the user never has to press Ctrl+C twice.
func runAgyUntilSignedIn(cmd *exec.Cmd, checkToken func() (string, error), termCh <-chan os.Signal) (string, error) {
	if err := cmd.Start(); err != nil {
		return "", err
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	stopChild := func() {
		if cmd.Process == nil {
			return
		}
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-waitCh:
			return
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			<-waitCh
		}
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-waitCh:
			return checkToken()
		case <-termCh:
			stopChild()
			return checkToken()
		case <-ticker.C:
			if raw, err := checkToken(); err == nil && parseTokenBlob(raw).Valid {
				time.Sleep(500 * time.Millisecond)
				stopChild()
				if latest, lErr := checkToken(); lErr == nil && parseTokenBlob(latest).Valid {
					return latest, nil
				}
				return raw, nil
			}
		}
	}
}

func cmdCapture(args []string) int {
	preferredSlot := 0
	label := ""
	if len(args) > 0 && isDigitsOnly(args[0]) {
		preferredSlot, _ = strconv.Atoi(args[0])
		if len(args) > 1 {
			label = strings.TrimSpace(strings.Join(args[1:], " "))
		}
	} else if len(args) > 0 {
		label = strings.TrimSpace(strings.Join(args, " "))
	}

	req := map[string]any{
		"slot":  preferredSlot,
		"label": label,
	}
	st, err := callDaemon(http.MethodPost, "/__agy/capture", req, 25*time.Second)
	if err != nil {
		mgr := NewManager(resolveSlotsFile())
		_, localSt, capErr := mgr.CaptureCurrentKeyring(preferredSlot, label)
		if capErr != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", capErr)
			return 1
		}
		st = &localSt
	}
	printStatusReport(*st)
	return 0
}

func cmdLabel(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "Usage: agy-acc label <slot> <label>")
		return 1
	}
	slotRef := args[0]
	label := strings.TrimSpace(strings.Join(args[1:], " "))
	req := map[string]any{
		"id":    slotRef,
		"label": label,
	}
	st, err := callDaemon(http.MethodPost, "/__agy/label", req, 10*time.Second)
	if err != nil {
		mgr := NewManager(resolveSlotsFile())
		localSt, lErr := mgr.SetLabel(slotRef, label)
		if lErr != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", lErr)
			return 1
		}
		st = &localSt
	}
	fmt.Printf("Updated label for slot %s -> %q (active slot: #%s)\n", slotRef, label, st.ActiveID)
	return 0
}

func cmdSwap(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "Usage: agy-acc swap <slotA> <slotB>")
		return 1
	}
	slotA, errA := strconv.Atoi(strings.TrimSpace(args[0]))
	slotB, errB := strconv.Atoi(strings.TrimSpace(args[1]))
	if errA != nil || errB != nil || slotA <= 0 || slotB <= 0 || slotA == slotB {
		fmt.Fprintln(os.Stderr, "Error: provide two distinct positive slot numbers, e.g. `agy-acc swap 1 3`")
		return 1
	}
	req := map[string]any{"slotA": slotA, "slotB": slotB}
	st, err := callDaemon(http.MethodPost, "/__agy/swap", req, 15*time.Second)
	if err != nil {
		mgr := NewManager(resolveSlotsFile())
		localSt, sErr := mgr.SwapSlots(slotA, slotB)
		if sErr != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", sErr)
			return 1
		}
		st = &localSt
	}
	fmt.Printf("Swapped Slot #%d <-> Slot #%d:\n\n", slotA, slotB)
	printStatusReport(*st)
	return 0
}

func cmdRemove(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "Usage: agy-acc remove <slot>")
		return 1
	}
	slotRef := args[0]
	req := map[string]any{"id": slotRef}
	st, err := callDaemon(http.MethodPost, "/__agy/remove", req, 10*time.Second)
	if err != nil {
		mgr := NewManager(resolveSlotsFile())
		localSt, rErr := mgr.RemoveSlot(slotRef)
		if rErr != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", rErr)
			return 1
		}
		st = &localSt
	}
	fmt.Printf("Removed slot %s (%d account(s) remaining).\n", slotRef, len(st.Accounts))
	return 0
}

func cmdReloadRex(args []string) int {
	var extraExcludes []string
	blockID := ""
	force := false
	targetSlot := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--force" || a == "-f":
			force = true
		case a == "--slot" && i+1 < len(args):
			i++
			n, err := strconv.Atoi(strings.TrimSpace(args[i]))
			if err != nil || n < 1 {
				fmt.Fprintf(os.Stderr, "Error: invalid --slot value %q\n", args[i])
				return 1
			}
			targetSlot = n
		case strings.HasPrefix(a, "--slot="):
			rawSlot := strings.TrimSpace(strings.TrimPrefix(a, "--slot="))
			n, err := strconv.Atoi(rawSlot)
			if err != nil || n < 1 {
				fmt.Fprintf(os.Stderr, "Error: invalid --slot value %q\n", rawSlot)
				return 1
			}
			targetSlot = n
		case a == "--block" && i+1 < len(args):
			i++
			blockID = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--block="):
			blockID = strings.TrimSpace(strings.TrimPrefix(a, "--block="))
		case a == "--exclude-block" && i+1 < len(args):
			i++
			extraExcludes = append(extraExcludes, args[i])
		case strings.HasPrefix(a, "--exclude-block="):
			extraExcludes = append(extraExcludes, strings.TrimPrefix(a, "--exclude-block="))
		}
	}
	excludes := collectDefaultExcludes(extraExcludes)
	req := map[string]any{
		"excludeBlocks": excludes,
		"force":         force,
	}
	if blockID != "" {
		req["blockId"] = blockID
	}
	if targetSlot > 0 {
		req["targetSlot"] = targetSlot
	}
	st, err := callDaemon(http.MethodPost, "/__agy/reload-rex", req, 20*time.Second)
	if err != nil {
		mgr := NewManager(resolveSlotsFile())
		if targetSlot > 0 && !mgr.HasSlotNumber(targetSlot) {
			fmt.Fprintf(os.Stderr, "Error: target slot %d is not configured\n", targetSlot)
			return 1
		}
		n, skipped := reloadAgyRexPanes(ReloadRexOptions{
			BlockID:       blockID,
			ExcludeBlocks: excludes,
			Force:         force,
			AccountSlot:   mgr.ActiveSlotNum(),
			TargetSlot:    targetSlot,
		})
		if skipped > 0 {
			fmt.Printf("Reloaded %d Rex agy pane(s) (skipped %d busy pane(s)).\n", n, skipped)
		} else {
			fmt.Printf("Reloaded %d Rex agy pane(s).\n", n)
		}
		return 0
	}
	n := 0
	if st.ReloadedPanes != nil {
		n = *st.ReloadedPanes
	}
	skipped := 0
	if st.SkippedBusy != nil {
		skipped = *st.SkippedBusy
	}
	if skipped > 0 {
		fmt.Printf("Reloaded %d Rex agy pane(s) (skipped %d busy pane(s)).\n", n, skipped)
	} else {
		fmt.Printf("Reloaded %d Rex agy pane(s).\n", n)
	}
	return 0
}

func printHelp() {
	fmt.Printf(`agy-acc %s — Multi-Account Isolation, Keychain Helper & Usage Monitor for Antigravity CLI

Concurrent CLI Launchers:
  agy / agy1                                           Launch Slot #1 (primary ~ Keychain)
  agy2 / agy3 / agy<N>                                 Launch Slot #N concurrently (isolated ~/.agy-N Keychain)

Account Commands:
  agy-acc [status|usage] [-r|--refresh] [--json]       Show account slots and live model quota bars
  agy-acc add [label]                                  Sign into a new Google account in the next isolated slot
  agy-acc login <slot> [label]                         Sign in / re-authenticate a specific slot (auto-saves on OAuth)
  agy-acc swap <slotA> <slotB>                         Swap two slot numbers and re-sync their Keychains
  agy-acc use <slot> [--reload-rex] [--force]          Switch Slot #1's primary Keychain to a saved account
  agy-acc capture [slot] [label]                       Import the current primary macOS Keychain session
  agy-acc label <slot> <label>                         Rename an account slot
  agy-acc remove <slot>                                Remove a saved slot from slots.json

Service & Diagnostics:
  agy-acc service <install|uninstall|restart|status|logs>
                                                       Manage the macOS LaunchAgent background daemon
  agy-acc doctor [--fix] [--json]                      Inspect & repair isolated Keychains, launchers, and daemon
  agy-acc daemon [--addr 127.0.0.1:18991]              Run loopback HTTP + WebSocket helper daemon in foreground
  agy-acc reload-rex [--block <id>] [--slot <N>]       Restart idle Rex terminal pane(s) (optional Rex integration)
  agy-acc version                                      Print version
`, appVersion)
}
