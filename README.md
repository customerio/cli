# Customer.io CLI (`cio`)

An agent-first CLI for Customer.io APIs.

**800+ Journeys routes + 100+ CDP Pipelines routes, zero per-endpoint code.** A single `cio api <path>` command covers every endpoint. Every command returns structured JSON to stdout. Every error returns structured JSON to stderr.

AI agents are the primary consumer. Use `cio schema` to introspect endpoints before calling them.

## Install

```bash
npm i -g @customerio/cli
cio --help
```

To build from source instead:

```bash
go install github.com/customerio/cli@latest
```

## Uninstall

```bash
# If installed via npm
npm uninstall -g @customerio/cli

# If installed via go install
rm -f "$(go env GOPATH)/bin/cio"
```

To remove stored credentials and cached data:

```bash
rm -rf ~/.cio
```

## Install the agent skill

This repo ships a [SKILL.md](skills/cio/SKILL.md) so Claude Code, Cursor, Codex, Windsurf, and other agents that support [open agent skills](https://github.com/vercel-labs/skills) know how to drive the CLI.

The CLI can install the current skills directly:

```bash
# Installs the bootstrap skill; prompts for global (~/.claude, ~/.agents)
# vs. project (./.claude, ./.agents)
cio skills install

cio skills install --global          # install for every project
cio skills install --project         # install into the current directory
cio skills install --target claude   # Claude Code only (use --target codex for Codex)
cio skills install --dry-run         # show what would be written
cio skills install --force           # overwrite an existing SKILL.md
```

This installs only the Customer.io bootstrap skill — its `SKILL.md` routing index is written to `<target>/skills/<name>/` for Claude Code (`.claude`) and the open agent skills convention (`.agents`) Codex, Cursor, and Windsurf read. Every other reference (Journeys, CDP, Design Studio, recipes, mobile) is served by the backend and pulled on demand via `cio skills read <skill>`, so nothing else is copied locally and the content stays current.

Or install via the open agent skills tooling:

```bash
npx skills add customerio/cli
```

## Authentication

The CLI uses **service account tokens** (`sa_live_...`) for authentication. These are exchanged for short-lived JWTs via OAuth 2.0 client credentials, just like `gh auth`.

### New to Customer.io?

Create an account from the CLI. `start` emails you a 6-digit code, and
`verify` checks it, creates the account and saves its credentials, so you
don't need to log in afterward.

```bash
cio auth signup start --json '{"email":"you@example.com"}'

cio auth signup verify --json '{
  "email": "you@example.com",
  "code": "123456",
  "company_name": "Acme",
  "first_name": "Ada",
  "last_name": "Lovelace",
  "data_center": "us"
}'
```

`data_center` is `us` or `eu`. `company_name` is optional but strongly
recommended: it names your account and its first workspace, and helps us get
your account ready.
AI agents can run this for the user; the full flow is in
`cio skills read cio/auth.md`.

Customer.io may create a new account under review. Then `verify` returns
`access_locked: true` and `status: "under_review"` with no token, and saves no
credentials, so the CLI has no login for the account yet. Once the review is
lifted, sign in to it with `cio auth login --from-clipboard --wait` (pass
`--profile <name>` to keep another account's login). An account put under
review after its login was saved fails each command with `ACCOUNT_UNDER_REVIEW`,
and `cio auth status` shows it as `verify_error_code`.

### Login

```bash
# Interactive — prints the browser login URL, then prompts for the minted token
cio auth login

# Read from stdin (for CI/automation; login still auto-discovers region)
echo "$SA_TOKEN" | cio auth login --with-token

# Verify auth works
cio auth status

# Print raw token
cio auth token

# Logout
cio auth logout
```

### Token Resolution Order

1. `--token` flag (highest priority)
2. `CIO_TOKEN` environment variable
3. Config file selected by `CIO_CONFIG`, or `~/.cio/config.json` by default

When you use `CIO_TOKEN` or `--token` directly on normal commands, you may
also need `CIO_REGION=us|eu` or `--api-url`.

Normal commands authenticated with `CIO_TOKEN` do not write the credential
config file, even when the same token is already stored there. Explicit
`auth login`, signup verification, logout, and profile management still save
or remove credentials when requested. API specs and other caches may be written.

`CIO_TOKEN` sessions cache their short-lived JWTs in private files under
`~/.cio/cache/tokens/`, separate from saved credentials. Cache keys hash the
service account token, API URL, and requested scopes. Concurrent commands share
one exchange, and tokens refresh 60 seconds before expiry or after a 401.

Set `CIO_CONFIG` to a separate file when another account must not share your
stored profiles. An empty or unset value uses `~/.cio/config.json`. Relative
paths resolve from the current directory. The override applies to credential
reads, writes, stored-profile JWT caching, and profile commands. Caches go in the CLI home
(`$CIO_HOME`, or `~/.cio`) when it can be written.

Set `CIO_HOME` to move everything the CLI writes, including the default config
file and its caches, from `~/.cio` to another directory. The caches hold API
specs, skills and the low-funds check's hourly throttle, which the CLI can
download or rebuild. If it can't write to its home, such as in a sandbox with a
read-only home directory, it keeps the caches in the user cache folder
(`os.UserCacheDir()/cio`) or, failing that, in `cio-<uid>` in the temp
directory. The CLI creates that folder so only you can use it, and it won't
use one that another user owns or can write to. Your config file and
credentials stay in the home, so `cio auth signup verify` stops before creating
an account when it can't save credentials there.

```bash
CIO_CONFIG="$HOME/.cio/agent.json" cio auth login --from-clipboard --wait
CIO_CONFIG="$HOME/.cio/agent.json" cio profile list
```

### Session Grouping

When Claude Code, Codex or Cursor runs the CLI, requests to Customer.io include
that tool's session ID (from `CLAUDE_CODE_SESSION_ID`, `CODEX_SESSION_ID`,
`CODEX_THREAD_ID` or `CURSOR_CONVERSATION_ID`) in the `X-CIO-Session-ID` header.
Customer.io uses it to group the requests one session made.

### Profiles

Keep multiple credential sets — production, staging, several client accounts —
in one config file and switch between them. Each profile has its own token,
region, and optional custom base URL.

```bash
# Log into a named profile (custom --api-url is remembered; switches to it)
echo "$STAGING_TOKEN" | cio auth login --profile staging --with-token --api-url https://<staging-host>

# List profiles (the saved default is marked current)
cio profile list

# Use a profile for one command…
cio --profile staging api /v1/campaigns
# …or a whole session
export CIO_PROFILE=staging

# Change the default, or remove a profile
cio profile use default
cio profile remove staging
```

Profile resolution: `--profile` flag → `CIO_PROFILE` → stored `current_profile`
→ `default`. An existing single-credential config is migrated to a `default`
profile automatically. Profile names may contain letters, digits, `.`, `-`,
and `_`.

`cio auth login` without `--profile` re-authenticates whichever profile is
currently selected, not always `default` — pass `--profile <name>` to target a
specific one. `cio profile list` marks the saved default (`current_profile`),
which a per-command `--profile` / `CIO_PROFILE` override does not change.

### How It Works

1. You provide a service account token (`sa_live_...` from Customer.io UI → Account Settings → Manage API Credentials → Service Accounts), or `cio auth signup verify` saves one for a new account
2. The CLI exchanges it for a JWT via `POST /v1/service_accounts/oauth/token`
3. The JWT is cached locally and refreshed automatically when it expires
4. All API calls use `Authorization: Bearer <jwt>`

### Override per-command

```bash
cio --token sa_live_xxx api /v1/environments/{environment_id}/campaigns --params '{"environment_id": "123"}'
CIO_TOKEN=sa_live_xxx cio api /v1/environments/{environment_id}/campaigns --params '{"environment_id": "123"}'
```

## Usage

Use `cio api <path>` for any API endpoint. Path placeholders are resolved from `--params`. Pass IDs taken from data that way: pasted into the path, a `?` in an ID would start the query. The HTTP method defaults to GET (or POST if `--json` is provided); override with `-X`:

`--params` takes a JSON object; URL-query syntax (`--params 'type=event&size=200'`) is also accepted. Repeat `--params` to split values across flags (`--params type=event --params size=200`); a key given more than once is an error. In the query form a bare `+` is rejected as ambiguous — write `%20` for a space and `%2B` for a plus (`email=a%2Btag@b.com`), or use the JSON form, where both are literal.

```bash
# List campaigns in workspace 123
cio api /v1/environments/{environment_id}/campaigns --params '{"environment_id": "123"}'

# Get a specific campaign
cio api /v1/environments/{environment_id}/campaigns/{campaign_id} \
  --params '{"environment_id": "123", "campaign_id": "456"}'

# Create a campaign
cio api /v1/environments/{environment_id}/campaigns \
  --params '{"environment_id": "123"}' \
  --json '{"campaign": {"name": "Welcome Flow", "type": "none"}}'

# Explicit method override
cio api /v1/environments/{environment_id}/campaigns/{campaign_id} -X DELETE \
  --params '{"environment_id": "123", "campaign_id": "456"}'

# Introspect endpoints
cio schema                          # list all resources
cio schema campaigns                # list endpoints for a resource
cio schema campaigns.list           # full schema for a method
cio schema GET /v1/environments/{environment_id}/campaigns  # by HTTP method + path
cio schema campaigns.list --compact # flattened one line per field instead of JSON Schema
```

### Account ID fallback

Paths that include `{account_id}` auto-fill from the account ID stored during `cio auth login`, so you don't need to pass it on every call:

```bash
cio api /v1/accounts/{account_id}/environments
```

Pass `--params '{"account_id": "..."}'` to override, or set `CIO_ACCESS_TOKEN` to disable the fallback (the pre-exchanged JWT may belong to a different account).

### Filtering with jq

```bash
# Filter with --jq to save context window
cio api /v1/environments/{environment_id}/campaigns \
  --params '{"environment_id": "123"}' \
  --jq '.campaigns[] | {id, name, state}'

# Complex filtering
cio api /v1/environments/{environment_id}/campaigns \
  --params '{"environment_id": "123"}' \
  --jq '.campaigns[] | select(.state == "active") | {id, name}'
```

### Write operations

```bash
# Always dry-run first
cio api /v1/environments/{environment_id}/campaigns \
  --params '{"environment_id": "123"}' \
  --json '{"campaign": {"name": "Welcome Flow", "type": "none"}}' --dry-run

# Then execute (removes --dry-run)
cio api /v1/environments/{environment_id}/campaigns \
  --params '{"environment_id": "123"}' \
  --json '{"campaign": {"name": "Welcome Flow", "type": "none"}}'
```

### Billing status (Flex)

```bash
# Balance, spend, free grants, forecasts and plan limits
cio billing status

# Just the warnings
cio billing status --jq .warnings
```

Forecasts use the average daily usage so far this billing period. The command
works on Flex accounts only, for a login that can read billing.

### Buying credits (Flex)

```bash
# Print a link to a page that buys credits (it can start a payment for 15 minutes)
cio billing buy-credits

# Just the link
cio billing buy-credits --jq .url -r
```

Payment happens on the page the link opens, with a card the person enters
there. The link doesn't sign the browser in. It only buys credits, and only for
this account, which the page names. The command works on Flex accounts only,
once the account is approved, and the login needs permission to view and manage
billing.

### Uploading a file to import

```bash
# Upload a CSV and print the path an import is created from
cio imports upload --environment-id 123 --file @people.csv

# Just the path
cio imports upload --environment-id 123 --file @people.csv --jq .path -r
```

The command asks Customer.io for a signed upload, sends the file straight to
the storage bucket that signature names, and prints `{"path": "..."}`. Pass
that path as `import.path` when you create the import with `cio api`.
`--environment-id` falls back to `CIO_ENVIRONMENT_ID`, and files can be up to
25 MB. The upload request carries no Customer.io credentials, follows no
redirects, and goes only to that bucket.

### Pagination

```bash
cio api /v1/environments/{environment_id}/campaigns \
  --params '{"environment_id": "123"}' --page 2 --limit 50

# Auto-paginate (emits NDJSON — one JSON object per line)
cio api /v1/environments/{environment_id}/campaigns \
  --params '{"environment_id": "123"}' --page-all
```

## Global Flags

| Flag | Env Var | Description |
|---|---|---|
| `--token <value>` | `CIO_TOKEN` | Service account token override |
| `--profile <name>` | `CIO_PROFILE` | Configuration profile to use |
| `-X, --method` | | HTTP method override (default: GET, or POST if --json) |
| `--json <payload>` | | Raw JSON request body or `@filename` to read from file |
| `--params <json>` | | Query parameters as JSON → query string (a `?k=v` query string in the quoted path is read the same way: `cio api '/v1/environments/{environment_id}/campaigns?limit=10&page=2' --params '{"environment_id": "456"}'`) |
| `--jq <expr>` | | jq expression filter (via gojq) |
| `--dry-run` | | Validate + print request, skip execution |
| `--api-url <url>` | | API base URL override |
| `--timeout <duration>` | `CIO_TIMEOUT` | HTTP request timeout (default: 30s) |
| | `CIO_RUN_REPORT` | Write a JSON summary of the run to this file |
| `--page <n>` | | Page number |
| `--limit <n>` | | Page size |
| `--page-all` | | Auto-paginate, emit NDJSON |

`cio api` retries timeouts for GET and HEAD, and for writes only when the request
was not sent. Writes whose response times out after sending are not retried because
they may already have applied. `--timeout` still bounds each HTTP attempt and
defaults to 30s.

A 5xx response is retried for GET and HEAD. It is also retried for a POST when the
response has the header `X-CIO-Read-Only: true`, which the API sends from POST
endpoints that only read.

Timeouts share the existing retry limit and exponential backoff with HTTP 429 and
retryable 5xx responses. `CIO_MAX_RETRIES` defaults to 3 retries, or 4 total
attempts; set it to 0 to disable these retries. Caller cancellation or an expired
caller deadline stops retries. Repeated timeouts can therefore take longer than
`--timeout` overall. If `--page-all` exhausts its retries, it exits with an error
and leaves any earlier pages in stdout; callers must check its exit status before
using the output as a complete result.

## Run Report

Set `CIO_RUN_REPORT` to a file path and each run writes one JSON object there as it exits, for tools
that run `cio` and log what happened. It never holds a value you passed (paths, parameters, bodies,
jq expressions) or error text.

| Field | Meaning |
|---|---|
| `version` | CLI version |
| `command` | Command path below `cio`, such as `api` or `send email`; empty when the command was not recognized |
| `exit_code` | Process exit code |
| `error_code` | The command's structured error code (`VALIDATION_ERROR`, `API_ERROR`, ...); null on success |
| `reason` | Why the run failed, null on success: `not_in_spec`, `wrong_method`, `missing_path_param`, `invalid_params`, `invalid_json`, `jq_error`, `unknown_flag`, `arg_count`, `unknown_command`, `schema_not_found`, `http_error`, `auth`, `network` or `other` |
| `method` | HTTP method of the last request, or null |
| `route` | Spec path template of the last request, such as `/v1/environments/{environment_id}/campaigns`, or null |
| `route_match` | `matched`, `not_in_spec` (also when the path exists only for another method) or `not_checked` |
| `requests` | API requests and skills downloads sent, counting retries and `--page-all` pages; token exchanges, spec downloads and the CLI's own housekeeping calls are left out |
| `status` | HTTP status of the last request, or null when it got no response |

## Exit Codes

| Code | Meaning |
|---|---|
| 0 | Success |
| 1 | General error |
| 2 | Validation / input error |
| 3 | Authentication error |
| 4 | Authorization error |
| 5 | API error (4xx/5xx) |

## Error Format

```json
{"error":true,"code":"AUTH_ERROR","message":"Not authenticated.","details":{"status_code":401}}
```

## Architecture

The CLI uses a **generic `api` command + route registry** architecture:

1. `cio api <path>` — a single command that takes any API path with `{placeholder}` params
2. OpenAPI specs are downloaded from the live API on first use and cached locally under `~/.cio/cache/specs/` (or `$CIO_HOME/cache/specs/`, or the fallback cache folder described above) (24h TTL, ETag-based conditional refresh). Use `cio schema --refresh` to force re-download.
3. `internal/routes/enrichment.json` — summaries, param descriptions, query params for routes not yet annotated in the OpenAPI spec

```bash
# Discover resources
cio schema

# List endpoints for a resource
cio schema campaigns

# Inspect a method's parameters
cio schema campaigns.list

# Make an API call
cio api /v1/environments/{environment_id}/campaigns --params '{"environment_id": "123"}'

# CDP Pipelines (workspace_id = environment_id)
cio api /cdp/api/workspaces/{workspace_id}/sources --params '{"workspace_id": "123"}'
cio schema sources
```

## Development

```bash
go build -o cio .
go test ./...
go test ./... -v -run TestAuthLogin
```

## License

Licensed under Apache License 2.0 with the Commons Clause Restriction. See [LICENSE](LICENSE).
