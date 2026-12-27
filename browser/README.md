# Browser MCP Server

A Model Context Protocol (MCP) server for browser automation, built in Go. This server enables AI agents to control a web browser through a standardized protocol.

## Features

- **Full browser control** via Chrome DevTools Protocol (CDP)
- **MCP 2026-07-28** over stateless Streamable HTTP, with legacy SSE and STDIO compatibility
- **Browser automation tools** for navigation, interaction, and content extraction
- **Self-hosted** with Docker support
- **Bundled browser** with a choice of Lightpanda or headless Chromium

## Architecture

```
┌─────────────────────────┐
│   AI Client (Claude)    │
└────────────┬────────────┘
             │ MCP (SSE/HTTP)
             ▼
┌─────────────────────────────────┐
│   Browser MCP Server (Go)       │
│   ├── MCP Tools                 │
│   └── CDP Client                │
└────────────┬────────────────────┘
             │ Chrome DevTools Protocol
             ▼
┌─────────────────────────────────┐
│   Lightpanda / Chrome / Chromium│
│   (Headless Browser)            │
└─────────────────────────────────┘
```

## MCP Tools

| Tool | Description |
|------|-------------|
| `browser_navigate` | Navigate to a URL |
| `browser_go_back` | Navigate back in history |
| `browser_go_forward` | Navigate forward in history |
| `browser_reload` | Reload the current page |
| `browser_get_page_info` | Get current page URL and title |
| `browser_click` | Click on an element |
| `browser_fill` | Fill a form field with text |
| `browser_select_option` | Select an option from a dropdown |
| `browser_get_text` | Extract text content from an element |
| `browser_get_html` | Extract HTML content |
| `browser_get_attribute` | Get an attribute value from an element |
| `browser_screenshot` | Take a screenshot (inline image or buffered reference with `buffer_options`) |
| `browser_scroll` | Scroll the page or element |
| `browser_evaluate` | Execute JavaScript in the page |
| `browser_wait_for_selector` | Wait for an element to appear/disappear |
| `browser_snapshot` | Capture semantic refs (`@e1`, `@e2`, ...) for interactive elements |
| `browser_find` | Find semantic elements from the current snapshot |
| `browser_procedure` | Record or replay a parameterized journey in an ordinary session |
| `browser_status` | Get browser and snapshot status |
| `browser_reconnect` | Reconnect to browser CDP endpoint |

Tools accept a `session_key` argument. It is required for `browser_procedure`. Calls with the same `session_key` stay sticky on the same pooled browser instance and share snapshot refs.

### Recovering a target and observing an action

Use `browser_find` with `format: "json"` to get a structured diagnostic for
`no_match` or `ambiguous` before result limiting. Up to three suggestions give
the role, accessible name and current ref. Verify the intended target before
acting. Suggestions never cause a click or change the set of matches.

Set `feedback: true` on `browser_click`, `browser_fill`, `browser_select_option`
or `browser_press_key` to compare with the session's last snapshot (or a new
baseline if absent). Without this flag the action response stays unchanged.
The optional `feedback` contains a status (`changed`, `unchanged`, `partial`
or `unavailable`), a URL change flag, up to eight added and eight removed
role/name pairs, and counts of console/network errors observed via CDP during
the operation. Zero counts and false flags are omitted. Only added targets
carry fresh refs. Discard previous refs after requesting feedback. Take a new
snapshot when you need the full page or when observation failed.

This is a short observation window. Unrelated page activity can appear in the
diff and late updates may be missed. A diff cannot establish that a business
operation succeeded. Check its postcondition separately and avoid retrying a
write because feedback was unavailable. Accessible labels may contain page data.

### Returning from a panel

Some applications replace the current URL when they open a side panel.
History back can therefore leave the list. When a click with `feedback: true`
returns `feedback.can_restore_view: true`, call `browser_go_back` with
`{"restore_view":true}` and the same session key to load the previous URL.
Success confirms the URL only. Verify that the expected list has rendered
before continuing. This reload can
discard unsaved edits. It adds a navigation and does not restore scroll position.

