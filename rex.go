package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const spinnerGlyphs = "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏◐◓◑◒✻✽✶✢"

var pidSlotMap sync.Map // map[int]int: agy foreground PID -> 1-based account slot

func recordPaneAccountSlot(pid, slot int) {
	if pid > 0 && slot > 0 {
		pidSlotMap.Store(pid, slot)
	}
}

func lookupPaneAccountSlot(pid int) int {
	if pid <= 0 {
		return 0
	}
	if v, ok := pidSlotMap.Load(pid); ok {
		if slot, ok := v.(int); ok && slot > 0 {
			return slot
		}
	}
	return 0
}

// parseAccountSlotFromPsEnv extracts the 1-based account slot from `ps eww -o command= -p <pid>` output.
func parseAccountSlotFromPsEnv(psOut string, userHome string, defaultPrimarySlot int) int {
	baseHome := filepath.Clean(strings.TrimSpace(userHome))
	if baseHome == "" || baseHome == "." {
		baseHome = resolveUserHome()
	}
	isoPrefix := baseHome + "/.agy-"

	var homeVal string
	for _, tok := range strings.Fields(psOut) {
		if strings.HasPrefix(tok, "AGY_ACCOUNT_SLOT=") {
			raw := strings.TrimPrefix(tok, "AGY_ACCOUNT_SLOT=")
			if n, err := strconv.Atoi(raw); err == nil && n >= 1 {
				return n
			}
		}
		if homeVal == "" && strings.HasPrefix(tok, "HOME=") {
			homeVal = strings.TrimPrefix(tok, "HOME=")
		}
	}

	if homeVal != "" {
		cleanHome := filepath.Clean(homeVal)
		if strings.HasPrefix(cleanHome, isoPrefix) {
			rest := strings.TrimPrefix(cleanHome, isoPrefix)
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				rest = rest[:slash]
			}
			if n, err := strconv.Atoi(rest); err == nil && n >= 2 {
				return n
			}
		}
		if cleanHome == baseHome && defaultPrimarySlot > 0 {
			return defaultPrimarySlot
		}
	}
	return 0
}

func detectProcessAccountSlot(pid int, userHome string, defaultPrimarySlot int) int {
	if pid <= 0 {
		return 0
	}
	if cached := lookupPaneAccountSlot(pid); cached > 0 {
		return cached
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "eww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	slot := parseAccountSlotFromPsEnv(string(out), userHome, defaultPrimarySlot)
	if slot > 0 {
		recordPaneAccountSlot(pid, slot)
	}
	return slot
}

func projectFromCWD(cwd, sessionLabel string) string {
	trimmed := strings.TrimSpace(cwd)
	if trimmed != "" {
		cleaned := filepath.Clean(trimmed)
		if cleaned != "" && cleaned != "." && cleaned != "/" {
			base := filepath.Base(cleaned)
			if base != "" && base != "." && base != "/" {
				return base
			}
		}
	}
	if lbl := strings.TrimSpace(sessionLabel); lbl != "" {
		return lbl
	}
	return "terminal"
}

func rexAvailable() bool {
	return resolveRexBinary() != ""
}

func runRexCmd(timeout time.Duration, args ...string) ([]byte, error) {
	rexBin := resolveRexBinary()
	if rexBin == "" {
		return nil, os.ErrNotExist
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, rexBin, args...)
	return cmd.Output()
}

type rexLSResp struct {
	Sessions []struct {
		SessionID string `json:"session_id"`
		Label     string `json:"label"`
	} `json:"sessions"`
}

type rexBlockLSResp struct {
	Blocks []struct {
		BlockID     string `json:"block_id"`
		CreatorName string `json:"creator_name"`
	} `json:"blocks"`
}

type rexProcessResp struct {
	Foreground *struct {
		PID  int    `json:"pid"`
		Name string `json:"name"`
		Path string `json:"path"`
		CWD  string `json:"cwd"`
	} `json:"foreground"`
	Ancestors []struct {
		PID  int    `json:"pid"`
		Name string `json:"name"`
	} `json:"ancestors"`
}

func isShellName(name string) bool {
	n := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "-")
	switch n {
	case "zsh", "bash", "fish", "sh":
		return true
	default:
		return false
	}
}

