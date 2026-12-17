package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	firecrawl "github.com/firecrawl/firecrawl/apps/go-sdk"
)

func firecrawlConfigured() bool {
	return strings.TrimSpace(os.Getenv("FIRECRAWL_API_KEY")) != ""
}

func firecrawlUsageSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"plan": map[string]any{
				"type":        "string",
				"description": "Plan name if shown on the page",
			},
			"windows": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"label": map[string]any{
							"type":        "string",
							"description": "Use '5-hour', 'Weekly', 'Monthly', or 'Weekly (Model)' for model-specific weekly limits",
						},
						"used_percent": map[string]any{
							"type":        "number",
							"description": "Percentage of the limit used, 0 to 100",
						},
						"remaining_percent": map[string]any{
							"type":        "number",
							"description": "Percentage of the limit remaining, 0 to 100",
						},
						"resets_at": map[string]any{
							"type":        "string",
							"description": "Reset time exactly as shown on the page (ISO 8601 if available)",
						},
					},
					"required": []string{"label", "used_percent"},
				},
			},
		},
		"required": []string{"windows"},
	}
}

type firecrawlWindow struct {
	Label            string   `json:"label"`
	UsedPercent      *float64 `json:"used_percent"`
	RemainingPercent *float64 `json:"remaining_percent"`
	ResetsAt         string   `json:"resets_at"`
}

type firecrawlUsage struct {
	Plan    string            `json:"plan"`
	Windows []firecrawlWindow `json:"windows"`
}

func decodeFirecrawlUsage(v any) (firecrawlUsage, error) {
	var out firecrawlUsage
	switch x := v.(type) {
	case nil:
		return out, errors.New("Firecrawl returned no extracted JSON")
	case string:
		if err := json.Unmarshal([]byte(x), &out); err != nil {
			return out, errors.New("Firecrawl returned an unreadable JSON extraction")
		}
	case []byte:
		if err := json.Unmarshal(x, &out); err != nil {
			return out, errors.New("Firecrawl returned an unreadable JSON extraction")
		}
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			return out, errors.New("Firecrawl returned an unexpected JSON extraction")
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return out, errors.New("Firecrawl returned an unexpected JSON extraction")
		}
	}
	return out, nil
}

var firecrawlParenRe = regexp.MustCompile(`\(([^)]+)\)`)

func normalizeFirecrawlLabel(raw string) (label, scope string) {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	switch {
	case strings.Contains(lower, "month"):
		return "Monthly", ""
	case strings.Contains(lower, "5-hour") || strings.Contains(lower, "5 hour") ||
		strings.Contains(lower, "five hour") || lower == "session" || strings.Contains(lower, "current session"):
		return "5-hour", ""
	case strings.Contains(lower, "week") || strings.Contains(lower, "7-day") || strings.Contains(lower, "7 day"):
		if m := firecrawlParenRe.FindStringSubmatch(s); len(m) == 2 {
			sc := strings.TrimSpace(m[1])
			if !strings.EqualFold(sc, "all models") && !strings.EqualFold(sc, "all") {
				return "Weekly", sc
			}
		}
		for _, model := range []string{"Fable", "Sonnet", "Opus"} {
			if strings.Contains(lower, strings.ToLower(model)) {
				return "Weekly", model
			}
		}
		return "Weekly", ""
	case strings.Contains(lower, "fable"):
		return "Weekly", "Fable"
	case strings.Contains(lower, "sonnet"):
		return "Weekly", "Sonnet"
	case strings.Contains(lower, "opus"):
		return "Weekly", "Opus"
	case s == "":
		return "Limit", ""
	default:
		return s, ""
	}
}

func parseFirecrawlReset(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if t := parseTimeString(raw); t != nil {
		return t
	}
	return parseClaudeCLIReset(raw, nowFunc())
}

