// usage-left shows the remaining allowance on ChatGPT, Claude, Fireworks
// Nexus Pro, and OpenCode Go subscriptions.
//
// Credentials are read in memory from the providers' own local login files,
// macOS Keychain, or environment variables. Nothing is written to disk and no
// refresh tokens are used or rotated.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const version = "1.3.0"

var (
	httpClient = &http.Client{Timeout: 15 * time.Second}
	nowFunc    = time.Now

	// Overridable in tests.
	codexUsageBase = "https://chatgpt.com/backend-api"
	claudeUsageURL = "https://api.anthropic.com/api/oauth/usage"
	opencodeBase   = "https://opencode.ai"

	userAgent = "usage-left/" + version
)

// ---------- result types ----------

type Window struct {
	Label            string     `json:"label"`
	Scope            string     `json:"scope,omitempty"`
	UsedPercent      float64    `json:"used_percent"`
	RemainingPercent float64    `json:"remaining_percent"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
	Limited          bool       `json:"limited,omitempty"`
	Detail           string     `json:"detail,omitempty"`
}

type ProviderResult struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	OK             bool     `json:"ok"`
	Plan           string   `json:"plan,omitempty"`
	Account        string   `json:"account,omitempty"`
	Source         string   `json:"credential_source,omitempty"`
	Windows        []Window `json:"windows,omitempty"`
	Notes          []string `json:"notes,omitempty"`
	MissingWeekly  string   `json:"missing_weekly,omitempty"`
	MissingMonthly string   `json:"missing_monthly,omitempty"`
	Error          string   `json:"error,omitempty"`
}

type Report struct {
	GeneratedAt time.Time        `json:"generated_at"`
	Providers   []ProviderResult `json:"providers"`
	Note        string           `json:"note"`
}

const amountNote = "Remaining is a percentage of each plan's allowance; these providers do not expose absolute token counts."

// ---------- helpers ----------

func clampPercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

func newWindow(label, scope string, used float64, resets *time.Time) Window {
	used = clampPercent(used)
	return Window{
		Label:            label,
		Scope:            scope,
		UsedPercent:      round2(used),
		RemainingPercent: round2(clampPercent(100 - used)),
		ResetsAt:         resets,
	}
}

func formatPct(v float64) string {
	v = round2(v)
	if v == float64(int64(v)) {
		return fmt.Sprintf("%.0f%%", v)
	}
	return fmt.Sprintf("%.1f%%", v)
}

func windowLabelFromSeconds(sec *int) string {
	if sec == nil || *sec <= 0 {
		return "Limit"
	}
	s := *sec
	switch {
	case s >= 4*3600 && s <= 6*3600:
		return "5-hour"
	case s >= 6*86400 && s <= 8*86400:
		return "Weekly"
	case s >= 28*86400 && s <= 31*86400:
		return "Monthly"
	case s%86400 == 0:
		return fmt.Sprintf("%dd", s/86400)
	case s%3600 == 0:
		return fmt.Sprintf("%dh", s/3600)
	default:
		return fmt.Sprintf("%dm", s/60)
	}
}

func findWindow(ws []Window, label, scope string) *Window {
	for i := range ws {
		if ws[i].Label == label && ws[i].Scope == scope {
			return &ws[i]
		}
	}
	return nil
}

func sortWindows(ws []Window) {
	rank := func(w Window) int {
		if w.Scope != "" {
			return 4
		}
		switch w.Label {
		case "Weekly":
			return 0
		case "Monthly":
			return 1
		case "5-hour":
			return 2
		default:
			return 3
		}
	}
	sort.SliceStable(ws, func(i, j int) bool {
		ri, rj := rank(ws[i]), rank(ws[j])
		if ri != rj {
			return ri < rj
		}
		if ws[i].Label != ws[j].Label {
			return ws[i].Label < ws[j].Label
		}
		return ws[i].Scope < ws[j].Scope
	})
}

func dedupeWindows(ws []Window) []Window {
	seen := map[string]bool{}
	out := ws[:0]
	for _, w := range ws {
		key := w.Label + "\x00" + w.Scope
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, w)
	}
	return out
}

func parseFlexibleTime(raw json.RawMessage) *time.Time {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil
		}
		return parseTimeString(s)
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err != nil || n <= 0 {
		return nil
	}
	return timeFromEpoch(n)
}

func parseTimeString(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return &t
		}
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil && n > 0 {
		return timeFromEpoch(n)
	}
	return nil
}

func timeFromEpoch(n float64) *time.Time {
	var t time.Time
	if n > 1e12 {
		t = time.UnixMilli(int64(n))
	} else {
		t = time.Unix(int64(n), 0)
	}
	return &t
}

func formatLocalTime(t time.Time) string {
	return t.Local().Format("Mon Jan 2, 15:04 MST")
}

func readFileLimited(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("file too large")
	}
	return data, nil
}

func readJSONFile(path string, v any) error {
	data, err := readFileLimited(path, 2<<20)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func homeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func runCommand(ctx context.Context, name string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return strings.TrimSpace(stdout.String()), nil
}

// keychainPassword reads a generic password from the macOS Keychain. On other
// systems, or when the item does not exist, it returns "".
func keychainPassword(ctx context.Context, service, account string) string {
	args := []string{"find-generic-password", "-s", service}
	if account != "" {
		args = append(args, "-a", account)
	}
	args = append(args, "-w")
	out, err := runCommand(ctx, "security", args...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func httpGet(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return resp, nil, err
	}
	return resp, body, nil
}

func errorDetail(body []byte) string {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return ""
	}
	var msg string
	switch m := v.(type) {
	case map[string]any:
		if e, ok := m["error"].(map[string]any); ok {
			if s, ok := e["message"].(string); ok {
				msg = s
			} else if s, ok := e["type"].(string); ok {
				msg = s
			}
		} else if e, ok := m["error"].(string); ok {
			msg = e
		} else if s, ok := m["detail"].(string); ok {
			msg = s
		} else if s, ok := m["message"].(string); ok {
			msg = s
		}
	case string:
		msg = m
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > 160 {
		msg = msg[:160] + "..."
	}
	return msg
}

func withDetail(prefix string, status int, body []byte) string {
	if d := errorDetail(body); d != "" {
		return fmt.Sprintf("%s (HTTP %d: %s)", prefix, status, d)
	}
	return fmt.Sprintf("%s (HTTP %d)", prefix, status)
}

func isLoopbackURL(u *url.URL) bool {
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// ---------- JWT helpers ----------

func decodeJWTClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[1] == "" {
		return nil, errors.New("not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, err
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, err
	}
	return claims, nil
}

func claimString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func openAIAuthClaims(claims map[string]any) map[string]any {
	if auth, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
		return auth
	}
	return claims
}

func codexIdentityFromClaims(claims map[string]any) (accountID, email, plan string) {
	auth := openAIAuthClaims(claims)
	accountID = claimString(auth, "chatgpt_account_id")
	if accountID == "" {
		accountID = claimString(auth, "account_id")
	}
	email = claimString(claims, "email")
	if email == "" {
		if profile, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
			email = claimString(profile, "email")
		}
	}
	plan = claimString(auth, "chatgpt_plan_type")
	return
}

// ---------- ChatGPT / Codex ----------

type codexCredentials struct {
	AccessToken string
	AccountID   string
	Email       string
	Plan        string
	Source      string
}

type codexTokenData struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	AccountID    string          `json:"account_id"`
	IDToken      json.RawMessage `json:"id_token"`
}

type codexAuthDoc struct {
	AuthMode      *string           `json:"auth_mode"`
	OpenAIAPIKey  *string           `json:"OPENAI_API_KEY"`
	Tokens        *codexTokenData   `json:"tokens"`
	OtherSessions []json.RawMessage `json:"other_sessions"`
}

func parseCodexAuth(data []byte) (*codexCredentials, error) {
	var doc codexAuthDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("could not parse Codex auth file: %w", err)
	}
	if doc.Tokens == nil || strings.TrimSpace(doc.Tokens.AccessToken) == "" {
		if doc.OpenAIAPIKey != nil && strings.TrimSpace(*doc.OpenAIAPIKey) != "" {
			return nil, errors.New("Codex is signed in with an OpenAI API key, not a ChatGPT subscription; no plan allowance is available. Run `codex login` with ChatGPT.")
		}
		return nil, errors.New("Codex auth file has no ChatGPT access token; run `codex login`.")
	}
	creds := &codexCredentials{AccessToken: strings.TrimSpace(doc.Tokens.AccessToken)}
	creds.AccountID = strings.TrimSpace(doc.Tokens.AccountID)

	if len(doc.Tokens.IDToken) > 0 {
		raw := bytes.TrimSpace(doc.Tokens.IDToken)
		if len(raw) > 0 && raw[0] == '"' {
			var jwt string
			if err := json.Unmarshal(raw, &jwt); err == nil {
				if claims, err := decodeJWTClaims(jwt); err == nil {
					acc, email, plan := codexIdentityFromClaims(claims)
					if creds.AccountID == "" {
						creds.AccountID = acc
					}
					creds.Email = email
					creds.Plan = plan
				}
			}
		} else {
			var info struct {
				AccountID string `json:"chatgpt_account_id"`
				Email     string `json:"email"`
				Plan      string `json:"chatgpt_plan_type"`
			}
			if err := json.Unmarshal(raw, &info); err == nil {
				if creds.AccountID == "" {
					creds.AccountID = strings.TrimSpace(info.AccountID)
				}
				creds.Email = strings.TrimSpace(info.Email)
				creds.Plan = strings.TrimSpace(info.Plan)
			}
		}
	}
	if creds.AccountID == "" {
		if claims, err := decodeJWTClaims(creds.AccessToken); err == nil {
			acc, email, plan := codexIdentityFromClaims(claims)
			creds.AccountID = acc
			if creds.Email == "" {
				creds.Email = email
			}
			if creds.Plan == "" {
				creds.Plan = plan
			}
		}
	}
	return creds, nil
}

func codexHome() string {
	if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
		return v
	}
	return filepath.Join(homeDir(), ".codex")
}

func codexKeychainAccount(codexHomePath string) string {
	canonical := codexHomePath
	if abs, err := filepath.Abs(codexHomePath); err == nil {
		canonical = abs
	}
	if real, err := filepath.EvalSymlinks(canonical); err == nil {
		canonical = real
	}
	sum := sha256.Sum256([]byte(canonical))
	return "cli|" + hex.EncodeToString(sum[:])[:16]
}

func loadCodexCredentials(ctx context.Context) (*codexCredentials, error) {
	dir := codexHome()
	authPath := filepath.Join(dir, "auth.json")
	var fileErr error
	tryFile := func() (*codexCredentials, bool, error) {
		data, err := readFileLimited(authPath, 2<<20)
		if err != nil {
			return nil, false, nil
		}
		creds, perr := parseCodexAuth(data)
		if perr != nil {
			fileErr = perr
			return nil, false, nil
		}
		creds.Source = authPath
		return creds, true, nil
	}
	tryKeychain := func() (*codexCredentials, bool, error) {
		// Keyring storage: service "Codex Auth", account derived from CODEX_HOME.
		account := codexKeychainAccount(dir)
		pw := keychainPassword(ctx, "Codex Auth", account)
		if pw == "" {
			return nil, false, nil
		}
		creds, perr := parseCodexAuth([]byte(pw))
		if perr != nil {
			return nil, false, perr
		}
		creds.Source = "macOS Keychain (Codex Auth)"
		return creds, true, nil
	}
	order := []func() (*codexCredentials, bool, error){tryFile, tryKeychain}
	if codexPrefersKeychain() {
		order = []func() (*codexCredentials, bool, error){tryKeychain, tryFile}
	}
	for _, load := range order {
		creds, found, err := load()
		if err != nil {
			return nil, err
		}
		if found {
			return creds, nil
		}
	}
	if fileErr != nil {
		return nil, fileErr
	}
	return nil, fmt.Errorf("no Codex login found at %s or in macOS Keychain (Codex Auth). Run `codex login` first, or run `usage-left login chatgpt` to store a ChatGPT web session cookie.", authPath)
}

var (
	chatgptBaseURLRe = regexp.MustCompile(`(?m)^\s*chatgpt_base_url\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	codexStoreRe     = regexp.MustCompile(`(?m)^\s*cli_auth_credentials_store\s*=\s*(?:"([^"]*)"|'([^']*)')`)
)

