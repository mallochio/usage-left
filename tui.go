package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/progress"
	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

var (
	colAccent  = lipgloss.AdaptiveColor{Light: "#5B21B6", Dark: "#C4B5FD"}
	colAccent2 = lipgloss.AdaptiveColor{Light: "#0369A1", Dark: "#7DD3FC"}
	colText    = lipgloss.AdaptiveColor{Light: "#1F2937", Dark: "#E5E7EB"}
	colMuted   = lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#9CA3AF"}
	colBorder  = lipgloss.AdaptiveColor{Light: "#D1D5DB", Dark: "#3F3F46"}
	colGreen   = lipgloss.AdaptiveColor{Light: "#15803D", Dark: "#4ADE80"}
	colAmber   = lipgloss.AdaptiveColor{Light: "#B45309", Dark: "#FBBF24"}
	colRed     = lipgloss.AdaptiveColor{Light: "#B91C1C", Dark: "#F87171"}

	styleTitle    = lipgloss.NewStyle().Bold(true).Foreground(colAccent)
	styleSubtitle = lipgloss.NewStyle().Foreground(colMuted)
	styleProvider = lipgloss.NewStyle().Bold(true).Foreground(colText)
	stylePlan     = lipgloss.NewStyle().Bold(true).Foreground(colAccent2)
	styleMuted    = lipgloss.NewStyle().Foreground(colMuted)
	styleGood     = lipgloss.NewStyle().Foreground(colGreen)
	styleAmber    = lipgloss.NewStyle().Foreground(colAmber)
	styleBad      = lipgloss.NewStyle().Foreground(colRed)
	styleRule     = lipgloss.NewStyle().Foreground(colBorder)
	styleKey      = lipgloss.NewStyle().Bold(true).Foreground(colAccent)
	styleNote     = lipgloss.NewStyle().Foreground(colMuted).Italic(true)
	styleErr      = lipgloss.NewStyle().Foreground(colRed)
)

type fetchMsg struct {
	results []ProviderResult
	at      time.Time
}

type tuiModel struct {
	width     int
	height    int
	providers []string
	results   []ProviderResult
	loading   bool
	filter    string
	updated   time.Time
	spinner   spinner.Model
}

func newTUIModel(providers []string) tuiModel {
	sp := spinner.New(
		spinner.WithSpinner(spinner.MiniDot),
		spinner.WithStyle(lipgloss.NewStyle().Foreground(colAccent)),
	)
	return tuiModel{
		width:     100,
		height:    32,
		providers: append([]string(nil), providers...),
		loading:   true,
		spinner:   sp,
	}
}

func fetchAll(ctx context.Context, providers []string) []ProviderResult {
	results := make([]ProviderResult, len(providers))
	var wg sync.WaitGroup
	for i, id := range providers {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			results[i] = runProvider(ctx, id)
		}(i, id)
	}
	wg.Wait()
	return results
}

func fetchCmd(providers []string) tea.Cmd {
	return func() tea.Msg {
		return fetchMsg{results: fetchAll(context.Background(), providers), at: nowFunc()}
	}
}

func (m tuiModel) Init() tea.Cmd {
	return tea.Batch(m.spinner.Tick, fetchCmd(m.providers))
}

func (m tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case spinner.TickMsg:
		if !m.loading {
			return m, nil
		}
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	case fetchMsg:
		m.results = msg.results
		m.updated = msg.at
		m.loading = false
		return m, nil
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "r":
			if !m.loading {
				m.loading = true
				return m, tea.Batch(m.spinner.Tick, fetchCmd(m.providers))
			}
		case "a", "0", "esc":
			m.filter = ""
		case "tab":
			m.filter = nextFilter(m.providers, m.filter, 1)
		case "shift+tab":
			m.filter = nextFilter(m.providers, m.filter, -1)
		case "1", "2", "3", "4":
			idx := int(msg.String()[0] - '1')
			if idx >= 0 && idx < len(m.providers) {
				m.filter = m.providers[idx]
			}
		}
	}
	return m, nil
}

