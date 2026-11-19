package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseTokenBlobNestedAndFlat(t *testing.T) {
	nested := `{"auth_method":"oauth","id_token_email":"alice@example.com","token":{"access_token":"tok123","refresh_token":"ref456","expiry":"2099-01-01T00:00:00Z"}}`
	p1 := parseTokenBlob(nested)
	if !p1.Valid || p1.Email != "alice@example.com" || p1.AccessToken != "tok123" || p1.RefreshToken != "ref456" {
		t.Fatalf("unexpected nested parse: %+v", p1)
	}
	if !p1.isAccessTokenValid(time.Now()) {
		t.Fatalf("expected future expiry to be valid")
	}

	flat := `{"email":"bob@example.com","user_tier":"Pro","project_id":"proj-1","access_token":"tok789","expiry":"2020-01-01T00:00:00Z"}`
	p2 := parseTokenBlob(flat)
	if !p2.Valid || p2.Email != "bob@example.com" || p2.Tier != "Pro" || p2.ProjectID != "proj-1" {
		t.Fatalf("unexpected flat parse: %+v", p2)
	}
	if p2.isAccessTokenValid(time.Now()) {
		t.Fatalf("expected past expiry to be invalid")
	}
}

func TestStandbyExpiredRolloverAndZeroTokenLeak(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "slots.json")
	mgr := NewManager(tmp)

	pastMs := time.Now().Add(-10 * time.Minute).UnixMilli()
	futureMs := time.Now().Add(24 * time.Hour).UnixMilli()

	slot := &AccountSlot{
		ID:             "2",
		Slot:           2,
		Label:          "Account 2",
		Email:          "standby@example.com",
		Tier:           "Pro",
		ProjectID:      "aicode-consumers",
		RawValue:       `{"id_token_email":"standby@example.com","token":{"access_token":"SECRET_ACCESS_123","refresh_token":"SECRET_REFRESH_456","expiry":"2020-01-01T00:00:00Z"}}`,
		AuthError:      "old error",
		QuotaUpdatedAt: time.Now().Add(-30 * time.Minute).UnixMilli(),
		Groups: []QuotaGroup{
			{
				ID:          "gemini",
				DisplayName: "GEMINI MODELS",
				Buckets: []QuotaBucket{
					{
						BucketID:         "g-5h",
						DisplayName:      "Five Hour Limit Remaining",
						Window:           "5h",
						RemainingPercent: 12.34,
						UsedPercent:      87.66,
						ResetAt:          &pastMs,
					},
					{
						BucketID:         "g-weekly",
						DisplayName:      "Weekly Limit Remaining",
						Window:           "weekly",
						RemainingPercent: 51.44,
						UsedPercent:      48.56,
						ResetAt:          &futureMs,
					},
				},
			},
		},
	}

	mgr.mu.Lock()
	mgr.state.Slots = []*AccountSlot{slot}
	mgr.state.ActiveID = "2"
	_ = mgr.refreshSlotQuotaLocked(slot, true, time.Now())
	snap := mgr.buildStatusSnapshotLocked([]RexPane{})
	mgr.mu.Unlock()

	if snap.AutoReloadRex {
		t.Fatalf("expected default AutoReloadRex=false, got true")
	}
	if snap.ResumeHint != "agy --dangerously-skip-permissions -c" {
		t.Fatalf("unexpected ResumeHint: %q", snap.ResumeHint)
	}
	if snap.Accounts[0].AuthError != "" {
		t.Fatalf("expected authError cleared on standby expired slot, got %q", snap.Accounts[0].AuthError)
	}
	// Weekly bucket sorted first, 5-hour bucket second
	bWeekly := snap.Accounts[0].Groups[0].Buckets[0]
	if bWeekly.BucketID != "g-weekly" || bWeekly.RemainingPercent != 51.44 || bWeekly.ResetAt == nil || *bWeekly.ResetAt != futureMs {
		t.Fatalf("expected future weekly bucket preserved first, got %+v", bWeekly)
	}
	b5h := snap.Accounts[0].Groups[0].Buckets[1]
	if b5h.BucketID != "g-5h" || b5h.RemainingPercent != 100 || b5h.UsedPercent != 0 || b5h.ResetAt != nil {
		t.Fatalf("expected expired 5h bucket to roll over to 100%%, got %+v", b5h)
	}

	jsonBytes, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	rawOut := string(jsonBytes)
	if strings.Contains(rawOut, "SECRET_ACCESS_123") || strings.Contains(rawOut, "SECRET_REFRESH_456") || strings.Contains(rawOut, "rawValue") {
		t.Fatalf("SECURITY VIOLATION: secret leaked in StatusResponse JSON: %s", rawOut)
	}
}