func codexPrefersKeychain() bool {
	data, err := readFileLimited(filepath.Join(codexHome(), "config.toml"), 1<<20)
	if err != nil {
		return false
	}
	m := codexStoreRe.FindSubmatch(data)
	if len(m) == 0 {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(string(m[1])))
	if v == "" && len(m) > 2 {
		v = strings.ToLower(strings.TrimSpace(string(m[2])))
	}
	return v == "keyring" || (v == "auto" && runtime.GOOS == "darwin")
}

func codexBaseURL() string {
	configPath := filepath.Join(codexHome(), "config.toml")
	if data, err := readFileLimited(configPath, 1<<20); err == nil {
		if m := chatgptBaseURLRe.FindSubmatch(data); len(m) > 0 {
			v := strings.TrimSpace(string(m[1]))
			if v == "" && len(m) > 2 {
				v = strings.TrimSpace(string(m[2]))
			}
			if v != "" {
				return strings.TrimRight(v, "/")
			}
		}
	}
	return strings.TrimRight(codexUsageBase, "/")
}

func codexUsageEndpoint() string {
	base := codexBaseURL()
	if strings.Contains(base, "/backend-api") {
		return base + "/wham/usage"
	}
	return base + "/api/codex/usage"
}

type codexWindow struct {
	UsedPercent        *float64 `json:"used_percent"`
	LimitWindowSeconds *int     `json:"limit_window_seconds"`
	ResetAt            *int64   `json:"reset_at"`
	ResetAfterSeconds  *int64   `json:"reset_after_seconds"`
}

type codexRateLimit struct {
	Allowed         *bool        `json:"allowed"`
	LimitReached    *bool        `json:"limit_reached"`
	PrimaryWindow   *codexWindow `json:"primary_window"`
	SecondaryWindow *codexWindow `json:"secondary_window"`
}

type codexAdditionalLimit struct {
	ID              string          `json:"id"`
	Title           string          `json:"title"`
	LimitName       string          `json:"limit_name"`
	MeteredFeature  string          `json:"metered_feature"`
	PrimaryWindow   *codexWindow    `json:"primary_window"`
	SecondaryWindow *codexWindow    `json:"secondary_window"`
	RateLimit       *codexRateLimit `json:"rate_limit"`
}

type codexSpendLimit struct {
	Source            *string  `json:"source"`
	Unit              string   `json:"unit"`
	Limit             string   `json:"limit"`
	Used              string   `json:"used"`
	Remaining         string   `json:"remaining"`
	UsedPercent       *float64 `json:"used_percent"`
	RemainingPercent  *float64 `json:"remaining_percent"`
	ResetAfterSeconds *int64   `json:"reset_after_seconds"`
	ResetAt           *int64   `json:"reset_at"`
}

type codexUsageResponse struct {
	Email                string                 `json:"email"`
	PlanType             string                 `json:"plan_type"`
	RateLimit            *codexRateLimit        `json:"rate_limit"`
	AdditionalRateLimits []codexAdditionalLimit `json:"additional_rate_limits"`
	CodeReviewRateLimit  *codexRateLimit        `json:"code_review_rate_limit"`
	Credits              *struct {
		HasCredits          *bool           `json:"has_credits"`
		Unlimited           *bool           `json:"unlimited"`
		Balance             json.RawMessage `json:"balance"`
		OverageLimitReached *bool           `json:"overage_limit_reached"`
	} `json:"credits"`
	SpendControl *struct {
		Reached         *bool            `json:"reached"`
		IndividualLimit *codexSpendLimit `json:"individual_limit"`
	} `json:"spend_control"`
	RateLimitReachedType json.RawMessage `json:"rate_limit_reached_type"`
}

func codexWindowToWindow(w *codexWindow, scope string, now time.Time) *Window {
	if w == nil || w.UsedPercent == nil {
		return nil
	}
	label := windowLabelFromSeconds(w.LimitWindowSeconds)
	var reset *time.Time
	if w.ResetAt != nil && *w.ResetAt > 0 {
		t := time.Unix(*w.ResetAt, 0)
		reset = &t
	} else if w.ResetAfterSeconds != nil && *w.ResetAfterSeconds > 0 {
		t := now.Add(time.Duration(*w.ResetAfterSeconds) * time.Second)
		reset = &t
	}
	win := newWindow(label, scope, *w.UsedPercent, reset)
	return &win
}

