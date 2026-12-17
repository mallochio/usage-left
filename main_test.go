package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setCleanEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"CODEX_HOME", "CLAUDE_CONFIG_DIR", "XDG_DATA_HOME", "XDG_CONFIG_HOME",
		"OPENCODE_API_KEY", "OPENCODE_AUTH_CONTENT", "OPENCODE_CONFIG",
		"OPENCODE_CONFIG_CONTENT", "OPENCODE_DB",
		"FIREWORKS_NEXUS_KEY", "FIREWORKS_NEXUS_API_KEY", "NEXUS_GATEWAY_URL",
		"CHATGPT_SESSION_COOKIE", "CHATGPT_COOKIE", "CHATGPT_SESSION_TOKEN", "CHATGPT_ACCESS_TOKEN",
		"CLAUDE_AI_SESSION_KEY", "CLAUDE_WEB_SESSION_KEY", "CLAUDE_SESSION_KEY",
		"CLAUDE_WEB_COOKIE", "CLAUDE_SESSION_COOKIE",
		"FIRECRAWL_API_KEY", "FIRECRAWL_API_URL", "CHATGPT_USAGE_URL", "CLAUDE_USAGE_URL",
	} {
		t.Setenv(k, "")
	}
}

func setHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeJWT(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, _ := json.Marshal(claims)
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func installFakeSecurity(t *testing.T, scriptBody string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "security")
	script := "#!/bin/sh\n" + scriptBody + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestWindowLabelFromSeconds(t *testing.T) {
	i := func(v int) *int { return &v }
	cases := map[int]string{
		18000:   "5-hour",
		604800:  "Weekly",
		2592000: "Monthly",
		2678400: "Monthly",
		86400:   "1d",
		3600:    "1h",
	}
	for sec, want := range cases {
		if got := windowLabelFromSeconds(i(sec)); got != want {
			t.Errorf("windowLabelFromSeconds(%d) = %q, want %q", sec, got, want)
		}
	}
	if got := windowLabelFromSeconds(nil); got != "Limit" {
		t.Errorf("nil seconds = %q", got)
	}
}

func TestParseFlexibleTime(t *testing.T) {
	cases := []string{
		`"2026-11-18T09:00:00Z"`,
		`"2026-11-18T09:00:00.000000+00:00"`,
		`"2026-11-18T09:00:00"`,
		`1784530149`,
		`1784530149000`,
	}
	for _, raw := range cases {
		got := parseFlexibleTime(json.RawMessage(raw))
		if got == nil {
			t.Errorf("parseFlexibleTime(%s) returned nil", raw)
		}
	}
	if got := parseFlexibleTime(json.RawMessage(`null`)); got != nil {
		t.Errorf("null time = %v", got)
	}
}

func TestChatGPTUsageFromCodexAuthFile(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	codexDir := filepath.Join(home, ".codex")
	idToken := makeJWT(map[string]any{
		"email": "sid@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-1",
			"chatgpt_plan_type":  "plus",
		},
	})
	auth := map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  "codex-access-token",
			"refresh_token": "refresh",
			"id_token":      idToken,
			"account_id":    "",
		},
		"other_sessions": []any{},
	}
	authBytes, _ := json.Marshal(auth)
	writeFile(t, filepath.Join(codexDir, "auth.json"), string(authBytes))

	var seenAuth, seenAccount, seenOriginator string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/wham/usage" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		seenAccount = r.Header.Get("chatgpt-account-id")
		seenOriginator = r.Header.Get("originator")
		io.WriteString(w, `{
			"user_id":"user-1","account_id":"acct-1","email":"sid@example.com","plan_type":"plus",
			"rate_limit":{"allowed":true,"limit_reached":false,
				"primary_window":{"used_percent":33,"limit_window_seconds":604800,"reset_after_seconds":500000,"reset_at":1784530149},
				"secondary_window":{"used_percent":9,"limit_window_seconds":18000,"reset_after_seconds":1000,"reset_at":1780000000}},
			"additional_rate_limits":[
				{"id":"codex-spark","title":"Codex Spark 5-hour","primary_window":{"used_percent":12.5,"limit_window_seconds":18000,"reset_at":1780000500}}
			],
			"code_review_rate_limit":null,
			"credits":{"has_credits":true,"unlimited":false,"balance":"$12.40","overage_limit_reached":false},
			"spend_control":{"reached":false,"individual_limit":null},
			"rate_limit_reached_type":null
		}`)
	}))
	defer server.Close()
	oldBase := codexUsageBase
	codexUsageBase = server.URL + "/backend-api"
	defer func() { codexUsageBase = oldBase }()

	res := fetchChatGPT(context.Background())
	if !res.OK {
		t.Fatalf("fetchChatGPT failed: %s", res.Error)
	}
	if seenAuth != "Bearer codex-access-token" || seenAccount != "acct-1" || seenOriginator != "codex_cli_rs" {
		t.Fatalf("headers: auth=%q account=%q originator=%q", seenAuth, seenAccount, seenOriginator)
	}
	if res.Plan != "plus" || res.Account != "sid@example.com" {
		t.Fatalf("plan/account = %q/%q", res.Plan, res.Account)
	}
	if !strings.Contains(res.Source, "auth.json") {
		t.Fatalf("source = %q", res.Source)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.UsedPercent != 33 || weekly.RemainingPercent != 67 {
		t.Fatalf("weekly = %+v", weekly)
	}
	if weekly.ResetsAt == nil || weekly.ResetsAt.Unix() != 1784530149 {
		t.Fatalf("weekly reset = %v", weekly.ResetsAt)
	}
	fiveHour := findWindow(res.Windows, "5-hour", "")
	if fiveHour == nil || fiveHour.UsedPercent != 9 || fiveHour.RemainingPercent != 91 {
		t.Fatalf("5-hour = %+v", fiveHour)
	}
	spark := findWindow(res.Windows, "5-hour", "Codex Spark 5-hour")
	if spark == nil || spark.UsedPercent != 12.5 || spark.RemainingPercent != 87.5 {
		t.Fatalf("spark = %+v", spark)
	}
	if res.MissingMonthly == "" {
		t.Fatal("expected missing monthly note")
	}
	foundCredit := false
	for _, n := range res.Notes {
		if strings.Contains(n, "$12.40") {
			foundCredit = true
		}
	}
	if !foundCredit {
		t.Fatalf("credits note missing: %v", res.Notes)
	}
}

