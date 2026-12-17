package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	chatgptWebOrigin = "https://chatgpt.com"
	claudeWebOrigin  = "https://claude.ai"

	browserUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

func fallbackFailure(err error, res ProviderResult) string {
	if err != nil {
		return err.Error()
	}
	if res.Error != "" {
		return res.Error
	}
	return "unavailable"
}

// ---------- ChatGPT fallbacks ----------

type codexAppWindow struct {
	UsedPercent        *float64 `json:"usedPercent"`
	WindowDurationMins *int     `json:"windowDurationMins"`
	ResetsAt           *int64   `json:"resetsAt"`
}

type codexAppSnapshot struct {
	LimitID          string          `json:"limitId"`
	LimitName        *string         `json:"limitName"`
	PlanType         string          `json:"planType"`
	Primary          *codexAppWindow `json:"primary"`
	Secondary        *codexAppWindow `json:"secondary"`
	RateLimitReached json.RawMessage `json:"rateLimitReachedType"`
}

type codexAppRateLimits struct {
	RateLimits          *codexAppSnapshot           `json:"rateLimits"`
	RateLimitsByLimitID map[string]codexAppSnapshot `json:"rateLimitsByLimitId"`
	AccountID           string                      `json:"accountId"`
}

func codexAppWindowToWindow(w *codexAppWindow, scope string) *Window {
	if w == nil || w.UsedPercent == nil {
		return nil
	}
	secs := 0
	if w.WindowDurationMins != nil {
		secs = *w.WindowDurationMins * 60
	}
	label := windowLabelFromSeconds(&secs)
	var reset *time.Time
	if w.ResetsAt != nil && *w.ResetsAt > 0 {
		t := time.Unix(*w.ResetsAt, 0)
		reset = &t
	}
	win := newWindow(label, scope, *w.UsedPercent, reset)
	return &win
}

func codexAppSnapshotToWindows(snap codexAppSnapshot) []Window {
	var out []Window
	scope := ""
	if snap.LimitName != nil {
		scope = strings.TrimSpace(*snap.LimitName)
	}
	if scope == "" && snap.LimitID != "" && snap.LimitID != "codex" {
		scope = snap.LimitID
	}
	add := func(w *Window) {
		if w != nil {
			out = append(out, *w)
		}
	}
	add(codexAppWindowToWindow(snap.Primary, scope))
	add(codexAppWindowToWindow(snap.Secondary, scope))
	return out
}

func codexAppServerUsage(ctx context.Context) (ProviderResult, bool, error) {
	if _, err := exec.LookPath("codex"); err != nil {
		return ProviderResult{}, false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "codex", "app-server", "--stdio")
	cmd.Dir = homeDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return ProviderResult{}, true, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ProviderResult{}, true, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return ProviderResult{}, true, err
	}
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		_ = cmd.Wait()
	}()

	enc := json.NewEncoder(stdin)
	send := func(v any) error {
		return enc.Encode(v)
	}
	initReq := map[string]any{
		"id":     1,
		"method": "initialize",
		"params": map[string]any{
			"clientInfo": map[string]any{"name": "usage-left", "title": "usage-left", "version": version},
		},
	}
	if err := send(initReq); err != nil {
		return ProviderResult{}, true, fmt.Errorf("codex app-server initialize write failed: %w", err)
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	var result json.RawMessage
	sentRead := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		id := strings.TrimSpace(string(msg.ID))
		if id == "1" {
			if msg.Error != nil {
				return ProviderResult{}, true, fmt.Errorf("codex app-server initialize failed: %s", msg.Error.Message)
			}
			if !sentRead {
				sentRead = true
				if err := send(map[string]any{"id": 2, "method": "account/rateLimits/read", "params": map[string]any{}}); err != nil {
					return ProviderResult{}, true, fmt.Errorf("codex app-server rate-limit request failed: %w", err)
				}
			}
		} else if id == "2" {
			if msg.Error != nil {
				return ProviderResult{}, true, fmt.Errorf("codex app-server rate-limit read failed: %s", msg.Error.Message)
			}
			result = msg.Result
			break
		}
	}
	if err := scanner.Err(); err != nil && result == nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			detail = ": " + truncateString(detail, 160)
		}
		return ProviderResult{}, true, fmt.Errorf("codex app-server did not answer%s", detail)
	}
	if len(result) == 0 {
		return ProviderResult{}, true, errors.New("codex app-server returned no rate-limit data")
	}
	var payload codexAppRateLimits
	if err := json.Unmarshal(result, &payload); err != nil {
		return ProviderResult{}, true, fmt.Errorf("codex app-server returned an unexpected response shape")
	}
	var windows []Window
	plan := ""
	if payload.RateLimits != nil {
		plan = payload.RateLimits.PlanType
		windows = append(windows, codexAppSnapshotToWindows(*payload.RateLimits)...)
	}
	for id, snap := range payload.RateLimitsByLimitID {
		if snap.LimitID == "" {
			snap.LimitID = id
		}
		if plan == "" {
			plan = snap.PlanType
		}
		windows = append(windows, codexAppSnapshotToWindows(snap)...)
	}
	windows = dedupeWindows(windows)
	if len(windows) == 0 {
		return ProviderResult{}, true, errors.New("codex app-server reported no usage windows")
	}
	sortWindows(windows)
	res := ProviderResult{
		ID:      "chatgpt",
		Name:    "ChatGPT",
		OK:      true,
		Plan:    plan,
		Source:  "codex app-server (account/rateLimits/read)",
		Windows: windows,
	}
	if findWindow(windows, "Weekly", "") == nil {
		res.MissingWeekly = "not reported for this plan"
	}
	if findWindow(windows, "Monthly", "") == nil {
		res.MissingMonthly = "not reported for this plan"
	}
	return res, true, nil
}

