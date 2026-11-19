package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Manager struct {
	mu                    sync.Mutex
	slotsPath             string
	userHome              string
	localBinDir           string
	agyBin                string
	enableIsolation       bool
	enableCLITokenRefresh bool
	state                 StoredState
	lastModTime           time.Time
	httpClient            *http.Client
	cloudCodeURLs         []string
	aiCodeURL             string
}

func NewManager(slotsPath string) *Manager {
	defaultFile := resolveSlotsFile()
	if slotsPath == "" {
		slotsPath = defaultFile
	}
	isProd := filepath.Clean(slotsPath) == filepath.Clean(defaultFile)
	m := &Manager{
		slotsPath: slotsPath,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		cloudCodeURLs: []string{prodCloudCodeBaseURL, dailyCloudCodeBaseURL},
		aiCodeURL:     aiCodeBaseURL,
	}
	if isProd {
		m.userHome = resolveUserHome()
		m.localBinDir = resolveLocalBinDir()
		m.agyBin = resolveAgyBinary()
		m.enableIsolation = true
		m.enableCLITokenRefresh = true
	}
	m.mu.Lock()
	_ = m.loadLocked()
	m.mu.Unlock()
	return m
}

func (m *Manager) effectiveUserHome() string {
	if strings.TrimSpace(m.userHome) != "" {
		return m.userHome
	}
	return resolveUserHome()
}

func (m *Manager) agyBinPath() string {
	if strings.TrimSpace(m.agyBin) != "" {
		return m.agyBin
	}
	return resolveAgyBinary()
}

func (m *Manager) getCloudCodeURLs() []string {
	if len(m.cloudCodeURLs) > 0 {
		return m.cloudCodeURLs
	}
	return []string{prodCloudCodeBaseURL, dailyCloudCodeBaseURL}
}

func (m *Manager) getAICodeURL() string {
	if m.aiCodeURL != "" {
		return m.aiCodeURL
	}
	return aiCodeBaseURL
}

func userAgentHeader() string {
	return fmt.Sprintf(
		"antigravity/%s (aidev_client; os_type=%s; arch=%s; cl=%s; auth_method=consumer; antigravity-cli/%s)",
		antigravityVersion,
		runtime.GOOS,
		runtime.GOARCH,
		antigravityBuildCL,
		antigravityVersion,
	)
}

func (m *Manager) reloadIfChangedLocked() {
	st, err := os.Stat(m.slotsPath)
	if err != nil {
		return
	}
	if !m.lastModTime.IsZero() && !st.ModTime().After(m.lastModTime) {
		return
	}
	_ = m.loadLocked()
}

func (m *Manager) loadLocked() error {
	data, err := os.ReadFile(m.slotsPath)
	if err != nil {
		if os.IsNotExist(err) {
			b := false
			m.state = StoredState{
				AutoReloadRex:   &b,
				MigratedV2:      true,
				MigratedQuotaV2: true,
				UpdatedAt:       time.Now().UnixMilli(),
				Slots:           []*AccountSlot{},
			}
			return nil
		}
		return err
	}
	// Ensure 0600 permissions on existing file
	_ = os.Chmod(m.slotsPath, 0o600)

	var s StoredState
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s.Slots == nil {
		s.Slots = []*AccountSlot{}
	}
	for _, sl := range s.Slots {
		if sl.Groups == nil {
			sl.Groups = []QuotaGroup{}
		}
		for i := range sl.Groups {
			if sl.Groups[i].Buckets == nil {
				sl.Groups[i].Buckets = []QuotaBucket{}
			}
		}
	}

	needsMigrationSave := false
	if !s.MigratedV2 {
		// One-time v2 migration: safe per-pane switching defaults autoReloadRex to false.
		b := false
		s.AutoReloadRex = &b
		s.MigratedV2 = true
		needsMigrationSave = true
	} else if s.AutoReloadRex == nil {
		b := false
		s.AutoReloadRex = &b
	}
	if !s.MigratedQuotaV2 {
		// Ensure slots with valid tokens missing Gemini Weekly + 5-Hour buckets immediately re-fetch v2 quota.
		s.MigratedQuotaV2 = true
		now := time.Now()
		for _, sl := range s.Slots {
			if !geminiHasBothWindows(sl.Groups) && parseTokenBlob(sl.RawValue).isAccessTokenValid(now) {
				sl.QuotaUpdatedAt = 0
				sl.LastRefreshTry = 0
			}
		}
		needsMigrationSave = true
	}
	for _, sl := range s.Slots {
		if sl.QuotaUpdatedAt == 0 && len(sl.Groups) > 0 && s.UpdatedAt > 0 {
			sl.QuotaUpdatedAt = s.UpdatedAt
			needsMigrationSave = true
		}
	}

	sortSlots(s.Slots)
	m.state = s
	if needsMigrationSave {
		_ = m.saveLocked()
		return nil
	}
	if st, err := os.Stat(m.slotsPath); err == nil {
		m.lastModTime = st.ModTime()
	}
	return nil
}

