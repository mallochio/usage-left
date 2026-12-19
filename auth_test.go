package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func installFakeKeychain(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := t.TempDir()
	// The fake logs how each call arrived. For "-i" it reads one command line
	// from stdin and lets the shell split it, which matches the real parser
	// for the quoting securityQuote produces as long as the secret has no $ or
	// backquote.
	script := `#!/bin/sh
store="$FAKE_KEYCHAIN_DIR"
if [ "$1" = "-i" ]; then
  echo interactive >> "$FAKE_KEYCHAIN_LOG"
  IFS= read -r line || exit 0
  eval "set -- $line"
else
  echo "$1" >> "$FAKE_KEYCHAIN_LOG"
fi
cmd="$1"; shift
service=""; account=""; password=""
while [ $# -gt 0 ]; do
  case "$1" in
    -s) service="$2"; shift 2;;
    -a) account="$2"; shift 2;;
    -w)
      if [ "$cmd" = "add-generic-password" ] && [ $# -ge 2 ]; then
        password="$2"; shift 2
      else
        shift
      fi
      ;;
    *) shift;;
  esac
done
key="$service--$account"
case "$cmd" in
  add-generic-password)
    /bin/mkdir -p "$store"
    printf '%s' "$password" > "$store/$key"
    ;;
  find-generic-password)
    if [ -f "$store/$key" ]; then /bin/cat "$store/$key"; else echo "could not be found" >&2; exit 44; fi
    ;;
  delete-generic-password)
    if [ -f "$store/$key" ]; then /bin/rm "$store/$key"; else echo "could not be found" >&2; exit 44; fi
    ;;
esac
`
	path := filepath.Join(bin, "security")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_KEYCHAIN_DIR", dir)
	t.Setenv("FAKE_KEYCHAIN_LOG", filepath.Join(bin, "calls.log"))
	t.Setenv("PATH", bin)
	return dir
}

// takeFakeKeychainCalls returns how the fake was called since the last take:
// "interactive" for `security -i`, otherwise the subcommand.
func takeFakeKeychainCalls(t *testing.T) []string {
	t.Helper()
	path := os.Getenv("FAKE_KEYCHAIN_LOG")
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(data))
}