func nextFilter(providers []string, current string, delta int) string {
	order := append([]string{""}, providers...)
	idx := 0
	for i, id := range order {
		if id == current {
			idx = i
			break
		}
	}
	idx = (idx + delta + len(order)) % len(order)
	return order[idx]
}

func (m tuiModel) visibleResults() []ProviderResult {
	if m.filter == "" {
		return m.results
	}
	for _, r := range m.results {
		if r.ID == m.filter {
			return []ProviderResult{r}
		}
	}
	return nil
}

func (m tuiModel) statusText() string {
	if m.loading {
		if len(m.results) == 0 {
			return m.spinner.View() + styleMuted.Render(" checking subscriptions…")
		}
		return m.spinner.View() + styleMuted.Render(" refreshing…")
	}
	ok := 0
	for _, r := range m.results {
		if r.OK {
			ok++
		}
	}
	status := fmt.Sprintf("%d/%d ok", ok, len(m.results))
	if !m.updated.IsZero() {
		status += " · updated " + m.updated.Local().Format("15:04")
	}
	if m.filter != "" {
		status += " · filter " + providerDisplayName(m.filter)
	}
	return styleMuted.Render(status)
}

func providerDisplayName(id string) string {
	switch id {
	case "chatgpt":
		return "ChatGPT"
	case "claude":
		return "Claude"
	case "fireworks":
		return "Fireworks"
	case "opencode":
		return "OpenCode"
	default:
		return id
	}
}

func (m tuiModel) View() string {
	width := m.width
	if width <= 0 {
		width = 100
	}
	height := m.height
	if height <= 0 {
		height = 32
	}
	header := m.renderHeader(width)
	footer := m.renderFooter(width)
	headerLines := strings.Count(header, "\n") + 1
	footerLines := strings.Count(footer, "\n") + 1
	bodyHeight := height - headerLines - footerLines
	if bodyHeight < 6 {
		bodyHeight = 6
	}
	var body string
	if len(m.results) == 0 && m.loading {
		names := make([]string, 0, len(m.providers))
		for _, id := range m.providers {
			names = append(names, providerDisplayName(id))
		}
		msg := m.spinner.View() + " Checking " + strings.Join(names, ", ") + "…"
		body = lipgloss.Place(width, bodyHeight, lipgloss.Center, lipgloss.Center, msg)
	} else {
		body = m.renderCards(width)
		body = clipLines(body, bodyHeight)
	}
	return header + "\n" + body + "\n" + footer
}

func (m tuiModel) renderHeader(width int) string {
	left := styleTitle.Render("◆ usage-left") + "  " + styleSubtitle.Render("subscription allowances")
	right := m.statusText()
	gap := width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	line := left + strings.Repeat(" ", gap) + right
	if lipgloss.Width(line) > width {
		line = ansi.Truncate(line, width, "…")
	}
	return line + "\n" + styleRule.Render(strings.Repeat("─", max(1, width)))
}

func (m tuiModel) renderFooter(width int) string {
	keys := styleKey.Render("r") + styleMuted.Render(" refresh  ") +
		styleKey.Render("tab") + styleMuted.Render(" filter  ") +
		styleKey.Render("a") + styleMuted.Render(" all  ") +
		styleKey.Render("1-4") + styleMuted.Render(" provider  ") +
		styleKey.Render("q") + styleMuted.Render(" quit")
	note := styleMuted.Render("Remaining is a percentage of plan allowance; providers do not expose token counts.")
	rule := styleRule.Render(strings.Repeat("─", max(1, width)))
	lines := []string{rule, keys, note}
	for i := range lines {
		if lipgloss.Width(lines[i]) > width {
			lines[i] = ansi.Truncate(lines[i], width, "…")
		}
	}
	return strings.Join(lines, "\n")
}