func isForegroundAgy(p *rexProcessResp) bool {
	if p == nil || p.Foreground == nil {
		return false
	}
	return p.Foreground.Name == "agy" || strings.HasSuffix(p.Foreground.Path, "/agy")
}

func hasShellAncestor(p *rexProcessResp) bool {
	if p == nil {
		return false
	}
	for _, a := range p.Ancestors {
		if isShellName(a.Name) {
			return true
		}
	}
	return false
}

func queryBlockProcess(sessionID, blockID string) (*rexProcessResp, error) {
	out, err := runRexCmd(4*time.Second, "block", "call", "-s", sessionID, "-b", blockID, "process", "{}")
	if err != nil {
		return nil, err
	}
	var proc rexProcessResp
	if err := json.Unmarshal(out, &proc); err != nil {
		return nil, err
	}
	return &proc, nil
}

// stripANSI removes ANSI CSI and OSC escape sequences from terminal text.
func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	n := len(s)
	for i := 0; i < n; i++ {
		if s[i] == '\x1b' && i+1 < n {
			next := s[i+1]
			if next == '[' {
				// CSI sequence: ESC [ ... final byte (0x40..0x7E)
				i += 2
				for i < n && (s[i] < 0x40 || s[i] > 0x7e) {
					i++
				}
				continue
			}
			if next == ']' {
				// OSC sequence: ESC ] ... BEL or ST (ESC \)
				i += 2
				for i < n {
					if s[i] == '\x07' {
						break
					}
					if s[i] == '\x1b' && i+1 < n && s[i+1] == '\\' {
						i++
						break
					}
					i++
				}
				continue
			}
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

func bottomNonEmptyLines(screen string, maxLines int) []string {
	cleaned := stripANSI(screen)
	rawLines := strings.Split(cleaned, "\n")
	nonEmpty := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		t := strings.TrimSpace(line)
		if t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	if len(nonEmpty) > maxLines {
		return nonEmpty[len(nonEmpty)-maxLines:]
	}
	return nonEmpty
}

func containsSpinnerGlyph(line string) bool {
	for _, r := range line {
		if (r >= 0x2801 && r <= 0x28ff) || strings.ContainsRune(spinnerGlyphs, r) {
			return true
		}
	}
	return false
}

// analyzeScreenBusy inspects the bottom ~15 non-empty lines of a captured Rex pane
// for active Bubble Tea turn / permission markers and checks whether an idle composer prompt is visible.
func analyzeScreenBusy(screen string) (busy bool, reason string, idlePrompt bool) {
	lines := bottomNonEmptyLines(screen, 15)
	for _, line := range lines {
		low := strings.ToLower(line)
		if strings.Contains(low, "allow once") || strings.Contains(low, "always allow") {
			return true, "waiting approval", false
		}
		if strings.Contains(low, "esc to interrupt") ||
			strings.Contains(low, "ctrl+c to interrupt") ||
			strings.Contains(low, "esc to cancel") ||
			strings.Contains(low, "ctrl+c to cancel") {
			return true, "working", false
		}
		if strings.Contains(low, "● agent(") || strings.Contains(low, "subagent(s)") {
			return true, "swarm active", false
		}
		if containsSpinnerGlyph(line) {
			for _, kw := range []string{"thinking", "processing", "running", "working", "generating", "waiting", "swarm"} {
				if strings.Contains(low, kw) {
					return true, kw, false
				}
			}
		}
	}

	tail := lines
	if len(tail) > 8 {
		tail = tail[len(tail)-8:]
	}
	for _, line := range tail {
		low := strings.ToLower(line)
		if strings.Contains(low, "? for shortcuts") ||
			strings.Contains(low, "see keyboard shortcuts") ||
			strings.Contains(low, "shift+tab to cycle") {
			idlePrompt = true
			break
		}
		stripped := strings.TrimLeft(line, " \t│┃╭╰├┤▎▍▌▊█")
		if strings.HasPrefix(stripped, ">") || strings.HasPrefix(stripped, "❯") {
			idlePrompt = true
			break
		}
	}
	return false, "", idlePrompt
}

// parseEtimeSeconds parses BSD ps elapsed time strings ([dd-]hh:mm:ss or mm:ss).
func parseEtimeSeconds(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	days := 0
	if dash := strings.IndexByte(s, '-'); dash >= 0 {
		d, err := strconv.Atoi(s[:dash])
		if err == nil && d > 0 {
			days = d
		}
		s = s[dash+1:]
	}
	parts := strings.Split(s, ":")
	switch len(parts) {
	case 2:
		m, _ := strconv.Atoi(parts[0])
		sec, _ := strconv.Atoi(parts[1])
		return days*86400 + m*60 + sec
	case 3:
		h, _ := strconv.Atoi(parts[0])
		m, _ := strconv.Atoi(parts[1])
		sec, _ := strconv.Atoi(parts[2])
		return days*86400 + h*3600 + m*60 + sec
	default:
		sec, _ := strconv.Atoi(s)
		return days*86400 + sec
	}
}

func isShortLivedToolName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "git", "go", "curl", "rg", "rex", "python", "python3", "sh", "zsh", "bash":
		return true
	default:
		return false
	}
}