func fakeKeychainWrite(t *testing.T, account, value string) {
	t.Helper()
	dir := os.Getenv("FAKE_KEYCHAIN_DIR")
	if dir == "" {
		t.Fatal("fake keychain not installed")
	}
	if err := os.WriteFile(filepath.Join(dir, keychainService+"--"+account), []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func withStdin(t *testing.T, input string, fn func()) {
	t.Helper()
	tmp := t.TempDir()
	path := filepath.Join(tmp, "stdin")
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = f
	defer func() {
		os.Stdin = old
		_ = f.Close()
	}()
	fn()
}

func TestLoginStoresInKeychainAndLogoutRemoves(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	installFakeKeychain(t)
	ctx := context.Background()

	withStdin(t, "__Secure-next-auth.session-token.0=abc; __Secure-next-auth.session-token.1=def\n", func() {
		if code := runLogin(ctx, []string{"chatgpt"}); code != 0 {
			t.Fatalf("runLogin code = %d", code)
		}
	})
	if got := keychainStored(ctx, keychainChatGPT); got != "__Secure-next-auth.session-token.0=abc; __Secure-next-auth.session-token.1=def" {
		t.Fatalf("stored chatgpt = %q", got)
	}

	cookie, access, source := resolveChatGPTWebAuth()
	if cookie == "" || access != "" || !strings.Contains(source, "usage-left/chatgpt-web") {
		t.Fatalf("resolveChatGPTWebAuth = %q/%q/%q", cookie, access, source)
	}

	if code := runLogout(ctx, []string{"chatgpt"}); code != 0 {
		t.Fatalf("runLogout code = %d", code)
	}
	if got := keychainStored(ctx, keychainChatGPT); got != "" {
		t.Fatalf("chatgpt credential not removed: %q", got)
	}
	_ = home
}

func TestLoginFireworksAndOpenCodeLoadersUseKeychain(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	installFakeKeychain(t)
	ctx := context.Background()

	withStdin(t, "fw_from_login\n", func() {
		if code := runLogin(ctx, []string{"fireworks"}); code != 0 {
			t.Fatalf("runLogin fireworks code = %d", code)
		}
	})
	creds, err := loadFireworksCredentials(ctx)
	if err != nil {
		t.Fatalf("loadFireworksCredentials failed: %v", err)
	}
	if creds.Key != "fw_from_login" || creds.Source != "macOS Keychain (usage-left/fireworks-nexus-key)" {
		t.Fatalf("creds = %+v", creds)
	}

	if err := storeProviderSecret(ctx, "opencode", "oc_sk_from_login"); err != nil {
		t.Fatalf("storeProviderSecret failed: %v", err)
	}
	candidates, _, _, err := collectOpenCodeCandidates(ctx)
	if err != nil {
		t.Fatalf("collectOpenCodeCandidates failed: %v", err)
	}
	if len(candidates) == 0 || candidates[0].Token != "oc_sk_from_login" {
		t.Fatalf("candidates = %+v", candidates)
	}
	if !strings.Contains(candidates[0].Source, "usage-left/opencode-api-key") {
		t.Fatalf("candidate source = %q", candidates[0].Source)
	}

	if err := storeProviderSecret(ctx, "claude", "Cookie: foo=bar; sessionKey=sk-ant-web"); err != nil {
		t.Fatalf("storeProviderSecret claude failed: %v", err)
	}
	key, source := resolveClaudeSessionKey()
	if key != "sk-ant-web" || !strings.Contains(source, "usage-left/claude-web-session") {
		t.Fatalf("claude session = %q/%q", key, source)
	}
}

func TestLoginPipedAccessTokenAndEmptySecret(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	installFakeKeychain(t)
	ctx := context.Background()
	withStdin(t, "eyJhbGciOiJub25lIn0.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2ln", func() {
		if code := runLogin(ctx, []string{"chatgpt"}); code != 0 {
			t.Fatalf("runLogin access token code = %d", code)
		}
	})
	token := strings.Join([]string{
		"eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
		"eyJzdWIiOiJ1c2VyLTEyMyIsImV4cCI6NDEwMjQ0NDgwMH0",
		"c2lnbmF0dXJlLXZhbHVl",
	}, ".")
	fakeKeychainWrite(t, keychainChatGPT, token)
	cookie, access, source := resolveChatGPTWebAuth()
	if access != token || cookie != "" || !strings.Contains(source, "usage-left/chatgpt-web") {
		t.Fatalf("access token resolve = %q/%q/%q", cookie, access, source)
	}

	withStdin(t, "\n", func() {
		if code := runLogin(ctx, []string{"fireworks"}); code == 0 {
			t.Fatal("empty secret should fail")
		}
	})
}

func TestEnableDisableProviders(t *testing.T) {
	setCleanEnv(t)
	home := setHome(t)
	xdg := filepath.Join(home, ".config")
	t.Setenv("XDG_CONFIG_HOME", xdg)

	if code := runEnableDisable([]string{"fireworks", "opencode"}, false); code != 0 {
		t.Fatalf("disable code = %d", code)
	}
	enabled := enabledProviders()
	if strings.Join(enabled, ",") != "chatgpt,claude" {
		t.Fatalf("enabled = %v", enabled)
	}
	path := configPath()
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("config file mode: %v %v", fi, err)
	}

	// Explicit runs still include disabled providers; only the default run skips them.
	// (Exercised via enabledProviders here and main's explicit path.)
	if code := runEnableDisable([]string{"fireworks"}, true); code != 0 {
		t.Fatalf("enable code = %d", code)
	}
	enabled = enabledProviders()
	if strings.Join(enabled, ",") != "chatgpt,claude,fireworks" {
		t.Fatalf("enabled after enable = %v", enabled)
	}

	if code := runEnableDisable([]string{"all"}, true); code != 0 {
		t.Fatalf("enable all code = %d", code)
	}
	if got := enabledProviders(); len(got) != 4 {
		t.Fatalf("enabled all = %v", got)
	}

	if code := runEnableDisable([]string{"all"}, false); code == 0 {
		t.Fatal("disable all should be rejected")
	}

	var out bytes.Buffer
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := runProviders(nil)
	os.Stdout = oldStdout
	_ = w.Close()
	if _, err := io.ReadAll(r); err != nil {
		t.Fatal(err)
	}
	_ = out
	if code != 0 {
		t.Fatalf("runProviders code = %d", code)
	}
}

func TestLoginHelpAndUnknownProvider(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	if code := runLogin(context.Background(), nil); code != 0 {
		t.Fatalf("login help code = %d", code)
	}
	if code := runLogin(context.Background(), []string{"bogus"}); code != 2 {
		t.Fatalf("unknown provider code = %d", code)
	}
}

// securityInteractiveSplit mirrors split_line in Apple's SecurityTool
// (SecurityTool/macOS/security.c), the parser `security -i` applies to each
// input line: a backslash escapes the next byte in bare and quoted arguments
// alike, whichever quote character opened the argument.
func securityInteractiveSplit(line string) []string {
	const (
		skipWS = iota
		readArg
		readArgEscaped
		quotedArg
		quotedArgEscaped
	)
	isSpace := func(c byte) bool { return c == ' ' || (c >= '\t' && c <= '\r') }
	var args []string
	var cur []byte
	var quote byte
	state := skipWS
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch state {
		case skipWS:
			if isSpace(c) {
				continue
			}
			cur = cur[:0]
			if c == '"' || c == '\'' {
				quote = c
				state = quotedArg
				continue
			}
			state = readArg
			fallthrough
		case readArg:
			switch {
			case c == '\\':
				state = readArgEscaped
			case isSpace(c):
				args = append(args, string(cur))
				state = skipWS
			default:
				cur = append(cur, c)
			}
		case quotedArg:
			switch c {
			case '\\':
				state = quotedArgEscaped
			case quote:
				args = append(args, string(cur))
				state = skipWS
			default:
				cur = append(cur, c)
			}
		case readArgEscaped:
			cur = append(cur, c)
			state = readArg
		case quotedArgEscaped:
			cur = append(cur, c)
			state = quotedArg
		}
	}
	if state != skipWS {
		args = append(args, string(cur))
	}
	return args
}

