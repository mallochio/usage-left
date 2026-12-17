package main

import (
	"os"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func sampleResults() []ProviderResult {
	reset := time.Date(2026, 12, 17, 17, 0, 0, 0, time.UTC)
	return []ProviderResult{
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
		{
			ID: "fireworks", Name: "Fireworks Nexus Pro", OK: true, Plan: "Pro", Source: "macOS Keychain",
			Windows: []Window{
				newWindow("Monthly", "", 2.573, &reset),
				newWindow("5-hour", "", 12.8, &reset),
			},
			MissingWeekly: "not exposed; Nexus Pro has a 5-hour rolling window and monthly allowance",
		},
		{
			ID: "opencode", Name: "OpenCode Go", OK: true, Plan: "Go", Source: "~/.local/share/opencode/opencode.db",
			Windows: []Window{
				newWindow("Weekly", "", 100, &reset),
				newWindow("Monthly", "", 50, &reset),
				newWindow("5-hour", "", 30, &reset),
			},
		},
	}
}

func TestTUIViewRendersAllProviders(t *testing.T) {
	m := newTUIModel([]string{"chatgpt", "claude", "fireworks", "opencode"})
	m.width, m.height = 130, 48
	m.results = sampleResults()
	m.loading = false
	m.updated = time.Date(2026, 12, 17, 17, 5, 0, 0, time.UTC)
	out := m.View()
	for _, want := range []string{
		"usage-left",
		"ChatGPT", "Claude", "Fireworks Nexus Pro", "OpenCode Go",
		"Weekly", "Monthly", "not offered by Claude", "not reported for this plan",
		"Weekly (Fable)", "r refresh", "q quit", "percentage of plan allowance",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("TUI view missing %q\n%s", want, out)
		}
	}
}

func TestTUIFilterAndRefreshKeys(t *testing.T) {
	m := newTUIModel([]string{"chatgpt", "claude", "fireworks", "opencode"})
	m.width, m.height = 120, 40
	m.results = sampleResults()
	m.loading = false

	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	m = next.(tuiModel)
	if m.filter != "claude" {
		t.Fatalf("filter = %q", m.filter)
	}
	out := m.View()
	if !strings.Contains(out, "Claude") || strings.Contains(out, "ChatGPT") {
		t.Fatalf("filtered view wrong:\n%s", out)
	}
	if cmd != nil {
		t.Fatal("filter key should not trigger a command")
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = next.(tuiModel)
	if m.filter != "" {
		t.Fatalf("filter after a = %q", m.filter)
	}

	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	m = next.(tuiModel)
	if !m.loading || cmd == nil {
		t.Fatalf("refresh should set loading and return a command")
	}

	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if cmd == nil {
		t.Fatal("quit should return a command")
	}
}

func TestTUIUpdateFetchAndErrorCard(t *testing.T) {
	m := newTUIModel([]string{"chatgpt", "claude"})
	m.width, m.height = 100, 30
	at := time.Date(2026, 12, 17, 17, 10, 0, 0, time.UTC)
	next, _ := m.Update(fetchMsg{results: []ProviderResult{
		{ID: "chatgpt", Name: "ChatGPT", Error: "no Codex login found"},
		{ID: "claude", Name: "Claude", OK: true, Plan: "Pro", Windows: []Window{newWindow("Weekly", "", 10, nil)}, MissingMonthly: "not offered by Claude"},
	}, at: at})
	m = next.(tuiModel)
	if m.loading || !m.updated.Equal(at) {
		t.Fatalf("loading=%v updated=%v", m.loading, m.updated)
	}
	out := m.View()
	if !strings.Contains(out, "unavailable") || !strings.Contains(out, "no Codex login found") {
		t.Fatalf("error card missing:\n%s", out)
	}
	if !strings.Contains(out, "1/2 ok") {
		t.Fatalf("status missing:\n%s", out)
	}
}

func TestTUILoadingViewAndSmallTerminal(t *testing.T) {
	m := newTUIModel([]string{"chatgpt", "claude", "fireworks", "opencode"})
	m.width, m.height = 60, 18
	out := m.View()
	if !strings.Contains(out, "Checking") {
		t.Fatalf("loading view missing:\n%s", out)
	}
	m.results = sampleResults()
	m.loading = false
	out = m.View()
	if !strings.Contains(out, "q quit") {
		t.Fatalf("footer missing on small terminal:\n%s", out)
	}
}

func TestIsTerminalOnPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if isTerminal(r) {
		t.Fatal("pipe should not be treated as a terminal")
	}
}
