# usage-left

A tiny macOS CLI that shows what is left on your **ChatGPT**, **Claude**, **Fireworks Nexus Pro**, and **OpenCode Go** subscriptions, with the reset time for each limit.

All four providers expose **percentages of your plan allowance**, not absolute token counts. `usage-left` reports the remaining percentage and reset time; it never invents a token number. It also states clearly when a provider does not have a weekly or monthly window.

## Install

Prebuilt binaries for Apple Silicon and Intel Macs are in `dist/`.

```bash
git clone https://github.com/mallochio/usage-left.git
cd usage-left
./install.sh
```

`install.sh` copies the right binary to `~/.local/bin/usage-left` (override with `INSTALL_DIR=...`). Add `~/.local/bin` to your `PATH` if it is not already there.

Or build from source (Go 1.24+):

```bash
go build -trimpath -ldflags='-s -w' -o usage-left .
```

## Usage

```bash
usage-left                 # interactive TUI in a terminal
usage-left claude opencode # only selected providers
usage-left --plain         # plain text instead of the TUI
usage-left --json          # machine-readable output
usage-left --help
```

In a terminal, `usage-left` opens a Bubble Tea TUI with provider cards, coloured progress bars for remaining allowance, reset times, and a status header. Keys: `r` refresh, `tab` / `shift+tab` cycle provider filter, `1`-`4` filter to a provider, `a` / `0` / `esc` show all, `q` quit. Piped or non-terminal output falls back to plain text automatically.

Plain-text example:

```text
OpenCode Go (Go) · via ~/.local/share/opencode/opencode.db
  Weekly     70% left (30% used) · resets Mon Nov 23, 01:00 CET
  Monthly    50% left (50% used) · resets Tue Dec 1, 01:00 CET
  5-hour     70% left (30% used) · resets Sat Nov 21, 16:00 CET
```

## What each provider exposes

| Provider | Windows exposed | Amount | Credential source | Status |
| --- | --- | --- | --- | --- |
| **ChatGPT** | 5-hour + weekly; monthly only when the plan reports one (e.g. Free) | % of allowance; credit balance shown separately | `~/.codex/auth.json` (or `$CODEX_HOME/auth.json`), macOS Keychain `Codex Auth`; fallbacks: `codex app-server`, ChatGPT web session cookie | Works for what the API reports. Typical Plus/Pro plans have no monthly token window. |
| **Claude** | 5-hour + weekly, plus model-scoped weekly limits when present (e.g. Fable) | % of allowance | `~/.claude/.credentials.json` (or `$CLAUDE_CONFIG_DIR`), macOS Keychain `Claude Code-credentials`; fallbacks: claude.ai web session key, `claude -p "/usage"` text scraper | Works. Claude plans have no monthly token allowance. |
| **Fireworks Nexus Pro** | 5-hour rolling + monthly | % of included usage | macOS Keychain `FireworksAI` / `fireworks-api-key`, `FIREWORKS_NEXUS_KEY`, `~/.nexus/config.json`, or `nexus key export --stored-only` | Works for Pro/Team seats. No weekly window is exposed. Already scrapes the same private gateway endpoints as the Nexus desktop app. |
| **OpenCode Go** | 5-hour rolling + weekly + monthly | % of allowance | `OPENCODE_API_KEY`, `OPENCODE_AUTH_CONTENT`, OpenCode 2 SQLite DB `~/.local/share/opencode/opencode.db`, legacy `auth.json`, or OpenCode config; fallback: local OpenCode API | Works fully. |

## Setup per provider

### ChatGPT (Codex)

Sign in with the Codex CLI:

```bash
codex login
```

`usage-left` reads `~/.codex/auth.json` (or `$CODEX_HOME/auth.json`), or the macOS Keychain item `Codex Auth` when Codex is configured with `cli_auth_credentials_store = "keyring"` / `"auto"`. It calls the same endpoint Codex uses:

```text
GET https://chatgpt.com/backend-api/wham/usage
```

