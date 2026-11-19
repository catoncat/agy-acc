package main

import (
	"encoding/json"
	"strings"
	"time"
)

const (
	keyringService = "gemini"
	keyringAccount = "antigravity"

	agyResumeCmd = "agy --dangerously-skip-permissions -c"

	quotaCacheTTLMS       = 10 * 60 * 1000 // 10 minutes
	refreshCooldownMS     = 15 * 1000      // 15 seconds
	prodCloudCodeBaseURL  = "https://cloudcode-pa.googleapis.com"
	dailyCloudCodeBaseURL = "https://daily-cloudcode-pa.googleapis.com"
	aiCodeBaseURL         = "https://aicode.googleapis.com"
	googleUserInfoURL     = "https://www.googleapis.com/oauth2/v2/userinfo"
	antigravityVersion    = "1.5.5"
	antigravityBuildCL    = "1017970541"
)

// StoredState is persisted at 0600 in ~/.gemini/agy-acc/slots.json.
type StoredState struct {
	ActiveID        string         `json:"activeId"`
	AutoReloadRex   *bool          `json:"autoReloadRex,omitempty"`
	MigratedV2      bool           `json:"migratedV2,omitempty"`
	MigratedQuotaV2 bool           `json:"migratedQuotaV2,omitempty"`
	UpdatedAt       int64          `json:"updatedAt"`
	Slots           []*AccountSlot `json:"slots"`
}

func (s *StoredState) autoReloadEnabled() bool {
	if s.AutoReloadRex == nil {
		return false
	}
	return *s.AutoReloadRex
}

// AccountSlot stores slot metadata and the exact raw Keychain payload.
// RawValue is NEVER included in any API response struct.
type AccountSlot struct {
	ID                string       `json:"id"`
	Slot              int          `json:"slot"`
	Label             string       `json:"label"`
	Email             string       `json:"email"`
	Tier              string       `json:"tier"`
	ProjectID         string       `json:"projectId"`
	RawValue          string       `json:"rawValue"`
	AuthError         string       `json:"authError"`
	QuotaUpdatedAt    int64        `json:"quotaUpdatedAt"`
	LastRefreshTry    int64        `json:"lastRefreshTry,omitempty"`
	LastCLIRefreshTry int64        `json:"lastCliRefreshTry,omitempty"`
	Groups            []QuotaGroup `json:"groups"`
}

// AccountView is the public, credential-free representation returned over HTTP/WS.
type AccountView struct {
	ID             string       `json:"id"`
	Slot           int          `json:"slot"`
	Email          string       `json:"email"`
	Label          string       `json:"label"`
	Tier           string       `json:"tier"`
	ProjectID      string       `json:"projectId"`
	Active         bool         `json:"active"`
	Live           bool         `json:"live"`
	Isolated       bool         `json:"isolated"`
	Command        string       `json:"command"`
	ResumeCommand  string       `json:"resumeCommand"`
	LivePanes      int          `json:"livePanes"`
	AuthError      string       `json:"authError"`
	QuotaUpdatedAt int64        `json:"quotaUpdatedAt"`
	Groups         []QuotaGroup `json:"groups"`
}

type QuotaGroup struct {
	ID          string        `json:"id"`
	DisplayName string        `json:"displayName"`
	Description string        `json:"description"`
	Buckets     []QuotaBucket `json:"buckets"`
}

type QuotaBucket struct {
	BucketID         string  `json:"bucketId"`
	DisplayName      string  `json:"displayName"`
	Window           string  `json:"window"`
	RemainingPercent float64 `json:"remainingPercent"`
	UsedPercent      float64 `json:"usedPercent"`
	ResetAt          *int64  `json:"resetAt"`
	Disabled         bool    `json:"disabled"`
}

type RexPane struct {
	SessionID    string `json:"sessionId"`
	SessionLabel string `json:"sessionLabel"`
	BlockID      string `json:"blockId"`
	PID          int    `json:"pid"`
	CWD          string `json:"cwd"`
	Project      string `json:"project"`
	Busy         bool   `json:"busy"`
	BusyReason   string `json:"busyReason"`
	AccountSlot  int    `json:"accountSlot,omitempty"`
}

type StatusResponse struct {
	OK            bool          `json:"ok"`
	Version       string        `json:"version,omitempty"`
	Mode          string        `json:"mode"`
	ActiveID      string        `json:"activeId"`
	AutoReloadRex bool          `json:"autoReloadRex"`
	RexAvailable  bool          `json:"rexAvailable"`
	ResumeHint    string        `json:"resumeHint"`
	RexPanes      []RexPane     `json:"rexPanes"`
	UpdatedAt     int64         `json:"updatedAt"`
	Accounts      []AccountView `json:"accounts"`
	ReloadedPanes *int          `json:"reloadedPanes,omitempty"`
	SkippedBusy   *int          `json:"skippedBusy,omitempty"`
}

type parsedToken struct {
	Valid        bool
	Email        string
	Tier         string
	ProjectID    string
	AccessToken  string
	RefreshToken string
	Expiry       time.Time
}

func (p parsedToken) isAccessTokenValid(now time.Time) bool {
	if p.AccessToken == "" {
		return false
	}
	if p.Expiry.IsZero() {
		return true
	}
	return now.Before(p.Expiry.Add(-15 * time.Second))
}

func firstNonEmptyStr(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func parseTimeAny(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func parseTokenBlob(raw string) parsedToken {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return parsedToken{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return parsedToken{}
	}
	tokMap, _ := m["token"].(map[string]any)

	email := firstNonEmptyStr(m, "id_token_email", "email")
	if email == "" {
		email = firstNonEmptyStr(tokMap, "id_token_email", "email")
	}

	tier := firstNonEmptyStr(m, "user_tier", "tier")
	if tier == "" {
		tier = firstNonEmptyStr(tokMap, "user_tier", "tier")
	}

	proj := firstNonEmptyStr(m, "project_id", "cloudaicompanion_project", "projectId")
	if proj == "" {
		proj = firstNonEmptyStr(tokMap, "project_id", "cloudaicompanion_project", "projectId")
	}

	accessTok := firstNonEmptyStr(m, "access_token", "accessToken")
	if accessTok == "" {
		accessTok = firstNonEmptyStr(tokMap, "access_token", "accessToken")
	}

	refreshTok := firstNonEmptyStr(m, "refresh_token", "refreshToken")
	if refreshTok == "" {
		refreshTok = firstNonEmptyStr(tokMap, "refresh_token", "refreshToken")
	}

	expiryStr := firstNonEmptyStr(m, "expiry", "expires_at", "expiresAt")
	if expiryStr == "" {
		expiryStr = firstNonEmptyStr(tokMap, "expiry", "expires_at", "expiresAt")
	}

	valid := accessTok != "" || refreshTok != ""
	return parsedToken{
		Valid:        valid,
		Email:        email,
		Tier:         tier,
		ProjectID:    proj,
		AccessToken:  accessTok,
		RefreshToken: refreshTok,
		Expiry:       parseTimeAny(expiryStr),
	}
}