func TestChatGPTMonthlyWindowAndResetAfter(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	codexDir := filepath.Join(home, ".codex")
	writeFile(t, filepath.Join(codexDir, "auth.json"), `{"tokens":{"access_token":"tok","account_id":"acct"}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{
			"plan_type":"free","email":"free@example.com",
			"rate_limit":{"primary_window":{"used_percent":20,"limit_window_seconds":2592000,"reset_after_seconds":3600,"reset_at":null}},
			"spend_control":{"reached":false,"individual_limit":{"unit":"usd","limit":"20.00","used":"5.00","remaining":"15.00","used_percent":25,"remaining_percent":75,"reset_after_seconds":7200,"reset_at":1800007200}}
		}`)
	}))
	defer server.Close()
	oldBase := codexUsageBase
	codexUsageBase = server.URL + "/backend-api"
	defer func() { codexUsageBase = oldBase }()
	oldNow := nowFunc
	nowFunc = func() time.Time { return time.Unix(1800000000, 0) }
	defer func() { nowFunc = oldNow }()

	res := fetchChatGPT(context.Background())
	if !res.OK {
		t.Fatalf("fetchChatGPT failed: %s", res.Error)
	}
	monthly := findWindow(res.Windows, "Monthly", "")
	if monthly == nil || monthly.UsedPercent != 20 || monthly.RemainingPercent != 80 {
		t.Fatalf("monthly = %+v", monthly)
	}
	if monthly.ResetsAt == nil || monthly.ResetsAt.Unix() != 1800003600 {
		t.Fatalf("monthly reset = %v", monthly.ResetsAt)
	}
	if res.MissingWeekly == "" {
		t.Fatal("expected missing weekly note")
	}
	spend := findWindow(res.Windows, "Monthly", "spend limit")
	if spend == nil || spend.UsedPercent != 25 || spend.RemainingPercent != 75 {
		t.Fatalf("spend control window = %+v", spend)
	}
}