(with `Authorization: Bearer <access_token>` and `chatgpt-account-id`). If `chatgpt_base_url` is set in `~/.codex/config.toml`, that base is used with `/api/codex/usage`.

An API-key-only Codex login has no ChatGPT subscription allowance and is reported as such. If the token is rejected or expired, run `codex login` or use Codex to refresh its login; `usage-left` never rotates tokens.

### Claude

Sign in with Claude Code (`claude`, then `/login`). `usage-left` reads:

1. `$CLAUDE_CONFIG_DIR/.credentials.json` or `~/.claude/.credentials.json`
2. macOS Keychain item `Claude Code-credentials`

It calls the same endpoint Claude Code's `/usage` uses:

```text
GET https://api.anthropic.com/api/oauth/usage
Authorization: Bearer <accessToken>
anthropic-beta: oauth-2025-04-20
```

Both the legacy `five_hour` / `seven_day` shape and the newer `limits` array are parsed. `claude setup-token` credentials lack the `user:profile` scope and are reported as unusable for usage. `usage-left` never refreshes Claude's tokens, because rotating the refresh token would sign Claude Code out; if the login expired, run `claude`.

### Fireworks Nexus Pro

Sign in with the Nexus CLI or the Nexus desktop app:

```bash
nexus login
```

The key is read from the macOS Keychain item service `FireworksAI`, account `fireworks-api-key`. Overrides, in order:

- `FIREWORKS_NEXUS_KEY` or `FIREWORKS_NEXUS_API_KEY`
- a literal key or `{env:...}` reference in `~/.nexus/config.json`
- `nexus key export --stored-only` if `nexus` is on `PATH`

`usage-left` uses the Nexus account's gateway endpoints (the same ones the Nexus desktop app's Overview card reads):

```text
GET https://api.fireworks.ai/verifyApiKey
GET https://api.fireworks.ai/v1/accounts/{account}/nexusPlans?pageSize=10
GET https://api.fireworks.ai/v1/accounts/{account}/users/{user}/nexusPlanUsage
```

`nexusPlanUsage` returns `monthly` and `rollingWindow` (5-hour session) percentages and reset times. Nexus Pro/Team has no weekly window; Enterprise is usage-billed and has no included allowance to report. These Nexus endpoints are undocumented and may change. `NEXUS_GATEWAY_URL` can override the gateway base.

### OpenCode Go

Use `/connect` in OpenCode (choose OpenCode Go), or `opencode auth login`, or set `OPENCODE_API_KEY`. `usage-left` looks for the credential in:

1. `OPENCODE_API_KEY`
2. `OPENCODE_AUTH_CONTENT`
3. OpenCode config (`OPENCODE_CONFIG_CONTENT`, `OPENCODE_CONFIG`, or `~/.config/opencode/opencode.json`) under provider `opencode-go` / `opencode`
4. OpenCode 2 SQLite DB (`~/.local/share/opencode/opencode.db`, or `$XDG_DATA_HOME`, `OPENCODE_DB`), table `credential`
5. Legacy `~/.local/share/opencode/auth.json` (or `~/Library/Application Support/opencode/auth.json`)

It calls the documented usage endpoint:

```text
GET https://opencode.ai/inference/go/v1/usage
Authorization: Bearer <key or OAuth access token>
```

and falls back to `/zen/go/v1/usage` if needed. Console OAuth sign-ins send the workspace in `x-opencode-org-id`. OpenCode 2 stores live credentials in SQLite; when that store exists, the stale legacy `auth.json` is ignored, matching OpenCode's own behavior. The response has `rolling` (5-hour), `weekly`, and `monthly` meters.

## Fallback scrapers

When a primary source fails, `usage-left` tries ad hoc local scrapers before giving up. The `via ...` line in the output says which source answered.