func normalizeChatGPTCookie(raw string) string {
	v := strings.TrimSpace(raw)
	v = regexp.MustCompile(`(?i)^cookie:\s*`).ReplaceAllString(v, "")
	if v == "" {
		return ""
	}
	if !strings.Contains(v, "=") && !strings.Contains(v, ";") {
		return "__Secure-next-auth.session-token=" + v
	}
	return v
}

func looksLikeJWT(s string) bool {
	parts := strings.Split(strings.TrimSpace(s), ".")
	return len(parts) == 3 && len(parts[0]) > 8 && len(parts[1]) > 8 && len(parts[2]) > 8
}

func resolveChatGPTWebAuth() (cookie, access, source string) {
	for _, name := range []string{"CHATGPT_SESSION_COOKIE", "CHATGPT_COOKIE"} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			cookie = normalizeChatGPTCookie(v)
			source = "env " + name
			break
		}
	}
	if cookie == "" {
		if v := strings.TrimSpace(os.Getenv("CHATGPT_SESSION_TOKEN")); v != "" {
			cookie = normalizeChatGPTCookie(v)
			source = "env CHATGPT_SESSION_TOKEN"
		}
	}
	if v := strings.TrimSpace(os.Getenv("CHATGPT_ACCESS_TOKEN")); v != "" {
		access = v
		if source == "" {
			source = "env CHATGPT_ACCESS_TOKEN"
		}
	}
	if cookie == "" && access == "" {
		if stored := strings.TrimSpace(keychainStored(context.Background(), keychainChatGPT)); stored != "" {
			stored = regexp.MustCompile(`(?i)^bearer\s+`).ReplaceAllString(stored, "")
			if looksLikeJWT(stored) {
				access = stored
			} else {
				cookie = normalizeChatGPTCookie(stored)
			}
			source = "macOS Keychain (usage-left/chatgpt-web)"
		}
	}
	return cookie, access, source
}

