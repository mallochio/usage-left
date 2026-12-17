package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChatGPTFirecrawlFallback(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	setEmptyPath(t)
	t.Setenv("CHATGPT_SESSION_COOKIE", "__Secure-next-auth.session-token=abc; _account=acct-web")
	t.Setenv("FIRECRAWL_API_KEY", "fc-test")

	var sawAuth, sawCookie, sawAccount, sawURL string
	var sawFormats []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/session":
			// Direct web path is blocked; Firecrawl should be tried next.
			w.Header().Set("cf-mitigated", "challenge")
			http.Error(w, "Just a moment", http.StatusForbidden)
		case "/v2/scrape":
			sawAuth = r.Header.Get("Authorization")
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			if err := json.Unmarshal(body, &req); err != nil {
				t.Errorf("bad Firecrawl body: %v", err)
			}
			sawURL, _ = req["url"].(string)
			if headers, ok := req["headers"].(map[string]any); ok {
				sawCookie, _ = headers["Cookie"].(string)
				sawAccount, _ = headers["chatgpt-account-id"].(string)
			}
			sawFormats, _ = req["formats"].([]any)
			io.WriteString(w, `{"success":true,"data":{"json":{"plan":"plus","windows":[
				{"label":"5-hour","used_percent":20,"resets_at":"2026-08-01T10:00:00Z"},
				{"label":"Weekly","used_percent":30,"resets_at":"2026-08-05T10:00:00Z"}
			]}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldOrigin := chatgptWebOrigin
	chatgptWebOrigin = server.URL
	defer func() { chatgptWebOrigin = oldOrigin }()
	t.Setenv("FIRECRAWL_API_URL", server.URL)

	res := fetchChatGPT(context.Background())
	if !res.OK {
		t.Fatalf("fetchChatGPT Firecrawl fallback failed: %s", res.Error)
	}
	if !strings.Contains(res.Source, "Firecrawl scrape") {
		t.Fatalf("source = %q", res.Source)
	}
	if sawAuth != "Bearer fc-test" {
		t.Fatalf("Firecrawl auth = %q", sawAuth)
	}
	if !strings.Contains(sawCookie, "session-token=abc") || sawAccount != "acct-web" {
		t.Fatalf("Firecrawl headers: cookie=%q account=%q", sawCookie, sawAccount)
	}
	if sawURL != "https://chatgpt.com/codex/settings/usage" {
		t.Fatalf("Firecrawl url = %q", sawURL)
	}
	if len(sawFormats) == 0 {
		t.Fatal("Firecrawl request had no formats")
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.UsedPercent != 30 || weekly.RemainingPercent != 70 {
		t.Fatalf("weekly = %+v", weekly)
	}
	if res.MissingMonthly == "" {
		t.Fatal("expected missing monthly note")
	}
	foundNote := false
	for _, n := range res.Notes {
		if strings.Contains(n, "Firecrawl") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("notes = %v", res.Notes)
	}
}

func TestClaudeFirecrawlFallback(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	setEmptyPath(t)
	t.Setenv("CLAUDE_WEB_COOKIE", "sessionKey=sk-ant-test; cf_clearance=cf-test")
	t.Setenv("FIRECRAWL_API_KEY", "fc-test")

	var sawCookie, sawURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/organizations":
			w.Header().Set("cf-mitigated", "challenge")
			http.Error(w, "Just a moment", http.StatusForbidden)
		case "/v2/scrape":
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			sawURL, _ = req["url"].(string)
			if headers, ok := req["headers"].(map[string]any); ok {
				sawCookie, _ = headers["Cookie"].(string)
			}
			io.WriteString(w, `{"success":true,"data":{"json":{"plan":"max","windows":[
				{"label":"5-hour session","used_percent":20,"resets_at":"2026-08-01T10:00:00Z"},
				{"label":"Weekly (all models)","used_percent":30,"resets_at":"2026-08-05T10:00:00Z"},
				{"label":"Weekly (Fable)","used_percent":40,"resets_at":"2026-08-05T10:00:00Z"}
			]}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldOrigin := claudeWebOrigin
	claudeWebOrigin = server.URL
	defer func() { claudeWebOrigin = oldOrigin }()
	t.Setenv("FIRECRAWL_API_URL", server.URL)

	res := fetchClaude(context.Background())
	if !res.OK {
		t.Fatalf("fetchClaude Firecrawl fallback failed: %s", res.Error)
	}
	if !strings.Contains(res.Source, "Firecrawl scrape") {
		t.Fatalf("source = %q", res.Source)
	}
	if sawURL != "https://claude.ai/settings/usage" {
		t.Fatalf("Firecrawl url = %q", sawURL)
	}
	if !strings.Contains(sawCookie, "sessionKey=sk-ant-test") || !strings.Contains(sawCookie, "cf_clearance=cf-test") {
		t.Fatalf("Firecrawl cookie = %q", sawCookie)
	}
	weekly := findWindow(res.Windows, "Weekly", "")
	if weekly == nil || weekly.RemainingPercent != 70 {
		t.Fatalf("weekly = %+v", weekly)
	}
	fable := findWindow(res.Windows, "Weekly", "Fable")
	if fable == nil || fable.RemainingPercent != 60 {
		t.Fatalf("fable = %+v", fable)
	}
	if res.Plan != "max" {
		t.Fatalf("plan = %q", res.Plan)
	}
	if res.MissingMonthly == "" {
		t.Fatal("expected missing monthly note")
	}
}

func TestNormalizeFirecrawlLabel(t *testing.T) {
	cases := []struct {
		in, label, scope string
	}{
		{"Current session", "5-hour", ""},
		{"5-hour limit", "5-hour", ""},
		{"Weekly (all models)", "Weekly", ""},
		{"Weekly (Fable)", "Weekly", "Fable"},
		{"Fable", "Weekly", "Fable"},
		{"Monthly", "Monthly", ""},
	}
	for _, tc := range cases {
		label, scope := normalizeFirecrawlLabel(tc.in)
		if label != tc.label || scope != tc.scope {
			t.Errorf("normalizeFirecrawlLabel(%q) = (%q,%q), want (%q,%q)", tc.in, label, scope, tc.label, tc.scope)
		}
	}
}