func TestChatGPTKeychainFallback(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	expectedAccount := codexKeychainAccount(codexDir)
	t.Setenv("FAKE_SECURITY_PAYLOAD", `{"tokens":{"access_token":"keychain-token","account_id":"acct-k"}}`)
	installFakeSecurity(t, fmt.Sprintf(`
service=""; account=""
while [ $# -gt 0 ]; do
  case "$1" in
    -s) service="$2"; shift 2;;
    -a) account="$2"; shift 2;;
    -w) shift;;
    *) shift;;
  esac
done
if [ "$service" = "Codex Auth" ] && [ "$account" = "%s" ]; then
  printf '%%s' "$FAKE_SECURITY_PAYLOAD"; exit 0
fi
exit 44
`, expectedAccount))

	var seenAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		io.WriteString(w, `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_at":1784530149}}}`)
	}))
	defer server.Close()
	oldBase := codexUsageBase
	codexUsageBase = server.URL + "/backend-api"
	defer func() { codexUsageBase = oldBase }()

	res := fetchChatGPT(context.Background())
	if !res.OK {
		t.Fatalf("fetchChatGPT failed: %s", res.Error)
	}
	if seenAuth != "Bearer keychain-token" {
		t.Fatalf("auth header = %q", seenAuth)
	}
	if res.Source != "macOS Keychain (Codex Auth)" {
		t.Fatalf("source = %q", res.Source)
	}
}

func TestClaudeModernLimitsShape(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	creds := map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":      "claude-access",
			"refreshToken":     "refresh",
			"expiresAt":        time.Now().Add(time.Hour).UnixMilli(),
			"subscriptionType": "max",
			"rateLimitTier":    "default_claude_max_5x",
			"scopes":           []string{"user:profile", "user:inference"},
		},
	}
	credBytes, _ := json.Marshal(creds)
	writeFile(t, filepath.Join(home, ".claude", ".credentials.json"), string(credBytes))

	var seenAuth, seenBeta, seenUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenBeta = r.Header.Get("anthropic-beta")
		seenUA = r.Header.Get("User-Agent")
		io.WriteString(w, `{
			"five_hour":{"utilization":27.5,"resets_at":"2026-07-27T09:00:00Z"},
			"seven_day":{"utilization":61.2,"resets_at":"2026-07-30T00:00:00Z"},
			"limits":[
				{"kind":"session","percent":27.5,"resets_at":"2026-07-27T09:00:00Z"},
				{"kind":"weekly_all","percent":61.2,"resets_at":"2026-07-30T00:00:00Z"},
				{"kind":"weekly_scoped","percent":12.0,"resets_at":"2026-07-30T00:00:00Z","scope":{"model":{"display_name":"Fable"}}}
			],
			"extra_usage":{"is_enabled":true,"monthly_limit":1000,"used_credits":250,"utilization":25}
		}`)
	}))
	defer server.Close()
	oldURL := claudeUsageURL
	claudeUsageURL = server.URL
	defer func() { claudeUsageURL = oldURL }()

	res := fetchClaude(context.Background())
	if !res.OK {
		t.Fatalf("fetchClaude failed: %s", res.Error)
	}
	if seenAuth != "Bearer claude-access" || seenBeta != "oauth-2025-04-20" || !strings.Contains(seenUA, "claude-cli/") {
		t.Fatalf("headers: auth=%q beta=%q ua=%q", seenAuth, seenBeta, seenUA)
	}
	if res.Plan != "Max 5x" {
		t.Fatalf("plan = %q", res.Plan)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.UsedPercent != 61.2 || weekly.RemainingPercent != 38.8 {
		t.Fatalf("weekly = %+v", weekly)
	}
	fable := findWindow(res.Windows, "Weekly", "Fable")
	if fable == nil || fable.UsedPercent != 12 || fable.RemainingPercent != 88 {
		t.Fatalf("fable = %+v", fable)
	}
	fiveHour := findWindow(res.Windows, "5-hour", "")
	if fiveHour == nil || fiveHour.UsedPercent != 27.5 {
		t.Fatalf("5-hour = %+v", fiveHour)
	}
	if res.MissingMonthly == "" {
		t.Fatal("expected missing monthly note")
	}
	if len(res.Windows) != 3 {
		t.Fatalf("windows = %+v", res.Windows)
	}
	foundExtra := false
	for _, n := range res.Notes {
		if strings.Contains(n, "Extra usage") {
			foundExtra = true
		}
	}
	if !foundExtra {
		t.Fatalf("extra usage note missing: %v", res.Notes)
	}
}