The option applies only to a query change on the same HTTP(S) origin and path
in an ordinary session. It expires on a new snapshot or navigation, checks
the current URL, and can be used once. A failed restore never navigates back
through history. Omitting `restore_view` retains normal history behavior.

Viewport PNGs use fast encoding. Captures can take up to the longer of the
operation and navigation timeouts, limited by the caller's deadline.

### Recording and replaying a checked procedure

`browser_procedure` executes a caller-supplied sequence in one call. Both
`record` and `replay` **perform the actions**. Start on the intended page in
an ordinary session. Held profiles are excluded. Recording does not watch
unrelated calls or retain a history. For example, take a snapshot, verify that
`@e12` names the desired link, and call the tool with these arguments.

```json
{
  "session_key": "demo",
  "mode": "record",
  "ref": "@e12",
  "procedure": {
    "steps": [
      {"action":"click","target":"company"},
      {"action":"assert_url","expected":"path"},
      {"action":"assert_text","expected":"title"}
    ]
  },
  "params": {"company":"Acme","path":"/companies/17","title":"Acme"}
}
```

On success save just the returned `procedure` object. It contains the observed
HTTP(S) origin, version 1, semantic roles and parameter names. The server
does not persist it. Return to the list and send that object with
`mode: "replay"`, an explicit `session_key`, new `params` and no `ref`.
For example, use `{"company":"Globex","path":"/companies/42","title":"Globex"}`.
Replay resolves targets afresh without calling a model. Review the procedure
and parameter values before authorizing a replay. Use ordinary data only.
Never supply secrets as parameter names, values or labels.

* Use 2–12 steps, starting with an action and ending with an assertion.
  `click` accepts a button or link. `fill` takes `target` and `value` parameter
  names and replaces a text, search or combo box value. Each target must
  match a unique case-sensitive substring of an accessible name within the
  allowed roles. Missing and ambiguous targets stop the run. With a truncated snapshot,
  a visible candidate must also pass a document-wide uniqueness check.
  Supply the full accessible name for an exact check, especially when an
  enclosing card includes the same text.
* `assert_text` checks body text. `assert_url` looks for a substring in the
  percent-decoded path, query or fragment. Use a distinguishing marker.
  Assertions wait up to four seconds each within a 15-second execution budget.
* Actions invalidate previously published snapshot refs. A failure identifies
  the stopping step. Earlier effects remain and actions are never automatically
  repeated by the runner. Verify state before retrying. Origin checks stop
  further execution after a redirect. They cannot prevent a click from leaving
  the site. No navigation, arbitrary scripts, credentials or uploads are part
  of the procedure format.

## Held sessions (instance-side session of a web entity)

Three tools keep the session of **one person on one entity** inside the instance (AGENT-1971, lot A):
`browser_profile_open`, `browser_profile_status`, `browser_profile_close`.

- **Isolation.** One dedicated browser context per `(person_ref, entity_ref)`; the opaque `profile_ref`
  is derived from the pair and is the `session_key` of every later `browser_*` call. No cookie or storage is
  shared across two profiles. A profile key never falls back to the shared browser: if the browser cannot
  give a dedicated context, the call fails.
- **Routes** (named in the receipt): `restored_session` (sealed state restored), `vault_credentials`
  (password site: the service reads the credential named by `credential_ref` and types it; the model never
  sees it; a credential carries its own origin and is only typed on it), `open_tab_only` (no route: only an open tab can serve the entity).
- **State**: `connected`, `reconnection_required` (the provider asked again for a proof; the stale state is
  purged; one automatic login per `BROWSER_PROFILE_LOGIN_COOLDOWN`, no lockout loop), `open_tab_only`.
- **Lifetime.** Eviction of an idle profile saves the session and closes its context; the next call restores
  it from the sealed store. Retention is bounded by `BROWSER_PROFILE_MAX_AGE` (default 168h) and shown as
  `expires_at`; refreshing cookies never extends it.