func firecrawlExtractUsage(ctx context.Context, pageURL, cookieHeader string, extraHeaders map[string]string, prompt string) (string, []Window, []string, error) {
	if !firecrawlConfigured() {
		return "", nil, nil, errors.New("FIRECRAWL_API_KEY is not set")
	}
	client, err := firecrawl.NewClient()
	if err != nil {
		return "", nil, nil, fmt.Errorf("could not create Firecrawl client: %w", err)
	}
	headers := map[string]string{
		"Cookie":          cookieHeader,
		"Accept-Language": "en-US,en;q=0.9",
	}
	for k, v := range extraHeaders {
		if strings.TrimSpace(v) != "" {
			headers[k] = v
		}
	}
	doc, err := client.Scrape(ctx, pageURL, &firecrawl.ScrapeOptions{
		Formats:         []string{"json"},
		Headers:         headers,
		JsonOptions:     &firecrawl.JsonOptions{Prompt: prompt, Schema: firecrawlUsageSchema()},
		WaitFor:         firecrawl.Int(5000),
		OnlyMainContent: firecrawl.Bool(false),
		StoreInCache:    firecrawl.Bool(false),
	})
	if err != nil {
		return "", nil, nil, fmt.Errorf("Firecrawl scrape failed: %w", err)
	}
	parsed, err := decodeFirecrawlUsage(doc.JSON)
	if err != nil {
		return "", nil, nil, err
	}
	var windows []Window
	var notes []string
	for _, w := range parsed.Windows {
		used := w.UsedPercent
		if used == nil && w.RemainingPercent != nil {
			v := clampPercent(100 - *w.RemainingPercent)
			used = &v
		}
		if used == nil {
			continue
		}
		label, scope := normalizeFirecrawlLabel(w.Label)
		reset := parseFirecrawlReset(w.ResetsAt)
		if reset == nil && strings.TrimSpace(w.ResetsAt) != "" {
			notes = append(notes, fmt.Sprintf("Firecrawl reset text for %s: %s", label, strings.TrimSpace(w.ResetsAt)))
		}
		windows = append(windows, newWindow(label, scope, *used, reset))
	}
	windows = dedupeWindows(windows)
	if len(windows) == 0 {
		return "", nil, nil, errors.New("Firecrawl extraction found no usage windows")
	}
	sortWindows(windows)
	return strings.TrimSpace(parsed.Plan), windows, notes, nil
}

func chatgptFirecrawlUsage(ctx context.Context) (ProviderResult, bool, error) {
	if !firecrawlConfigured() {
		return ProviderResult{}, false, nil
	}
	cookie, _, _ := resolveChatGPTWebAuth()
	if cookie == "" {
		return ProviderResult{}, false, nil
	}
	pageURL := firstNonEmpty(os.Getenv("CHATGPT_USAGE_URL"), "https://chatgpt.com/codex/settings/usage")
	extraHeaders := map[string]string{
		"Referer": "https://chatgpt.com/",
	}
	if m := regexp.MustCompile(`(?:^|;\s*)_account=([^;\s]+)`).FindStringSubmatch(cookie); len(m) == 2 {
		extraHeaders["chatgpt-account-id"] = strings.TrimSpace(m[1])
	}
	prompt := "Extract the ChatGPT/Codex subscription usage limits shown on this page. " +
		"Include every limit window shown, such as the 5-hour session, weekly, monthly, or model-specific limits. " +
		"Report percentage used, percentage remaining, and the reset time exactly as shown. " +
		"Do not invent a monthly limit if the page does not show one."
	plan, windows, notes, err := firecrawlExtractUsage(ctx, pageURL, cookie, extraHeaders, prompt)
	if err != nil {
		return ProviderResult{}, true, err
	}
	res := ProviderResult{
		ID:      "chatgpt",
		Name:    "ChatGPT",
		OK:      true,
		Plan:    plan,
		Source:  "Firecrawl scrape (" + pageURL + ")",
		Windows: windows,
		Notes:   append(notes, "Extracted by Firecrawl from the web usage page (best effort); the session cookie was sent to Firecrawl."),
	}
	if findWindow(windows, "Weekly", "") == nil {
		res.MissingWeekly = "not reported for this plan"
	}
	if findWindow(windows, "Monthly", "") == nil {
		res.MissingMonthly = "not reported for this plan"
	}
	return res, true, nil
}

func claudeFirecrawlUsage(ctx context.Context, plan string) (ProviderResult, bool, error) {
	if !firecrawlConfigured() {
		return ProviderResult{}, false, nil
	}
	sessionKey, _ := resolveClaudeSessionKey()
	if sessionKey == "" {
		return ProviderResult{}, false, nil
	}
	cookie := claudeWebCookieHeader(sessionKey)
	pageURL := firstNonEmpty(os.Getenv("CLAUDE_USAGE_URL"), "https://claude.ai/settings/usage")
	prompt := "Extract the Claude subscription usage limits shown on this page. " +
		"Include the current 5-hour session, weekly all-models, and any model-specific weekly limits. " +
		"Report percentage used, percentage remaining, and the reset time exactly as shown. " +
		"Do not invent a monthly limit if the page does not show one."
	extractedPlan, windows, notes, err := firecrawlExtractUsage(ctx, pageURL, cookie, map[string]string{"Referer": "https://claude.ai/"}, prompt)
	if err != nil {
		return ProviderResult{}, true, err
	}
	res := ProviderResult{
		ID:      "claude",
		Name:    "Claude",
		OK:      true,
		Plan:    firstNonEmpty(extractedPlan, plan),
		Source:  "Firecrawl scrape (" + pageURL + ")",
		Windows: windows,
		Notes:   append(notes, "Extracted by Firecrawl from the web usage page (best effort); the session cookie was sent to Firecrawl."),
	}
	if findWindow(windows, "Weekly", "") == nil {
		res.MissingWeekly = "not reported by Claude"
	}
	if findWindow(windows, "Monthly", "") == nil {
		res.MissingMonthly = "not offered by Claude (no monthly token allowance)"
	}
	return res, true, nil
}
