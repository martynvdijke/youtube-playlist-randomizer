# youtube-playlist-randomizer

> Takes a YouTube playlist, shuffles it, and saves it as a new playlist

[![Go Version](https://img.shields.io/github/go-mod/go-version/martynvdijke/youtube-playlist-randomizer)](https://github.com/martynvdijke/youtube-playlist-randomizer)

Since the Chromecast cannot shuffle a YouTube playlist, this tool provides a web UI to randomize your playlists via the YouTube Data API v3.

## Features

- **Web UI** — HTMX-powered interface to browse, filter, and randomize playlists
- **Quota management** — Tracks YouTube API quota usage and auto-pauses/resumes jobs when quota resets
- **Job persistence** — SQLite-backed job state survives server restarts
- **Docker support** — Ready-to-run container image
- **Mock mode** — Run without YouTube API credentials for development

## Quick Start

### Prerequisites

1. A [Google Cloud project](https://developers.google.com/youtube/v3/quickstart/go) with the YouTube Data API v3 enabled
2. An OAuth 2.0 client ID for a desktop application (download as `client_secret.json`)

### Using Docker

```sh
docker run -p 6270:6270 \
  -e OAUTH_CALLBACK_URL=http://localhost:6270/callback \
  -v /path/to/client_secret.json:/config/client_secret.json \
  -v ypr-data:/db \
  ghcr.io/martynvdijke/ypr:latest
```

### From Source

```sh
go build -o ypr-server .
./ypr-server -i client_secret.json
```

Open http://localhost:6270 and authorize with your Google account.

## CLI Options

| Flag | Default | Description |
|------|---------|-------------|
| `-p` | `6270` | Port to listen on |
| `-i` | `client_secret.json` | Path to OAuth client secret JSON |
| `-d` | `.` | Data directory for DB and cached token |
| `-mock` | `false` | Run in mock mode (no YouTube API) |
| `-version` | | Print version and exit |

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `DOCKER` | `false` | Toggles Docker-specific paths and OAuth port behaviour |
| `PORT` | `6270` | OAuth callback port (used when `DOCKER=true`) |
| `OAUTH_CALLBACK_URL` | — | Custom OAuth redirect URL. Set to an HTTP address (e.g. `http://localhost:6270/callback`) when the callback server must be reachable from outside the container. The listener binds to `0.0.0.0` so the port must be mapped. |
| `ADMIN_PASSWORD` | — | Enables the login page for admin and mutating routes. **Set this whenever the app is reachable from another machine.** When unset, those routes only accept loopback clients and requests carrying proxy forwarding headers are denied. |
| `SESSION_SECRET` | random per start | Key used to sign admin session cookies. Set a long random value to keep sessions valid across restarts. |
| `COOKIE_SECURE` | `false` | Set to `true` when served over HTTPS so session and CSRF cookies get the `Secure` flag. Also enabled automatically when `OAUTH_CALLBACK_URL` starts with `https://`. |
| `CORS_ALLOWED_ORIGIN` | — | Single origin allowed to call the API cross-origin. When unset, browsers get no CORS headers (same-origin only). |
| `YPR_MCP_TOKEN` | — | Bearer token for the MCP endpoint at `POST /api/mcp`. When unset the endpoint denies every request. |
| `MCP_WRITES` | `false` | Opt-in flag that enables mutating MCP tools. Truthy values: `1`, `true`, `yes`, `enabled` (case-insensitive). When unset/false the MCP server stays read-only and write tools are neither listed nor callable. |
| `SETTINGS_ENCRYPTION_KEY` | — | Encrypts integration secrets (Gotify token) at rest with AES-256-GCM. Without it secrets are stored as plaintext and are still masked in API/HTML responses. Existing plaintext values keep working and are encrypted the next time they are saved. |
| `OTEL_SERVICE_NAME` | `youtube-playlist-randomizer` | OpenTelemetry service name |
| `VERSION` | — | Override version reported in telemetry |

### Security

- Admin and state-changing endpoints require a signed `HttpOnly` session cookie obtained from `/login`.
- OAuth `state` values are random and single-use.
- The Gotify token is never returned by the API or settings form; leave the token field blank to keep the existing value.
- `/api/mcp` is bearer-token only (`YPR_MCP_TOKEN`): it ignores session cookies, CSRF tokens and the loopback fallback. It exposes read-only tools by default; mutating job tools require the opt-in `MCP_WRITES` flag and the same bearer token.
- The OAuth token file is written with `0600` permissions.

## Development

```sh
# Build and run
go build -o ypr-server .
./ypr-server -mock

# With hot reload (requires air)
air -c .air.toml

# Build TypeScript
npx tsc

# Run tests
go test -v ./...
npx playwright test

# Lint
go vet ./...
```

## API

The server exposes REST endpoints under `/api/`:

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/api/quota` | GET | Current API quota usage |
| `/api/playlists` | GET | List user's playlists |
| `/api/randomize` | POST | Start a randomize job |
| `/api/jobs/{id}` | GET | Job status |
| `/api/mcp` | POST | MCP server (Streamable HTTP, bearer token `YPR_MCP_TOKEN`; read-only unless `MCP_WRITES` is enabled) |

See [static/swagger.json](static/swagger.json) for the full API specification.

## MCP Server

The server exposes a [Model Context Protocol](https://modelcontextprotocol.io/)
server over Streamable HTTP at `POST /api/mcp` (JSON-RPC 2.0). It authenticates
only with `Authorization: Bearer <YPR_MCP_TOKEN>`; session cookies, CSRF tokens
and the loopback fallback do not apply to this route. When `YPR_MCP_TOKEN` is
unset every request is rejected with `401` and a `WWW-Authenticate: Bearer`
challenge. Requests are POST only (`405` with `Allow: POST` otherwise), batch
requests are rejected, and bodies over 4 MiB return `413`.

The endpoint is read-only by default. Set `MCP_WRITES=true` (`1`, `yes` or
`enabled` also work) to opt in to the mutating job tools below. With the flag
off, write tools are neither listed by `tools/list` nor callable via
`tools/call`. Turning it on does not change authentication: the same bearer
token is required, and session cookies/CSRF still do not authenticate. Write
tool arguments are strictly decoded (unknown fields, wrong types and trailing
JSON are rejected), and every write is validated before it changes state.

Read-only tools (always available):

| Tool | Description |
|---|---|
| `get_quota` | Today's YouTube API quota: date, used units, limit and remaining usable quota |
| `list_playlists` | Playlists from the authenticated YouTube account (live API call, 1 quota unit); optional title filter `q` and clamped `limit` |
| `get_latest_job` | Most recently created randomize job plus its live progress snapshot |
| `get_job` | One randomize job by `id` (status, playlists, progress, error) |
| `list_jobs` | Randomize jobs, newest first; `archived: true` lists archived jobs; clamped `limit` |
| `get_logs` | Application logs, newest first; filters `level`, `source`, `limit`, `offset`; filesystem paths are redacted |

Write tools (opt-in, require `MCP_WRITES=true`):

| Tool | Description |
|---|---|
| `start_randomize_job` | Start a randomize job: `newName` plus `playlistId` or `playlistIds` (mirrors `POST /api/randomize`); requires an authenticated YouTube client |
| `resume_job` | Resume a `pending`, `paused`, `fetching`, `shuffling` or `inserting` job by `jobId` (mirrors `POST /api/jobs/resume`); requires an authenticated YouTube client |
| `undo_job` | Delete the YouTube playlist created by a `done` job and mark it `undone` by `jobId` (mirrors `POST /api/jobs/undo`); requires an authenticated YouTube client |
| `archive_job` | Archive a job by `jobId` so it leaves the active queue (mirrors `POST /api/jobs/archive`) |
| `delete_job` | Delete a job and its stored shuffled items by `jobId` (mirrors `POST /api/jobs/delete`); does not delete any YouTube playlist |

The endpoint never returns the admin password, session cookies, API/OAuth
credentials or internal filesystem paths, and no tools expose admin settings,
configuration or token changes. Write tools follow the same semantics as the
web UI's job operations, including YouTube authentication and job-state checks.

Example OpenCode remote MCP configuration:

```json
{
  "mcp": {
    "servers": {
      "ypr": {
        "type": "remote",
        "url": "https://ypr.vandijke.xyz/api/mcp",
        "headers": {
          "Authorization": "Bearer {env:YPR_MCP_TOKEN}"
        },
        "oauth": false,
        "disabled": false,
        "codemode": false
      }
    }
  }
}
```

Set `YPR_MCP_TOKEN` to the same long random value configured on the server
(for example in `/root/.config/opencode/secrets/ypr_token` and your shell or
OpenCode environment), and keep it out of version control.

## How it works

1. Lists your YouTube playlists via the Data API
2. Fetches all video IDs from the selected playlist
3. Shuffles them using Fisher-Yates algorithm
4. Creates a new playlist with the shuffled order
5. Inserts items with automatic pause/resume when API quota is exhausted

## [Changelog](CHANGELOG.md)

## License

[MIT](https://choosealicense.com/licenses/mit/)