func fetchChatGPTPrimary(ctx context.Context) ProviderResult {
	res := ProviderResult{ID: "chatgpt", Name: "ChatGPT"}
	creds, err := loadCodexCredentials(ctx)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Source = creds.Source
	headers := map[string]string{
		"Authorization": "Bearer " + creds.AccessToken,
		"originator":    "codex_cli_rs",
		"User-Agent":    "codex_cli_rs/0.56.0",
	}
	if creds.AccountID != "" {
		headers["chatgpt-account-id"] = creds.AccountID
	}
	endpoint := codexUsageEndpoint()
	resp, body, err := httpGet(ctx, endpoint, headers)
	if err != nil {
		res.Error = fmt.Sprintf("could not reach ChatGPT usage endpoint: %v", err)
		return res
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		res.Error = "ChatGPT rejected or expired the Codex login token. Run `codex login` (or use Codex to refresh its login) and try again."
		return res
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res.Error = withDetail("ChatGPT usage request failed", resp.StatusCode, body)
		return res
	}
	var payload codexUsageResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		res.Error = "ChatGPT returned an unexpected response shape (could not decode JSON)."
		return res
	}
	return buildChatGPTResult(payload, creds.Plan, creds.Email, creds.Source)
}

func buildChatGPTResult(payload codexUsageResponse, planFallback, emailFallback, source string) ProviderResult {
	res := ProviderResult{ID: "chatgpt", Name: "ChatGPT", Source: source}
	now := nowFunc()
	var windows []Window
	add := func(w *Window) {
		if w != nil {
			windows = append(windows, *w)
		}
	}
	if payload.RateLimit != nil {
		add(codexWindowToWindow(payload.RateLimit.PrimaryWindow, "", now))
		add(codexWindowToWindow(payload.RateLimit.SecondaryWindow, "", now))
	}
	for _, extra := range payload.AdditionalRateLimits {
		scope := firstNonEmpty(extra.Title, extra.LimitName, extra.MeteredFeature, extra.ID, "extra")
		if extra.RateLimit != nil {
			add(codexWindowToWindow(extra.RateLimit.PrimaryWindow, scope, now))
			add(codexWindowToWindow(extra.RateLimit.SecondaryWindow, scope, now))
		}
		add(codexWindowToWindow(extra.PrimaryWindow, scope, now))
		add(codexWindowToWindow(extra.SecondaryWindow, scope, now))
	}
	if payload.CodeReviewRateLimit != nil {
		add(codexWindowToWindow(payload.CodeReviewRateLimit.PrimaryWindow, "Code review", now))
		add(codexWindowToWindow(payload.CodeReviewRateLimit.SecondaryWindow, "Code review", now))
	}
	if payload.SpendControl != nil && payload.SpendControl.IndividualLimit != nil {
		il := payload.SpendControl.IndividualLimit
		var used *float64
		switch {
		case il.RemainingPercent != nil:
			v := clampPercent(100 - *il.RemainingPercent)
			used = &v
		case il.UsedPercent != nil:
			v := clampPercent(*il.UsedPercent)
			used = &v
		default:
			if l, err1 := strconv.ParseFloat(strings.TrimSpace(il.Limit), 64); err1 == nil && l > 0 {
				if u, err2 := strconv.ParseFloat(strings.TrimSpace(il.Used), 64); err2 == nil {
					v := clampPercent(u / l * 100)
					used = &v
				}
			}
		}
		if used != nil {
			var reset *time.Time
			if il.ResetAt != nil && *il.ResetAt > 0 {
				t := time.Unix(*il.ResetAt, 0)
				reset = &t
			} else if il.ResetAfterSeconds != nil && *il.ResetAfterSeconds > 0 {
				t := now.Add(time.Duration(*il.ResetAfterSeconds) * time.Second)
				reset = &t
			}
			windows = append(windows, newWindow("Monthly", "spend limit", *used, reset))
		}
		if payload.SpendControl.Reached != nil && *payload.SpendControl.Reached {
			res.Notes = append(res.Notes, "Spend control limit reached.")
		}
	}
	windows = dedupeWindows(windows)
	if len(windows) == 0 {
		res.Error = "ChatGPT returned no usage windows for this plan."
		return res
	}
	sortWindows(windows)
	res.OK = true
	res.Plan = firstNonEmpty(payload.PlanType, planFallback)
	res.Account = firstNonEmpty(payload.Email, emailFallback)
	res.Windows = windows

	if findWindow(windows, "Weekly", "") == nil {
		res.MissingWeekly = "not reported for this plan"
	}
	if findWindow(windows, "Monthly", "") == nil {
		res.MissingMonthly = "not reported for this plan"
	}
	if payload.RateLimit != nil && payload.RateLimit.LimitReached != nil && *payload.RateLimit.LimitReached {
		res.Notes = append(res.Notes, "Rate limit currently reached.")
	} else if len(bytes.TrimSpace(payload.RateLimitReachedType)) > 0 && !bytes.Equal(bytes.TrimSpace(payload.RateLimitReachedType), []byte("null")) {
		res.Notes = append(res.Notes, "Rate limit currently reached.")
	}
	if payload.Credits != nil {
		if payload.Credits.Unlimited != nil && *payload.Credits.Unlimited {
			res.Notes = append(res.Notes, "Credits: unlimited")
		} else if balance := rawJSONScalarString(payload.Credits.Balance); balance != "" {
			res.Notes = append(res.Notes, "Credits balance: "+balance)
		}
		if payload.Credits.OverageLimitReached != nil && *payload.Credits.OverageLimitReached {
			res.Notes = append(res.Notes, "Credit overage limit reached.")
		}
	}
	return res
}

func fetchChatGPT(ctx context.Context) ProviderResult {
	primary := fetchChatGPTPrimary(ctx)
	if primary.OK {
		return primary
	}
	var failures []string
	if res, attempted, err := codexAppServerUsage(ctx); err == nil && res.OK {
		return res
	} else if attempted {
		failures = append(failures, "codex app-server: "+fallbackFailure(err, res))
	}
	if res, attempted, err := chatgptWebUsage(ctx); err == nil && res.OK {
		return res
	} else if attempted {
		failures = append(failures, "ChatGPT web session: "+fallbackFailure(err, res))
	}
	if res, attempted, err := chatgptFirecrawlUsage(ctx); err == nil && res.OK {
		return res
	} else if attempted {
		failures = append(failures, "Firecrawl: "+fallbackFailure(err, res))
	}
	if len(failures) > 0 {
		primary.Error = primary.Error + " Fallbacks failed: " + strings.Join(failures, "; ") + "."
	}
	return primary
}

func rawJSONScalarString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	return string(raw)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ---------- Claude ----------

type claudeCredentials struct {
	AccessToken      string
	ExpiresAt        int64 // unix milliseconds, 0 if unknown
	SubscriptionType string
	RateLimitTier    string
	Scopes           []string
	Source           string
}

type claudeCredentialFile struct {
	ClaudeAiOauth *struct {
		AccessToken      string          `json:"accessToken"`
		RefreshToken     string          `json:"refreshToken"`
		ExpiresAt        json.RawMessage `json:"expiresAt"`
		SubscriptionType string          `json:"subscriptionType"`
		RateLimitTier    string          `json:"rateLimitTier"`
		Scopes           []string        `json:"scopes"`
	} `json:"claudeAiOauth"`
}

func parseClaudeCredentials(data []byte) (*claudeCredentials, error) {
	var file claudeCredentialFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("could not parse Claude credentials: %w", err)
	}
	if file.ClaudeAiOauth == nil || strings.TrimSpace(file.ClaudeAiOauth.AccessToken) == "" {
		return nil, errors.New("Claude credentials contain no access token")
	}
	o := file.ClaudeAiOauth
	c := &claudeCredentials{
		AccessToken:      strings.TrimSpace(o.AccessToken),
		SubscriptionType: strings.TrimSpace(o.SubscriptionType),
		RateLimitTier:    strings.TrimSpace(o.RateLimitTier),
		Scopes:           o.Scopes,
	}
	raw := bytes.TrimSpace(o.ExpiresAt)
	if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if raw[0] == '"' {
			var s string
			if err := json.Unmarshal(raw, &s); err == nil {
				if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
					c.ExpiresAt = n
				}
			}
		} else {
			var n float64
			if err := json.Unmarshal(raw, &n); err == nil {
				c.ExpiresAt = int64(n)
			}
		}
	}
	return c, nil
}

func claudeConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return v
	}
	return filepath.Join(homeDir(), ".claude")
}