// containsTransientToolProcess parses `ps -o pid=,etime=,ucomm=,args=` output for child processes of agyPID,
// ignoring persistent MCP stdio servers (`rea`, `opencli`, `mcp`, or long-lived daemons) and returning true
// if a transient tool command is running.
func containsTransientToolProcess(psOutput string) bool {
	for _, rawLine := range strings.Split(psOutput, "\n") {
		fields := strings.Fields(rawLine)
		if len(fields) < 3 {
			continue
		}
		etimeSec := parseEtimeSeconds(fields[1])
		ucomm := strings.ToLower(filepath.Base(fields[2]))
		fullArgs := strings.ToLower(strings.Join(fields[2:], " "))

		// Ignore persistent MCP stdio servers and long-lived background daemons
		if ucomm == "rea" || ucomm == "opencli" ||
			strings.Contains(fullArgs, "opencli") ||
			strings.Contains(fullArgs, "/rea") ||
			strings.Contains(fullArgs, "rea ") ||
			strings.Contains(fullArgs, "mcp") ||
			etimeSec >= 60 {
			continue
		}

		if isShortLivedToolName(ucomm) {
			return true
		}
		if len(fields) >= 4 {
			arg0Base := strings.ToLower(filepath.Base(fields[3]))
			if isShortLivedToolName(arg0Base) {
				return true
			}
		}
	}
	return false
}