func TestClaudeLegacyShapeAndPercentScale(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	writeFile(t, filepath.Join(home, ".claude", ".credentials.json"),
		`{"claudeAiOauth":{"accessToken":"tok","expiresAt":0,"subscriptionType":"pro"}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{
			"five_hour":{"utilization":1.0,"resets_at":"2026-11-13T15:00:00.000000+00:00"},
			"seven_day":{"utilization":41.0,"resets_at":"2026-11-18T09:00:00.000000+00:00"},
			"seven_day_sonnet":{"utilization":10,"resets_at":"2026-11-18T09:00:00Z"}
		}`)
	}))
	defer server.Close()
	oldURL := claudeUsageURL
	claudeUsageURL = server.URL
	defer func() { claudeUsageURL = oldURL }()

	res := fetchClaude(context.Background())
	if !res.OK {
		t.Fatalf("fetchClaude failed: %s", res.Error)
	}
	fiveHour := findWindow(res.Windows, "5-hour", "")
	if fiveHour == nil || fiveHour.UsedPercent != 1 || fiveHour.RemainingPercent != 99 {
		t.Fatalf("1%% must not be rescaled: %+v", fiveHour)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.UsedPercent != 41 || weekly.RemainingPercent != 59 {
		t.Fatalf("weekly = %+v", weekly)
	}
	sonnet := findWindow(res.Windows, "Weekly", "Sonnet")
	if sonnet == nil || sonnet.UsedPercent != 10 || sonnet.RemainingPercent != 90 {
		t.Fatalf("sonnet = %+v", sonnet)
	}
	if res.Plan != "Pro" {
		t.Fatalf("plan = %q", res.Plan)
	}
}

func TestClaudeScopedLimitDoesNotHideLegacyWeekly(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	writeFile(t, filepath.Join(home, ".claude", ".credentials.json"),
		`{"claudeAiOauth":{"accessToken":"tok","subscriptionType":"max"}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{
			"five_hour":{"utilization":20,"resets_at":"2026-07-27T09:00:00Z"},
			"seven_day":{"utilization":50,"resets_at":"2026-07-30T00:00:00Z"},
			"limits":[
				{"kind":"session","percent":20,"resets_at":"2026-07-27T09:00:00Z"},
				{"kind":"weekly_scoped","percent":10,"resets_at":"2026-07-30T00:00:00Z","scope":{"model":{"display_name":"Fable"}}}
			]
		}`)
	}))
	defer server.Close()
	oldURL := claudeUsageURL
	claudeUsageURL = server.URL
	defer func() { claudeUsageURL = oldURL }()

	res := fetchClaude(context.Background())
	if !res.OK {
		t.Fatalf("fetchClaude failed: %s", res.Error)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.UsedPercent != 50 {
		t.Fatalf("legacy weekly should fill missing weekly_all: %+v", res.Windows)
	}
	if fable := findWindow(res.Windows, "Weekly", "Fable"); fable == nil || fable.UsedPercent != 10 {
		t.Fatalf("fable missing: %+v", res.Windows)
	}
}