func loadClaudeCredentials(ctx context.Context) (*claudeCredentials, error) {
	dir := claudeConfigDir()
	credPath := filepath.Join(dir, ".credentials.json")
	if data, err := readFileLimited(credPath, 2<<20); err == nil {
		c, perr := parseClaudeCredentials(data)
		if perr != nil {
			return nil, perr
		}
		c.Source = credPath
		return c, nil
	}
	// macOS Keychain. Try the current user's item first, then the service-only
	// item some installs use.
	user := strings.TrimSpace(os.Getenv("USER"))
	services := []string{"Claude Code-credentials"}
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		norm := v
		if abs, err := filepath.Abs(v); err == nil {
			norm = abs
		}
		sum := sha256.Sum256([]byte(norm))
		services = append([]string{"Claude Code-credentials-" + hex.EncodeToString(sum[:])[:8]}, services...)
	}
	for _, service := range services {
		var pw string
		if user != "" {
			pw = keychainPassword(ctx, service, user)
		}
		if pw == "" {
			pw = keychainPassword(ctx, service, "")
		}
		if pw != "" {
			c, perr := parseClaudeCredentials([]byte(pw))
			if perr != nil {
				return nil, perr
			}
			c.Source = "macOS Keychain (" + service + ")"
			return c, nil
		}
	}
	return nil, fmt.Errorf("no Claude Code login found at %s or in macOS Keychain (Claude Code-credentials). Run `claude` and sign in first.", credPath)
}

func claudePlanLabel(subscriptionType, tier string) string {
	sub := strings.ToLower(strings.TrimSpace(subscriptionType))
	t := strings.ToLower(strings.TrimSpace(tier))
	switch sub {
	case "max":
		if strings.Contains(t, "20x") {
			return "Max 20x"
		}
		if strings.Contains(t, "5x") {
			return "Max 5x"
		}
		return "Max"
	case "pro":
		return "Pro"
	case "team":
		return "Team"
	case "enterprise":
		return "Enterprise"
	case "ultra":
		return "Ultra"
	case "":
		return ""
	default:
		return strings.ToUpper(sub[:1]) + sub[1:]
	}
}

type claudeWindow struct {
	Utilization *float64        `json:"utilization"`
	Percent     *float64        `json:"percent"`
	ResetsAt    json.RawMessage `json:"resets_at"`
}

type claudeLimit struct {
	Kind        string          `json:"kind"`
	Group       string          `json:"group"`
	Percent     *float64        `json:"percent"`
	Utilization *float64        `json:"utilization"`
	ResetsAt    json.RawMessage `json:"resets_at"`
	Scope       *struct {
		Model *struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
	} `json:"scope"`
	IsActive *bool `json:"is_active"`
}

type claudeUsageResponse struct {
	FiveHour       *claudeWindow `json:"five_hour"`
	SevenDay       *claudeWindow `json:"seven_day"`
	SevenDayOpus   *claudeWindow `json:"seven_day_opus"`
	SevenDaySonnet *claudeWindow `json:"seven_day_sonnet"`
	Limits         []claudeLimit `json:"limits"`
	ExtraUsage     *struct {
		IsEnabled bool `json:"is_enabled"`
	} `json:"extra_usage"`
}

func claudeUsed(w *claudeWindow) *float64 {
	if w == nil {
		return nil
	}
	if w.Utilization != nil {
		return w.Utilization
	}
	return w.Percent
}

func claudeScopeName(l claudeLimit) string {
	if l.Scope != nil && l.Scope.Model != nil {
		return strings.TrimSpace(l.Scope.Model.DisplayName)
	}
	return ""
}

func fetchClaudePrimary(ctx context.Context) ProviderResult {
	res := ProviderResult{ID: "claude", Name: "Claude"}
	creds, err := loadClaudeCredentials(ctx)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Source = creds.Source
	res.Plan = claudePlanLabel(creds.SubscriptionType, creds.RateLimitTier)
	if len(creds.Scopes) > 0 {
		hasProfile := false
		for _, s := range creds.Scopes {
			if s == "user:profile" {
				hasProfile = true
				break
			}
		}
		if !hasProfile {
			res.Error = "Claude login lacks the user:profile scope (setup-token logins cannot read usage). Sign in with `claude` instead."
			return res
		}
	}
	if creds.ExpiresAt > 0 && nowFunc().UnixMilli() >= creds.ExpiresAt {
		res.Error = fmt.Sprintf("Claude login expired at %s. Run `claude` to refresh it (usage-left never rotates Claude's tokens).", formatLocalTime(time.UnixMilli(creds.ExpiresAt)))
		return res
	}
	headers := map[string]string{
		"Authorization":  "Bearer " + creds.AccessToken,
		"anthropic-beta": "oauth-2025-04-20",
		"User-Agent":     "claude-cli/2.1.319 (external, cli)",
	}
	resp, body, err := httpGet(ctx, claudeUsageURL, headers)
	if err != nil {
		res.Error = fmt.Sprintf("could not reach Claude usage endpoint: %v", err)
		return res
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		res.Error = "Claude rejected or expired the Claude Code login. Run `claude` to refresh its login and try again."
		return res
	}
	if resp.StatusCode == 429 {
		res.Error = "Claude usage endpoint is rate limited right now (HTTP 429). Try again in a few minutes."
		return res
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res.Error = withDetail("Claude usage request failed", resp.StatusCode, body)
		return res
	}
	var payload claudeUsageResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		res.Error = "Claude returned an unexpected response shape (could not decode JSON)."
		return res
	}
	return buildClaudeResult(payload, res.Plan, creds.Source)
}

func buildClaudeResult(payload claudeUsageResponse, plan, source string) ProviderResult {
	res := ProviderResult{ID: "claude", Name: "Claude", Source: source, Plan: plan}
	var windows []Window
	seenSession, seenWeeklyAll := false, false
	for _, l := range payload.Limits {
		used := l.Percent
		if used == nil {
			used = l.Utilization
		}
		if used == nil {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(l.Kind))
		scope := claudeScopeName(l)
		reset := parseFlexibleTime(l.ResetsAt)
		label := ""
		switch {
		case kind == "session":
			label = "5-hour"
			seenSession = true
		case kind == "weekly_all":
			label = "Weekly"
			seenWeeklyAll = true
		case strings.HasPrefix(kind, "weekly"):
			label = "Weekly"
			if scope == "" {
				if kind != "weekly_scoped" {
					scope = strings.TrimPrefix(kind, "weekly_")
				}
			}
		case kind != "":
			label = strings.ReplaceAll(kind, "_", " ")
		default:
			continue
		}
		if label == "Weekly" && scope == "" && findWindow(windows, "Weekly", "") != nil {
			// Another unscoped weekly entry; keep only the first one.
			continue
		}
		windows = append(windows, newWindow(label, scope, *used, reset))
	}
	if !seenSession {
		if w := payload.FiveHour; w != nil && claudeUsed(w) != nil {
			windows = append(windows, newWindow("5-hour", "", *claudeUsed(w), parseFlexibleTime(w.ResetsAt)))
		}
	}
	if !seenWeeklyAll {
		if w := payload.SevenDay; w != nil && claudeUsed(w) != nil {
			windows = append(windows, newWindow("Weekly", "", *claudeUsed(w), parseFlexibleTime(w.ResetsAt)))
		}
	}
	if w := payload.SevenDayOpus; w != nil && claudeUsed(w) != nil && findWindow(windows, "Weekly", "Opus") == nil {
		windows = append(windows, newWindow("Weekly", "Opus", *claudeUsed(w), parseFlexibleTime(w.ResetsAt)))
	}
	if w := payload.SevenDaySonnet; w != nil && claudeUsed(w) != nil && findWindow(windows, "Weekly", "Sonnet") == nil {
		windows = append(windows, newWindow("Weekly", "Sonnet", *claudeUsed(w), parseFlexibleTime(w.ResetsAt)))
	}
	windows = dedupeWindows(windows)
	if len(windows) == 0 {
		res.Error = "Claude returned no usage windows (endpoint shape may have changed)."
		return res
	}
	sortWindows(windows)
	res.OK = true
	res.Windows = windows
	if findWindow(windows, "Weekly", "") == nil {
		res.MissingWeekly = "not reported by Claude"
	}
	if findWindow(windows, "Monthly", "") == nil {
		res.MissingMonthly = "not offered by Claude (no monthly token allowance)"
	}
	if payload.ExtraUsage != nil && payload.ExtraUsage.IsEnabled {
		res.Notes = append(res.Notes, "Extra usage credits are enabled and billed separately.")
	}
	return res
}