func (m tuiModel) renderCards(width int) string {
	visible := m.visibleResults()
	if len(visible) == 0 {
		return lipgloss.Place(width, 6, lipgloss.Center, lipgloss.Center, styleMuted.Render("No provider selected."))
	}
	single := m.filter != "" || width < 96 || len(visible) == 1
	if single {
		totalWidth := min(width-2, 112)
		if totalWidth < 34 {
			totalWidth = max(20, width-2)
		}
		inner := max(12, totalWidth-6)
		cardStyle := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colBorder).
			Padding(1, 2).
			Width(inner + 4)
		var cards []string
		for _, r := range visible {
			card := renderCard(r, inner, cardStyle, m.filter != "")
			cards = append(cards, lipgloss.PlaceHorizontal(width, lipgloss.Center, card))
		}
		return strings.Join(cards, "\n")
	}
	gap := 2
	colWidth := (width - 2 - gap) / 2
	inner := colWidth - 6
	if inner < 28 {
		inner = 28
		colWidth = inner + 6
	}
	cardStyle := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(colBorder).
		Padding(1, 2).
		Width(inner + 4)
	var rows []string
	for i := 0; i < len(visible); i += 2 {
		if i+1 >= len(visible) {
			left := renderCard(visible[i], inner, cardStyle, false)
			rows = append(rows, left)
			continue
		}
		leftLines := cardContentLines(visible[i], inner)
		rightLines := cardContentLines(visible[i+1], inner)
		maxLines := max(len(leftLines), len(rightLines))
		for len(leftLines) < maxLines {
			leftLines = append(leftLines, "")
		}
		for len(rightLines) < maxLines {
			rightLines = append(rightLines, "")
		}
		rowStyle := cardStyle.Height(maxLines + 2)
		left := rowStyle.Render(strings.Join(leftLines, "\n"))
		right := rowStyle.Render(strings.Join(rightLines, "\n"))
		rows = append(rows, lipgloss.JoinHorizontal(lipgloss.Top, left, strings.Repeat(" ", gap), right))
	}
	return strings.Join(rows, "\n")
}

func renderCard(r ProviderResult, inner int, baseStyle lipgloss.Style, focused bool) string {
	style := baseStyle
	if !r.OK {
		style = style.BorderForeground(colRed)
	} else if focused {
		style = style.BorderForeground(colAccent)
	}
	return style.Render(strings.Join(cardContentLines(r, inner), "\n"))
}

func cardContentLines(r ProviderResult, inner int) []string {
	var lines []string

	// Header line with status dot, name, plan.
	dot := styleGood.Render("●")
	if !r.OK {
		dot = styleBad.Render("○")
	}
	header := dot + " " + styleProvider.Render(r.Name)
	if r.Plan != "" {
		header += " " + stylePlan.Render("("+r.Plan+")")
	}
	if !r.OK {
		header += " " + styleBad.Render("unavailable")
	}
	lines = append(lines, ansi.Truncate(header, inner, "…"))

	// Account / source line.
	metaParts := []string{}
	if r.Account != "" {
		metaParts = append(metaParts, r.Account)
	}
	if r.Source != "" {
		metaParts = append(metaParts, "via "+r.Source)
	}
	if len(metaParts) > 0 {
		lines = append(lines, styleMuted.Render(ansi.Truncate(strings.Join(metaParts, " · "), inner, "…")))
	}

	if !r.OK {
		lines = append(lines, "")
		for _, line := range wrapPlain(r.Error, inner) {
			lines = append(lines, styleErr.Render(line))
		}
		return lines
	}

	if len(r.Windows) == 0 {
		lines = append(lines, "")
		for _, n := range r.Notes {
			for _, line := range wrapPlain("• "+n, inner) {
				lines = append(lines, styleNote.Render(line))
			}
		}
		return lines
	}

	lines = append(lines, "")
	for _, row := range cardRows(r) {
		lines = append(lines, renderWindowRow(row, inner)...)
	}
	for _, n := range r.Notes {
		for _, line := range wrapPlain("note: "+n, inner) {
			lines = append(lines, styleNote.Render(line))
		}
	}
	return lines
}

type cardRow struct {
	label   string
	win     *Window
	missing string
}