func (m *Manager) saveLocked() error {
	dir := filepath.Dir(m.slotsPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	sortSlots(m.state.Slots)
	m.state.UpdatedAt = time.Now().UnixMilli()

	data, err := json.MarshalIndent(m.state, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := m.slotsPath + ".tmp"
	if err := os.WriteFile(tmpPath, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, m.slotsPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(m.slotsPath, 0o600)
	if st, err := os.Stat(m.slotsPath); err == nil {
		m.lastModTime = st.ModTime()
	}
	return nil
}

func sortSlots(slots []*AccountSlot) {
	sort.Slice(slots, func(i, j int) bool {
		return slots[i].Slot < slots[j].Slot
	})
}

func (m *Manager) ActiveSlotNum() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloadIfChangedLocked()
	for _, s := range m.state.Slots {
		if s.ID == m.state.ActiveID {
			return s.Slot
		}
	}
	return 0
}

func (m *Manager) nextSlotNumLocked(preferred int) int {
	used := make(map[int]bool, len(m.state.Slots))
	for _, s := range m.state.Slots {
		used[s.Slot] = true
	}
	if preferred > 0 && !used[preferred] {
		return preferred
	}
	n := 1
	for used[n] {
		n++
	}
	return n
}

func (m *Manager) findSlotByRefLocked(ref string) *AccountSlot {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	for _, s := range m.state.Slots {
		if s.ID == ref || strconv.Itoa(s.Slot) == ref {
			return s
		}
	}
	for _, s := range m.state.Slots {
		if (s.Email != "" && strings.EqualFold(s.Email, ref)) || (s.Label != "" && strings.EqualFold(s.Label, ref)) {
			return s
		}
	}
	return nil
}

// syncFromKeyringLocked reads the primary userHome macOS Keychain ("gemini"/"antigravity") and syncs/auto-adds slots.
// Returns (changed, matchedOrCreatedSlot).
func (m *Manager) syncFromKeyringLocked(preferredSlot int, preferredLabel string) (bool, *AccountSlot) {
	if !m.enableIsolation || strings.TrimSpace(m.userHome) == "" {
		return false, nil
	}
	return m.syncFromHomeKeyringLocked(m.userHome, true, preferredSlot, preferredLabel)
}

func (m *Manager) syncFromHomeKeyringLocked(homeDir string, isPrimaryHome bool, preferredSlot int, preferredLabel string) (bool, *AccountSlot) {
	m.reloadIfChangedLocked()

	raw, err := readKeychainInHome(m.effectiveUserHome(), homeDir)
	if err != nil || strings.TrimSpace(raw) == "" {
		return false, nil
	}

	now := time.Now()
	tok := parseTokenBlob(raw)
	if !tok.Valid {
		return false, nil
	}

	if tok.Email == "" && tok.isAccessTokenValid(now) {
		if email := m.fetchUserInfoEmail(tok.AccessToken); email != "" {
			tok.Email = email
		}
	}

	// Match existing slot by email, refresh_token, or preferredSlot override during explicit login/capture
	var matched *AccountSlot
	for _, s := range m.state.Slots {
		sTok := parseTokenBlob(s.RawValue)
		if tok.Email != "" && ((s.Email != "" && strings.EqualFold(s.Email, tok.Email)) || (sTok.Email != "" && strings.EqualFold(sTok.Email, tok.Email))) {
			matched = s
			break
		}
		if tok.RefreshToken != "" && sTok.RefreshToken != "" && tok.RefreshToken == sTok.RefreshToken {
			matched = s
			break
		}
		if s.RawValue == raw {
			matched = s
			break
		}
	}

	// If explicit capture/login specified an existing slot number that had no different email conflict:
	if matched == nil && preferredSlot > 0 {
		if existing := m.findSlotByRefLocked(strconv.Itoa(preferredSlot)); existing != nil {
			matched = existing
		}
	}

	dirty := false
	if matched != nil {
		if isPrimaryHome && m.state.ActiveID != matched.ID {
			m.state.ActiveID = matched.ID
			dirty = true
		}
		if tok.Email != "" && !strings.EqualFold(matched.Email, tok.Email) {
			matched.Email = tok.Email
			matched.Tier = normalizeTier(tok.Tier)
			matched.ProjectID = tok.ProjectID
			matched.Groups = nil
			matched.QuotaUpdatedAt = 0
			dirty = true
		} else if tok.Email != "" && matched.Email != tok.Email {
			matched.Email = tok.Email
			dirty = true
		}
		if preferredLabel != "" && matched.Label != preferredLabel {
			matched.Label = preferredLabel
			dirty = true
		}
		if tok.Tier != "" && matched.Tier == "" {
			matched.Tier = normalizeTier(tok.Tier)
			dirty = true
		}
		if tok.ProjectID != "" && matched.ProjectID == "" {
			matched.ProjectID = tok.ProjectID
			dirty = true
		}
		if matched.RawValue != raw {
			matched.RawValue = raw
			matched.AuthError = ""
			dirty = true
		}
		if dirty {
			_ = m.saveLocked()
		}
		return dirty, matched
	}

	// Auto-add new slot
	slotNum := m.nextSlotNumLocked(preferredSlot)
	slotID := strconv.Itoa(slotNum)
	label := strings.TrimSpace(preferredLabel)
	if label == "" {
		label = "Account " + slotID
	}
	newSlot := &AccountSlot{
		ID:        slotID,
		Slot:      slotNum,
		Label:     label,
		Email:     tok.Email,
		Tier:      normalizeTier(tok.Tier),
		ProjectID: tok.ProjectID,
		RawValue:  raw,
		AuthError: "",
		Groups:    []QuotaGroup{},
	}
	m.state.Slots = append(m.state.Slots, newSlot)
	if isPrimaryHome || m.state.ActiveID == "" {
		m.state.ActiveID = newSlot.ID
	}
	_ = m.saveLocked()

	// Ensure isolated home & launchers exist for the new slot
	if newSlot.Slot >= 1 && m.localBinDir != "" {
		_ = ensureSlotLauncherScripts(m.effectiveUserHome(), m.localBinDir, m.agyBinPath(), newSlot.Slot)
	}
	if newSlot.Slot >= 2 {
		if isoHome, err := ensureIsolatedHomeLayout(m.effectiveUserHome(), newSlot.Slot); err == nil {
			_ = writeKeychainInHome(m.effectiveUserHome(), isoHome, newSlot.RawValue)
		}
	}

	// Immediately fetch tier, project, and initial quota for the newly imported slot
	_ = m.refreshSlotQuotaLocked(newSlot, true, now)
	_ = m.saveLocked()
	return true, newSlot
}

func normalizeTier(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	switch {
	case strings.Contains(low, "ultra"):
		return "Ultra"
	case strings.Contains(low, "pro"):
		return "Pro"
	case low == "standard-tier" || strings.Contains(low, "standard"):
		return "Standard"
	case low == "free-tier" || low == "antigravity" || low == "free":
		return "Free"
	default:
		return s
	}
}

func (m *Manager) fetchUserInfoEmail(accessToken string) string {
	req, err := http.NewRequest("GET", googleUserInfoURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return ""
	}
	var u struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(body, &u) == nil {
		return strings.TrimSpace(u.Email)
	}
	return ""
}

func applyResetRollover(slot *AccountSlot, nowMs int64) bool {
	changed := false
	for gi := range slot.Groups {
		for bi := range slot.Groups[gi].Buckets {
			b := &slot.Groups[gi].Buckets[bi]
			if b.ResetAt != nil && nowMs >= *b.ResetAt {
				b.RemainingPercent = 100
				b.UsedPercent = 0
				b.ResetAt = nil
				changed = true
			}
		}
	}
	return changed
}

func roundPct(frac float64) (rem float64, used float64) {
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	rem = math.Round(frac*10000) / 100
	used = math.Round((1-frac)*10000) / 100
	return rem, used
}

func (m *Manager) refreshSlotQuotaLocked(slot *AccountSlot, force bool, now time.Time) bool {
	nowMs := now.UnixMilli()
	if slot.Groups == nil {
		slot.Groups = []QuotaGroup{}
	}

	// 10-minute cache check when not forced
	if !force && slot.QuotaUpdatedAt > 0 && len(slot.Groups) > 0 && (nowMs-slot.QuotaUpdatedAt) < quotaCacheTTLMS {
		return applyResetRollover(slot, nowMs)
	}

	// 15-second cooldown check when forced (skip cooldown only on brand-new slot with QuotaUpdatedAt == 0)
	if force && slot.QuotaUpdatedAt > 0 && slot.LastRefreshTry > 0 && (nowMs-slot.LastRefreshTry) < refreshCooldownMS {
		return applyResetRollover(slot, nowMs)
	}

	tok := parseTokenBlob(slot.RawValue)
	if !tok.isAccessTokenValid(now) {
		if m.tryRefreshExpiredTokenViaCLI(slot, force, now) {
			now = time.Now()
			nowMs = now.UnixMilli()
			tok = parseTokenBlob(slot.RawValue)
		}
	}
	if !tok.isAccessTokenValid(now) {
		// Standby / expired token rule: keep cached groups, clear authError, roll over passed resetAt buckets
		changed := slot.AuthError != ""
		slot.AuthError = ""
		if applyResetRollover(slot, nowMs) {
			changed = true
		}
		return changed
	}

	slot.LastRefreshTry = nowMs
	dirty := false

	if slot.Email == "" {
		if email := m.fetchUserInfoEmail(tok.AccessToken); email != "" {
			slot.Email = email
			dirty = true
		}
	}

	// Resolve tier & projectId via :loadCodeAssist if unknown
	if slot.ProjectID == "" || slot.Tier == "" {
		proj, tier, status := m.callLoadCodeAssist(tok.AccessToken)
		if status == http.StatusUnauthorized {
			slot.AuthError = ""
			if applyResetRollover(slot, nowMs) {
				dirty = true
			}
			return dirty
		}
		if proj != "" && slot.ProjectID != proj {
			slot.ProjectID = proj
			dirty = true
		}
		if tier != "" && slot.Tier != tier {
			slot.Tier = tier
			dirty = true
		}
	}

	groups, status, errMsg := m.callRetrieveQuota(tok.AccessToken, slot.ProjectID, nowMs)
	if status == http.StatusUnauthorized {
		slot.AuthError = ""
		if applyResetRollover(slot, nowMs) {
			dirty = true
		}
		return dirty
	}
	if status != http.StatusOK {
		if errMsg == "" {
			errMsg = fmt.Sprintf("quota request failed (HTTP %d)", status)
		}
		if slot.AuthError != errMsg {
			slot.AuthError = errMsg
			dirty = true
		}
		if applyResetRollover(slot, nowMs) {
			dirty = true
		}
		return dirty
	}

	slot.Groups = groups
	slot.QuotaUpdatedAt = nowMs
	slot.AuthError = ""
	applyResetRollover(slot, nowMs)
	return true
}

func (m *Manager) callLoadCodeAssist(accessToken string) (projectID string, tier string, statusCode int) {
	payload := []byte(`{"metadata":{"ideType":"ANTIGRAVITY","platform":"PLATFORM_UNSPECIFIED","pluginType":"GEMINI"}}`)
	lastStatus := 0
	for _, baseURL := range m.getCloudCodeURLs() {
		req, err := http.NewRequest("POST", baseURL+"/v1internal:loadCodeAssist", bytes.NewReader(payload))
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", userAgentHeader())

		resp, err := m.httpClient.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		resp.Body.Close()
		lastStatus = resp.StatusCode
		if resp.StatusCode == http.StatusUnauthorized {
			return "", "", http.StatusUnauthorized
		}
		if resp.StatusCode != http.StatusOK {
			continue
		}

		var data map[string]any
		if err := json.Unmarshal(body, &data); err != nil {
			continue
		}

		switch p := data["cloudaicompanionProject"].(type) {
		case string:
			projectID = strings.TrimSpace(p)
		case map[string]any:
			projectID = firstNonEmptyStr(p, "id", "projectId")
		}

		if pt, ok := data["paidTier"].(map[string]any); ok {
			if rawTier := firstNonEmptyStr(pt, "name", "id"); rawTier != "" {
				tier = normalizeTier(rawTier)
			}
		}
		if tier == "" {
			if ct, ok := data["currentTier"].(map[string]any); ok {
				if rawTier := firstNonEmptyStr(ct, "name", "id"); rawTier != "" {
					tier = normalizeTier(rawTier)
				}
			}
		}
		return projectID, tier, http.StatusOK
	}
	return "", "", lastStatus
}

type upstreamSummaryBucket struct {
	BucketID           string   `json:"bucketId"`
	DisplayName        string   `json:"displayName"`
	Window             string   `json:"window"`
	RefreshWindowLabel string   `json:"refreshWindowLabel"`
	RemainingFraction  *float64 `json:"remainingFraction"`
	RemainingAmount    string   `json:"remainingAmount"`
	Disabled           bool     `json:"disabled"`
	ResetTime          string   `json:"resetTime"`
}

type upstreamSummaryGroup struct {
	DisplayName string                  `json:"displayName"`
	Description string                  `json:"description"`
	Buckets     []upstreamSummaryBucket `json:"buckets"`
}

type upstreamRawModelBucket struct {
	ModelID           string   `json:"modelId"`
	Model             string   `json:"model"`
	TokenType         string   `json:"tokenType"`
	QuotaType         string   `json:"quotaType"`
	RemainingFraction *float64 `json:"remainingFraction"`
	RemainingAmount   string   `json:"remainingAmount"`
	ResetTime         string   `json:"resetTime"`
}

type upstreamFlexibleQuotaResp struct {
	Groups       []upstreamSummaryGroup `json:"groups"`
	QuotaSummary *struct {
		Description string                 `json:"description"`
		Groups      []upstreamSummaryGroup `json:"groups"`
	} `json:"quotaSummary"`
	Buckets []upstreamRawModelBucket `json:"buckets"`
}

func (m *Manager) doQuotaPostAt(baseURL, accessToken, endpoint string, bodyBytes []byte) ([]byte, int, error) {
	req, err := http.NewRequest("POST", baseURL+endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgentHeader())

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	return b, resp.StatusCode, err
}

func (m *Manager) doQuotaGet(fullURL, accessToken string) ([]byte, int, error) {
	req, err := http.NewRequest("GET", fullURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgentHeader())

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	return b, resp.StatusCode, err
}

func slugifyGroupID(name string) (id string, display string) {
	low := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(low, "gemini"):
		return "gemini", "GEMINI MODELS"
	case strings.Contains(low, "claude"):
		return "claude", "CLAUDE AND GPT MODELS"
	default:
		var sb strings.Builder
		for _, r := range low {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				sb.WriteRune(r)
			} else if sb.Len() > 0 && !strings.HasSuffix(sb.String(), "-") {
				sb.WriteRune('-')
			}
		}
		res := strings.Trim(sb.String(), "-")
		if res == "" {
			res = "models"
		}
		return res, strings.ToUpper(strings.TrimSpace(name))
	}
}