func TestClaudeExpiredAndScopeChecks(t *testing.T) {
	setCleanEnv(t)
	setEmptyPath(t)
	home := setHome(t)
	// Expired token: should fail before any network call.
	writeFile(t, filepath.Join(home, ".claude", ".credentials.json"),
		fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok","expiresAt":%d,"subscriptionType":"max"}}`, time.Now().Add(-time.Minute).UnixMilli()))
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		io.WriteString(w, `{}`)
	}))
	defer server.Close()
	oldURL := claudeUsageURL
	claudeUsageURL = server.URL
	defer func() { claudeUsageURL = oldURL }()

	res := fetchClaude(context.Background())
	if res.OK || !strings.Contains(strings.ToLower(res.Error), "expired") {
		t.Fatalf("expected expired error, got ok=%v err=%q", res.OK, res.Error)
	}
	if called {
		t.Fatal("expired token should not hit the endpoint")
	}

	// setup-token style credential lacks user:profile.
	writeFile(t, filepath.Join(home, ".claude", ".credentials.json"),
		`{"claudeAiOauth":{"accessToken":"tok","scopes":["user:inference"]}}`)
	res = fetchClaude(context.Background())
	if res.OK || !strings.Contains(res.Error, "user:profile") {
		t.Fatalf("expected scope error, got ok=%v err=%q", res.OK, res.Error)
	}
}

func TestClaudeKeychain(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	t.Setenv("USER", "sid")
	t.Setenv("FAKE_SECURITY_PAYLOAD", fmt.Sprintf(
		`{"claudeAiOauth":{"accessToken":"kc-token","expiresAt":%d,"subscriptionType":"max","rateLimitTier":"default_claude_max_20x"}}`,
		time.Now().Add(time.Hour).UnixMilli()))
	installFakeSecurity(t, `
service=""
while [ $# -gt 0 ]; do
  case "$1" in
    -s) service="$2"; shift 2;;
    -a) shift 2;;
    -w) shift;;
    *) shift;;
  esac
done
if [ "$service" = "Claude Code-credentials" ]; then
  printf '%s' "$FAKE_SECURITY_PAYLOAD"; exit 0
fi
exit 44
`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer kc-token" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		io.WriteString(w, `{"five_hour":{"utilization":5,"resets_at":"2026-11-13T15:00:00Z"},"seven_day":{"utilization":10,"resets_at":"2026-11-18T09:00:00Z"}}`)
	}))
	defer server.Close()
	oldURL := claudeUsageURL
	claudeUsageURL = server.URL
	defer func() { claudeUsageURL = oldURL }()

	res := fetchClaude(context.Background())
	if !res.OK {
		t.Fatalf("fetchClaude failed: %s", res.Error)
	}
	if res.Source != "macOS Keychain (Claude Code-credentials)" || res.Plan != "Max 20x" {
		t.Fatalf("source/plan = %q/%q", res.Source, res.Plan)
	}
}