func TestSecurityQuoteSurvivesInteractiveParser(t *testing.T) {
	secrets := []string{
		"fw_plainkey",
		"a=b; c=d e",
		`it's "quoted"`,
		`back\slash`,
		`trailing\`,
		`both ' and \ and "`,
	}
	for _, secret := range secrets {
		args := securityInteractiveSplit(strings.TrimSuffix(securityAddLine(keychainChatGPT, secret), "\n"))
		if len(args) != 8 {
			t.Errorf("secret %q: parsed %d arguments, want 8: %q", secret, len(args), args)
			continue
		}
		if got := args[7]; got != secret {
			t.Errorf("secret %q would be stored as %q", secret, got)
		}
	}
}

func forceSecurityInteractive(t *testing.T) {
	t.Helper()
	old := securityInteractive
	securityInteractive = true
	t.Cleanup(func() { securityInteractive = old })
}

func TestKeychainStoreKeepsLongSecretsOffTheInteractiveLine(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	installFakeKeychain(t)
	forceSecurityInteractive(t)
	ctx := context.Background()

	// The longest secret whose line `security -i` still reads as one command.
	fits := strings.Repeat("a", securityMaxLine-len(securityAddLine(keychainChatGPT, "")))
	for _, tc := range []struct {
		name, secret, want string
	}{
		{"quoted", `it's "quoted" back\slash`, "interactive"},
		{"fits the line", fits, "interactive"},
		{"one byte over", fits + "a", "add-generic-password"},
		{"sharded cookie", "__Secure-next-auth.session-token.0=" + strings.Repeat("b", 5000), "add-generic-password"},
	} {
		takeFakeKeychainCalls(t)
		if err := keychainStore(ctx, keychainChatGPT, tc.secret); err != nil {
			t.Fatalf("%s: keychainStore failed: %v", tc.name, err)
		}
		if calls := takeFakeKeychainCalls(t); len(calls) != 1 || calls[0] != tc.want {
			t.Errorf("%s: security calls = %q, want one %q", tc.name, calls, tc.want)
		}
		if got := keychainStored(ctx, keychainChatGPT); got != tc.secret {
			t.Errorf("%s: stored %d bytes, want the %d-byte secret unchanged", tc.name, len(got), len(tc.secret))
		}
	}
}

func TestLoginRefusesSecretsThatSecurityWouldSplit(t *testing.T) {
	setCleanEnv(t)
	setHome(t)
	installFakeKeychain(t)
	forceSecurityInteractive(t)
	ctx := context.Background()

	for _, input := range []string{"fw_first\ndelete-keychain\n", "fw_first\rsecond", "fw_first\x00second"} {
		takeFakeKeychainCalls(t)
		withStdin(t, input, func() {
			if code := runLogin(ctx, []string{"fireworks"}); code == 0 {
				t.Errorf("login with %q should fail", input)
			}
		})
		if calls := takeFakeKeychainCalls(t); len(calls) != 0 {
			t.Errorf("login with %q reached security: %q", input, calls)
		}
		if got := keychainStored(ctx, keychainFireworks); got != "" {
			t.Errorf("login with %q stored %q", input, got)
		}
	}
}