func hasTransientToolChild(agyPID int) bool {
	if agyPID <= 0 {
		return false
	}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel1()
	pgOut, err := exec.CommandContext(ctx1, "/usr/bin/pgrep", "-P", strconv.Itoa(agyPID)).Output()
	if err != nil {
		return false
	}
	var pids []string
	for _, line := range strings.Split(strings.TrimSpace(string(pgOut)), "\n") {
		p := strings.TrimSpace(line)
		if p != "" {
			if _, err := strconv.Atoi(p); err == nil {
				pids = append(pids, p)
			}
		}
	}
	if len(pids) == 0 {
		return false
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel2()
	psOut, err := exec.CommandContext(ctx2, "/bin/ps", "-o", "pid=,etime=,ucomm=,args=", "-p", strings.Join(pids, ",")).Output()
	if err != nil {
		return false
	}
	return containsTransientToolProcess(string(psOut))
}

// detectPaneBusy determines whether an open `agy` Rex pane is actively generating, streaming,
// waiting for permission approval, or executing a tool command.
func detectPaneBusy(sessionID, blockID string, agyPID int) (busy bool, reason string) {
	out1, err1 := runRexCmd(2*time.Second, "capture", "-s", sessionID, "-b", blockID, "--trim")
	snap1 := ""
	idlePrompt := false
	if err1 == nil {
		snap1 = strings.TrimSpace(string(out1))
		if b, r, idle := analyzeScreenBusy(snap1); b {
			return true, r
		} else {
			idlePrompt = idle
		}
	}

	time.Sleep(180 * time.Millisecond)

	out2, err2 := runRexCmd(2*time.Second, "capture", "-s", sessionID, "-b", blockID, "--trim")
	if err2 == nil {
		snap2 := strings.TrimSpace(string(out2))
		if b, r, idle := analyzeScreenBusy(snap2); b {
			return true, r
		} else {
			idlePrompt = idle
		}
		if err1 == nil && snap1 != snap2 {
			return true, "streaming"
		}
	}

	if agyPID > 0 && !idlePrompt && hasTransientToolChild(agyPID) {
		return true, "running tool"
	}
	return false, ""
}

// listAgyRexPanes enumerates all open Rex terminal blocks running `agy` inside a shell.
func listAgyRexPanes() []RexPane {
	return listAgyRexPanesWithDefault(resolveUserHome(), 1)
}

func listAgyRexPanesWithDefault(userHome string, defaultPrimarySlot int) []RexPane {
	if !rexAvailable() {
		return []RexPane{}
	}
	lsOut, err := runRexCmd(4*time.Second, "ls", "--json")
	if err != nil {
		return []RexPane{}
	}
	var sessions rexLSResp
	if err := json.Unmarshal(lsOut, &sessions); err != nil || len(sessions.Sessions) == 0 {
		return []RexPane{}
	}

	type candidate struct {
		idx          int
		sessionID    string
		sessionLabel string
		blockID      string
	}
	var candidates []candidate
	idx := 0
	for _, s := range sessions.Sessions {
		if s.SessionID == "" {
			continue
		}
		bOut, err := runRexCmd(4*time.Second, "block", "ls", "-s", s.SessionID, "--json")
		if err != nil {
			continue
		}
		var bl rexBlockLSResp
		if err := json.Unmarshal(bOut, &bl); err != nil {
			continue
		}
		for _, b := range bl.Blocks {
			if b.CreatorName == "com.superlogical.terminal" && b.BlockID != "" {
				candidates = append(candidates, candidate{
					idx:          idx,
					sessionID:    s.SessionID,
					sessionLabel: s.Label,
					blockID:      b.BlockID,
				})
				idx++
			}
		}
	}

	if len(candidates) == 0 {
		return []RexPane{}
	}

	results := make([]*RexPane, len(candidates))
	sem := make(chan struct{}, 12)
	var wg sync.WaitGroup
	for _, c := range candidates {
		c := c
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			proc, err := queryBlockProcess(c.sessionID, c.blockID)
			if err != nil || proc == nil {
				return
			}
			if isForegroundAgy(proc) && hasShellAncestor(proc) {
				pid := proc.Foreground.PID
				cwd := proc.Foreground.CWD
				busy, reason := detectPaneBusy(c.sessionID, c.blockID, pid)
				results[c.idx] = &RexPane{
					SessionID:    c.sessionID,
					SessionLabel: c.sessionLabel,
					BlockID:      c.blockID,
					PID:          pid,
					CWD:          cwd,
					Project:      projectFromCWD(cwd, c.sessionLabel),
					Busy:         busy,
					BusyReason:   reason,
					AccountSlot:  detectProcessAccountSlot(pid, userHome, defaultPrimarySlot),
				}
			}
		}()
	}
	wg.Wait()

	panes := make([]RexPane, 0, len(candidates))
	for _, r := range results {
		if r != nil {
			panes = append(panes, *r)
		}
	}
	return panes
}

type ReloadRexOptions struct {
	BlockID       string
	IncludeBlocks []string
	ExcludeBlocks []string
	Force         bool
	AccountSlot   int // fallback primary slot when pane.AccountSlot == 0
	TargetSlot    int // optional explicit slot override (>0 moves/restarts pane onto TargetSlot)
}