func TestFireworksNexusProUsage(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	t.Setenv("FIREWORKS_NEXUS_KEY", "fw_test")
	var sawUsagePath, sawFilter string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fw_test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/verifyApiKey":
			w.Header().Set("x-fireworks-account-id", "accounts/acct1")
			w.Header().Set("x-fireworks-developer-email", "sid@example.com")
			w.WriteHeader(http.StatusOK)
		case "/v1/accounts/acct1/users":
			sawFilter = r.URL.Query().Get("filter")
			io.WriteString(w, `{"users":[{"name":"accounts/acct1/users/u1"}]}`)
		case "/v1/accounts/acct1/nexusPlans":
			io.WriteString(w, `{"nexusPlans":[{"tier":"PRO","state":"ENDED"},{"tier":"PRO","state":"ACTIVE","currentPeriodStartTime":"2026-11-03T00:00:00Z","currentPeriodEndTime":"2026-12-03T00:00:00Z"}]}`)
		case "/v1/accounts/acct1/users/u1/nexusPlanUsage":
			sawUsagePath = r.URL.Path
			io.WriteString(w, `{"monthly":{"usedPercent":2.573,"startTime":"2026-11-03T00:00:00Z","endTime":"2026-12-03T00:00:00Z"},"rollingWindow":{"usedPercent":12.8,"startTime":"2026-11-04T00:00:00Z","endTime":"2026-11-04T05:17:52Z"}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("NEXUS_GATEWAY_URL", server.URL)

	res := fetchFireworks(context.Background())
	if !res.OK {
		t.Fatalf("fetchFireworks failed: %s", res.Error)
	}
	if sawFilter != `email="sid@example.com"` || sawUsagePath != "/v1/accounts/acct1/users/u1/nexusPlanUsage" {
		t.Fatalf("filter=%q path=%q", sawFilter, sawUsagePath)
	}
	if res.Plan != "Pro" || res.Account != "sid@example.com" || res.Source != "env FIREWORKS_NEXUS_KEY" {
		t.Fatalf("plan/account/source = %q/%q/%q", res.Plan, res.Account, res.Source)
	}
	monthly := findWindow(res.Windows, "Monthly", "")
	if monthly == nil || monthly.UsedPercent != 2.57 || monthly.RemainingPercent != 97.43 {
		t.Fatalf("monthly = %+v", monthly)
	}
	if monthly.ResetsAt == nil || monthly.ResetsAt.UTC().Format(time.RFC3339) != "2026-12-03T00:00:00Z" {
		t.Fatalf("monthly reset = %v", monthly.ResetsAt)
	}
	fiveHour := findWindow(res.Windows, "5-hour", "")
	if fiveHour == nil || fiveHour.UsedPercent != 12.8 || fiveHour.RemainingPercent != 87.2 {
		t.Fatalf("5-hour = %+v", fiveHour)
	}
	if !strings.Contains(res.MissingWeekly, "no weekly") && !strings.Contains(res.MissingWeekly, "not exposed") {
		t.Fatalf("missing weekly = %q", res.MissingWeekly)
	}
}

func TestFireworksEnterpriseAndKeychainFallback(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	t.Setenv("FAKE_SECURITY_PAYLOAD", "fw_keychain")
	installFakeSecurity(t, `
service=""; account=""
while [ $# -gt 0 ]; do
  case "$1" in
    -s) service="$2"; shift 2;;
    -a) account="$2"; shift 2;;
    -w) shift;;
    *) shift;;
  esac
done
if [ "$service" = "FireworksAI" ] && [ "$account" = "fireworks-api-key" ]; then
  printf '%s' "$FAKE_SECURITY_PAYLOAD"; exit 0