func fetchClaude(ctx context.Context) ProviderResult {
	primary := fetchClaudePrimary(ctx)
	if primary.OK {
		return primary
	}
	plan := primary.Plan
	var failures []string
	if res, attempted, err := claudeWebUsage(ctx); err == nil && res.OK {
		res.Plan = firstNonEmpty(res.Plan, plan)
		return res
	} else if attempted {
		failures = append(failures, "Claude web session: "+fallbackFailure(err, res))
	}
	if res, attempted, err := claudeCLIUsage(ctx, plan); err == nil && res.OK {
		return res
	} else if attempted {
		failures = append(failures, "claude CLI: "+fallbackFailure(err, res))
	}
	if res, attempted, err := claudeFirecrawlUsage(ctx, plan); err == nil && res.OK {
		res.Plan = firstNonEmpty(res.Plan, plan)
		return res
	} else if attempted {
		failures = append(failures, "Firecrawl: "+fallbackFailure(err, res))
	}
	if len(failures) > 0 {
		primary.Error = primary.Error + " Fallbacks failed: " + strings.Join(failures, "; ") + "."
	}
	return primary
}

// ---------- Fireworks Nexus ----------

type fireworksCredentials struct {
	Key    string
	Source string
}

func fireworksGatewayURL() (string, error) {
	base := strings.TrimSpace(os.Getenv("NEXUS_GATEWAY_URL"))
	if base == "" {
		base = "https://api.fireworks.ai"
	}
	base = strings.TrimRight(base, "/")
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid NEXUS_GATEWAY_URL")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackURL(u)) {
		return "", fmt.Errorf("NEXUS_GATEWAY_URL must use HTTPS (or loopback HTTP)")
	}
	return base, nil
}

func loadFireworksCredentials(ctx context.Context) (*fireworksCredentials, error) {
	for _, name := range []string{"FIREWORKS_NEXUS_KEY", "FIREWORKS_NEXUS_API_KEY"} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return &fireworksCredentials{Key: v, Source: "env " + name}, nil
		}
	}
	if stored := keychainStored(ctx, keychainFireworks); stored != "" {
		return &fireworksCredentials{Key: stored, Source: "macOS Keychain (usage-left/fireworks-nexus-key)"}, nil
	}
	if pw := keychainPassword(ctx, "FireworksAI", "fireworks-api-key"); pw != "" {
		return &fireworksCredentials{Key: pw, Source: "macOS Keychain (FireworksAI / fireworks-api-key)"}, nil
	}
	// Legacy literal key or env reference in ~/.nexus/config.json.
	configPath := filepath.Join(homeDir(), ".nexus", "config.json")
	var cfg struct {
		APIKey string `json:"apiKey"`
	}
	if err := readJSONFile(configPath, &cfg); err == nil {
		v := strings.TrimSpace(cfg.APIKey)
		if strings.HasPrefix(v, "{env:") && strings.HasSuffix(v, "}") {
			envName := strings.TrimSuffix(strings.TrimPrefix(v, "{env:"), "}")
			if envVal := strings.TrimSpace(os.Getenv(envName)); envVal != "" {
				return &fireworksCredentials{Key: envVal, Source: "env " + envName + " (via ~/.nexus/config.json)"}, nil
			}
		} else if v != "" && !strings.HasPrefix(v, "{") {
			return &fireworksCredentials{Key: v, Source: configPath}, nil
		}
	}
	// Let the Nexus CLI resolve its own key store (encrypted-file fallback, etc.).
	if _, err := exec.LookPath("nexus"); err == nil {
		if out, err := runCommand(ctx, "nexus", "key", "export", "--stored-only"); err == nil {
			fields := strings.Fields(out)
			if len(fields) > 0 && !strings.HasPrefix(fields[0], "{") {
				return &fireworksCredentials{Key: fields[0], Source: "nexus key export --stored-only"}, nil
			}
		}
	}
	return nil, errors.New("no Fireworks Nexus key found. Run `nexus login` (Nexus CLI) or the Nexus desktop app, set FIREWORKS_NEXUS_KEY, or run `usage-left login fireworks`.")
}

type fireworksPlan struct {
	Tier                   string `json:"tier"`
	State                  string `json:"state"`
	CurrentPeriodStartTime string `json:"currentPeriodStartTime"`
	CurrentPeriodEndTime   string `json:"currentPeriodEndTime"`
}

type fireworksUsageWindow struct {
	UsedPercent *float64 `json:"usedPercent"`
	StartTime   string   `json:"startTime"`
	EndTime     string   `json:"endTime"`
}

type fireworksPlanUsage struct {
	Monthly       *fireworksUsageWindow `json:"monthly"`
	RollingWindow *fireworksUsageWindow `json:"rollingWindow"`
}

var userResourceRe = regexp.MustCompile(`^accounts/([^/\s]+)/users/([^/\s]+)$`)

func fireworksTierName(tier string) string {
	switch strings.ToUpper(strings.TrimSpace(tier)) {
	case "PRO":
		return "Pro"
	case "TEAMS", "TEAM":
		return "Team"
	case "ENTERPRISE":
		return "Enterprise"
	case "":
		return "Nexus"
	default:
		t := strings.TrimSpace(tier)
		return strings.ToUpper(t[:1]) + strings.ToLower(t[1:])
	}
}

func isFireworksSeatTier(tier string) bool {
	switch strings.ToUpper(strings.TrimSpace(tier)) {
	case "PRO", "TEAMS", "TEAM":
		return true
	}
	return false
}

func fetchFireworks(ctx context.Context) ProviderResult {
	res := ProviderResult{ID: "fireworks", Name: "Fireworks Nexus Pro"}
	creds, err := loadFireworksCredentials(ctx)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Source = creds.Source
	base, err := fireworksGatewayURL()
	if err != nil {
		res.Error = err.Error()
		return res
	}
	authHeaders := map[string]string{"Authorization": "Bearer " + creds.Key}
	resp, body, err := httpGet(ctx, base+"/verifyApiKey", authHeaders)
	if err != nil {
		res.Error = fmt.Sprintf("could not reach Fireworks gateway: %v", err)
		return res
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		res.Error = "Fireworks rejected the Nexus key. Run `nexus login` to refresh it."
		return res
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res.Error = withDetail("Fireworks key verification failed", resp.StatusCode, body)
		return res
	}
	accountID := strings.TrimPrefix(strings.TrimSpace(resp.Header.Get("x-fireworks-account-id")), "accounts/")
	email := strings.TrimSpace(resp.Header.Get("x-fireworks-developer-email"))
	if accountID == "" {
		res.Error = "Fireworks key verification returned no account id."
		return res
	}
	res.Account = email

	// Resolve the user resource needed by nexusPlanUsage.
	userName := ""
	if email != "" {
		q := url.Values{}
		q.Set("filter", fmt.Sprintf("email=%q", email))
		q.Set("pageSize", "2")
		usersURL := fmt.Sprintf("%s/v1/accounts/%s/users?%s", base, url.PathEscape(accountID), q.Encode())
		uResp, uBody, uErr := httpGet(ctx, usersURL, authHeaders)
		if uErr == nil && uResp.StatusCode >= 200 && uResp.StatusCode < 300 {
			var users struct {
				Users []struct {
					Name string `json:"name"`
				} `json:"users"`
			}
			if json.Unmarshal(uBody, &users) == nil {
				for _, u := range users.Users {
					m := userResourceRe.FindStringSubmatch(strings.TrimSpace(u.Name))
					if len(m) == 3 && m[1] == accountID {
						userName = strings.TrimSpace(u.Name)
						break
					}
				}
			}
		}
	}
	if userName == "" {
		// Fall back to the user recorded by `nexus login`.
		mintedPath := filepath.Join(homeDir(), ".nexus", "minted-key.json")
		var minted struct {
			UserName string `json:"userName"`
		}
		if readJSONFile(mintedPath, &minted) == nil {
			m := userResourceRe.FindStringSubmatch(strings.TrimSpace(minted.UserName))
			if len(m) == 3 && m[1] == accountID {
				userName = strings.TrimSpace(minted.UserName)
			}
		}
	}
	if userName == "" {
		if email == "" {
			res.Error = "Fireworks Nexus seat usage needs a user sign-in key; service-account keys have no plan usage."
		} else {
			res.Error = "Could not resolve the signed-in Fireworks user for this key. Run `nexus login` again."
		}
		return res
	}

	plansURL := fmt.Sprintf("%s/v1/accounts/%s/nexusPlans?pageSize=10", base, url.PathEscape(accountID))
	pResp, pBody, pErr := httpGet(ctx, plansURL, authHeaders)
	if pErr != nil {
		res.Error = fmt.Sprintf("could not reach Fireworks plan endpoint: %v", pErr)
		return res
	}
	if pResp.StatusCode == 401 || pResp.StatusCode == 403 {
		res.Error = "Fireworks rejected the Nexus key for plan lookup. Run `nexus login` to refresh it."
		return res
	}
	if pResp.StatusCode < 200 || pResp.StatusCode >= 300 {
		res.Error = withDetail("Fireworks plan request failed", pResp.StatusCode, pBody)
		return res
	}
	var plansPayload struct {
		NexusPlans []fireworksPlan `json:"nexusPlans"`
	}
	if err := json.Unmarshal(pBody, &plansPayload); err != nil {
		res.Error = "Fireworks returned an unexpected plan response shape."
		return res
	}
	var plan *fireworksPlan
	for i := range plansPayload.NexusPlans {
		p := &plansPayload.NexusPlans[i]
		if strings.TrimSpace(p.Tier) != "" && !strings.EqualFold(strings.TrimSpace(p.State), "ENDED") {
			plan = p
			break
		}
	}
	if plan == nil {
		res.Error = "No active Nexus plan found for this account (is this a Fireworks platform key rather than a Nexus key?)."
		return res
	}
	res.Plan = fireworksTierName(plan.Tier)
	if !isFireworksSeatTier(plan.Tier) {
		res.OK = true
		res.Notes = append(res.Notes, "Nexus Enterprise is usage-billed; there is no included weekly or monthly allowance to report.")
		return res
	}

	usageURL := fmt.Sprintf("%s/v1/%s/nexusPlanUsage", base, userName)
	uResp, uBody, uErr := httpGet(ctx, usageURL, authHeaders)
	if uErr != nil {
		res.Error = fmt.Sprintf("could not reach Fireworks usage endpoint: %v", uErr)
		return res
	}
	if uResp.StatusCode == 401 || uResp.StatusCode == 403 {
		res.Error = "Fireworks rejected the Nexus key for usage. Run `nexus login` to refresh it."
		return res
	}
	if uResp.StatusCode < 200 || uResp.StatusCode >= 300 {
		res.Error = withDetail("Fireworks usage request failed", uResp.StatusCode, uBody)
		return res
	}
	var usage fireworksPlanUsage
	if err := json.Unmarshal(uBody, &usage); err != nil {
		res.Error = "Fireworks returned an unexpected usage response shape."
		return res
	}
	if usage.Monthly == nil || usage.Monthly.UsedPercent == nil {
		res.Error = "Fireworks usage response is missing the monthly window."
		return res
	}
	var windows []Window
	addFW := func(label string, w *fireworksUsageWindow) {
		if w == nil || w.UsedPercent == nil {
			return
		}
		reset := parseTimeString(w.EndTime)
		if reset == nil && strings.TrimSpace(w.EndTime) != "" {
			res.Notes = append(res.Notes, fmt.Sprintf("Fireworks returned an unreadable reset time for the %s window.", strings.ToLower(label)))
		}
		windows = append(windows, newWindow(label, "", *w.UsedPercent, reset))
	}
	addFW("Monthly", usage.Monthly)
	addFW("5-hour", usage.RollingWindow)
	sortWindows(windows)
	res.OK = true
	res.Windows = windows
	if findWindow(windows, "Weekly", "") == nil {
		res.MissingWeekly = "not exposed; Nexus Pro has a 5-hour rolling window and monthly allowance"
	}
	if findWindow(windows, "Monthly", "") == nil {
		res.MissingMonthly = "not reported by Nexus"
	}
	return res
}