var rexReloadMu sync.Mutex

// paneLaunchCommand computes the shell command and resulting 1-based slot for restarting or moving a Rex pane.
func paneLaunchCommand(localBinDir string, pane RexPane, opts ReloadRexOptions) (launchCmd string, resolvedSlot int) {
	binDir := filepath.Clean(strings.TrimSpace(localBinDir))
	if binDir == "" || binDir == "." {
		binDir = resolveLocalBinDir()
	}

	curSlot := pane.AccountSlot
	if curSlot <= 0 {
		curSlot = opts.AccountSlot
	}
	if curSlot <= 0 {
		curSlot = 1
	}

	resolvedSlot = curSlot
	switchingSlot := false
	if opts.TargetSlot > 0 {
		resolvedSlot = opts.TargetSlot
		if pane.AccountSlot > 0 && opts.TargetSlot != pane.AccountSlot {
			switchingSlot = true
		}
	}

	if switchingSlot {
		if resolvedSlot <= 1 {
			for _, candidate := range []string{"agy1", "agyx1", "agyx"} {
				p := filepath.Join(binDir, candidate)
				if st, err := os.Stat(p); err == nil && !st.IsDir() {
					return p, 1
				}
			}
			return "agy --dangerously-skip-permissions", 1
		}
		return filepath.Join(binDir, "agy"+strconv.Itoa(resolvedSlot)), resolvedSlot
	}

	// Same-slot restart: resume conversation via `-c`
	if resolvedSlot <= 1 {
		return agyResumeCmd, 1
	}
	return filepath.Join(binDir, "agy"+strconv.Itoa(resolvedSlot)) + " -c", resolvedSlot
}

