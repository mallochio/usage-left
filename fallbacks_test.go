package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setEmptyPath(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
}

func writeFakeCLI(t *testing.T, name, body string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestChatGPTFallbackCodexAppServer(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	writeFakeCLI(t, "codex", `
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      printf '%s\n' '{"id":1,"result":{"userAgent":"test"}}'
      ;;
    *'"method":"account/rateLimits/read"'*)
      printf '%s\n' '{"id":2,"result":{"rateLimits":{"limitId":"codex","planType":"plus","primary":{"usedPercent":25,"windowDurationMins":300,"resetsAt":1780000000},"secondary":{"usedPercent":40,"windowDurationMins":10080,"resetsAt":1784530149}},"rateLimitsByLimitId":{"codex":{"limitId":"codex","planType":"plus","primary":{"usedPercent":25,"windowDurationMins":300,"resetsAt":1780000000},"secondary":{"usedPercent":40,"windowDurationMins":10080,"resetsAt":1784530149}},"codex_spark":{"limitId":"codex_spark","limitName":"Codex Spark","primary":{"usedPercent":10,"windowDurationMins":300,"resetsAt":1780000500}}}}}'
      ;;
  esac
done
`)
	res := fetchChatGPT(context.Background())
	if !res.OK {
		t.Fatalf("fetchChatGPT fallback failed: %s", res.Error)
	}
	if !strings.Contains(res.Source, "codex app-server") {
		t.Fatalf("source = %q", res.Source)
	}
	if res.Plan != "plus" {
		t.Fatalf("plan = %q", res.Plan)
	}
	fiveHour := findWindow(res.Windows, "5-hour", "")
	if fiveHour == nil || fiveHour.UsedPercent != 25 || fiveHour.RemainingPercent != 75 {
		t.Fatalf("5-hour = %+v", fiveHour)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.UsedPercent != 40 || weekly.RemainingPercent != 60 {
		t.Fatalf("weekly = %+v", weekly)
	}
	spark := findWindow(res.Windows, "5-hour", "Codex Spark")
	if spark == nil || spark.UsedPercent != 10 || spark.RemainingPercent != 90 {
		t.Fatalf("spark = %+v", spark)
	}
	if res.MissingMonthly == "" {
		t.Fatal("expected missing monthly note")
	}
}

func TestChatGPTFallbackWebCookie(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	setEmptyPath(t)
	t.Setenv("CHATGPT_SESSION_COOKIE", "Cookie: __Secure-next-auth.session-token.0=abc; __Secure-next-auth.session-token.1=def")
	var sawSessionCookie, sawAuth, sawUsageCookie, sawAccount string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/session":
			sawSessionCookie = r.Header.Get("Cookie")
			io.WriteString(w, `{"accessToken":"web-token","user":{"email":"web@example.com"},"account":{"id":"acct-web","planType":"plus"}}`)
		case "/backend-api/wham/usage":
			sawAuth = r.Header.Get("Authorization")
			sawUsageCookie = r.Header.Get("Cookie")
			sawAccount = r.Header.Get("chatgpt-account-id")
			io.WriteString(w, `{"plan_type":"plus","email":"web@example.com","rate_limit":{"primary_window":{"used_percent":33,"limit_window_seconds":604800,"reset_at":1784530149},"secondary_window":{"used_percent":9,"limit_window_seconds":18000,"reset_at":1780000000}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldOrigin := chatgptWebOrigin
	chatgptWebOrigin = server.URL
	defer func() { chatgptWebOrigin = oldOrigin }()

	res := fetchChatGPT(context.Background())
	if !res.OK {
		t.Fatalf("fetchChatGPT web fallback failed: %s", res.Error)
	}
	if !strings.Contains(sawSessionCookie, "__Secure-next-auth.session-token.0=abc") || !strings.Contains(sawSessionCookie, "__Secure-next-auth.session-token.1=def") {
		t.Fatalf("session cookie = %q", sawSessionCookie)
	}
	if sawAuth != "Bearer web-token" || !strings.Contains(sawUsageCookie, "session-token.0=abc") || sawAccount != "acct-web" {
		t.Fatalf("usage headers: auth=%q cookie=%q account=%q", sawAuth, sawUsageCookie, sawAccount)
	}
	if !strings.Contains(res.Source, "ChatGPT web session (env CHATGPT_SESSION_COOKIE)") {
		t.Fatalf("source = %q", res.Source)
	}
	if res.Account != "web@example.com" || res.Plan != "plus" {
		t.Fatalf("account/plan = %q/%q", res.Account, res.Plan)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.RemainingPercent != 67 {
		t.Fatalf("weekly = %+v", weekly)
	}
}

func TestClaudeFallbackWebSession(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	setEmptyPath(t)
	t.Setenv("CLAUDE_AI_SESSION_KEY", "sk-ant-session-test")
	var sawCookie, sawUsagePath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/organizations":
			sawCookie = r.Header.Get("Cookie")
			io.WriteString(w, `[
				{"uuid":"api-org","capabilities":["api"],"billing_type":"api_evaluation"},
				{"uuid":"chat-org","capabilities":["claude_max","chat"],"billing_type":"stripe_subscription"}
			]`)
		case "/api/organizations/chat-org/usage":
			sawUsagePath = r.URL.RequestURI()
			io.WriteString(w, `{
				"limits":[
					{"kind":"session","percent":20,"resets_at":"2026-08-01T10:00:00Z"},
					{"kind":"weekly_all","percent":30,"resets_at":"2026-08-05T10:00:00Z"},
					{"kind":"weekly_scoped","percent":40,"resets_at":"2026-08-05T10:00:00Z","scope":{"model":{"display_name":"Fable"}}}
				]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldOrigin := claudeWebOrigin
	claudeWebOrigin = server.URL
	defer func() { claudeWebOrigin = oldOrigin }()

	res := fetchClaude(context.Background())
	if !res.OK {
		t.Fatalf("fetchClaude web fallback failed: %s", res.Error)
	}
	if sawCookie != "sessionKey=sk-ant-session-test" {
		t.Fatalf("cookie = %q", sawCookie)
	}
	if !strings.Contains(sawUsagePath, "/api/organizations/chat-org/usage") {
		t.Fatalf("usage path = %q", sawUsagePath)
	}
	if !strings.Contains(res.Source, "Claude web session (env CLAUDE_AI_SESSION_KEY)") {
		t.Fatalf("source = %q", res.Source)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.RemainingPercent != 70 {
		t.Fatalf("weekly = %+v", weekly)
	}
	fable := findWindow(res.Windows, "Weekly", "Fable")
	if fable == nil || fable.RemainingPercent != 60 {
		t.Fatalf("fable = %+v", fable)
	}
	if res.MissingMonthly == "" {
		t.Fatal("expected missing monthly note")
	}
}

func TestClaudeFallbackCLIUsageText(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	resultText := "You are currently using your subscription to power your Claude Code usage\n\n" +
		"Current session: 60% used · resets Aug 10 at 8:59pm (Asia/Seoul)\n" +
		"Current week (all models): 96% used · resets Aug 13 at 7:59am (Asia/Seoul)\n" +
		"Current week (Fable): 100% used · resets Aug 13 at 8am (Asia/Seoul)\n"
	env, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": resultText})
	writeFakeCLI(t, "claude", fmt.Sprintf("printf '%%s\\n' %s", shellSingleQuote(string(env))))
	oldNow := nowFunc
	nowFunc = func() time.Time { return time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC) }
	defer func() { nowFunc = oldNow }()

	res := fetchClaude(context.Background())
	if !res.OK {
		t.Fatalf("fetchClaude CLI fallback failed: %s", res.Error)
	}
	if res.Source != "claude CLI (/usage)" {
		t.Fatalf("source = %q", res.Source)
	}
	fiveHour := findWindow(res.Windows, "5-hour", "")
	if fiveHour == nil || fiveHour.UsedPercent != 60 || fiveHour.RemainingPercent != 40 {
		t.Fatalf("5-hour = %+v", fiveHour)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.UsedPercent != 96 || weekly.RemainingPercent != 4 {
		t.Fatalf("weekly = %+v", weekly)
	}
	fable := findWindow(res.Windows, "Weekly", "Fable")
	if fable == nil || fable.UsedPercent != 100 || fable.RemainingPercent != 0 {
		t.Fatalf("fable = %+v", fable)
	}
	loc, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		t.Fatal(err)
	}
	if fiveHour.ResetsAt == nil || fiveHour.ResetsAt.In(loc).Format("2006-01-02 15:04") != "2026-08-10 20:59" {
		t.Fatalf("session reset = %v", fiveHour.ResetsAt)
	}
	if weekly.ResetsAt == nil || weekly.ResetsAt.In(loc).Format("2006-01-02 15:04") != "2026-08-13 07:59" {
		t.Fatalf("weekly reset = %v", weekly.ResetsAt)
	}
	if fable.ResetsAt == nil || fable.ResetsAt.In(loc).Format("2006-01-02 15:04") != "2026-08-13 08:00" {
		t.Fatalf("fable reset = %v", fable.ResetsAt)
	}
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func TestParseClaudeCLIResetFormats(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		text string
		want string
	}{
		{"Aug 10 at 8:59pm (Asia/Seoul)", "2026-08-10 20:59"},
		{"Oct 2, 12:59am (Asia/Bangkok)", "2026-10-02 00:59"},
		{"Aug 13 at 8am (UTC)", "2026-08-13 08:00"},
	}
	for _, tc := range cases {
		got := parseClaudeCLIReset(tc.text, now)
		if got == nil {
			t.Fatalf("parseClaudeCLIReset(%q) returned nil", tc.text)
		}
		if got.Format("2006-01-02 15:04") != tc.want {
			t.Errorf("parseClaudeCLIReset(%q) = %s, want %s", tc.text, got.Format("2006-01-02 15:04"), tc.want)
		}
	}
}

func TestOpenCodeFallbackLocalAPI(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	writeFakeCLI(t, "opencode", `
printf '%s\n' '{"data":{"workspace":{"id":"w"},"go":{"rolling":{"percent":10,"limited":false,"resetsAt":1780000000000},"weekly":{"percent":100,"limited":true,"resetsAt":1784530149000},"monthly":{"percent":50,"limited":false,"resetsAt":1790000000000}},"budgets":[]}}'
`)
	res := fetchOpenCode(context.Background())
	if !res.OK {
		t.Fatalf("fetchOpenCode local fallback failed: %s", res.Error)
	}
	if !strings.Contains(res.Source, "opencode local API") {
		t.Fatalf("source = %q", res.Source)
	}
	fiveHour := findWindow(res.Windows, "5-hour", "")
	if fiveHour == nil || fiveHour.UsedPercent != 10 || fiveHour.RemainingPercent != 90 {
		t.Fatalf("5-hour = %+v", fiveHour)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || !weekly.Limited || weekly.RemainingPercent != 0 {
		t.Fatalf("weekly = %+v", weekly)
	}
	monthly := findWindow(res.Windows, "Monthly", "")
	if monthly == nil || monthly.UsedPercent != 50 || monthly.RemainingPercent != 50 {
		t.Fatalf("monthly = %+v", monthly)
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