func isWeeklyBucket(b QuotaBucket) bool {
	s := strings.ToLower(b.Window + " " + b.BucketID + " " + b.DisplayName)
	return strings.Contains(s, "week") || strings.Contains(s, "7d") || strings.Contains(s, "168h") || strings.Contains(s, "604800")
}

func isFiveHourBucket(b QuotaBucket) bool {
	s := strings.ToLower(b.Window + " " + b.BucketID + " " + b.DisplayName)
	return strings.Contains(s, "5h") ||
		strings.Contains(s, "five hour") ||
		strings.Contains(s, "5 hour") ||
		strings.Contains(s, "5-hour") ||
		strings.Contains(s, "18000")
}

func hasGroup(groups []QuotaGroup, id string) bool {
	for _, g := range groups {
		if g.ID == id && len(g.Buckets) > 0 {
			return true
		}
	}
	return false
}

func geminiHasBothWindows(groups []QuotaGroup) bool {
	for _, g := range groups {
		if g.ID != "gemini" {
			continue
		}
		hasWeekly := false
		has5h := false
		for _, b := range g.Buckets {
			if isWeeklyBucket(b) {
				hasWeekly = true
			}
			if isFiveHourBucket(b) {
				has5h = true
			}
		}
		return hasWeekly && has5h
	}
	return false
}