func chatgptWebUsage(ctx context.Context) (ProviderResult, bool, error) {
	cookie, access, source := resolveChatGPTWebAuth()
	if cookie == "" && access == "" {
		return ProviderResult{}, false, nil
	}
	origin := strings.TrimRight(chatgptWebOrigin, "/")
	headers := map[string]string{
		"Accept":     "application/json",
		"User-Agent": browserUserAgent,
	}
	if cookie != "" {
		headers["Cookie"] = cookie
	}
	var plan, email, accountID string
	if access == "" {
		resp, body, err := httpGet(ctx, origin+"/api/auth/session", headers)
		if err != nil {
			return ProviderResult{}, true, fmt.Errorf("could not reach ChatGPT web session endpoint: %w", err)
		}
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return ProviderResult{}, true, errors.New("ChatGPT web session cookie was rejected or expired")
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return ProviderResult{}, true, errors.New(withDetail("ChatGPT web session request failed", resp.StatusCode, body))
		}
		var session struct {
			AccessToken string `json:"accessToken"`
			User        struct {
				Email string `json:"email"`
			} `json:"user"`
			Account struct {
				ID       string `json:"id"`
				PlanType string `json:"planType"`
			} `json:"account"`
		}
		if err := json.Unmarshal(body, &session); err != nil {
			return ProviderResult{}, true, errors.New("ChatGPT web session returned an unexpected shape")
		}
		access = strings.TrimSpace(session.AccessToken)
		email = strings.TrimSpace(session.User.Email)
		accountID = strings.TrimSpace(session.Account.ID)
		plan = strings.TrimSpace(session.Account.PlanType)
		if access == "" {
			return ProviderResult{}, true, errors.New("ChatGPT web session did not return an access token (signed out or cookie incomplete)")
		}
	}
	if claims, err := decodeJWTClaims(access); err == nil {
		acc, jemail, jplan := codexIdentityFromClaims(claims)
		if accountID == "" {
			accountID = acc
		}
		if email == "" {
			email = jemail
		}
		if plan == "" {
			plan = jplan
		}
	}
	usageHeaders := map[string]string{
		"Authorization": "Bearer " + access,
		"Accept":        "application/json",
		"User-Agent":    browserUserAgent,
	}
	if cookie != "" {
		usageHeaders["Cookie"] = cookie
	}
	if accountID != "" {
		usageHeaders["chatgpt-account-id"] = accountID
	}
	resp, body, err := httpGet(ctx, origin+"/backend-api/wham/usage", usageHeaders)
	if err != nil {
		return ProviderResult{}, true, fmt.Errorf("could not reach ChatGPT web usage endpoint: %w", err)
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return ProviderResult{}, true, errors.New("ChatGPT web usage request was rejected or blocked (expired cookie or Cloudflare challenge)")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ProviderResult{}, true, errors.New(withDetail("ChatGPT web usage request failed", resp.StatusCode, body))
	}
	var payload codexUsageResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return ProviderResult{}, true, errors.New("ChatGPT web usage returned an unexpected response shape")
	}
	res := buildChatGPTResult(payload, plan, email, "ChatGPT web session ("+source+")")
	if !res.OK {
		return ProviderResult{}, true, errors.New(res.Error)
	}
	return res, true, nil
}

// ---------- Claude fallbacks ----------

func normalizeClaudeSessionKey(raw string) string {
	v := strings.TrimSpace(raw)
	v = regexp.MustCompile(`(?i)^cookie:\s*`).ReplaceAllString(v, "")
	re := regexp.MustCompile(`(?:^|;\s*)sessionKey=([^;\s]+)`)
	if m := re.FindStringSubmatch(v); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return v
}

func resolveClaudeSessionKey() (key, source string) {
	for _, name := range []string{"CLAUDE_AI_SESSION_KEY", "CLAUDE_WEB_SESSION_KEY", "CLAUDE_SESSION_KEY"} {
		if v := normalizeClaudeSessionKey(os.Getenv(name)); v != "" {
			return v, "env " + name
		}
	}
	for _, name := range []string{"CLAUDE_WEB_COOKIE", "CLAUDE_SESSION_COOKIE"} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			v = regexp.MustCompile(`(?i)^cookie:\s*`).ReplaceAllString(v, "")
			re := regexp.MustCompile(`(?:^|;\s*)sessionKey=([^;\s]+)`)
			if m := re.FindStringSubmatch(v); len(m) == 2 {
				return strings.TrimSpace(m[1]), "env " + name
			}
		}
	}
	if stored := normalizeClaudeSessionKey(keychainStored(context.Background(), keychainClaude)); stored != "" {
		return stored, "macOS Keychain (usage-left/claude-web-session)"
	}
	return "", ""
}