- **Out of scope, on purpose.** No assisted login in the instance browser, no export of the person's own
  browser cookies, no storage of a second-factor seed or backup codes, no CAPTCHA solving, no device or
  address impersonation. A site that needs SSO or a second factor stays on the person's own browser.
- **Sealed store.** `BROWSER_PROFILE_STATE_DIR` and `BROWSER_PROFILE_STATE_KEY_FILE` (32 bytes, raw, hex or
  base64) enable AES-256-GCM files, mode 0600, bound to their profile. Without them the tools answer
  `profile_vault_unavailable`; there is no clear-text fallback. The credential and state provider is the
  `profile.Store` interface: wiring the instance vault (`vault_use_v1`) is a later provider.
- **Known limit (lot A).** Only cookies are sealed: a site that keeps its session token only in
  `localStorage` ends in `reconnection_required` after an eviction.
- **Trusted caller context (who the profile belongs to).** `person_ref` and `entity_ref` are never tool
  arguments (an argument comes from the model; supplying them is refused). The calling server
  binds them, with the entity's own origin, in a signed token (HMAC-SHA256, `browser-profile/v2`): person,
  entity, `origin`, declared identity-provider origins, `profile_ref`, a `scope` (`control` for open, status and
  close, bound to one tool and one unique operation; `use` for any `browser_*` call with a `profile:` session_key),
  a key identifier and an expiry (at most 5 minutes ahead; the calling server issues one minute). The token travels
  in the `X-Maurice-Profile-Context` header on the HTTP `/mcp` endpoint and in the `_meta` of the tools/call
  (`agentmaurice.profile_context/v1`) on every transport: stdio, the sidecar's MQTT relay, SSE. When both are
  present they must be the same token. Without a valid context every profile tool, and every `browser_*` call
  using a `profile:` session_key, is refused (fail closed); a profile that is not the verified identity's own is
  refused. Person and entity identifiers must be canonical (`[A-Za-z0-9._:@-]`, no space, no trimming): `alice`
  and `alice ` are never two spellings of one identity.
- **Origin bound by the caller.** `check_url` and `login_url` of `browser_profile_open` must be on the origin in
  the context, and `allowed_origins` can only name identity providers the context declares
  (`profile_origin_forbidden`); the model cannot point a held session at another site.
- **Control authority (Claim, Begin, Confirm).** Open, status and close run through the calling server's authority
  (`BROWSER_PROFILE_AUTHORITY_URL`, bearer in `BROWSER_PROFILE_AUTHORITY_KEY_FILE`, mode 0600): the context is the
  grant; the authority claims the operation once, dispatches it once, and takes the confirmation of its outcome.
  A replayed context, a binding revoked or moved since the context was signed, or an authority that is absent is
  refused (`profile_authority_refused`, `profile_authority_unavailable`).
- **Key rotation.** `BROWSER_PROFILE_CONTEXT_KEY_FILE` holds `kid=secret` lines (mode 0600, at least 32 bytes
  each, at most 8). It is re-read when it changes. Rotate by adding the new key as the calling server's first line,
  wait for the longest context lifetime (5 minutes), then remove the old line: no restart.
- **Never in a log, receipt, error or test fixture:** passwords, cookies, session state.

## External Pool Orchestrator

Use the dedicated `pool-manager` process when you want orchestration outside the sidecar/container.

### Start pool-manager

```bash
BROWSER_POOL_MANAGER_ENABLE_DEFAULT_POOL=true \
BROWSER_POOL_MANAGER_DEFAULT_PROVIDER=static \
BROWSER_POOL_MANAGER_ENDPOINTS="ws://lightpanda-1:9222,ws://lightpanda-2:9222" \
BROWSER_POOL_MANAGER_ADDRESS=":8090" \
go run ./cmd/pool-manager
```

Optional hardening:

- `BROWSER_POOL_MANAGER_AUTH_TOKEN`
- `BROWSER_POOL_MANAGER_MAX_SESSIONS_PER_INSTANCE`
- `BROWSER_POOL_MANAGER_SESSION_IDLE_TTL`
- `BROWSER_POOL_MANAGER_SELECTION_POLICY`

Pool manager HTTP API:

- `POST /v1/pools/reconcile`
- `POST /v1/pools/{pool_id}/allocate-session`
- `POST /v1/pools/{pool_id}/release-session`
- `GET /v1/pools/{pool_id}/status`
- `DELETE /v1/pools/{pool_id}`

### Point browser-mcp to the orchestrator

```bash
BROWSER_BROWSER_POOL_MODE=external \
BROWSER_BROWSER_POOL_MANAGER_URL=http://pool-manager:8090 \
BROWSER_BROWSER_POOL_ID=default \
BROWSER_BROWSER_POOL_MANAGER_TOKEN=... \
go run ./cmd/browser
```

## Quick Start

### Prerequisites

- Go 1.24+
- Docker (optional, for containerized deployment)
- A CDP-compatible browser (Lightpanda, Chrome, Chromium)

### Local Development

1. Clone the repository:
```bash
cd mcp/browser
```

2. Install dependencies:
```bash
go mod download
```

3. Start a browser with CDP enabled:
```bash
# Option 1: Chrome/Chromium
google-chrome --remote-debugging-port=9222 --headless

# Option 2: Lightpanda (if installed)
lightpanda serve --host 127.0.0.1 --port 9222
```

4. Run the server:
```bash
go run ./cmd/browser
```

### Docker deployment

Select the engine by image tag. Each Linux amd64 image includes its own browser.
Use Lightpanda for lightweight automation and Chromium for pages that need the full
browser runtime. An engine startup failure stops the server. It never switches engines.

| Engine | Standalone HTTP | Managed sidecar |
| --- | --- | --- |
| Lightpanda (default) | `browser:v1.0.32-lightpanda` | `browser-sidecar:v1.0.32-lightpanda` |
| Chromium | `browser:v1.0.32-chromium` | `browser-sidecar:v1.0.32-chromium` |

Both repositories are under `ghcr.io/agentmaurice/mcp/`. The plain release tag
and `latest` select Lightpanda. The moving tags `lightpanda` and `chromium` track
their respective engines. Pin a version and digest for reproducible deployments.

Run one of the two images, then connect to `http://127.0.0.1:8085/mcp`.
The sidecar wraps the same browser in stdio mode and requires a configured broker.

```bash
engine=lightpanda  # or chromium
docker run --rm --platform linux/amd64 --cap-drop=ALL --security-opt=no-new-privileges \
  -p 127.0.0.1:8085:8085 "ghcr.io/agentmaurice/mcp/browser:v1.0.32-$engine"
```

The embedded CDP endpoint listens on container loopback. Keep the MCP port private.
Chromium runs as a non-root user with a temporary profile per process and
`--no-sandbox`. Isolate its container, keep credentials and host mounts out of it,
and restrict network access for untrusted pages. An explicit remote
`BROWSER_BROWSER_CDP_ENDPOINT` or external pool bypasses the bundled browser.

To build from the repository root containing both `browser/` and `shared/`:

```bash
docker build --platform linux/amd64 --build-arg BROWSER_ENGINE="$engine" -t browser-local -f browser/Dockerfile .
docker build --platform linux/amd64 --build-arg BROWSER_ENGINE="$engine" -t browser-sidecar-local -f browser/Dockerfile.sidecar .
bash browser/docker/test-engines.sh "$engine" browser-local browser-sidecar-local
```

For Compose, run `BROWSER_ENGINE=chromium docker compose -f browser/docker/docker-compose.yml up --build`.
The Compose example maps host port 3000 to container port 8085.

## Configuration

Configuration is loaded from `configs/config.json` and can be overridden with environment variables.

### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `BROWSER_SERVER_ADDRESS` | Server bind address | `:8085` |
| `BROWSER_SERVER_SSE_PATH` | SSE endpoint path | `/mcp/sse` |
| `BROWSER_SERVER_MESSAGE_PATH` | Message endpoint path | `/mcp/message` |
| `BROWSER_BROWSER_CDP_ENDPOINT` | CDP WebSocket URL | `ws://127.0.0.1:9222` |
| `BROWSER_BROWSER_POOL_MODE` | Pool mode (`single`, `internal`, `external`) | `single` |
| `BROWSER_BROWSER_POOL_SIZE` | Number of local browser instances in `internal` mode | `1` |
| `BROWSER_BROWSER_POOL_ENDPOINTS` | Comma-separated CDP endpoints in `external` mode | `` |
| `BROWSER_BROWSER_POOL_MANAGER_URL` | Dedicated external pool-manager URL (e.g. `http://pool-manager:8090`) | `` |
| `BROWSER_BROWSER_POOL_MANAGER_TOKEN` | Optional bearer token for pool-manager API | `` |
| `BROWSER_BROWSER_POOL_MANAGER_TIMEOUT` | Timeout for pool-manager API calls | `2s` |
| `BROWSER_BROWSER_POOL_CLIENT_ID` | Optional client identifier used in pool-manager calls | `` |
| `BROWSER_BROWSER_POOL_ID` | Logical pool identifier when using external pool-manager | `default` |
| `BROWSER_BROWSER_MAX_SESSIONS_PER_INSTANCE` | Sticky sessions per instance (`0` = unlimited) | `0` |
| `BROWSER_BROWSER_SESSION_IDLE_TTL` | Idle TTL before session eviction | `10m` |
| `BROWSER_BROWSER_ACQUIRE_TIMEOUT` | Timeout to acquire a pooled session | `2s` |
| `BROWSER_BROWSER_MAX_QUEUE_DEPTH` | Max waiting acquire requests (`0` = unlimited) | `128` |
| `BROWSER_BROWSER_SELECTION_POLICY` | Pool selection policy (`least_loaded`, `round_robin`) | `least_loaded` |
| `BROWSER_BROWSER_DEFAULT_TIMEOUT` | Default operation timeout | `30s` |
| `BROWSER_BROWSER_NAVIGATION_TIMEOUT` | Navigation timeout | `60s` |
| `BROWSER_BUFFER_URL` | Buffer service base URL | `` |
| `BROWSER_BUFFER_NAMESPACE` | Default buffer namespace | `browser` |
| `BROWSER_BUFFER_SOFT_THRESHOLD_BYTES` | Buffer trigger threshold | `500000` |
| `BROWSER_LOGGING_LEVEL` | Log level (debug/info/warn/error) | `info` |
| `BROWSER_LOGGING_FORMAT` | Log format (json/console) | `json` |

### Config File Example

```json
{
  "server": {
    "address": ":8085",
    "sse_path": "/mcp/sse",
    "message_path": "/mcp/message",
    "health_path": "/health"
  },
  "browser": {
    "cdp_endpoint": "ws://127.0.0.1:9222",
    "headless": true,
    "pool_mode": "single",
    "pool_size": 1,
    "pool_endpoints": [],
    "pool_manager_url": "",
    "pool_manager_token": "",
    "pool_manager_timeout": "2s",
    "pool_client_id": "",
    "pool_id": "default",
    "max_sessions_per_instance": 0,
    "session_idle_ttl": "10m",
    "acquire_timeout": "2s",
    "max_queue_depth": 128,
    "selection_policy": "least_loaded",
    "default_timeout": "30s",
    "navigation_timeout": "60s",
    "screenshot_format": "png",
    "screenshot_quality": 80,
    "window_width": 1920,
    "window_height": 1080
  },
  "buffer": {
    "enabled": false,
    "url": "",
    "auth_token": "",
    "namespace": "browser",
    "soft_threshold_bytes": 500000,
    "hard_threshold_bytes": 1000000,
    "max_upload_bytes": 20000000,
    "ttl_seconds": 600,
    "network_retries": 1,
    "timeout": "10s"
  },
  "logging": {
    "level": "info",
    "format": "json",
    "output_path": "stdout"
  }
}
```

### Screenshot `buffer_options`

`browser_screenshot` accepts an optional `buffer_options` object.  
When `buffer_options.enabled=true` and payload size is above `soft_threshold_bytes`, image data is uploaded to `POST {url}/buffer` and the tool returns a `buffer://<key>` reference instead of inline base64.