func sortGroupBuckets(buckets []QuotaBucket) {
	sort.SliceStable(buckets, func(i, j int) bool {
		rank := func(b QuotaBucket) int {
			switch {
			case isWeeklyBucket(b):
				return 0
			case isFiveHourBucket(b):
				return 1
			default:
				return 2
			}
		}
		return rank(buckets[i]) < rank(buckets[j])
	})
}

func sortQuotaGroups(groups []QuotaGroup) {
	for i := range groups {
		sortGroupBuckets(groups[i].Buckets)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		rank := func(id string) int {
			switch id {
			case "gemini":
				return 0
			case "claude":
				return 1
			default:
				return 2
			}
		}
		return rank(groups[i].ID) < rank(groups[j].ID)
	})
}

func mergeQuotaGroups(primary []QuotaGroup, extra []QuotaGroup) []QuotaGroup {
	if len(extra) == 0 {
		sortQuotaGroups(primary)
		return primary
	}
	out := make([]QuotaGroup, len(primary))
	copy(out, primary)

	for _, eg := range extra {
		if len(eg.Buckets) == 0 {
			continue
		}
		idx := -1
		for i := range out {
			if out[i].ID == eg.ID {
				idx = i
				break
			}
		}
		if idx < 0 {
			cp := eg
			bks := make([]QuotaBucket, len(eg.Buckets))
			copy(bks, eg.Buckets)
			cp.Buckets = bks
			out = append(out, cp)
			continue
		}

		// Merge any missing Weekly or 5-Hour bucket into the existing group
		cur := &out[idx]
		if cur.Description == "" && eg.Description != "" {
			cur.Description = eg.Description
		}
		curHasWeekly := false
		curHas5h := false
		existingIDs := make(map[string]bool, len(cur.Buckets))
		for _, b := range cur.Buckets {
			if b.BucketID != "" {
				existingIDs[b.BucketID] = true
			}
			if isWeeklyBucket(b) {
				curHasWeekly = true
			}
			if isFiveHourBucket(b) {
				curHas5h = true
			}
		}
		for _, eb := range eg.Buckets {
			if isWeeklyBucket(eb) && !curHasWeekly {
				cur.Buckets = append(cur.Buckets, eb)
				curHasWeekly = true
			} else if isFiveHourBucket(eb) && !curHas5h {
				cur.Buckets = append(cur.Buckets, eb)
				curHas5h = true
			} else if eb.BucketID != "" && !existingIDs[eb.BucketID] && !isWeeklyBucket(eb) && !isFiveHourBucket(eb) {
				cur.Buckets = append(cur.Buckets, eb)
				existingIDs[eb.BucketID] = true
			}
		}
	}

	sortQuotaGroups(out)
	return out
}