func TestV2MigrationPreservesAccountsAndDisablesAutoReload(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "slots.json")
	v1JSON := `{
  "activeId": "2",
  "autoReloadRex": true,
  "updatedAt": 1700000000000,
  "slots": [
    {"id": "1", "slot": 1, "label": "Slot 1", "email": "one@example.com", "tier": "Ultra", "projectId": "aicode-consumers", "rawValue": "{\"token\":{\"refresh_token\":\"r1\"}}", "quotaUpdatedAt": 1700000000000, "groups": []},
    {"id": "2", "slot": 2, "label": "Slot 2", "email": "two@example.com", "tier": "Ultra", "projectId": "aicode-consumers", "rawValue": "{\"token\":{\"refresh_token\":\"r2\"}}", "quotaUpdatedAt": 1700000000000, "groups": []}
  ]
}`
	if err := os.WriteFile(tmp, []byte(v1JSON), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(tmp)
	mgr.mu.Lock()
	snap := mgr.buildStatusSnapshotLocked(nil)
	raw1 := mgr.state.Slots[0].RawValue
	raw2 := mgr.state.Slots[1].RawValue
	migrated := mgr.state.MigratedV2
	mgr.mu.Unlock()

	if snap.AutoReloadRex {
		t.Fatalf("expected v2 migration to set AutoReloadRex=false, got true")
	}
	if !migrated {
		t.Fatalf("expected MigratedV2=true")
	}
	if snap.ActiveID != "2" || len(snap.Accounts) != 2 {
		t.Fatalf("expected activeId=2 and 2 accounts intact, got activeId=%q len=%d", snap.ActiveID, len(snap.Accounts))
	}
	if !strings.Contains(raw1, `"r1"`) || !strings.Contains(raw2, `"r2"`) {
		t.Fatalf("expected rawValue credentials preserved intact")
	}
	st, err := os.Stat(tmp)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on slots.json, got %v (err=%v)", st.Mode().Perm(), err)
	}
}

func TestAnalyzeScreenBusyAndTransientProcesses(t *testing.T) {
	idleScreen := "Antigravity v1.5.5\n╭──────────────────────╮\n│ >                    │\n╰──────────────────────╯\n? for shortcuts\n"
	busy, reason, idle := analyzeScreenBusy(idleScreen)
	if busy || reason != "" || !idle {
		t.Fatalf("expected idle composer screen -> busy=false idle=true, got busy=%v reason=%q idle=%v", busy, reason, idle)
	}

	turnScreen := "Writing server.go...\nPress esc to interrupt generation.\n│ > │\n"
	if b, r, _ := analyzeScreenBusy(turnScreen); !b || r != "working" {
		t.Fatalf("expected esc to interrupt -> busy=true working, got %v %q", b, r)
	}

	approvalScreen := "Run command: launchctl kickstart\n  1. Allow once\n  2. Yes, and always allow\n"
	if b, r, _ := analyzeScreenBusy(approvalScreen); !b || r != "waiting approval" {
		t.Fatalf("expected approval prompt -> busy=true waiting approval, got %v %q", b, r)
	}

	spinnerScreen := "⠹ Thinking about quota buckets...\n"
	if b, r, _ := analyzeScreenBusy(spinnerScreen); !b || r != "thinking" {
		t.Fatalf("expected spinner + thinking -> busy=true thinking, got %v %q", b, r)
	}

	swarmScreen := "⢿  Working...\n> \n  ● Swarm(agy-switcher v2)\nesc to cancel   auto · Gemini · 2 subagent(s)\n"
	if b, _, _ := analyzeScreenBusy(swarmScreen); !b {
		t.Fatalf("expected 8-dot Braille spinner + esc to cancel -> busy=true")
	}

	parkedSwarmScreen := "> \n  ● Swarm(agy-switcher v2)\n  ● Agent(worker: backend-2) Working · 5m\n? for shortcuts   auto · Gemini · 2 subagent(s)\n"
	if b, r, _ := analyzeScreenBusy(parkedSwarmScreen); !b || r != "swarm active" {
		t.Fatalf("expected parked swarm coordinator with live subagents -> busy=true swarm active, got %v %q", b, r)
	}

	psMCPOnly := " 101 05:12 rea /Users/alice/.local/bin/rea mcp\n 102 00:03 node /opt/homebrew/bin/node /path/opencli-mcp\n 103 02:30 zsh /bin/zsh -l\n"
	if containsTransientToolProcess(psMCPOnly) {
		t.Fatalf("expected persistent MCP / long-lived processes to be ignored")
	}

	psActiveTool := " 101 05:12 rea /Users/alice/.local/bin/rea mcp\n 205 00:02 go /opt/homebrew/bin/go test ./...\n"
	if !containsTransientToolProcess(psActiveTool) {
		t.Fatalf("expected short-lived `go test` child process to be detected")
	}

	if got := projectFromCWD("/Users/alice/.gemini/agy-acc", "main"); got != "agy-acc" {
		t.Fatalf("unexpected projectFromCWD: %q", got)
	}
	if got := projectFromCWD("/", "my-session"); got != "my-session" {
		t.Fatalf("expected root cwd fallback to sessionLabel, got %q", got)
	}
	if got := projectFromCWD("", ""); got != "terminal" {
		t.Fatalf("expected empty fallback to terminal, got %q", got)
	}
}