fi
exit 44
`)
	// User lookup returns nothing; minted-key.json supplies the user path.
	writeFile(t, filepath.Join(home, ".nexus", "minted-key.json"),
		`{"userName":"accounts/acct2/users/u2","keyId":"k1","displayName":"Sid"}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fw_keychain" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/verifyApiKey":
			w.Header().Set("x-fireworks-account-id", "acct2")
			w.Header().Set("x-fireworks-developer-email", "sid@example.com")
		case "/v1/accounts/acct2/users":
			io.WriteString(w, `{"users":[]}`)
		case "/v1/accounts/acct2/nexusPlans":
			io.WriteString(w, `{"nexusPlans":[{"tier":"ENTERPRISE","state":"ACTIVE"}]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("NEXUS_GATEWAY_URL", server.URL)

	res := fetchFireworks(context.Background())
	if !res.OK {
		t.Fatalf("fetchFireworks failed: %s", res.Error)
	}
	if res.Plan != "Enterprise" || len(res.Windows) != 0 {
		t.Fatalf("plan/windows = %q/%+v", res.Plan, res.Windows)
	}
	if res.Source != "macOS Keychain (FireworksAI / fireworks-api-key)" {
		t.Fatalf("source = %q", res.Source)
	}
	found := false
	for _, n := range res.Notes {
		if strings.Contains(n, "usage-billed") {
			found = true
		}
	}
	if !found {
		t.Fatalf("notes = %v", res.Notes)
	}
}

func TestOpenCodeGoOfficialShape(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	t.Setenv("OPENCODE_API_KEY", "oc_sk_test")
	var seenAuth, seenPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path
		io.WriteString(w, `{
			"usage":{
				"rolling":{"status":"ok","percent":30,"resetsAt":"2026-11-21T15:00:00.000Z"},
				"weekly":{"status":"rate-limited","percent":100,"resetsAt":"2026-11-23T00:00:00.000Z"},
				"monthly":{"status":"ok","percent":50,"resetsAt":"2026-12-01T00:00:00.000Z"}
			}
		}`)
	}))
	defer server.Close()
	oldBase := opencodeBase
	opencodeBase = server.URL
	defer func() { opencodeBase = oldBase }()

	res := fetchOpenCode(context.Background())
	if !res.OK {
		t.Fatalf("fetchOpenCode failed: %s", res.Error)
	}
	if seenAuth != "Bearer oc_sk_test" || seenPath != "/inference/go/v1/usage" {
		t.Fatalf("auth/path = %q/%q", seenAuth, seenPath)
	}
	if res.Plan != "Go" || res.Source != "env OPENCODE_API_KEY" {
		t.Fatalf("plan/source = %q/%q", res.Plan, res.Source)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || !weekly.Limited || weekly.RemainingPercent != 0 {
		t.Fatalf("weekly = %+v", weekly)
	}
	monthly := findWindow(res.Windows, "Monthly", "")
	if monthly == nil || monthly.UsedPercent != 50 || monthly.RemainingPercent != 50 {
		t.Fatalf("monthly = %+v", monthly)
	}
	fiveHour := findWindow(res.Windows, "5-hour", "")
	if fiveHour == nil || fiveHour.UsedPercent != 30 || fiveHour.RemainingPercent != 70 {
		t.Fatalf("5-hour = %+v", fiveHour)
	}
	found := false
	for _, n := range res.Notes {
		if strings.Contains(n, "Weekly limit currently reached") {
			found = true
		}
	}
	if !found {
		t.Fatalf("notes = %v", res.Notes)
	}
}

func createOpenCodeV2DB(t *testing.T, path string, rows ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	sql := `CREATE TABLE session_v2 (id TEXT);
CREATE TABLE credential (id TEXT PRIMARY KEY, integration_id TEXT, label TEXT NOT NULL, value TEXT NOT NULL, connector_id TEXT, method_id TEXT, active INTEGER, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL);`
	sql += strings.Join(rows, "\n")
	cmd := exec.Command("sqlite3", path, sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v: %s", err, out)
	}
}

func TestOpenCodeGoV2DatabaseIgnoresStaleAuthJSON(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	dbPath := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	createOpenCodeV2DB(t, dbPath,
		`INSERT INTO credential (id,integration_id,label,value,active,time_created,time_updated) VALUES ('c1','opencode-go','default','{"type":"key","key":"oc_sk_db"}',1,100,100);`)
	writeFile(t, filepath.Join(home, ".local", "share", "opencode", "auth.json"),
		`{"opencode-go":{"type":"api","key":"oc_sk_stale"}}`)

	var seenAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		if seenAuth != "Bearer oc_sk_db" {
			http.Error(w, `{"error":{"message":"api_key_expired"}}`, http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"usage":{"rolling":{"status":"ok","percent":10,"resetsAt":"2026-11-21T15:00:00.000Z"},"weekly":{"status":"ok","percent":20,"resetsAt":"2026-11-23T00:00:00.000Z"},"monthly":{"status":"ok","percent":30,"resetsAt":"2026-12-01T00:00:00.000Z"}}}`)
	}))
	defer server.Close()
	oldBase := opencodeBase
	opencodeBase = server.URL
	defer func() { opencodeBase = oldBase }()

	res := fetchOpenCode(context.Background())
	if !res.OK {
		t.Fatalf("fetchOpenCode failed: %s", res.Error)
	}
	if seenAuth != "Bearer oc_sk_db" {
		t.Fatalf("auth = %q", seenAuth)
	}
	if !strings.Contains(res.Source, "opencode.db") {
		t.Fatalf("source = %q", res.Source)
	}
}