func extractGeminiGroupFromRawBuckets(raw []upstreamRawModelBucket, nowMs int64) (QuotaGroup, bool) {
	if len(raw) == 0 {
		return QuotaGroup{}, false
	}

	type winAgg struct {
		found bool
		frac  float64
		reset *int64
	}
	var weekly, fiveH winAgg

	for _, rb := range raw {
		modelName := strings.ToLower(strings.TrimSpace(rb.ModelID))
		if modelName == "" {
			modelName = strings.ToLower(strings.TrimSpace(rb.Model))
		}
		typeLabel := strings.ToLower(strings.TrimSpace(rb.TokenType + " " + rb.QuotaType))
		if modelName != "" && !strings.Contains(modelName, "gemini") {
			continue
		}
		if modelName == "" && !strings.Contains(typeLabel, "gemini") {
			continue
		}

		frac := 0.0
		if rb.RemainingFraction != nil {
			frac = *rb.RemainingFraction
		} else if rb.ResetTime == "" && rb.RemainingAmount == "" {
			continue
		}

		var rMs *int64
		if t := parseTimeAny(rb.ResetTime); !t.IsZero() {
			ms := t.UnixMilli()
			rMs = &ms
		}

		isWeekly := strings.Contains(typeLabel, "week") ||
			strings.Contains(typeLabel, "7d") ||
			strings.Contains(modelName, "week") ||
			(rMs != nil && (*rMs-nowMs) > 6*3600*1000)

		target := &fiveH
		if isWeekly {
			target = &weekly
		}
		if !target.found || frac < target.frac || (frac == target.frac && target.reset == nil && rMs != nil) {
			target.found = true
			target.frac = frac
			target.reset = rMs
		}
	}

	var buckets []QuotaBucket
	if weekly.found {
		rem, used := roundPct(weekly.frac)
		buckets = append(buckets, QuotaBucket{
			BucketID:         "gemini-weekly",
			DisplayName:      "Weekly Limit Remaining",
			Window:           "weekly",
			RemainingPercent: rem,
			UsedPercent:      used,
			ResetAt:          weekly.reset,
		})
	}
	if fiveH.found {
		rem, used := roundPct(fiveH.frac)
		buckets = append(buckets, QuotaBucket{
			BucketID:         "gemini-5h",
			DisplayName:      "Five Hour Limit Remaining",
			Window:           "5h",
			RemainingPercent: rem,
			UsedPercent:      used,
			ResetAt:          fiveH.reset,
		})
	}
	if len(buckets) == 0 {
		return QuotaGroup{}, false
	}
	return QuotaGroup{
		ID:          "gemini",
		DisplayName: "GEMINI MODELS",
		Description: "Models within this group: Gemini Pro, Gemini Flash",
		Buckets:     buckets,
	}, true
}

func parseQuotaSummaryJSON(body []byte, nowMs int64) ([]QuotaGroup, bool) {
	var parsed upstreamFlexibleQuotaResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, false
	}

	rawGroups := parsed.Groups
	if len(rawGroups) == 0 && parsed.QuotaSummary != nil {
		rawGroups = parsed.QuotaSummary.Groups
	}

	groups := make([]QuotaGroup, 0, len(rawGroups)+1)
	for _, ug := range rawGroups {
		gid, gdisp := slugifyGroupID(ug.DisplayName)
		buckets := make([]QuotaBucket, 0, len(ug.Buckets))
		for _, ub := range ug.Buckets {
			frac := 0.0
			if ub.RemainingFraction != nil {
				frac = *ub.RemainingFraction
			}
			rem, used := roundPct(frac)
			var resetAt *int64
			if t := parseTimeAny(ub.ResetTime); !t.IsZero() {
				ms := t.UnixMilli()
				resetAt = &ms
			}
			win := strings.TrimSpace(ub.Window)
			if win == "" {
				win = strings.TrimSpace(ub.RefreshWindowLabel)
			}
			disp := strings.TrimSpace(ub.DisplayName)
			if win == "" {
				low := strings.ToLower(ub.BucketID + " " + disp)
				switch {
				case strings.Contains(low, "week"):
					win = "weekly"
				case strings.Contains(low, "5h") || strings.Contains(low, "five hour") || strings.Contains(low, "5 hour"):
					win = "5h"
				case resetAt != nil && (*resetAt-nowMs) > 6*3600*1000:
					win = "weekly"
				case resetAt != nil:
					win = "5h"
				}
			}
			if disp == "" {
				if strings.Contains(strings.ToLower(win), "week") {
					disp = "Weekly Limit Remaining"
				} else if strings.Contains(strings.ToLower(win), "5") {
					disp = "Five Hour Limit Remaining"
				}
			}
			buckets = append(buckets, QuotaBucket{
				BucketID:         ub.BucketID,
				DisplayName:      disp,
				Window:           win,
				RemainingPercent: rem,
				UsedPercent:      used,
				ResetAt:          resetAt,
				Disabled:         ub.Disabled,
			})
		}
		sortGroupBuckets(buckets)
		groups = append(groups, QuotaGroup{
			ID:          gid,
			DisplayName: gdisp,
			Description: ug.Description,
			Buckets:     buckets,
		})
	}

	if gemRaw, ok := extractGeminiGroupFromRawBuckets(parsed.Buckets, nowMs); ok {
		groups = mergeQuotaGroups(groups, []QuotaGroup{gemRaw})
	}

	if len(groups) == 0 {
		return nil, false
	}
	sortQuotaGroups(groups)
	return groups, true
}

func quotaRequestBodies(projectID string) [][]byte {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return [][]byte{[]byte(`{}`)}
	}
	withProj, _ := json.Marshal(map[string]string{"project": projectID})
	// Native agy 1.5.5 CLIAuthProvider.GetCAICProject() returns "" for consumer accounts,
	// sending `{}` so consumer AICode Gemini Weekly + 5-Hour buckets are included alongside 3P buckets.
	if strings.EqualFold(projectID, "aicode-consumers") {
		return [][]byte{[]byte(`{}`), withProj}
	}
	return [][]byte{withProj, []byte(`{}`)}
}