func TestSelectiveReloadSkipsBusyUnlessForced(t *testing.T) {
	panes := []RexPane{
		{SessionID: "s1", BlockID: "block:coord-busy", PID: 1001, Busy: true, BusyReason: "working"},
		{SessionID: "s1", BlockID: "block:idle-a", PID: 1002, Busy: false},
		{SessionID: "s2", BlockID: "block:idle-b", PID: 1003, Busy: false},
	}

	var mu sync.Mutex
	var called []string
	execFn := func(_, blockID string, slot int) bool {
		mu.Lock()
		called = append(called, blockID)
		mu.Unlock()
		return true
	}

	// 1. Default reload (Force=false): skips busy coordinator, reloads only idle-a and idle-b
	reloaded, skipped := reloadPanesWithExecutor(panes, ReloadRexOptions{Force: false, AccountSlot: 2}, execFn)
	if reloaded != 2 || skipped != 1 {
		t.Fatalf("expected reloaded=2 skipped=1, got reloaded=%d skipped=%d", reloaded, skipped)
	}
	for _, b := range called {
		if b == "block:coord-busy" {
			t.Fatalf("CRITICAL BUG: busy pane was reloaded when Force=false!")
		}
	}

	// 2. Single busy block with Force=false -> reloaded=0, skipped=1
	called = nil
	reloaded, skipped = reloadPanesWithExecutor(panes, ReloadRexOptions{BlockID: "block:coord-busy", Force: false}, execFn)
	if reloaded != 0 || skipped != 1 || len(called) != 0 {
		t.Fatalf("expected busy single block skipped (0,1), got (%d,%d) called=%v", reloaded, skipped, called)
	}

	// 3. Single busy block with Force=true -> reloaded=1, skipped=0
	called = nil
	reloaded, skipped = reloadPanesWithExecutor(panes, ReloadRexOptions{BlockID: "block:coord-busy", Force: true}, execFn)
	if reloaded != 1 || skipped != 0 || len(called) != 1 || called[0] != "block:coord-busy" {
		t.Fatalf("expected forced single block reloaded (1,0), got (%d,%d) called=%v", reloaded, skipped, called)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonHTTPResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestGeminiWeeklyAndFiveHourQuotaMerging(t *testing.T) {
	weeklyReset := time.Now().Add(5 * 24 * time.Hour).UTC().Format(time.RFC3339)
	fiveHourReset := time.Now().Add(3 * time.Hour).UTC().Format(time.RFC3339)
	nowMs := time.Now().UnixMilli()

	// Case 1: cloudcode :retrieveUserQuotaSummary returns Claude + 1 Gemini 5h bucket,
	// while AICode fetchQuotaStatus supplies Gemini Weekly via refreshWindowLabel.
	mgr := NewManager(filepath.Join(t.TempDir(), "slots.json"))
	mgr.cloudCodeURLs = []string{"https://cloudcode-pa.googleapis.com"}
	mgr.aiCodeURL = "https://aicode.googleapis.com"
	mgr.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host + r.URL.Path {
			case "cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary":
				return jsonHTTPResp(http.StatusOK, `{
					"groups": [
						{
							"displayName": "GEMINI MODELS",
							"description": "Gemini Pro, Gemini Flash",
							"buckets": [
								{"bucketId": "gemini-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "remainingFraction": 0.9655, "resetTime": "`+fiveHourReset+`"}
							]
						},
						{
							"displayName": "CLAUDE AND GPT MODELS",
							"description": "Claude, GPT-OSS",
							"buckets": [
								{"bucketId": "3p-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": 0.9992, "resetTime": "`+weeklyReset+`"},
								{"bucketId": "3p-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "remainingFraction": 1.0}
							]
						}
					]
				}`), nil
			case "aicode.googleapis.com/v1alpha:fetchQuotaStatus":
				return jsonHTTPResp(http.StatusOK, `{
					"quotaSummary": {
						"groups": [
							{
								"displayName": "Gemini Models",
								"buckets": [
									{"bucketId": "gemini-weekly", "displayName": "Weekly Limit Remaining", "refreshWindowLabel": "weekly", "remainingFraction": 0.824, "resetTime": "`+weeklyReset+`"},
									{"bucketId": "gemini-5h", "displayName": "Five Hour Limit Remaining", "refreshWindowLabel": "5h", "remainingFraction": 0.9655, "resetTime": "`+fiveHourReset+`"}
								]
							}
						]
					}
				}`), nil
			default:
				return jsonHTTPResp(http.StatusNotFound, `{}`), nil
			}
		}),
	}

	groups, status, errMsg := mgr.callRetrieveQuota("dummy-token", "aicode-consumers", nowMs)
	if status != http.StatusOK || errMsg != "" {
		t.Fatalf("expected 200 OK, got status=%d err=%q", status, errMsg)
	}
	if len(groups) != 2 || groups[0].ID != "gemini" || groups[1].ID != "claude" {
		t.Fatalf("expected [gemini, claude] groups, got %+v", groups)
	}
	if len(groups[0].Buckets) != 2 {
		t.Fatalf("expected 2 Gemini buckets (Weekly + 5h), got %+v", groups[0].Buckets)
	}
	if groups[0].Buckets[0].Window != "weekly" || groups[0].Buckets[0].RemainingPercent != 82.4 {
		t.Fatalf("expected Gemini Weekly first at 82.4%%, got %+v", groups[0].Buckets[0])
	}
	if groups[0].Buckets[1].Window != "5h" || groups[0].Buckets[1].RemainingPercent != 96.55 {
		t.Fatalf("expected Gemini 5h second at 96.55%%, got %+v", groups[0].Buckets[1])
	}

	// Case 2: :retrieveUserQuota multi-window `buckets[]` supplies both Gemini Weekly and 5-Hour
	mgr2 := NewManager(filepath.Join(t.TempDir(), "slots2.json"))
	mgr2.cloudCodeURLs = []string{"https://cloudcode-pa.googleapis.com"}
	mgr2.aiCodeURL = "https://aicode.googleapis.com"
	mgr2.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host + r.URL.Path {
			case "cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary":
				return jsonHTTPResp(http.StatusOK, `{
					"groups": [
						{
							"displayName": "CLAUDE AND GPT MODELS",
							"buckets": [
								{"bucketId": "3p-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": 0.5}
							]
						}
					]
				}`), nil
			case "cloudcode-pa.googleapis.com/v1internal:retrieveUserQuota":
				return jsonHTTPResp(http.StatusOK, `{
					"buckets": [
						{"modelId": "gemini-2.5-pro", "tokenType": "WEEKLY", "remainingFraction": 0.7125, "resetTime": "`+weeklyReset+`"},
						{"modelId": "gemini-2.5-pro", "tokenType": "FIVE_HOUR", "remainingFraction": 0.6402, "resetTime": "`+fiveHourReset+`"}
					]
				}`), nil
			default:
				return jsonHTTPResp(http.StatusNotFound, `{}`), nil
			}
		}),
	}
	groups2, status2, _ := mgr2.callRetrieveQuota("dummy-token", "aicode-consumers", nowMs)
	if status2 != http.StatusOK || len(groups2) != 2 || len(groups2[0].Buckets) != 2 {
		t.Fatalf("expected 2 groups & 2 Gemini buckets from :retrieveUserQuota, got status=%d groups=%+v", status2, groups2)
	}
	if groups2[0].Buckets[0].RemainingPercent != 71.25 || groups2[0].Buckets[1].RemainingPercent != 64.02 {
		t.Fatalf("unexpected Gemini buckets from :retrieveUserQuota: %+v", groups2[0].Buckets)
	}

	// Case 3: Consumer account ("aicode-consumers") sends `{}` with agy 1.5.5 consumer User-Agent
	// and merges `{}` (Gemini Weekly + 5h) with `{"project":"aicode-consumers"}` (Claude/GPT).
	var seenUA string
	mgr3 := NewManager(filepath.Join(t.TempDir(), "slots3.json"))
	mgr3.cloudCodeURLs = []string{"https://cloudcode-pa.googleapis.com"}
	mgr3.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenUA = r.Header.Get("User-Agent")
			reqBytes, _ := io.ReadAll(r.Body)
			if r.URL.Host+r.URL.Path == "cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary" {
				if strings.TrimSpace(string(reqBytes)) == "{}" {
					return jsonHTTPResp(http.StatusOK, `{
						"groups": [
							{
								"displayName": "Gemini Models",
								"buckets": [
									{"bucketId": "gemini-weekly", "displayName": "Weekly Limit Remaining", "window": "604800s", "remainingFraction": 0.9102, "resetTime": "`+weeklyReset+`"},
									{"bucketId": "gemini-5h", "displayName": "Five Hour Limit Remaining", "window": "18000s", "remainingFraction": 0.8437, "resetTime": "`+fiveHourReset+`"}
								]
							}
						]
					}`), nil
				}
				return jsonHTTPResp(http.StatusOK, `{
					"groups": [
						{
							"displayName": "Claude and GPT Models",
							"buckets": [
								{"bucketId": "3p-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": 0.9992, "resetTime": "`+weeklyReset+`"},
								{"bucketId": "3p-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "remainingFraction": 1.0}
							]
						}
					]
				}`), nil
			}
			return jsonHTTPResp(http.StatusNotFound, `{}`), nil
		}),
	}
	groups3, status3, _ := mgr3.callRetrieveQuota("dummy-token", "aicode-consumers", nowMs)
	if !strings.Contains(seenUA, "aidev_client") || !strings.Contains(seenUA, "auth_method=consumer") || !strings.Contains(seenUA, "antigravity-cli/1.5.5") {
		t.Fatalf("expected agy 1.5.5 consumer User-Agent, got %q", seenUA)
	}
	if status3 != http.StatusOK || len(groups3) != 2 || len(groups3[0].Buckets) != 2 || len(groups3[1].Buckets) != 2 {
		t.Fatalf("expected full Gemini (2) + Claude (2) buckets, got status=%d groups=%+v", status3, groups3)
	}
	if groups3[0].Buckets[0].RemainingPercent != 91.02 || groups3[0].Buckets[1].RemainingPercent != 84.37 {
		t.Fatalf("unexpected consumer Gemini buckets: %+v", groups3[0].Buckets)
	}
}