func TestOpenCodeGoLegacyAuthFileAndOAuth(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	writeFile(t, filepath.Join(home, ".local", "share", "opencode", "auth.json"),
		`{"opencode-go":{"type":"api","key":"oc_sk_file"}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer oc_sk_file" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"usage":{"rolling":{"status":"ok","percent":1,"resetsAt":"2026-11-21T15:00:00.000Z"},"weekly":{"status":"ok","percent":2,"resetsAt":"2026-11-23T00:00:00.000Z"},"monthly":{"status":"ok","percent":3,"resetsAt":"2026-12-01T00:00:00.000Z"}}}`)
	}))
	defer server.Close()
	oldBase := opencodeBase
	opencodeBase = server.URL
	defer func() { opencodeBase = oldBase }()

	res := fetchOpenCode(context.Background())
	if !res.OK {
		t.Fatalf("legacy auth.json failed: %s", res.Error)
	}
	if !strings.Contains(res.Source, "auth.json") {
		t.Fatalf("source = %q", res.Source)
	}

	// OAuth console sign-in from OPENCODE_AUTH_CONTENT, with workspace header.
	setCleanEnv(t)
	setHome(t)
	exp := time.Now().Add(time.Hour).UnixMilli()
	t.Setenv("OPENCODE_AUTH_CONTENT", fmt.Sprintf(`{"opencode":{"type":"oauth","access":"oauth_tok","expires":%d,"metadata":{"orgID":"org-1"}}}`, exp))
	var seenOrg string
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer oauth_tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		seenOrg = r.Header.Get("x-opencode-org-id")
		io.WriteString(w, `{"usage":{"rolling":{"status":"ok","percent":5,"resetsAt":"2026-11-21T15:00:00.000Z"},"weekly":{"status":"ok","percent":6,"resetsAt":"2026-11-23T00:00:00.000Z"},"monthly":{"status":"ok","percent":7,"resetsAt":"2026-12-01T00:00:00.000Z"}}}`)
	}))
	defer server2.Close()
	opencodeBase = server2.URL
	res = fetchOpenCode(context.Background())
	if !res.OK {
		t.Fatalf("oauth failed: %s", res.Error)
	}
	if seenOrg != "org-1" {
		t.Fatalf("org header = %q", seenOrg)
	}
}

func TestRenderTextAndJSON(t *testing.T) {
	reset := time.Date(2026, 12, 17, 17, 0, 0, 0, time.UTC)
	results := []ProviderResult{
		{
			ID: "chatgpt", Name: "ChatGPT", OK: true, Plan: "plus", Account: "sid@example.com", Source: "~/.codex/auth.json",
			Windows: []Window{
				newWindow("Weekly", "", 33, &reset),
				newWindow("5-hour", "", 9, &reset),
			},
			MissingMonthly: "not reported for this plan",
		},
		{
			ID: "claude", Name: "Claude", OK: true, Plan: "Max 5x", Source: "macOS Keychain",
			Windows: []Window{
				newWindow("Weekly", "", 41, &reset),
				newWindow("Weekly", "Fable", 12, &reset),
				newWindow("5-hour", "", 100, &reset),
			},
			MissingMonthly: "not offered by Claude (no monthly token allowance)",
			Notes:          []string{"Extra usage credits are enabled and billed separately."},
		},
		{ID: "fireworks", Name: "Fireworks Nexus Pro", Error: "no key"},
	}
	out := renderText(results)
	for _, want := range []string{
		"ChatGPT (plus) · sid@example.com · via ~/.codex/auth.json",
		"Weekly",
		"Monthly",
		"not reported for this plan",
		"Weekly (Fable)",
		"not offered by Claude",
		"Extra usage credits",
		"Fireworks Nexus Pro",
		"unavailable: no key",
		"percentage of each plan's allowance",
	} {
		if want == "Weekly" {
			continue
		}
		if !strings.Contains(out, want) {
			t.Errorf("renderText missing %q\n%s", want, out)
		}
	}
	if !strings.Contains(out, "Weekly") || !strings.Contains(out, "resets") {
		t.Errorf("renderText missing weekly/reset text:\n%s", out)
	}
	report := Report{GeneratedAt: reset, Providers: results, Note: amountNote}
	if _, err := json.Marshal(report); err != nil {
		t.Fatalf("json marshal: %v", err)
	}
}
