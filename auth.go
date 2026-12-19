package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	xterm "github.com/charmbracelet/x/term"
)

const keychainService = "usage-left"

const (
	keychainChatGPT   = "chatgpt-web"
	keychainClaude    = "claude-web-session"
	keychainFireworks = "fireworks-nexus-key"
	keychainOpenCode  = "opencode-api-key"
)

var cookiePrefixRe = regexp.MustCompile(`(?i)^cookie:\s*`)

// ---------- Keychain storage ----------

// securityQuote quotes one argument for a `security -i` input line. That
// parser treats a backslash as an escape inside single and double quotes
// alike, so backslashes are always escaped.
func securityQuote(v string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v)
	return `"` + escaped + `"`
}

func securityCombined(ctx context.Context, args []string, stdin string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "security", args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	err := cmd.Run()
	return out.String(), err
}

// securityMaxLine is the longest input line `security -i` runs as one command.
// Its line buffer holds 4096 bytes, and it runs whatever is left of a longer
// line as further commands (readline.c in Apple's SecurityTool).
const securityMaxLine = 4095

// securityInteractive says whether to try `security -i` first. Tests set it.
var securityInteractive = runtime.GOOS == "darwin"

// securityAddLine is the `security -i` input line that stores secret.
func securityAddLine(account, secret string) string {
	return fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n",
		securityQuote(keychainService), securityQuote(account), securityQuote(secret))
}

func keychainStore(ctx context.Context, account, secret string) error {
	// `security -i` runs every input line as a command and stops reading an
	// argument at a NUL byte, so such a secret must never reach it.
	if strings.ContainsAny(secret, "\r\n\x00") {
		return errors.New("the credential contains a line break or NUL byte; nothing was stored. Paste it as a single line")
	}
	if _, err := exec.LookPath("security"); err != nil {
		return errors.New("macOS Keychain (`security`) is not available on this system; use environment variables instead")
	}
	if securityInteractive {
		// Interactive mode keeps the secret out of `ps` output, but only for a
		// line that fits its buffer. A longer secret, such as a ChatGPT cookie
		// with sharded session tokens, is passed as an argument below.
		if line := securityAddLine(account, secret); len(line) <= securityMaxLine {
			if _, err := securityCombined(ctx, []string{"-i"}, line); err == nil {
				return nil
			}
		}
	}
	out, err := securityCombined(ctx, []string{
		"add-generic-password", "-U",
		"-s", keychainService,
		"-a", account,
		"-w", secret,
	}, "")
	if err != nil {
		detail := strings.TrimSpace(out)
		if detail != "" {
			detail = ": " + truncateString(detail, 200)
		}
		return fmt.Errorf("could not store the credential in macOS Keychain%s", detail)
	}
	return nil
}

func keychainRemove(ctx context.Context, account string) (bool, error) {
	if _, err := exec.LookPath("security"); err != nil {
		return false, errors.New("macOS Keychain (`security`) is not available on this system")
	}
	out, err := securityCombined(ctx, []string{
		"delete-generic-password",
		"-s", keychainService,
		"-a", account,
	}, "")
	if err != nil {
		lower := strings.ToLower(out)
		if strings.Contains(lower, "could not be found") || strings.Contains(lower, "the specified item could not be found") {
			return false, nil
		}
		return false, fmt.Errorf("could not remove the Keychain item: %s", truncateString(strings.TrimSpace(out), 200))
	}
	return true, nil
}

func keychainStored(ctx context.Context, account string) string {
	return keychainPassword(ctx, keychainService, account)
}

// ---------- login/logout ----------

type providerLogin struct {
	account string
	prompt  string
}

var providerLogins = map[string]providerLogin{
	"chatgpt":   {account: keychainChatGPT, prompt: "Paste the ChatGPT Cookie header (or __Secure-next-auth.session-token value): "},
	"claude":    {account: keychainClaude, prompt: "Paste the claude.ai sessionKey or Cookie header (optional web fallback): "},
	"fireworks": {account: keychainFireworks, prompt: "Paste the Fireworks Nexus API key (fw_...): "},
	"opencode":  {account: keychainOpenCode, prompt: "Paste the OpenCode personal API key (oc_sk_...): "},
}

func readSecret(prompt string) (string, error) {
	if xterm.IsTerminal(os.Stdin.Fd()) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := xterm.ReadPassword(os.Stdin.Fd())
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func storeProviderSecret(ctx context.Context, id, secret string) error {
	login, ok := providerLogins[id]
	if !ok {
		return fmt.Errorf("unknown provider: %s", id)
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return errors.New("the credential is empty; nothing was stored")
	}
	if id == "chatgpt" {
		secret = cookiePrefixRe.ReplaceAllString(secret, "")
	}
	return keychainStore(ctx, login.account, secret)
}

func loginHelp() string {
	return `usage-left login — store a provider credential in the macOS Keychain

Usage:
  usage-left login <provider>

Providers and where the credential comes from:
  chatgpt    Sign in at https://chatgpt.com, open DevTools → Network, copy the
             Cookie request header (or the __Secure-next-auth.session-token
             cookie value, including .0/.1 shards), and paste it.
  claude     Optional: the claude.ai sessionKey or Cookie header, used only by
             the web fallback. Your Claude Code login is used first automatically.
  fireworks  Create an API key at https://nexus.fireworks.ai/settings/api-keys
             (Settings → API Keys → Create API key) and paste the fw_... key.
  opencode   Create a personal API key at https://opencode.ai/console
             (Account → Personal API keys → Add API key) and paste oc_sk_....

The value is read with the input hidden (or from stdin when piped) and stored
under Keychain service "usage-left". Remove it later with
` + "`usage-left logout <provider>`" + `.
`
}

func runLogin(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(loginHelp())
		return 0
	}
	id, ok := canonicalProvider(args[0])
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown provider: %s\n\n%s", args[0], loginHelp())
		return 2
	}
	login, ok := providerLogins[id]
	if !ok {
		fmt.Fprintf(os.Stderr, "login is not needed for %s\n", id)
		return 2
	}
	secret, err := readSecret(login.prompt)
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not read the credential: %v\n", err)
		return 1
	}
	if err := storeProviderSecret(ctx, id, secret); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	fmt.Printf("Stored the %s credential in macOS Keychain (service %q, account %q).\nRun `usage-left logout %s` to remove it.\n",
		providerDisplayName(id), keychainService, login.account, id)
	return 0
}