func claudeWebCookieHeader(sessionKey string) string {
	for _, name := range []string{"CLAUDE_WEB_COOKIE", "CLAUDE_SESSION_COOKIE"} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			v = regexp.MustCompile(`(?i)^cookie:\s*`).ReplaceAllString(v, "")
			if strings.Contains(v, "sessionKey=") {
				return v
			}
		}
	}
	return "sessionKey=" + sessionKey
}

func isCloudflareChallenge(resp *http.Response, body []byte) bool {
	if resp == nil {
		return false
	}
	if strings.TrimSpace(resp.Header.Get("cf-mitigated")) != "" {
		return true
	}
	if resp.StatusCode == 403 {
		lower := strings.ToLower(string(body))
		return strings.Contains(lower, "just a moment") || strings.Contains(lower, "cloudflare") || strings.Contains(lower, "challenge")
	}
	return false
}

func claudeWebUsage(ctx context.Context) (ProviderResult, bool, error) {
	sessionKey, source := resolveClaudeSessionKey()
	if sessionKey == "" {
		return ProviderResult{}, false, nil
	}
	origin := strings.TrimRight(claudeWebOrigin, "/")
	headers := map[string]string{
		"Cookie":     "sessionKey=" + sessionKey,
		"Accept":     "application/json",
		"User-Agent": browserUserAgent,
	}
	resp, body, err := httpGet(ctx, origin+"/api/organizations", headers)
	if err != nil {
		return ProviderResult{}, true, fmt.Errorf("could not reach Claude web organizations endpoint: %w", err)
	}
	if isCloudflareChallenge(resp, body) {
		return ProviderResult{}, true, errors.New("Claude web API was blocked by a Cloudflare challenge")
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return ProviderResult{}, true, errors.New("Claude web session key was rejected or expired")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ProviderResult{}, true, errors.New(withDetail("Claude web organizations request failed", resp.StatusCode, body))
	}
	type org struct {
		UUID         string   `json:"uuid"`
		Name         string   `json:"name"`
		Capabilities []string `json:"capabilities"`
		BillingType  string   `json:"billing_type"`
	}
	var orgs []org
	if err := json.Unmarshal(body, &orgs); err != nil {
		var wrapped struct {
			Data          []org `json:"data"`
			Organizations []org `json:"organizations"`
		}
		if err2 := json.Unmarshal(body, &wrapped); err2 != nil {
			return ProviderResult{}, true, errors.New("Claude web organizations returned an unexpected shape")
		}
		orgs = wrapped.Data
		if len(orgs) == 0 {
			orgs = wrapped.Organizations
		}
	}
	orgID := ""
	for _, o := range orgs {
		if strings.TrimSpace(o.UUID) == "" {
			continue
		}
		for _, cap := range o.Capabilities {
			if cap == "chat" {
				orgID = strings.TrimSpace(o.UUID)
				break
			}
		}
		if orgID != "" {
			break
		}
	}
	if orgID == "" {
		for _, o := range orgs {
			if strings.TrimSpace(o.UUID) != "" {
				orgID = strings.TrimSpace(o.UUID)
				break
			}
		}
	}
	if orgID == "" {
		return ProviderResult{}, true, errors.New("Claude web account has no organization to query")
	}
	usageURL := origin + "/api/organizations/" + url.PathEscape(orgID) + "/usage?cedar_ember=1"
	resp, body, err = httpGet(ctx, usageURL, headers)
	if err != nil {
		return ProviderResult{}, true, fmt.Errorf("could not reach Claude web usage endpoint: %w", err)
	}
	if resp.StatusCode == 403 && !isCloudflareChallenge(resp, body) {
		// Some surfaces reject the reset opt-in; retry the plain usage request.
		usageURL = origin + "/api/organizations/" + url.PathEscape(orgID) + "/usage"
		resp, body, err = httpGet(ctx, usageURL, headers)
		if err != nil {
			return ProviderResult{}, true, fmt.Errorf("could not reach Claude web usage endpoint: %w", err)
		}
	}
	if isCloudflareChallenge(resp, body) {
		return ProviderResult{}, true, errors.New("Claude web API was blocked by a Cloudflare challenge (try the `claude -p /usage` fallback)")
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return ProviderResult{}, true, errors.New("Claude web session key was rejected or expired")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ProviderResult{}, true, errors.New(withDetail("Claude web usage request failed", resp.StatusCode, body))
	}
	var payload claudeUsageResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return ProviderResult{}, true, errors.New("Claude web usage returned an unexpected shape")
	}
	res := buildClaudeResult(payload, "", "Claude web session ("+source+")")
	if !res.OK {
		return ProviderResult{}, true, errors.New(res.Error)
	}
	return res, true, nil
}