func (m *Manager) callRetrieveQuota(accessToken string, projectID string, nowMs int64) ([]QuotaGroup, int, string) {
	reqBodies := quotaRequestBodies(projectID)

	var groups []QuotaGroup
	gotAnyOK := false
	lastStatus := 0
	lastErrMsg := ""

	// 1. Query :retrieveUserQuotaSummary on production cloudcode-pa first (matching native agy consumer auth),
	//    trying both `{}` and `{"project": projectID}` until both Gemini windows + Claude/GPT are present.
	for _, baseURL := range m.getCloudCodeURLs() {
		for _, reqBody := range reqBodies {
			body, status, err := m.doQuotaPostAt(baseURL, accessToken, "/v1internal:retrieveUserQuotaSummary", reqBody)
			if err != nil {
				if lastErrMsg == "" {
					lastErrMsg = "network error fetching quota"
				}
				continue
			}
			if status == http.StatusUnauthorized {
				return nil, http.StatusUnauthorized, ""
			}
			lastStatus = status
			if status != http.StatusOK {
				continue
			}
			gotAnyOK = true
			if gHost, ok := parseQuotaSummaryJSON(body, nowMs); ok {
				groups = mergeQuotaGroups(groups, gHost)
			}
			if geminiHasBothWindows(groups) && hasGroup(groups, "claude") {
				return groups, http.StatusOK, ""
			}
		}
	}

	// 2. If Gemini is missing or only has 1 window (e.g. missing Weekly Limit Remaining),
	//    check AICode v1alpha:fetchQuotaStatus (`quotaSummary.groups` + `buckets`).
	if !geminiHasBothWindows(groups) || len(groups) == 0 {
		if aiGroups, aiStatus := m.fetchAICodeQuotaStatus(accessToken, nowMs); aiStatus == http.StatusUnauthorized && !gotAnyOK {
			return nil, http.StatusUnauthorized, ""
		} else if len(aiGroups) > 0 {
			gotAnyOK = true
			groups = mergeQuotaGroups(groups, aiGroups)
		}
	}

	// 3. If Gemini still lacks either Weekly or 5-Hour bucket, check :retrieveUserQuota (`buckets[]`).
	if !geminiHasBothWindows(groups) {
		if gemGroup, ok := m.fetchRetrieveUserQuotaBuckets(accessToken, projectID, nowMs); ok {
			gotAnyOK = true
			groups = mergeQuotaGroups(groups, []QuotaGroup{gemGroup})
		}
	}

	// 4. Final fallback: :fetchAvailableModels (`models[gemini-*].quotaInfo`).
	if !geminiHasBothWindows(groups) {
		if gemGroup, ok := m.fetchGeminiGroupFromModels(accessToken, projectID, nowMs); ok {
			gotAnyOK = true
			groups = mergeQuotaGroups(groups, []QuotaGroup{gemGroup})
		}
	}

	if !gotAnyOK {
		if lastStatus == 0 {
			return nil, 0, lastErrMsg
		}
		return nil, lastStatus, ""
	}
	if len(groups) == 0 {
		return nil, http.StatusBadGateway, "invalid quota JSON"
	}
	sortQuotaGroups(groups)
	return groups, http.StatusOK, ""
}

func (m *Manager) fetchAICodeQuotaStatus(accessToken string, nowMs int64) ([]QuotaGroup, int) {
	body, status, err := m.doQuotaGet(m.getAICodeURL()+"/v1alpha:fetchQuotaStatus", accessToken)
	if err != nil {
		return nil, 0
	}
	if status != http.StatusOK {
		return nil, status
	}
	groups, ok := parseQuotaSummaryJSON(body, nowMs)
	if !ok {
		return nil, http.StatusBadGateway
	}
	return groups, http.StatusOK
}

func (m *Manager) fetchRetrieveUserQuotaBuckets(accessToken string, projectID string, nowMs int64) (QuotaGroup, bool) {
	reqBodies := quotaRequestBodies(projectID)
	var merged []QuotaGroup
	for _, baseURL := range m.getCloudCodeURLs() {
		for _, reqBody := range reqBodies {
			body, status, err := m.doQuotaPostAt(baseURL, accessToken, "/v1internal:retrieveUserQuota", reqBody)
			if err != nil || status != http.StatusOK {
				continue
			}
			var resp struct {
				Buckets []upstreamRawModelBucket `json:"buckets"`
			}
			if json.Unmarshal(body, &resp) == nil {
				if g, ok := extractGeminiGroupFromRawBuckets(resp.Buckets, nowMs); ok {
					merged = mergeQuotaGroups(merged, []QuotaGroup{g})
					if geminiHasBothWindows(merged) {
						break
					}
				}
			}
		}
		if geminiHasBothWindows(merged) {
			break
		}
	}
	for _, g := range merged {
		if g.ID == "gemini" && len(g.Buckets) > 0 {
			return g, true
		}
	}
	return QuotaGroup{}, false
}