type hijackPipeRecorder struct {
	hdr        http.Header
	statusCode int
	serverConn net.Conn
}

func (h *hijackPipeRecorder) Header() http.Header {
	if h.hdr == nil {
		h.hdr = make(http.Header)
	}
	return h.hdr
}

func (h *hijackPipeRecorder) Write(b []byte) (int, error) {
	return h.serverConn.Write(b)
}

func (h *hijackPipeRecorder) WriteHeader(code int) {
	h.statusCode = code
}

func (h *hijackPipeRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	rw := bufio.NewReadWriter(bufio.NewReader(h.serverConn), bufio.NewWriter(h.serverConn))
	return h.serverConn, rw, nil
}

func TestWebSocketImmediateAndBroadcastFrame(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "slots.json")
	mgr := NewManager(tmp)
	srv := NewServer(mgr)
	var lastOpts ReloadRexOptions
	srv.reloadFunc = func(opts ReloadRexOptions) (int, int) {
		lastOpts = opts
		return 1, 2
	}
	handler := srv.routes()

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()

	wsReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18991/__agy/ws", nil)
	wsReq.Header.Set("Upgrade", "websocket")
	wsReq.Header.Set("Connection", "Upgrade")
	wsReq.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	wsReq.Header.Set("Sec-WebSocket-Version", "13")

	rec := &hijackPipeRecorder{serverConn: serverConn}
	go handler.ServeHTTP(rec, wsReq)

	br := bufio.NewReader(clientConn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 Switching Protocols, got %q (err=%v)", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}

	readFrame := func() StatusResponse {
		_ = clientConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			t.Fatalf("read ws header: %v", err)
		}
		if hdr[0] != 0x81 {
			t.Fatalf("expected FIN+Text frame 0x81, got 0x%x", hdr[0])
		}
		ln := uint64(hdr[1] & 0x7F)
		if ln == 126 {
			var ext [2]byte
			_, _ = io.ReadFull(br, ext[:])
			ln = uint64(binary.BigEndian.Uint16(ext[:]))
		} else if ln == 127 {
			var ext [8]byte
			_, _ = io.ReadFull(br, ext[:])
			ln = binary.BigEndian.Uint64(ext[:])
		}
		payload := make([]byte, ln)
		if _, err := io.ReadFull(br, payload); err != nil {
			t.Fatalf("read ws payload: %v", err)
		}
		var st StatusResponse
		if err := json.Unmarshal(payload, &st); err != nil {
			t.Fatalf("unmarshal ws json: %v", err)
		}
		return st
	}

	// 1. Immediate frame upon connection: v2 defaults AutoReloadRex=false & ResumeHint with --dangerously-skip-permissions
	st1 := readFrame()
	if !st1.OK || st1.Mode != "keychain" || st1.AutoReloadRex || st1.ResumeHint != agyResumeCmd {
		t.Fatalf("unexpected initial ws frame: %+v", st1)
	}

	// 2. HTTP POST /__agy/reload-rex returns reloadedPanes & skippedBusy, while WS frame omits both
	reloadReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18991/__agy/reload-rex", bytes.NewBufferString(`{"blockId":"block:test-1","force":false}`))
	reloadReq.Header.Set("Content-Type", "application/json")
	reloadRec := httptest.NewRecorder()
	doneReload := make(chan struct{})
	go func() {
		handler.ServeHTTP(reloadRec, reloadReq)
		close(doneReload)
	}()

	wsAfterReload := readFrame()
	<-doneReload

	if wsAfterReload.ReloadedPanes != nil || wsAfterReload.SkippedBusy != nil {
		t.Fatalf("expected WS broadcast to strip reloadedPanes & skippedBusy, got %+v", wsAfterReload)
	}

	var reloadSt StatusResponse
	if err := json.NewDecoder(reloadRec.Body).Decode(&reloadSt); err != nil {
		t.Fatal(err)
	}
	if lastOpts.BlockID != "block:test-1" || lastOpts.Force {
		t.Fatalf("unexpected reload options: %+v", lastOpts)
	}
	if reloadSt.ReloadedPanes == nil || *reloadSt.ReloadedPanes != 1 || reloadSt.SkippedBusy == nil || *reloadSt.SkippedBusy != 2 {
		t.Fatalf("expected HTTP response reloadedPanes=1 skippedBusy=2, got %+v", reloadSt)
	}
}