var (
	claudeCLILineRe = regexp.MustCompile(`(?i)^(Current session|Current week(?:\s*\([^)]*\))?):\s*([0-9]+(?:\.[0-9]+)?)%\s+used\s*(?:·|-|—)?\s*resets\s+(.+?)\s*$`)
	claudeCLITZRe   = regexp.MustCompile(`^(.*?)\s*\(([^()]+)\)\s*$`)
)

func parseClaudeCLIReset(text string, now time.Time) *time.Time {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	timePart := text
	loc := time.Local
	if m := claudeCLITZRe.FindStringSubmatch(text); len(m) == 3 {
		timePart = strings.TrimSpace(m[1])
		if l, err := time.LoadLocation(strings.TrimSpace(m[2])); err == nil {
			loc = l
		}
	}
	candidates := []string{
		timePart,
		strings.ReplaceAll(timePart, ",", " at"),
		strings.ReplaceAll(timePart, ",", ""),
		strings.ReplaceAll(timePart, " at ", " "),
	}
	layouts := []string{
		"Jan 2 at 3:04pm",
		"Jan 2 at 3pm",
		"Jan 2, 3:04pm",
		"Jan 2, 3pm",
		"Jan 2 3:04pm",
		"Jan 2 3pm",
		"Jan 2 at 15:04",
		"Jan 2, 15:04",
		"Jan 2 15:04",
	}
	for _, cand := range candidates {
		cand = strings.Join(strings.Fields(cand), " ")
		for _, layout := range layouts {
			if t, err := time.ParseInLocation(layout, cand, loc); err == nil {
				year := now.In(loc).Year()
				full := time.Date(year, t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc)
				if full.Before(now.Add(-24 * time.Hour)) {
					full = time.Date(year+1, t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc)
				}
				return &full
			}
		}
	}
	return nil
}

func claudeCLIUsage(ctx context.Context, plan string) (ProviderResult, bool, error) {
	if _, err := exec.LookPath("claude"); err != nil {
		return ProviderResult{}, false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "claude", "-p", "/usage", "--output-format", "json")
	cmd.Dir = homeDir()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			detail = ": " + truncateString(detail, 160)
		}
		return ProviderResult{}, true, fmt.Errorf("claude CLI failed%s", detail)
	}
	text := strings.TrimSpace(stdout.String())
	if strings.HasPrefix(text, "{") {
		var envelope struct {
			Result  string `json:"result"`
			IsError bool   `json:"is_error"`
		}
		if json.Unmarshal([]byte(text), &envelope) == nil {
			if envelope.Result != "" {
				text = envelope.Result
			}
		}
	}
	now := nowFunc()
	var windows []Window
	var notes []string
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		m := claudeCLILineRe.FindStringSubmatch(line)
		if len(m) != 4 {
			continue
		}
		labelPart := strings.TrimSpace(m[1])
		used, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			continue
		}
		resetText := strings.TrimSpace(m[3])
		label := "Weekly"
		scope := ""
		lower := strings.ToLower(labelPart)
		switch {
		case lower == "current session":
			label = "5-hour"
		case lower == "current week" || lower == "current week (all models)":
			label = "Weekly"
		case strings.HasPrefix(lower, "current week ("):
			start := strings.Index(labelPart, "(")
			end := strings.LastIndex(labelPart, ")")
			if start >= 0 && end > start {
				scope = strings.TrimSpace(labelPart[start+1 : end])
			}
		}
		reset := parseClaudeCLIReset(resetText, now)
		if reset == nil {
			notes = append(notes, fmt.Sprintf("Claude CLI reset text for %s: %s", strings.ToLower(labelPart), resetText))
		}
		windows = append(windows, newWindow(label, scope, used, reset))
	}
	windows = dedupeWindows(windows)
	if len(windows) == 0 {
		return ProviderResult{}, true, errors.New("claude CLI did not report subscription plan limits (is it signed in to a subscription?)")
	}
	sortWindows(windows)
	res := ProviderResult{
		ID:      "claude",
		Name:    "Claude",
		OK:      true,
		Plan:    plan,
		Source:  "claude CLI (/usage)",
		Windows: windows,
		Notes:   notes,
	}
	if findWindow(windows, "Weekly", "") == nil {
		res.MissingWeekly = "not reported by Claude"
	}
	if findWindow(windows, "Monthly", "") == nil {
		res.MissingMonthly = "not offered by Claude (no monthly token allowance)"
	}
	return res, true, nil
}