// ---------- OpenCode Go ----------

type opencodeCandidate struct {
	Token   string
	OrgID   string
	Source  string
	Kind    string
	Expired bool
	Expiry  time.Time
}

type opencodeAuthEntry struct {
	Type        string          `json:"type"`
	Key         string          `json:"key"`
	Access      string          `json:"access"`
	AccessToken string          `json:"access_token"`
	Expires     json.RawMessage `json:"expires"`
	Metadata    map[string]any  `json:"metadata"`
	OrgID       string          `json:"orgID"`
	AccountID   string          `json:"accountId"`
}

func parseOpenCodeExpiry(raw json.RawMessage) (time.Time, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return time.Time{}, false
	}
	var n float64
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return time.Time{}, false
		}
		var err error
		n, err = strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			if t := parseTimeString(s); t != nil {
				return *t, true
			}
			return time.Time{}, false
		}
	} else if err := json.Unmarshal(raw, &n); err != nil {
		return time.Time{}, false
	}
	if n <= 0 {
		return time.Time{}, false
	}
	// OpenCode stores epoch milliseconds; tolerate seconds from older files.
	if n < 1e11 {
		return time.Unix(int64(n), 0), true
	}
	return time.UnixMilli(int64(n)), true
}

func opencodeMetadataString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func candidateFromOpenCodeEntry(entry opencodeAuthEntry, source, provider string) *opencodeCandidate {
	typ := strings.ToLower(strings.TrimSpace(entry.Type))
	org := entry.OrgID
	if org == "" {
		org = opencodeMetadataString(entry.Metadata, "orgID", "orgId", "workspaceID", "workspaceId")
	}
	if entry.AccountID != "" && org == "" {
		org = entry.AccountID
	}
	switch typ {
	case "key", "api", "":
		if strings.TrimSpace(entry.Key) != "" {
			return &opencodeCandidate{Token: strings.TrimSpace(entry.Key), OrgID: org, Source: source, Kind: provider}
		}
	case "oauth":
		token := firstNonEmpty(entry.Access, entry.AccessToken)
		if token != "" {
			c := &opencodeCandidate{Token: token, OrgID: org, Source: source, Kind: provider + " oauth"}
			if exp, ok := parseOpenCodeExpiry(entry.Expires); ok {
				c.Expiry = exp
				c.Expired = !nowFunc().Before(exp)
			}
			return c
		}
	}
	return nil
}

func parseOpenCodeAuthBlob(data []byte, source string) ([]opencodeCandidate, bool) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, false
	}
	var out []opencodeCandidate
	for _, provider := range []string{"opencode-go", "opencode"} {
		raw, ok := root[provider]
		if !ok {
			continue
		}
		var entry opencodeAuthEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			continue
		}
		if c := candidateFromOpenCodeEntry(entry, source, provider); c != nil {
			out = append(out, *c)
		}
	}
	return out, true
}

func opencodeDataDir() string {
	if v := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); v != "" && filepath.IsAbs(v) {
		return v
	}
	return filepath.Join(homeDir(), ".local", "share")
}

func opencodeDBPaths() []string {
	if v := strings.TrimSpace(os.Getenv("OPENCODE_DB")); v != "" {
		if filepath.IsAbs(v) {
			return []string{v}
		}
		return []string{filepath.Join(opencodeDataDir(), "opencode", v)}
	}
	dir := filepath.Join(opencodeDataDir(), "opencode")
	matches, _ := filepath.Glob(filepath.Join(dir, "opencode*.db"))
	var paths []string
	for _, m := range matches {
		if strings.HasSuffix(m, "-wal") || strings.HasSuffix(m, "-shm") {
			continue
		}
		paths = append(paths, m)
	}
	sort.SliceStable(paths, func(i, j int) bool {
		si, ei := os.Stat(paths[i])
		sj, ej := os.Stat(paths[j])
		if ei != nil || ej != nil {
			return paths[i] < paths[j]
		}
		return si.ModTime().After(sj.ModTime())
	})
	fallback := filepath.Join(dir, "opencode.db")
	if len(paths) == 0 {
		return []string{fallback}
	}
	found := false
	for _, p := range paths {
		if p == fallback {
			found = true
			break
		}
	}
	if !found {
		paths = append(paths, fallback)
	}
	return paths
}

func sqliteJSON(ctx context.Context, dbPath, query string) ([]byte, error) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sqlite3", "-readonly", "-json", "-cmd", ".timeout 2000", dbPath, query)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	out := bytes.TrimSpace(stdout.Bytes())
	if len(out) == 0 {
		return []byte("[]"), nil
	}
	return out, nil
}

type opencodeDBRow struct {
	IntegrationID string `json:"integration_id"`
	Value         string `json:"value"`
	Active        *int   `json:"active"`
	TimeCreated   int64  `json:"time_created"`
	ID            string `json:"id"`
	Label         string `json:"label"`
}