- **ChatGPT**
  1. `codex app-server --stdio` JSON-RPC `account/rateLimits/read`, if `codex` is on `PATH`. This uses Codex's own login and refreshes its token the way Codex does.
  2. ChatGPT web session cookie: set `CHATGPT_SESSION_COOKIE` (or `CHATGPT_COOKIE`) to the full `Cookie:` header from a logged-in chatgpt.com request, or `CHATGPT_SESSION_TOKEN` to the bare `__Secure-next-auth.session-token` value, or `CHATGPT_ACCESS_TOKEN` to a bearer token. `usage-left` exchanges the cookie at `/api/auth/session` and calls `/backend-api/wham/usage`. Copy the `.0` / `.1` session-token shards and `oai-sc` if present; partial cookies will fail.
  3. Firecrawl scrape of `https://chatgpt.com/codex/settings/usage` (override with `CHATGPT_USAGE_URL`) when `FIRECRAWL_API_KEY` and a ChatGPT cookie are set. See below.
- **Claude**
  1. claude.ai web session key: set `CLAUDE_AI_SESSION_KEY` / `CLAUDE_WEB_SESSION_KEY` / `CLAUDE_SESSION_KEY`, or `CLAUDE_WEB_COOKIE` / `CLAUDE_SESSION_COOKIE` containing `sessionKey=...`. It calls `/api/organizations`, picks the org with the `chat` capability, then calls `/api/organizations/{id}/usage`. Claude.ai may answer a Cloudflare challenge to a plain HTTP client; if that happens, the CLI fallback is tried next.
  2. `claude -p "/usage" --output-format json` text scraper, if `claude` is on `PATH`. It parses the `Current session`, `Current week (all models)`, and per-model weekly lines. This is handled locally by Claude Code and spends no quota.
  3. Firecrawl scrape of `https://claude.ai/settings/usage` (override with `CLAUDE_USAGE_URL`) when `FIRECRAWL_API_KEY` and a Claude session cookie/key are set. See below.
- **OpenCode Go**
  - `opencode api GET /api/experimental/usage/limits`, if `opencode` is on `PATH`, reading the local OpenCode server's Go meters.
- **Fireworks Nexus Pro**
  - Already uses the same private gateway endpoints as the Nexus desktop app, so there is no additional web scraper. Key lookup falls back through env, Keychain, `~/.nexus/config.json`, and `nexus key export --stored-only`.

Web-session and CLI scrapers rely on undocumented or UI-level behavior and may break when the provider changes its app. The primary API/CLI paths are tried first.

### Firecrawl fallback

If `FIRECRAWL_API_KEY` is set, `usage-left` uses the official Firecrawl Go SDK as a last-resort scraper for the ChatGPT and Claude web usage pages when the direct web-session request fails (for example, on a Cloudflare challenge). It sends the page URL, the session cookie header, and a JSON schema asking Firecrawl to extract the usage windows; the result is validated and labelled `via Firecrawl scrape (...)` in the output.

**Privacy note:** Firecrawl receives the session cookie header for that scrape. Use a self-hosted Firecrawl by setting `FIRECRAWL_API_URL`, or leave `FIRECRAWL_API_KEY` unset to keep everything local. The direct local web-session API and CLI scrapers are always tried before Firecrawl. Firecrawl extraction is best effort and adds a note to the result when used.

## Credentials and safety

- Credentials are read in memory on every run; nothing is cached or written to disk.
- Tokens and API keys are never printed. Error messages contain only HTTP status and a short sanitized message.
- `usage-left` is read-only: it never redeems resets, changes plans, or refreshes/rotates OAuth tokens.
- On macOS, the first Keychain read may show a permission prompt because the item belongs to another app; choose **Allow**.
- A provider that cannot be read prints `unavailable: ...` with the setup step instead of showing guessed numbers.

## Tests

```bash
go test ./...
```

The tests use real response shapes from the providers' APIs and CLIs (Codex `wham/usage`, Codex app-server `account/rateLimits/read`, Claude legacy and `limits` payloads, Claude `/usage` text, Nexus `nexusPlanUsage`, OpenCode Go meters and local API) against mock HTTP servers, fake CLI binaries, and temporary credential files/SQLite databases. They also cover the Bubble Tea TUI model and Firecrawl fallback requests against a mock Firecrawl API. The live endpoints were also checked unauthenticated (all return 401 without a key); authenticated live calls require your own logins.