func TestParseAccountSlotFromPsEnvAndSlotAwareReload(t *testing.T) {
	t.Setenv("AGY_ACC_BIN_DIR", "/Users/alice/.local/bin")

	ps1 := "/Users/alice/.local/bin/agy --dangerously-skip-permissions TERM=xterm-256color HOME=/Users/alice PATH=/usr/bin"
	if got := parseAccountSlotFromPsEnv(ps1, "/Users/alice", 1); got != 1 {
		t.Fatalf("expected primary HOME -> slot 1, got %d", got)
	}

	ps2 := "/Users/alice/.local/bin/agy --dangerously-skip-permissions AGY_ACCOUNT_SLOT=2 HOME=/Users/alice/.agy-2 PATH=/usr/bin"
	if got := parseAccountSlotFromPsEnv(ps2, "/Users/alice", 1); got != 2 {
		t.Fatalf("expected AGY_ACCOUNT_SLOT=2 -> slot 2, got %d", got)
	}

	ps2HomeOnly := "/Users/alice/.local/bin/agy -c HOME=/Users/alice/.agy-2 USER=alice"
	if got := parseAccountSlotFromPsEnv(ps2HomeOnly, "/Users/alice", 1); got != 2 {
		t.Fatalf("expected HOME=/Users/alice/.agy-2 -> slot 2, got %d", got)
	}

	panes := []RexPane{
		{SessionID: "s1", BlockID: "block:slot1-idle", PID: 201, AccountSlot: 1, Busy: false},
		{SessionID: "s1", BlockID: "block:slot2-idle", PID: 202, AccountSlot: 2, Busy: false},
		{SessionID: "s1", BlockID: "block:slot2-busy", PID: 203, AccountSlot: 2, Busy: true, BusyReason: "working"},
	}

	seen := make(map[string]string)
	seenSlot := make(map[string]int)
	var mu sync.Mutex
	reloaded, skipped := reloadPanesWithCmdExecutor(panes, ReloadRexOptions{AccountSlot: 1}, func(_, blockID, cmd string, slot int) bool {
		mu.Lock()
		seen[blockID] = cmd
		seenSlot[blockID] = slot
		mu.Unlock()
		return true
	})
	if reloaded != 2 || skipped != 1 {
		t.Fatalf("expected reloaded=2 skipped=1, got (%d,%d)", reloaded, skipped)
	}
	if seen["block:slot1-idle"] != agyResumeCmd || seenSlot["block:slot1-idle"] != 1 {
		t.Fatalf("expected slot 1 resume via %q, got cmd=%q slot=%d", agyResumeCmd, seen["block:slot1-idle"], seenSlot["block:slot1-idle"])
	}
	if seen["block:slot2-idle"] != "/Users/alice/.local/bin/agy2 -c" || seenSlot["block:slot2-idle"] != 2 {
		t.Fatalf("expected slot 2 resume via agy2 -c, got cmd=%q slot=%d", seen["block:slot2-idle"], seenSlot["block:slot2-idle"])
	}

	// Switching idle slot 1 pane -> TargetSlot 2 starts fresh agy2 without -c
	switchCmd, switchSlot := paneLaunchCommand("/Users/alice/.local/bin", panes[0], ReloadRexOptions{TargetSlot: 2})
	if switchCmd != "/Users/alice/.local/bin/agy2" || switchSlot != 2 {
		t.Fatalf("expected slot 1 -> 2 switch to run /Users/alice/.local/bin/agy2, got %q (slot %d)", switchCmd, switchSlot)
	}
}