func opencodeDBCandidates(ctx context.Context) (candidates []opencodeCandidate, isV2 bool, err error) {
	paths := opencodeDBPaths()
	var lastErr error
	for _, dbPath := range paths {
		if _, statErr := os.Stat(dbPath); statErr != nil {
			if !os.IsNotExist(statErr) {
				lastErr = statErr
			}
			continue
		}
		// Detect OpenCode 2's store (it has both session_v2 and credential
		// tables). A v2 store is authoritative even if it has no Go login, so
		// the stale legacy auth.json is not consulted.
		detect, derr := sqliteJSON(ctx, dbPath, "SELECT count(*) AS n FROM sqlite_master WHERE type='table' AND name IN ('session_v2','credential')")
		if derr == nil {
			var rows []struct {
				N int `json:"n"`
			}
			if json.Unmarshal(detect, &rows) == nil && len(rows) > 0 && rows[0].N >= 2 {
				isV2 = true
			}
		}
		query := "SELECT integration_id, value, active, time_created, id, label FROM credential " +
			"WHERE integration_id IN ('opencode-go','opencode') " +
			"ORDER BY CASE WHEN integration_id='opencode-go' THEN 0 ELSE 1 END, COALESCE(active,0) DESC, time_created DESC, id DESC"
		out, qerr := sqliteJSON(ctx, dbPath, query)
		if qerr != nil {
			lastErr = qerr
			continue
		}
		var rows []opencodeDBRow
		if jerr := json.Unmarshal(out, &rows); jerr != nil {
			lastErr = jerr
			continue
		}
		for _, row := range rows {
			var entry opencodeAuthEntry
			if json.Unmarshal([]byte(row.Value), &entry) != nil {
				continue
			}
			if c := candidateFromOpenCodeEntry(entry, dbPath, row.IntegrationID); c != nil {
				candidates = append(candidates, *c)
			}
		}
		if len(rows) > 0 {
			break
		}
	}
	return candidates, isV2, lastErr
}