func cardRows(r ProviderResult) []cardRow {
	var rows []cardRow
	if w := findWindow(r.Windows, "Weekly", ""); w != nil {
		rows = append(rows, cardRow{label: "Weekly", win: w})
	} else {
		rows = append(rows, cardRow{label: "Weekly", missing: firstNonEmpty(r.MissingWeekly, "not reported")})
	}
	for i := range r.Windows {
		w := &r.Windows[i]
		if w.Label == "Weekly" && w.Scope != "" {
			rows = append(rows, cardRow{label: "Weekly (" + w.Scope + ")", win: w})
		}
	}
	if w := findWindow(r.Windows, "Monthly", ""); w != nil {
		rows = append(rows, cardRow{label: "Monthly", win: w})
	} else {
		rows = append(rows, cardRow{label: "Monthly", missing: firstNonEmpty(r.MissingMonthly, "not reported")})
	}
	for i := range r.Windows {
		w := &r.Windows[i]
		if w.Label == "Weekly" || (w.Label == "Monthly" && w.Scope == "") {
			continue
		}
		label := w.Label
		if w.Scope != "" {
			label += " (" + w.Scope + ")"
		}
		rows = append(rows, cardRow{label: label, win: w})
	}
	return rows
}

func renderWindowRow(row cardRow, inner int) []string {
	if row.win == nil {
		var out []string
		for _, line := range wrapPlain(row.label+"  — "+row.missing, inner) {
			out = append(out, styleMuted.Render(line))
		}
		out = append(out, "")
		return out
	}
	w := row.win
	pctStyle := styleGood
	color := "#22C55E"
	switch {
	case w.Limited || w.RemainingPercent < 20:
		pctStyle = styleBad
		color = "#EF4444"
	case w.RemainingPercent < 50:
		pctStyle = styleAmber
		color = "#F59E0B"
	}
	left := styleProvider.Render(row.label)
	right := pctStyle.Bold(true).Render(formatPct(w.RemainingPercent)+" left") +
		styleMuted.Render(" ("+formatPct(w.UsedPercent)+" used)")
	gap := inner - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	line1 := left + strings.Repeat(" ", gap) + right
	if lipgloss.Width(line1) > inner {
		line1 = ansi.Truncate(line1, inner, "…")
	}
	resetText := "reset time unknown"
	if w.ResetsAt != nil {
		resetText = "resets " + formatLocalTime(*w.ResetsAt)
	}
	if w.Limited {
		resetText = "limit reached · " + resetText
	}
	resetStyled := styleMuted.Render(resetText)
	if w.Limited {
		resetStyled = styleBad.Render(resetText)
	}
	barSpace := inner - lipgloss.Width(resetStyled) - 2
	var lines []string
	lines = append(lines, line1)
	if barSpace >= 12 {
		bar := renderProgressBar(w.RemainingPercent, barSpace, color)
		lines = append(lines, bar+"  "+resetStyled)
	} else {
		bar := renderProgressBar(w.RemainingPercent, max(8, inner), color)
		lines = append(lines, bar)
		lines = append(lines, resetStyled)
	}
	return lines
}

func renderProgressBar(remaining float64, width int, color string) string {
	p := progress.New(
		progress.WithWidth(max(4, width)),
		progress.WithSolidFill(color),
		progress.WithoutPercentage(),
		progress.WithFillCharacters('█', '░'),
	)
	p.EmptyColor = "#4B5563"
	return p.ViewAs(clampPercent(remaining) / 100)
}

func wrapPlain(s string, width int) []string {
	if width <= 4 {
		return []string{s}
	}
	words := strings.Fields(s)
	if len(words) == 0 {
		return []string{""}
	}
	var lines []string
	cur := ""
	for _, w := range words {
		if cur == "" {
			cur = w
			continue
		}
		if len([]rune(cur))+1+len([]rune(w)) <= width {
			cur += " " + w
		} else {
			lines = append(lines, cur)
			cur = w
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

func clipLines(s string, maxLines int) string {
	if maxLines <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	if maxLines == 1 {
		return lines[0]
	}
	clipped := append([]string(nil), lines[:maxLines-1]...)
	clipped = append(clipped, styleMuted.Render("… more content (enlarge terminal or press 1-4 to filter)"))
	return strings.Join(clipped, "\n")
}

func isTerminal(f *os.File) bool {
	if os.Getenv("TERM") == "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func runTUI(providers []string) error {
	p := tea.NewProgram(newTUIModel(providers), tea.WithAltScreen())
	_, err := p.Run()
	return err
}