Required fields when enabled:

- `buffer_options.url`
- `buffer_options.auth_token` (sent as `Authorization: Bearer <token>`)

Optional overrides:

- `namespace`, `summary`
- `soft_threshold_bytes`, `hard_threshold_bytes`, `max_upload_bytes`
- `ttl_seconds`, `network_retries`, `timeout_ms`

## Integration with AI Agents

### Claude Desktop Configuration

Add to your `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "browser": {
      "url": "http://localhost:8085/mcp"
    }
  }
}
```

### AgentMaurice Integration

The Browser MCP server can be registered as a remote MCP server in AgentMaurice:

```go
// In your agent configuration
mcpClient := mcp.NewClient("http://localhost:8085")
tools, _ := mcpClient.ListTools(ctx)
```

## Project Structure

```
browser/
├── cmd/browser/           # Main entry point
│   └── main.go
├── internal/
│   ├── app/              # Application bootstrap
│   │   └── app.go
│   ├── browser/          # CDP client
│   │   └── client.go
│   ├── business/         # Business logic
│   │   └── browser_manager.go
│   ├── config/           # Configuration
│   │   └── config.go
│   ├── shared/           # Shared types & interfaces
│   │   ├── errors.go
│   │   ├── interfaces.go
│   │   └── types.go
│   └── transport/
│       └── mcp/          # MCP server & tools
│           ├── server.go
│           ├── helpers.go
│           ├── tool_navigate.go
│           ├── tool_click.go
│           ├── tool_fill.go
│           ├── tool_get_text.go
│           └── tool_screenshot.go
├── configs/
│   └── config.json
├── docker/
│   ├── Dockerfile
│   ├── docker-compose.yml
│   └── start.sh
├── go.mod
├── go.sum
├── README.md
└── agent.md
```

## API Endpoints

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/mcp` | POST | Stateless Streamable HTTP (MCP 2026-07-28 and legacy requests) |
| `/mcp/sse` | GET | SSE connection for MCP protocol |
| `/mcp/message` | POST | Message endpoint for MCP requests |
| `/health` | GET | Health check endpoint |

## Health Check

```bash
curl http://localhost:8085/health
# {"status":"healthy"}
```

## Development

### Building

```bash
go build -o browser-mcp ./cmd/browser
```

### Testing

```bash
go test ./...
```

### Running in Debug Mode

```bash
BROWSER_LOGGING_LEVEL=debug BROWSER_LOGGING_FORMAT=console go run ./cmd/browser
```

## Dependencies

| Library | Purpose |
|---------|---------|
| `github.com/chromedp/chromedp` | CDP client for browser control |
| `github.com/mark3labs/mcp-go` | MCP 2026-07-28 Streamable HTTP and legacy SSE/STDIO compatibility |
| `github.com/spf13/viper` | Configuration management |
| `go.uber.org/zap` | Structured logging |
| `github.com/rs/xid` | Distributed unique IDs |

## License

MIT License - see LICENSE file for details.

### Site binding and configuration checks (AGENT-1971)

- A held profile only navigates on the origin of its `check_url` (sealed with
  the recipe) and on the identity-provider origins declared in
  `allowed_origins`. `browser_navigate` with another origin is refused up front
  (`navigation_origin_forbidden`). The browser tabs of the profile also carry a
  CDP `Fetch` interception at the request stage on every document navigation
  (main frame and iframes): clicks, server redirects, `window.location` and
  scripts to another origin are failed before loading. A new tab opened by the
  page (`window.open`, `target=_blank`) is attached at once, carries the same
  rule and is closed if it sits on or goes to a forbidden origin; its first
  request can reach that server before the tab is closed. A profile with this
  guard never lets the instance fetch a page outside the browser. The calling server binds the entity to its origin.
- A new configuration is first tried in a blank context with no cookie: if
  `logged_in_selector` is visible there, it is refused
  (`marker_visible_without_session`) and nothing is sealed.
- A failed check (browser or network error) reports state `unknown`
  (`check_failed`): the session is kept and the check is tried again later.