func runLogout(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: usage-left logout <provider>")
		return 2
	}
	code := 0
	for _, arg := range args {
		id, ok := canonicalProvider(arg)
		if !ok {
			fmt.Fprintf(os.Stderr, "unknown provider: %s\n", arg)
			code = 2
			continue
		}
		login, ok := providerLogins[id]
		if !ok {
			fmt.Printf("No stored credential for %s.\n", providerDisplayName(id))
			continue
		}
		removed, err := keychainRemove(ctx, login.account)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			code = 1
			continue
		}
		if removed {
			fmt.Printf("Removed the stored %s credential from macOS Keychain.\n", providerDisplayName(id))
		} else {
			fmt.Printf("No stored %s credential found.\n", providerDisplayName(id))
		}
	}
	return code
}

// ---------- enabled/disabled providers ----------

type providerConfig struct {
	Disabled []string `json:"disabled,omitempty"`
}

func configPath() string {
	base := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if base == "" || !filepath.IsAbs(base) {
		base = filepath.Join(homeDir(), ".config")
	}
	return filepath.Join(base, "usage-left", "config.json")
}

func loadProviderConfig() providerConfig {
	var cfg providerConfig
	data, err := readFileLimited(configPath(), 64*1024)
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(data, &cfg)
	return cfg
}

func saveProviderConfig(cfg providerConfig) error {
	path := configPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func defaultProviderOrder() []string {
	return []string{"chatgpt", "claude", "fireworks", "opencode"}
}

func enabledProviders() []string {
	cfg := loadProviderConfig()
	disabled := map[string]bool{}
	for _, id := range cfg.Disabled {
		disabled[id] = true
	}
	var out []string
	for _, id := range defaultProviderOrder() {
		if !disabled[id] {
			out = append(out, id)
		}
	}
	return out
}

func setProvidersEnabled(ids []string, enabled bool) error {
	cfg := loadProviderConfig()
	set := map[string]bool{}
	for _, id := range cfg.Disabled {
		set[id] = true
	}
	for _, id := range ids {
		if enabled {
			delete(set, id)
		} else {
			set[id] = true
		}
	}
	cfg.Disabled = cfg.Disabled[:0]
	for _, id := range defaultProviderOrder() {
		if set[id] {
			cfg.Disabled = append(cfg.Disabled, id)
		}
	}
	return saveProviderConfig(cfg)
}

func runEnableDisable(args []string, enable bool) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "usage: usage-left %s <provider> [provider ...]\n", map[bool]string{true: "enable", false: "disable"}[enable])
		return 2
	}
	var ids []string
	for _, arg := range args {
		if strings.EqualFold(arg, "all") {
			if enable {
				ids = append(ids, defaultProviderOrder()...)
				continue
			}
			fmt.Fprintln(os.Stderr, "disabling every provider leaves nothing to check; disable them one by one")
			return 2
		}
		id, ok := canonicalProvider(arg)
		if !ok {
			fmt.Fprintf(os.Stderr, "unknown provider: %s\n", arg)
			return 2
		}
		ids = append(ids, id)
	}
	if err := setProvidersEnabled(ids, enable); err != nil {
		fmt.Fprintf(os.Stderr, "could not save the provider list: %v\n", err)
		return 1
	}
	verb := "Disabled"
	if enable {
		verb = "Enabled"
	}
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		names = append(names, providerDisplayName(id))
	}
	fmt.Printf("%s: %s.\n", verb, strings.Join(names, ", "))
	if !enable {
		fmt.Println("`usage-left` will skip disabled providers unless you name them explicitly. Re-enable with `usage-left enable <provider>`.")
	}
	return 0
}

func runProviders(args []string) int {
	jsonOut := false
	for _, a := range args {
		switch a {
		case "--json":
			jsonOut = true
		case "-h", "--help":
			fmt.Println("usage: usage-left providers [--json]")
			return 0
		default:
			fmt.Fprintf(os.Stderr, "unknown option: %s\nusage: usage-left providers [--json]\n", a)
			return 2
		}
	}
	cfg := loadProviderConfig()
	disabled := map[string]bool{}
	for _, id := range cfg.Disabled {
		disabled[id] = true
	}
	if jsonOut {
		type row struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		}
		rows := make([]row, 0, 4)
		for _, id := range defaultProviderOrder() {
			rows = append(rows, row{ID: id, Name: providerDisplayName(id), Enabled: !disabled[id]})
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"providers": rows}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	fmt.Println("Providers (default run):")
	for _, id := range defaultProviderOrder() {
		status := "enabled"
		if disabled[id] {
			status = "disabled"
		}
		fmt.Printf("  %-10s %s\n", id, status)
	}
	fmt.Println("\nToggle with `usage-left enable|disable <provider>`; disabled providers still run when named explicitly.")
	return 0
}