func TestIsolatedHomeProvisioningAndKeychainSync(t *testing.T) {
	fakeHome := t.TempDir()
	binDir := filepath.Join(fakeHome, ".local", "bin")
	if err := os.MkdirAll(filepath.Join(fakeHome, ".gemini", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fakeHome, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fakeHome, "Library", "Application Support", "rex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".gemini", "antigravity-cli", "settings.json"), []byte(`{"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".gemini", "antigravity-cli", "jetski_state.pbtxt"), []byte("onboarding: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	slotsFile := filepath.Join(fakeHome, "slots.json")
	mgr := NewManager(slotsFile)
	mgr.userHome = fakeHome
	mgr.localBinDir = binDir
	mgr.agyBin = filepath.Join(binDir, "agy")
	mgr.enableIsolation = true
	mgr.enableCLITokenRefresh = false

	tok1 := `{"id_token_email":"one@example.com","token":{"access_token":"acc1","refresh_token":"ref1","expiry":"2026-01-01T00:00:00Z"}}`
	tok2Old := `{"id_token_email":"two@example.com","token":{"access_token":"acc2-old","refresh_token":"ref2","expiry":"2026-01-01T00:00:00Z"}}`
	tok2Refreshed := `{"id_token_email":"two@example.com","token":{"access_token":"acc2-fresh","refresh_token":"ref2","expiry":"2099-01-01T00:00:00Z"}}`

	mgr.mu.Lock()
	mgr.state.ActiveID = "1"
	mgr.state.Slots = []*AccountSlot{
		{ID: "1", Slot: 1, Label: "Slot 1", Email: "one@example.com", RawValue: tok1},
		{ID: "2", Slot: 2, Label: "Slot 2", Email: "two@example.com", RawValue: tok2Old},
	}
	_ = mgr.syncIsolatedSlotsLocked(time.Now())
	mgr.mu.Unlock()

	isoHome := filepath.Join(fakeHome, ".agy-2")
	// 1. Verify Library/Application Support is a REAL directory (not symlink), while rex inside it IS a symlink
	appSupFi, err := os.Lstat(filepath.Join(isoHome, "Library", "Application Support"))
	if err != nil || !appSupFi.IsDir() || appSupFi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected Library/Application Support to be a real directory, got fi=%+v err=%v", appSupFi, err)
	}
	rexFi, err := os.Lstat(filepath.Join(isoHome, "Library", "Application Support", "rex"))
	if err != nil || rexFi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected Library/Application Support/rex to be a symlink, got fi=%+v err=%v", rexFi, err)
	}

	// 2. Verify settings.json symlink & jetski_state.pbtxt seeded copy
	setFi, err := os.Lstat(filepath.Join(isoHome, ".gemini", "antigravity-cli", "settings.json"))
	if err != nil || setFi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected settings.json symlink, got err=%v", err)
	}
	jetskiBytes, err := os.ReadFile(filepath.Join(isoHome, ".gemini", "antigravity-cli", "jetski_state.pbtxt"))
	if err != nil || string(jetskiBytes) != "onboarding: true\n" {
		t.Fatalf("expected seeded jetski_state.pbtxt, got %q err=%v", string(jetskiBytes), err)
	}

	// 3. Verify agy2 launcher script includes agy-slot.keychain-db unlock
	agy2Bytes, err := os.ReadFile(filepath.Join(binDir, "agy2"))
	if err != nil || !strings.Contains(string(agy2Bytes), "AGY_ACCOUNT_SLOT=2") || !strings.Contains(string(agy2Bytes), "--dangerously-skip-permissions") || !strings.Contains(string(agy2Bytes), "unlock-keychain -p \"\"") || !strings.Contains(string(agy2Bytes), isolatedRealKeychainName) {
		t.Fatalf("unexpected agy2 launcher content: %q (err=%v)", string(agy2Bytes), err)
	}

	// 4. Verify isolated Keychain is agy-slot.keychain-db symlinked from login.keychain-db, survives lock/unlock, and syncs back!
	linkFi, err := os.Lstat(isolatedKeychainPath(isoHome))
	if err != nil || linkFi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected login.keychain-db to be a symlink in %s, got fi=%+v err=%v", isoHome, linkFi, err)
	}
	if target, err := os.Readlink(isolatedKeychainPath(isoHome)); err != nil || target != isolatedRealKeychainName {
		t.Fatalf("expected login.keychain-db symlink -> %s, got %q err=%v", isolatedRealKeychainName, target, err)
	}
	gotKC, err := readKeychainInHome(fakeHome, isoHome)
	if err != nil || gotKC != tok2Old {
		t.Fatalf("expected isolated Keychain seeded with tok2Old, got %q (err=%v)", gotKC, err)
	}
	if err := writeKeychainInHome(fakeHome, isoHome, tok2Refreshed); err != nil {
		t.Fatalf("write refreshed token to isolated Keychain failed: %v", err)
	}
	// Simulate reboot: lock the real keychain and verify ensureIsolatedKeychain + readKeychainInHome unlock cleanly.
	if out, lockErr := runSecurityInHome(isoHome, 5*time.Second, "lock-keychain", isolatedRealKeychainPath(isoHome)); lockErr != nil {
		t.Fatalf("lock-keychain failed: %v (%s)", lockErr, string(out))
	}
	if afterLock, err := readKeychainInHome(fakeHome, isoHome); err != nil || afterLock != tok2Refreshed {
		t.Fatalf("expected isolated Keychain to unlock cleanly after lock-keychain, got %q err=%v", afterLock, err)
	}

	mgr.mu.Lock()
	changed := mgr.syncIsolatedSlotsLocked(time.Now())
	updatedRaw2 := mgr.state.Slots[1].RawValue
	snap := mgr.buildStatusSnapshotLocked([]RexPane{{BlockID: "b1", AccountSlot: 1}, {BlockID: "b2", AccountSlot: 2}})
	mgr.mu.Unlock()

	if !changed || updatedRaw2 != tok2Refreshed {
		t.Fatalf("expected refreshed token synced back from isolated Keychain, changed=%v raw=%q", changed, updatedRaw2)
	}
	if snap.Mode != "dual" || !snap.Accounts[0].Live || !snap.Accounts[1].Live || !snap.Accounts[1].Isolated {
		t.Fatalf("expected dual mode with both accounts live, got mode=%q accs=%+v", snap.Mode, snap.Accounts)
	}
	if snap.Accounts[0].Command != "agy" || snap.Accounts[1].Command != "agy2" || snap.Accounts[1].LivePanes != 1 {
		t.Fatalf("unexpected AccountView commands/livePanes: %+v", snap.Accounts)
	}

	// 5. Verify symlinked ancestor Library is replaced with a real directory and stale isolated login.keychain-db is removed
	badHome := filepath.Join(fakeHome, ".agy-3")
	if err := os.MkdirAll(badHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(fakeHome, "Library"), filepath.Join(badHome, "Library")); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureIsolatedHomeLayout(fakeHome, 3); err != nil {
		t.Fatalf("ensureIsolatedHomeLayout failed cleaning symlinked Library: %v", err)
	}
	libFi, err := os.Lstat(filepath.Join(badHome, "Library"))
	if err != nil || !libFi.IsDir() || libFi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected .agy-3/Library to become a real directory, got fi=%+v err=%v", libFi, err)
	}
	staleKC := isolatedKeychainPath(badHome)
	_ = os.Remove(staleKC)
	if err := os.WriteFile(staleKC, []byte("stale-locked-keychain"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureIsolatedHomeLayout(fakeHome, 3); err != nil {
		t.Fatalf("ensureIsolatedHomeLayout failed replacing stale login.keychain-db: %v", err)
	}
	if linkFi, statErr := os.Lstat(staleKC); statErr != nil || linkFi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected stale login.keychain-db replaced with symlink, got fi=%+v err=%v", linkFi, statErr)
	}

	// 6. Verify login lock prevents background syncIsolatedSlotsLocked from reseeding deleted Keychain
	unlock, err := acquireIsolatedLoginLock(isoHome)
	if err != nil {
		t.Fatal(err)
	}
	_ = deleteKeychainInHome(fakeHome, isoHome)
	mgr.mu.Lock()
	_ = mgr.syncIsolatedSlotsLocked(time.Now())
	mgr.mu.Unlock()
	if _, kcErr := readKeychainInHome(fakeHome, isoHome); kcErr == nil {
		t.Fatalf("expected isolated Keychain to remain empty while login lock is held")
	}
	unlock()
	mgr.mu.Lock()
	_ = mgr.syncIsolatedSlotsLocked(time.Now())
	mgr.mu.Unlock()
	if reseeded, kcErr := readKeychainInHome(fakeHome, isoHome); kcErr != nil || reseeded != tok2Refreshed {
		t.Fatalf("expected isolated Keychain reseeded after login lock released, got %q err=%v", reseeded, kcErr)
	}

	// 7. Verify POST /__agy/reload-rex rejects unconfigured targetSlot before calling reloadFunc
	srv := NewServer(mgr)
	reloadCalled := false
	srv.reloadFunc = func(_ ReloadRexOptions) (int, int) {
		reloadCalled = true
		return 1, 0
	}
	badReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18991/__agy/reload-rex", bytes.NewBufferString(`{"targetSlot":9}`))
	badRec := httptest.NewRecorder()
	srv.routes().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest || reloadCalled {
		t.Fatalf("expected 400 Bad Request without reload for unconfigured targetSlot=9, got code=%d called=%v", badRec.Code, reloadCalled)
	}
}