// ---------- OpenCode fallback ----------

type opencodeLocalMeter struct {
	Percent  *float64 `json:"percent"`
	Limited  bool     `json:"limited"`
	ResetsAt *float64 `json:"resetsAt"`
}

type opencodeLocalGo struct {
	Rolling *opencodeLocalMeter `json:"rolling"`
	Weekly  *opencodeLocalMeter `json:"weekly"`
	Monthly *opencodeLocalMeter `json:"monthly"`
}

type opencodeLocalInfo struct {
	Go *opencodeLocalGo `json:"go"`
}

func opencodeLocalUsage(ctx context.Context) (ProviderResult, bool, error) {
	if _, err := exec.LookPath("opencode"); err != nil {
		return ProviderResult{}, false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	run := func(method string) error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(cctx, "opencode", "api", method, "/api/experimental/usage/limits")
		cmd.Dir = homeDir()
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	}
	if err := run("GET"); err != nil {
		if err2 := run("get"); err2 != nil {
			detail := strings.TrimSpace(stderr.String())
			if detail != "" {
				detail = ": " + truncateString(detail, 160)
			}
			return ProviderResult{}, true, fmt.Errorf("opencode local API failed%s", detail)
		}
	}
	text := stdout.String()
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return ProviderResult{}, true, errors.New("opencode local API returned no JSON")
	}
	var wrapper struct {
		Data *opencodeLocalInfo `json:"data"`
		Go   *opencodeLocalGo   `json:"go"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &wrapper); err != nil {
		return ProviderResult{}, true, errors.New("opencode local API returned an unexpected shape")
	}
	var goInfo *opencodeLocalGo
	if wrapper.Data != nil && wrapper.Data.Go != nil {
		goInfo = wrapper.Data.Go
	} else if wrapper.Go != nil {
		goInfo = wrapper.Go
	}
	if goInfo == nil {
		return ProviderResult{}, true, errors.New("opencode local API reported no Go allowance for the signed-in workspace")
	}
	var windows []Window
	add := func(label string, m *opencodeLocalMeter) {
		if m == nil || m.Percent == nil {
			return
		}
		used := clampPercent(*m.Percent)
		if m.Limited {
			used = 100
		}
		var reset *time.Time
		if m.ResetsAt != nil && *m.ResetsAt > 0 {
			t := time.UnixMilli(int64(*m.ResetsAt))
			reset = &t
		}
		w := newWindow(label, "", used, reset)
		w.Limited = m.Limited
		windows = append(windows, w)
	}
	add("5-hour", goInfo.Rolling)
	add("Weekly", goInfo.Weekly)
	add("Monthly", goInfo.Monthly)
	if len(windows) == 0 {
		return ProviderResult{}, true, errors.New("opencode local API returned no usage meters")
	}
	sortWindows(windows)
	res := ProviderResult{
		ID:      "opencode",
		Name:    "OpenCode Go",
		OK:      true,
		Plan:    "Go",
		Source:  "opencode local API",
		Windows: windows,
	}
	if findWindow(windows, "Weekly", "") == nil {
		res.MissingWeekly = "not reported by OpenCode"
	}
	if findWindow(windows, "Monthly", "") == nil {
		res.MissingMonthly = "not reported by OpenCode"
	}
	for _, w := range windows {
		if w.Limited {
			res.Notes = append(res.Notes, w.Label+" limit currently reached.")
		}
	}
	return res, true, nil
}

func truncateString(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