func (m *Manager) fetchGeminiGroupFromModels(accessToken string, projectID string, nowMs int64) (QuotaGroup, bool) {
	reqBodies := quotaRequestBodies(projectID)

	var merged []QuotaGroup
	for _, baseURL := range m.getCloudCodeURLs() {
		for _, reqBody := range reqBodies {
			body, status, err := m.doQuotaPostAt(baseURL, accessToken, "/v1internal:fetchAvailableModels", reqBody)
			if err != nil || status != http.StatusOK {
				continue
			}

			var resp struct {
				Models map[string]struct {
					QuotaInfo *struct {
						RemainingFraction *float64 `json:"remainingFraction"`
						ResetTime         string   `json:"resetTime"`
					} `json:"quotaInfo"`
				} `json:"models"`
			}
			if err := json.Unmarshal(body, &resp); err != nil || len(resp.Models) == 0 {
				continue
			}

			modelKeys := make([]string, 0, len(resp.Models))
			for k := range resp.Models {
				if strings.HasPrefix(strings.ToLower(k), "gemini-") {
					modelKeys = append(modelKeys, k)
				}
			}
			sort.Strings(modelKeys)

			rawBuckets := make([]upstreamRawModelBucket, 0, len(modelKeys))
			for _, k := range modelKeys {
				qi := resp.Models[k].QuotaInfo
				if qi == nil {
					continue
				}
				if qi.RemainingFraction == nil && qi.ResetTime == "" {
					continue
				}
				rawBuckets = append(rawBuckets, upstreamRawModelBucket{
					ModelID:           k,
					RemainingFraction: qi.RemainingFraction,
					ResetTime:         qi.ResetTime,
				})
			}

			if g, ok := extractGeminiGroupFromRawBuckets(rawBuckets, nowMs); ok {
				merged = mergeQuotaGroups(merged, []QuotaGroup{g})
				if geminiHasBothWindows(merged) {
					break
				}
			}
		}
		if geminiHasBothWindows(merged) {
			break
		}
	}

	for _, g := range merged {
		if g.ID == "gemini" && len(g.Buckets) > 0 {
			return g, true
		}
	}
	return QuotaGroup{}, false
}

func (m *Manager) listRexPanesForSnapshot() []RexPane {
	primarySlot := m.ActiveSlotNum()
	if primarySlot <= 0 {
		primarySlot = 1
	}
	return listAgyRexPanesWithDefault(m.effectiveUserHome(), primarySlot)
}

func (m *Manager) buildStatusSnapshotLocked(rexPanes []RexPane) StatusResponse {
	if rexPanes == nil {
		rexPanes = []RexPane{}
	}
	paneCounts := make(map[int]int)
	for _, p := range rexPanes {
		if p.AccountSlot > 0 {
			paneCounts[p.AccountSlot]++
		}
	}

	accounts := make([]AccountView, 0, len(m.state.Slots))
	for _, s := range m.state.Slots {
		groups := make([]QuotaGroup, len(s.Groups))
		for gi, g := range s.Groups {
			bks := make([]QuotaBucket, len(g.Buckets))
			copy(bks, g.Buckets)
			sortGroupBuckets(bks)
			groups[gi] = QuotaGroup{
				ID:          g.ID,
				DisplayName: g.DisplayName,
				Description: g.Description,
				Buckets:     bks,
			}
		}
		sortQuotaGroups(groups)

		shortCmd, shortResume, _, _ := slotCommands(m.localBinDir, s.Slot)
		isActive := s.ID == m.state.ActiveID
		isIsolated := s.Slot >= 2
		isLive := isActive || (isIsolated && m.enableIsolation)

		accounts = append(accounts, AccountView{
			ID:             s.ID,
			Slot:           s.Slot,
			Email:          s.Email,
			Label:          s.Label,
			Tier:           s.Tier,
			ProjectID:      s.ProjectID,
			Active:         isActive,
			Live:           isLive,
			Isolated:       isIsolated,
			Command:        shortCmd,
			ResumeCommand:  shortResume,
			LivePanes:      paneCounts[s.Slot],
			AuthError:      s.AuthError,
			QuotaUpdatedAt: s.QuotaUpdatedAt,
			Groups:         groups,
		})
	}
	updatedAt := m.state.UpdatedAt
	if updatedAt == 0 {
		updatedAt = time.Now().UnixMilli()
	}
	mode := "keychain"
	if m.enableIsolation && len(accounts) >= 2 {
		mode = "dual"
	}
	return StatusResponse{
		OK:            true,
		Version:       appVersion,
		Mode:          mode,
		ActiveID:      m.state.ActiveID,
		AutoReloadRex: m.state.autoReloadEnabled(),
		RexAvailable:  rexAvailable(),
		ResumeHint:    agyResumeCmd,
		RexPanes:      rexPanes,
		UpdatedAt:     updatedAt,
		Accounts:      accounts,
	}
}

func (m *Manager) GetStatus(forceRefresh bool) (StatusResponse, bool) {
	m.mu.Lock()
	changed, _ := m.syncFromKeyringLocked(0, "")
	now := time.Now()
	if m.syncIsolatedSlotsLocked(now) {
		changed = true
	}
	for _, s := range m.state.Slots {
		if m.refreshSlotQuotaLocked(s, forceRefresh, now) {
			changed = true
		}
	}
	if changed {
		_ = m.saveLocked()
	}
	primarySlot := 1
	for _, s := range m.state.Slots {
		if s.ID == m.state.ActiveID && s.Slot > 0 {
			primarySlot = s.Slot
			break
		}
	}
	m.mu.Unlock()

	rexPanes := listAgyRexPanesWithDefault(m.effectiveUserHome(), primarySlot)

	m.mu.Lock()
	defer m.mu.Unlock()
	return m.buildStatusSnapshotLocked(rexPanes), changed
}

func (m *Manager) SwitchSlot(targetRef string, reloadRexOverride *bool) (targetID string, shouldReload bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Sync current keyring into its matching slot before switching
	_, _ = m.syncFromKeyringLocked(0, "")

	target := m.findSlotByRefLocked(targetRef)
	if target == nil {
		return "", false, fmt.Errorf("account slot %q not found (configured slots: %d)", targetRef, len(m.state.Slots))
	}

	if err := writeKeychainInHome(m.effectiveUserHome(), m.effectiveUserHome(), target.RawValue); err != nil {
		return "", false, fmt.Errorf("failed writing slot %s to Keychain: %w", target.ID, err)
	}

	m.state.ActiveID = target.ID
	_ = m.refreshSlotQuotaLocked(target, false, time.Now())
	if err := m.saveLocked(); err != nil {
		return "", false, err
	}

	shouldReload = m.state.autoReloadEnabled()
	if reloadRexOverride != nil {
		shouldReload = *reloadRexOverride
	}
	return target.ID, shouldReload, nil
}