func reloadPanesWithCmdExecutor(
	panes []RexPane,
	opts ReloadRexOptions,
	execCmdFn func(sessionID, blockID, launchCmd string, accountSlot int) bool,
) (reloaded int, skippedBusy int) {
	excluded := make(map[string]bool, len(opts.ExcludeBlocks))
	for _, b := range opts.ExcludeBlocks {
		b = strings.TrimSpace(b)
		if b != "" {
			excluded[b] = true
		}
	}

	included := make(map[string]bool, len(opts.IncludeBlocks)+1)
	if single := strings.TrimSpace(opts.BlockID); single != "" {
		included[single] = true
	}
	for _, b := range opts.IncludeBlocks {
		b = strings.TrimSpace(b)
		if b != "" {
			included[b] = true
		}
	}

	targets := make([]RexPane, 0, len(panes))
	for _, p := range panes {
		if excluded[p.BlockID] {
			continue
		}
		if len(included) > 0 && !included[p.BlockID] {
			continue
		}
		// CRITICAL: Never interrupt a busy agent pane unless Force == true.
		if !opts.Force && p.Busy {
			skippedBusy++
			continue
		}
		targets = append(targets, p)
	}
	if len(targets) == 0 {
		return 0, skippedBusy
	}

	localBin := resolveLocalBinDir()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, pane := range targets {
		pane := pane
		launchCmd, resolvedSlot := paneLaunchCommand(localBin, pane, opts)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if execCmdFn(pane.SessionID, pane.BlockID, launchCmd, resolvedSlot) {
				mu.Lock()
				reloaded++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return reloaded, skippedBusy
}

func reloadPanesWithExecutor(
	panes []RexPane,
	opts ReloadRexOptions,
	reloadFn func(sessionID, blockID string, accountSlot int) bool,
) (reloaded int, skippedBusy int) {
	return reloadPanesWithCmdExecutor(panes, opts, func(sessionID, blockID, _ string, accountSlot int) bool {
		return reloadFn(sessionID, blockID, accountSlot)
	})
}

// reloadAgyRexPanes cleanly exits target `agy` TUI panes via double ctrl+c,
// verifies foreground returned to the shell, and resumes each pane on its own (or target) account slot.
// Busy panes are skipped unless opts.Force is true.
func reloadAgyRexPanes(opts ReloadRexOptions) (reloaded int, skippedBusy int) {
	rexReloadMu.Lock()
	defer rexReloadMu.Unlock()

	if !rexAvailable() {
		return 0, 0
	}

	defaultPrimary := opts.AccountSlot
	if defaultPrimary <= 0 {
		defaultPrimary = 1
	}
	panes := listAgyRexPanesWithDefault(resolveUserHome(), defaultPrimary)
	return reloadPanesWithCmdExecutor(panes, opts, reloadSingleRexPaneWithCmd)
}

func reloadSingleRexPane(sessionID, blockID string, accountSlot int) bool {
	cmd := agyResumeCmd
	if accountSlot >= 2 {
		cmd = filepath.Join(resolveLocalBinDir(), "agy"+strconv.Itoa(accountSlot)) + " -c"
	}
	return reloadSingleRexPaneWithCmd(sessionID, blockID, cmd, accountSlot)
}

func reloadSingleRexPaneWithCmd(sessionID, blockID, launchCmd string, accountSlot int) bool {
	if strings.TrimSpace(launchCmd) == "" {
		launchCmd = agyResumeCmd
	}
	// 1. Send double ctrl+c (120ms apart) required by agy TUI to exit
	_, _ = runRexCmd(3*time.Second, "send-key", "-s", sessionID, "-b", blockID, "ctrl+c")
	time.Sleep(120 * time.Millisecond)
	_, _ = runRexCmd(3*time.Second, "send-key", "-s", sessionID, "-b", blockID, "ctrl+c")

	// 2. Poll every 150ms for up to 3s until foreground is no longer agy
	start := time.Now()
	deadline := start.Add(3 * time.Second)
	sentExtra := false
	exited := false

	for time.Now().Before(deadline) {
		time.Sleep(150 * time.Millisecond)
		proc, err := queryBlockProcess(sessionID, blockID)
		if err != nil {
			continue
		}
		if proc.Foreground == nil || (!isForegroundAgy(proc) && proc.Foreground.Name != "agy") {
			exited = true
			break
		}
		if !sentExtra && time.Since(start) >= 1200*time.Millisecond {
			sentExtra = true
			_, _ = runRexCmd(3*time.Second, "send-key", "-s", sessionID, "-b", blockID, "ctrl+c")
		}
	}

	if !exited {
		return false
	}

	// 3. ONLY after confirming foreground != "agy", launch/resume slot command
	time.Sleep(60 * time.Millisecond)
	if _, err := runRexCmd(3*time.Second, "send", "-s", sessionID, "-b", blockID, launchCmd); err != nil {
		return false
	}
	if _, err := runRexCmd(3*time.Second, "send-key", "-s", sessionID, "-b", blockID, "enter"); err != nil {
		return false
	}

	// 4. Poll up to ~800ms to capture the newly spawned foreground `agy` PID -> accountSlot mapping
	if accountSlot > 0 {
		pidDeadline := time.Now().Add(800 * time.Millisecond)
		for time.Now().Before(pidDeadline) {
			time.Sleep(120 * time.Millisecond)
			proc, err := queryBlockProcess(sessionID, blockID)
			if err == nil && isForegroundAgy(proc) && proc.Foreground.PID > 0 {
				recordPaneAccountSlot(proc.Foreground.PID, accountSlot)
				break
			}
		}
	}
	return true
}

// detectCurrentRexBlock returns the Rex block_id of the caller's terminal (if running inside Rex).
func detectCurrentRexBlock() string {
	for _, envKey := range []string{"REX_BLOCK_ID", "REX_BLOCK"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); strings.HasPrefix(v, "block:") {
			return v
		}
	}
	if !rexAvailable() {
		return ""
	}
	out, err := runRexCmd(2*time.Second, "whoami", "--json")
	if err != nil {
		return ""
	}
	var w struct {
		BlockID string `json:"block_id"`
	}
	if json.Unmarshal(out, &w) == nil {
		return strings.TrimSpace(w.BlockID)
	}
	return ""
}