func TestRunAgyUntilSignedInAutoExits(t *testing.T) {
	wantTok := `{"id_token_email":"new@example.com","token":{"access_token":"acc-new","refresh_token":"ref-new","expiry":"2099-01-01T00:00:00Z"}}`
	var calls atomic.Int32
	cmd := exec.Command("/bin/sleep", "30")
	termCh := make(chan os.Signal, 1)

	start := time.Now()
	got, err := runAgyUntilSignedIn(cmd, func() (string, error) {
		if calls.Add(1) >= 2 {
			return wantTok, nil
		}
		return "", os.ErrNotExist
	}, termCh)
	elapsed := time.Since(start)
	if err != nil || got != wantTok {
		t.Fatalf("expected auto-detected token %q, got %q err=%v", wantTok, got, err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("expected runAgyUntilSignedIn to auto-stop child quickly, took %v", elapsed)
	}
}

func TestSwapSlotsAndLaunchAgentPlist(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(filepath.Join(dir, "slots.json"))
	mgr.mu.Lock()
	mgr.state.ActiveID = "1"
	mgr.state.Slots = []*AccountSlot{
		{ID: "1", Slot: 1, Label: "Account 1", Email: "one@example.com", Tier: "Pro"},
		{ID: "2", Slot: 2, Label: "Work", Email: "two@example.com", Tier: "Ultra"},
		{ID: "3", Slot: 3, Label: "Account 3", Email: "three@example.com", Tier: "Ultra"},
	}
	mgr.mu.Unlock()

	st, err := mgr.SwapSlots(1, 3)
	if err != nil {
		t.Fatalf("SwapSlots(1, 3) failed: %v", err)
	}
	if len(st.Accounts) != 3 {
		t.Fatalf("expected 3 accounts, got %d", len(st.Accounts))
	}
	if st.Accounts[0].Email != "three@example.com" || st.Accounts[0].Slot != 1 || st.Accounts[0].Label != "Account 1" {
		t.Fatalf("unexpected swapped slot #1: %+v", st.Accounts[0])
	}
	if st.Accounts[2].Email != "one@example.com" || st.Accounts[2].Slot != 3 || st.Accounts[2].Label != "Account 3" {
		t.Fatalf("unexpected swapped slot #3: %+v", st.Accounts[2])
	}
	if st.ActiveID != "3" {
		t.Fatalf("expected ActiveID to follow swapped account to '3', got %q", st.ActiveID)
	}

	plist := renderLaunchAgentPlist("/Users/alice/.local/bin/agy-acc", "/Users/alice", "/Users/alice/.gemini/agy-acc", "/Users/alice/.gemini/agy-acc/daemon.log", "127.0.0.1:18991")
	if !strings.Contains(plist, "<string>"+defaultLaunchAgentLabel+"</string>") || !strings.Contains(plist, "<string>/Users/alice/.local/bin/agy-acc</string>") {
		t.Fatalf("unexpected LaunchAgent plist: %s", plist)
	}
}