func (m *Manager) SetAutoReloadRex(enabled bool) StatusResponse {
	rexPanes := m.listRexPanesForSnapshot()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloadIfChangedLocked()

	v := enabled
	m.state.AutoReloadRex = &v
	m.state.MigratedV2 = true
	_ = m.saveLocked()
	return m.buildStatusSnapshotLocked(rexPanes)
}

func (m *Manager) CaptureCurrentKeyring(preferredSlot int, label string) (*AccountView, StatusResponse, error) {
	return m.CaptureKeyringFromSlotHome(0, preferredSlot, label)
}

func (m *Manager) CaptureKeyringFromSlotHome(sourceSlot int, preferredSlot int, label string) (*AccountView, StatusResponse, error) {
	rexPanes := m.listRexPanesForSnapshot()

	m.mu.Lock()
	defer m.mu.Unlock()

	userHome := m.effectiveUserHome()
	sourceHome := userHome
	isPrimary := true
	if sourceSlot >= 2 {
		sourceHome = slotHomeDir(userHome, sourceSlot)
		isPrimary = false
	}

	_, slot := m.syncFromHomeKeyringLocked(sourceHome, isPrimary, preferredSlot, label)
	if slot == nil {
		return nil, m.buildStatusSnapshotLocked(rexPanes), fmt.Errorf("no valid Antigravity session found in Keychain (%s)", sourceHome)
	}
	_ = m.syncIsolatedSlotsLocked(time.Now())
	_ = m.refreshSlotQuotaLocked(slot, true, time.Now())
	_ = m.saveLocked()

	snap := m.buildStatusSnapshotLocked(rexPanes)
	var view *AccountView
	for i := range snap.Accounts {
		if snap.Accounts[i].ID == slot.ID {
			v := snap.Accounts[i]
			view = &v
			break
		}
	}
	return view, snap, nil
}

func (m *Manager) NextAvailableSlot(preferredSlot int) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloadIfChangedLocked()
	if preferredSlot > 0 {
		return preferredSlot
	}
	return m.nextSlotNumLocked(0)
}

func (m *Manager) HasSlotNumber(slot int) bool {
	if slot <= 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloadIfChangedLocked()
	for _, s := range m.state.Slots {
		if s.Slot == slot {
			return true
		}
	}
	return false
}

func (m *Manager) SetLabel(slotRef string, label string) (StatusResponse, error) {
	rexPanes := m.listRexPanesForSnapshot()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloadIfChangedLocked()

	s := m.findSlotByRefLocked(slotRef)
	if s == nil {
		return m.buildStatusSnapshotLocked(rexPanes), fmt.Errorf("slot %q not found", slotRef)
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "Account " + s.ID
	}
	s.Label = label
	_ = m.saveLocked()
	return m.buildStatusSnapshotLocked(rexPanes), nil
}

func (m *Manager) RemoveSlot(slotRef string) (StatusResponse, error) {
	rexPanes := m.listRexPanesForSnapshot()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloadIfChangedLocked()

	target := m.findSlotByRefLocked(slotRef)
	if target == nil {
		return m.buildStatusSnapshotLocked(rexPanes), fmt.Errorf("slot %q not found", slotRef)
	}

	nextSlots := make([]*AccountSlot, 0, len(m.state.Slots))
	for _, s := range m.state.Slots {
		if s.ID != target.ID {
			nextSlots = append(nextSlots, s)
		}
	}
	m.state.Slots = nextSlots
	if m.state.ActiveID == target.ID {
		if len(m.state.Slots) > 0 {
			m.state.ActiveID = m.state.Slots[0].ID
			_ = writeKeychainInHome(m.effectiveUserHome(), m.effectiveUserHome(), m.state.Slots[0].RawValue)
		} else {
			m.state.ActiveID = ""
		}
	}
	_ = m.saveLocked()
	return m.buildStatusSnapshotLocked(rexPanes), nil
}

// SwapSlots swaps two configured slots' numbers, IDs, default labels, and Keychain assignments.
func (m *Manager) SwapSlots(slotA, slotB int) (StatusResponse, error) {
	rexPanes := m.listRexPanesForSnapshot()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloadIfChangedLocked()

	if slotA <= 0 || slotB <= 0 || slotA == slotB {
		return m.buildStatusSnapshotLocked(rexPanes), fmt.Errorf("invalid slots to swap: %d and %d", slotA, slotB)
	}
	a := m.findSlotByRefLocked(strconv.Itoa(slotA))
	b := m.findSlotByRefLocked(strconv.Itoa(slotB))
	if a == nil || b == nil {
		return m.buildStatusSnapshotLocked(rexPanes), fmt.Errorf("both slot %d and slot %d must exist", slotA, slotB)
	}

	oldAID, oldBID := a.ID, b.ID
	a.Slot, b.Slot = slotB, slotA
	a.ID, b.ID = strconv.Itoa(a.Slot), strconv.Itoa(b.Slot)
	if a.Label == "Account "+oldAID {
		a.Label = "Account " + a.ID
	}
	if b.Label == "Account "+oldBID {
		b.Label = "Account " + b.ID
	}
	if m.state.ActiveID == oldAID {
		m.state.ActiveID = a.ID
	} else if m.state.ActiveID == oldBID {
		m.state.ActiveID = b.ID
	}

	sort.Slice(m.state.Slots, func(i, j int) bool {
		return m.state.Slots[i].Slot < m.state.Slots[j].Slot
	})

	if m.enableIsolation {
		userHome := m.effectiveUserHome()
		for _, s := range []*AccountSlot{a, b} {
			if !parseTokenBlob(s.RawValue).Valid {
				continue
			}
			targetHome := slotHomeDir(userHome, s.Slot)
			if s.Slot >= 2 {
				if _, err := ensureIsolatedHomeLayout(userHome, s.Slot); err == nil {
					_ = deleteKeychainInHome(userHome, targetHome)
					_ = writeKeychainInHome(userHome, targetHome, s.RawValue)
				}
			} else {
				_ = writeKeychainInHome(userHome, userHome, s.RawValue)
				m.state.ActiveID = s.ID
			}
		}
	}

	_ = m.saveLocked()
	return m.buildStatusSnapshotLocked(rexPanes), nil
}