func parseOpenCodeConfigCandidates(data []byte, source string) []opencodeCandidate {
	var cfg struct {
		Provider map[string]struct {
			Options struct {
				APIKey string `json:"apiKey"`
			} `json:"options"`
		} `json:"provider"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return nil
	}
	var out []opencodeCandidate
	for _, id := range []string{"opencode-go", "opencode"} {
		p, ok := cfg.Provider[id]
		if !ok {
			continue
		}
		key := strings.TrimSpace(p.Options.APIKey)
		if strings.HasPrefix(key, "{env:") && strings.HasSuffix(key, "}") {
			envName := strings.TrimSuffix(strings.TrimPrefix(key, "{env:"), "}")
			key = strings.TrimSpace(os.Getenv(envName))
		}
		if key != "" {
			out = append(out, opencodeCandidate{Token: key, Source: source, Kind: id})
		}
	}
	return out
}

func collectOpenCodeCandidates(ctx context.Context) (candidates []opencodeCandidate, isV2 bool, sawExpired bool, err error) {
	if key := strings.TrimSpace(os.Getenv("OPENCODE_API_KEY")); key != "" {
		candidates = append(candidates, opencodeCandidate{Token: key, Source: "env OPENCODE_API_KEY", Kind: "key"})
	}
	if stored := strings.TrimSpace(keychainStored(ctx, keychainOpenCode)); stored != "" {
		candidates = append(candidates, opencodeCandidate{Token: stored, Source: "macOS Keychain (usage-left/opencode-api-key)", Kind: "key"})
	}
	if blob := strings.TrimSpace(os.Getenv("OPENCODE_AUTH_CONTENT")); blob != "" {
		if cs, ok := parseOpenCodeAuthBlob([]byte(blob), "env OPENCODE_AUTH_CONTENT"); ok {
			candidates = append(candidates, cs...)
		}
	}
	if cfg := strings.TrimSpace(os.Getenv("OPENCODE_CONFIG_CONTENT")); cfg != "" {
		candidates = append(candidates, parseOpenCodeConfigCandidates([]byte(cfg), "env OPENCODE_CONFIG_CONTENT")...)
	}
	configPaths := []string{}
	if p := strings.TrimSpace(os.Getenv("OPENCODE_CONFIG")); p != "" {
		configPaths = append(configPaths, p)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
		configPaths = append(configPaths, filepath.Join(xdg, "opencode", "opencode.json"))
	}
	configPaths = append(configPaths, filepath.Join(homeDir(), ".config", "opencode", "opencode.json"))
	for _, p := range configPaths {
		if data, rerr := readFileLimited(p, 1<<20); rerr == nil {
			candidates = append(candidates, parseOpenCodeConfigCandidates(data, p)...)
		}
	}

	dbCandidates, v2, dbErr := opencodeDBCandidates(ctx)
	isV2 = v2
	candidates = append(candidates, dbCandidates...)
	if !isV2 {
		authPaths := []string{filepath.Join(opencodeDataDir(), "opencode", "auth.json")}
		authPaths = append(authPaths, filepath.Join(homeDir(), "Library", "Application Support", "opencode", "auth.json"))
		seenPath := map[string]bool{}
		for _, p := range authPaths {
			if seenPath[p] {
				continue
			}
			seenPath[p] = true
			if data, rerr := readFileLimited(p, 1<<20); rerr == nil {
				if cs, ok := parseOpenCodeAuthBlob(data, p); ok {
					candidates = append(candidates, cs...)
				}
			}
		}
	}
	if len(candidates) == 0 && dbErr != nil && !isV2 {
		err = dbErr
	}
	// Filter expired OAuth tokens but remember that one was present.
	live := candidates[:0]
	seen := map[string]bool{}
	for _, c := range candidates {
		if c.Expired {
			sawExpired = true
			continue
		}
		key := c.Token + "\x00" + c.OrgID
		if seen[key] {
			continue
		}
		seen[key] = true
		live = append(live, c)
	}
	return live, isV2, sawExpired, err
}

type opencodeMeter struct {
	Status   string          `json:"status"`
	Percent  *float64        `json:"percent"`
	ResetsAt json.RawMessage `json:"resetsAt"`
}

type opencodeUsageResponse struct {
	Plan  string `json:"plan"`
	Usage struct {
		Rolling *opencodeMeter `json:"rolling"`
		Weekly  *opencodeMeter `json:"weekly"`
		Monthly *opencodeMeter `json:"monthly"`
	} `json:"usage"`
}

func fetchOpenCodePrimary(ctx context.Context) ProviderResult {
	res := ProviderResult{ID: "opencode", Name: "OpenCode Go"}
	candidates, _, sawExpired, err := collectOpenCodeCandidates(ctx)
	if err != nil && len(candidates) == 0 {
		res.Error = fmt.Sprintf("could not read OpenCode credentials: %v", err)
		return res
	}
	if len(candidates) == 0 {
		if sawExpired {
			res.Error = "OpenCode login has expired. Run `opencode` (or `opencode auth login`) to refresh it, or set OPENCODE_API_KEY."
		} else {
			res.Error = "no OpenCode Go credential found. Run `opencode auth login` / `/connect` in OpenCode, set OPENCODE_API_KEY, or run `usage-left login opencode`."
		}
		return res
	}
	base := strings.TrimRight(opencodeBase, "/")
	paths := []string{"/inference/go/v1/usage", "/zen/go/v1/usage"}
	var lastErr string
	var last403 string
	for _, c := range candidates {
		headers := map[string]string{
			"Authorization": "Bearer " + c.Token,
			"User-Agent":    userAgent,
		}
		if c.OrgID != "" {
			headers["x-opencode-org-id"] = c.OrgID
		}
		var resp *http.Response
		var body []byte
		var reqErr error
		for i, p := range paths {
			resp, body, reqErr = httpGet(ctx, base+p, headers)
			if reqErr != nil {
				break
			}
			if resp.StatusCode == 404 && i+1 < len(paths) {
				continue
			}
			break
		}
		if reqErr != nil {
			res.Error = fmt.Sprintf("could not reach OpenCode usage endpoint: %v", reqErr)
			return res
		}
		if resp.StatusCode == 401 {
			lastErr = "OpenCode rejected or expired this credential (HTTP 401). Run `opencode auth login` or refresh OPENCODE_API_KEY."
			continue
		}
		if resp.StatusCode == 403 {
			msg := errorDetail(body)
			if msg == "" {
				msg = "workspace has no active Go subscription"
			}
			last403 = msg
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			res.Error = withDetail("OpenCode usage request failed", resp.StatusCode, body)
			return res
		}
		var payload opencodeUsageResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			res.Error = "OpenCode returned an unexpected usage response shape (could not decode JSON)."
			return res
		}
		var windows []Window
		addMeter := func(label string, m *opencodeMeter) {
			if m == nil || m.Percent == nil {
				return
			}
			used := clampPercent(*m.Percent)
			limited := strings.EqualFold(strings.TrimSpace(m.Status), "rate-limited")
			if limited {
				used = 100
			}
			reset := parseFlexibleTime(m.ResetsAt)
			w := newWindow(label, "", used, reset)
			w.Limited = limited
			if m.Status != "" {
				w.Detail = m.Status
			}
			windows = append(windows, w)
		}
		addMeter("5-hour", payload.Usage.Rolling)
		addMeter("Weekly", payload.Usage.Weekly)
		addMeter("Monthly", payload.Usage.Monthly)
		if len(windows) == 0 {
			res.Error = "OpenCode returned no usage meters."
			return res
		}
		sortWindows(windows)
		res.OK = true
		res.Source = c.Source
		res.Plan = firstNonEmpty(payload.Plan, "Go")
		res.Windows = windows
		if findWindow(windows, "Weekly", "") == nil {
			res.MissingWeekly = "not reported by OpenCode"
		}
		if findWindow(windows, "Monthly", "") == nil {
			res.MissingMonthly = "not reported by OpenCode"
		}
		if payload.Usage.Rolling == nil || payload.Usage.Rolling.Percent == nil {
			res.Notes = append(res.Notes, "OpenCode did not report the 5-hour rolling window.")
		}
		for _, w := range windows {
			if w.Limited {
				res.Notes = append(res.Notes, w.Label+" limit currently reached.")
			}
		}
		return res
	}
	if last403 != "" {
		res.Error = "OpenCode key is valid but has no Go allowance: " + last403
	} else if lastErr != "" {
		res.Error = lastErr
	} else {
		res.Error = "OpenCode usage is unavailable for this credential."
	}
	return res
}

// ---------- rendering ----------

func renderText(results []ProviderResult) string {
	var b strings.Builder
	for idx, r := range results {
		if idx > 0 {
			b.WriteString("\n")
		}
		header := r.Name
		if r.Plan != "" {
			header += " (" + r.Plan + ")"
		}
		if r.Account != "" {
			header += " · " + r.Account
		}
		if r.Source != "" {
			header += " · via " + r.Source
		}
		b.WriteString(header + "\n")
		if !r.OK {
			b.WriteString("  unavailable: " + r.Error + "\n")
			continue
		}
		if len(r.Windows) == 0 {
			for _, n := range r.Notes {
				b.WriteString("  " + n + "\n")
			}
			continue
		}
		type row struct {
			label string
			value string
		}
		var rows []row
		mainWeekly := findWindow(r.Windows, "Weekly", "")
		if mainWeekly != nil {
			rows = append(rows, row{"Weekly", formatWindow(*mainWeekly)})
		} else {
			rows = append(rows, row{"Weekly", "— " + r.MissingWeekly})
		}
		for _, w := range r.Windows {
			if w.Label == "Weekly" && w.Scope != "" {
				rows = append(rows, row{"Weekly (" + w.Scope + ")", formatWindow(w)})
			}
		}
		mainMonthly := findWindow(r.Windows, "Monthly", "")
		if mainMonthly != nil {
			rows = append(rows, row{"Monthly", formatWindow(*mainMonthly)})
		} else {
			rows = append(rows, row{"Monthly", "— " + r.MissingMonthly})
		}
		for _, w := range r.Windows {
			if w.Label == "Weekly" || (w.Label == "Monthly" && w.Scope == "") {
				continue
			}
			label := w.Label
			if w.Scope != "" {
				label += " (" + w.Scope + ")"
			}
			rows = append(rows, row{label, formatWindow(w)})
		}
		width := 0
		for _, rw := range rows {
			if len(rw.label) > width {
				width = len(rw.label)
			}
		}
		if width < 8 {
			width = 8
		}
		for _, rw := range rows {
			fmt.Fprintf(&b, "  %-*s  %s\n", width, rw.label, rw.value)
		}
		for _, n := range r.Notes {
			b.WriteString("  note: " + n + "\n")
		}
	}
	b.WriteString("\n" + amountNote + "\n")
	return b.String()
}

func formatWindow(w Window) string {
	s := fmt.Sprintf("%s left (%s used)", formatPct(w.RemainingPercent), formatPct(w.UsedPercent))
	if w.ResetsAt != nil {
		s += " · resets " + formatLocalTime(*w.ResetsAt)
	} else {
		s += " · reset time unknown"
	}
	if w.Limited {
		s += " · limit reached"
	}
	return s
}

// ---------- CLI ----------

func usage() string {
	return `usage-left — remaining usage on ChatGPT, Claude, Fireworks Nexus Pro, and OpenCode Go

Usage:
  usage-left [--json | --plain] [provider ...]
  usage-left login <provider>      store a cookie/API key in the macOS Keychain
  usage-left logout <provider>     remove a stored credential
  usage-left enable|disable <provider>
                                    show or skip a provider in the default run
  usage-left providers [--json]    list providers and their enabled state

Providers:
  chatgpt    (alias: codex)
  claude
  fireworks  (alias: nexus)
  opencode   (aliases: go, opencode-go)

A plain "usage-left" run checks every enabled provider; disabled providers are
skipped unless you name them explicitly. Toggle with enable/disable, and see
the current list with "usage-left providers".

Options:
  --json       Print machine-readable JSON
  --plain      Print plain text instead of the interactive TUI
  -h, --help   Show this help
  --version    Show version

In a terminal usage-left opens an interactive TUI (r refresh, tab filter,
a all, 1-4 filter to a provider, q quit). Piped output uses plain text.

Credentials are read from each provider's own local login files, the macOS
Keychain, or environment variables. "usage-left login" stores a pasted cookie or
API key in the macOS Keychain (service "usage-left"), so Codex, Nexus, or
OpenCode CLIs are not required. If a primary source fails, local CLI,
web-session cookie, and (when FIRECRAWL_API_KEY is set) Firecrawl scrapers are
tried.
`
}

func canonicalProvider(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "chatgpt", "codex":
		return "chatgpt", true
	case "claude":
		return "claude", true
	case "fireworks", "nexus", "nexus-pro":
		return "fireworks", true
	case "opencode", "opencode-go", "go":
		return "opencode", true
	}
	return "", false
}

func runProvider(ctx context.Context, id string) ProviderResult {
	switch id {
	case "chatgpt":
		return fetchChatGPT(ctx)
	case "claude":
		return fetchClaude(ctx)
	case "fireworks":
		return fetchFireworks(ctx)
	case "opencode":
		return fetchOpenCode(ctx)
	default:
		return ProviderResult{ID: id, Name: id, Error: "unknown provider"}
	}
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "login", "auth":
			os.Exit(runLogin(context.Background(), args[1:]))
		case "logout":
			os.Exit(runLogout(context.Background(), args[1:]))
		case "enable":
			os.Exit(runEnableDisable(args[1:], true))
		case "disable":
			os.Exit(runEnableDisable(args[1:], false))
		case "providers":
			os.Exit(runProviders(args[1:]))
		}
	}
	jsonOut := false
	plainOut := false
	var providers []string
	seen := map[string]bool{}
	for _, a := range args {
		switch a {
		case "-h", "--help", "help":
			fmt.Print(usage())
			return
		case "--version", "-V":
			fmt.Println("usage-left " + version)
			return
		case "--json":
			jsonOut = true
		case "--plain", "--no-tui":
			plainOut = true
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(os.Stderr, "unknown option: %s\n\n%s", a, usage())
				os.Exit(2)
			}
			for _, part := range strings.Split(a, ",") {
				id, ok := canonicalProvider(part)
				if !ok {
					fmt.Fprintf(os.Stderr, "unknown provider: %s\n\n%s", part, usage())
					os.Exit(2)
				}
				if !seen[id] {
					seen[id] = true
					providers = append(providers, id)
				}
			}
		}
	}
	if len(providers) == 0 {
		providers = enabledProviders()
		if len(providers) == 0 {
			fmt.Fprintln(os.Stderr, "Every provider is disabled. Re-enable one with `usage-left enable <provider>` or list them with `usage-left providers`.")
			os.Exit(1)
		}
	}
	ctx := context.Background()
	if !jsonOut && !plainOut && isTerminal(os.Stdout) {
		if err := runTUI(providers); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	results := fetchAll(ctx, providers)
	if jsonOut {
		report := Report{
			GeneratedAt: nowFunc(),
			Providers:   results,
			Note:        amountNote,
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	fmt.Print(renderText(results))
}

func fetchOpenCode(ctx context.Context) ProviderResult {
	primary := fetchOpenCodePrimary(ctx)
	if primary.OK {
		return primary
	}
	var failures []string
	if res, attempted, err := opencodeLocalUsage(ctx); err == nil && res.OK {
		return res
	} else if attempted {
		failures = append(failures, "opencode local API: "+fallbackFailure(err, res))
	}
	if len(failures) > 0 {
		primary.Error = primary.Error + " Fallbacks failed: " + strings.Join(failures, "; ") + "."
	}
	return primary
}
