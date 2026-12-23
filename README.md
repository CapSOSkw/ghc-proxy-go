# ghc-proxy-go

Run GitHub Copilot behind a local HTTP endpoint for Codex CLI, Claude Code and OpenAI-compatible clients. You need a github.com account with Copilot access. The single binary includes the dashboard and needs no separate web server.

## Start the proxy

Download the archive for macOS (Apple Silicon), Windows (x64) or Linux (x64 or ARM64) from [Releases](https://github.com/CapSOSkw/ghc-proxy-go/releases). Verify the archive against `SHA256SUMS.txt` and extract it. In the extracted directory, run the following commands. On Windows use `.\ghc-proxy-go.exe` instead of `./ghc-proxy-go`.

```sh
./ghc-proxy-go version
./ghc-proxy-go
```

1. Open the WebUI address in the startup log, normally <http://127.0.0.1:8313/>.
2. Choose **Sign in with GitHub**, open the verification link and enter the displayed code before the countdown expires. You can cancel the login. **Import from gh** uses the GitHub CLI's saved github.com login. You can also paste a GitHub token in the dashboard.
3. Check **Models** for supported endpoints and context windows. The catalog refreshes on startup and after login. Use **Refresh models** to try again.
4. Configure your client below. Check **Recent requests** for status, duration and token counts. The proxy keeps up to 30 completed inference and token-count requests in memory, newest first. A smaller positive `recent_requests` setting is respected. The ring stores metadata only. It is cleared on restart.
5. **Log out** clears the saved GitHub token and catalog. Press Ctrl+C in the terminal to stop the server.

### Automatic sign-in renewal

The running proxy refreshes the Copilot session in the background, including while idle. It uses the earlier of GitHub's refresh interval and expiry, retries transient failures with backoff and checks again when a request arrives.

- Device login renews the underlying GitHub authorization when GitHub issues a refresh token. The proxy saves the rotated pair together in the private `github_token.txt` file.
- **Import from gh** records the verified GitHub account when available. After a 401 the proxy can pick up a newer CLI credential for that same account. To enable this on a legacy plain-text import, use **Import from gh** once.
- Revoked authorizations, expired refresh tokens and expired manually supplied or environment tokens require a new login or replacement. Older plain-text logins still work for Copilot session renewal.

### Continue a Codex conversation after signing in again

Sign back in from the dashboard, then retry the failed turn in the **same Codex conversation** if the client has not already retried. A new login releases requests still waiting for their first output on the old login. Normal background renewal leaves streams running. If a client remains stuck locally, stop that turn and send the follow-up in the same conversation.

The proxy treats an upstream login failure separately from an invalid local API key. An explicit pre-output expiry event can refresh the Copilot session. When the provider specifically rejects encrypted history, the proxy retries once without the stale reasoning items and optional encrypted fields on tool calls and results. This changes only the outgoing request. It keeps visible messages, tool calls, results and their IDs, and never edits Codex session files. Once output has started, the proxy does not replay the turn.

### Continue a large image or audio conversation

After upgrading, retry the failed turn in the same Codex conversation. **Media optimization** is enabled by default for Responses. It only changes the outgoing copy, never the files in your project or saved thread.

- The proxy ordinarily sends the original request. If the provider returns HTTP 413 or an explicit size error before model output, the proxy can retry once with a smaller body. A tool call or visible output ends the replay opportunity.
- It processes historical tool media first. Duplicate attachments are marked, eligible static PNG and JPEG previews can be re-encoded, and older consumed tool media can be omitted. Current inputs and pending tool results are kept. Historical user images can be resized as a last resort. Unique user audio is never dropped. Text, tool IDs and call/result pairs stay intact.
- Media that is omitted is marked in the outgoing history. The model cannot inspect those bytes. Reattach the relevant original if a later task needs fine detail or the audio itself. If the current inputs alone exceed the upstream limit, reduce them and retry.
- After a successful size recovery, the proxy remembers the rejected and accepted sizes for 30 minutes. It can optimize comparable follow-ups before upload, scoped to the same login, upstream, model, settings and Thread-Id. Without that header, there is no cross-turn size prediction. An exact repeat of a final size failure can be stopped locally for 60 seconds. This in-memory cache is bounded to 128 entries and retains no media, raw thread IDs or prompts.
- **Recent requests** shows client and upstream status separately, original and reduced sizes, preflight, compression, deduplication, omissions and failed recovery. The diagnostics count encoded media bytes. User media is part of the audio and image total.

In the dashboard, adjust the recovery target (1–128 MiB, default 28), preview longest edge (320–2048 px, default 1280, or 0 to skip re-encoding) and JPEG quality (40–95, default 82). Save to apply to new requests. Turning optimization off prevents media rewriting while keeping error reporting. The target is a recovery goal, not a known provider limit. A first retry aims for the smaller of that target and 87.5% of the rejected size. The separate local `max_body_bytes` limit still applies before forwarding.

Large media uploads can wait up to five seconds before the first keepalive. Codex clients can retry an unchanged HTTP 413 or an unrecognized stream error several times. When recovery is exhausted before output, the proxy reports a non-retryable HTTP 400 to recognized Codex clients, or a terminal `response.failed` with `invalid_prompt` if HTTP 200 has already been sent. The message identifies the size problem. For other clients the proxy forwards HTTP 413 when headers are still uncommitted.

### Update from the dashboard

Click **Update** in the header. This checks the latest stable `vX.Y.Z` release of **CapSOSkw/ghc-proxy-go**. The proxy downloads the matching archive only for a newer release (or a `dev` build), verifies its size and GitHub SHA-256 digest, then runs its version command. It keeps the previous executable as `.previous` beside the new one. The executable directory must be writable.

The proxy stops accepting new connections while existing requests finish, then restarts with the same arguments. The dashboard reconnects automatically. Saved settings and login are preserved. In-memory history starts empty. If the replacement cannot launch, the proxy attempts to restore the backup. For manual recovery, stop the proxy and rename the backup to the original executable name.

Starting with v0.1.2, **Update** checks and downloads public releases anonymously. No GitHub CLI, token or Copilot login is required for updates. Downloads follow the proxy settings. GitHub may temporarily rate-limit anonymous checks.

If v0.1.0 or v0.1.1 asks for GitHub credentials, download the matching [release archive](https://github.com/CapSOSkw/ghc-proxy-go/releases/latest) in your browser and verify its checksum. Stop the old proxy, replace only the executable and start it again with the same configuration directory. Future updates can use the button without signing in.

### macOS first launch

The Apple Silicon build has an ad-hoc signature and is not notarized. A browser download may trigger Gatekeeper. Download with `curl` or the GitHub CLI to avoid adding the browser quarantine attribute.

```sh
gh release download --repo CapSOSkw/ghc-proxy-go --pattern '*_darwin_arm64.tar.gz' --pattern SHA256SUMS.txt
```

For a trusted, verified browser download that Gatekeeper blocks, remove quarantine from **only the extracted binary** and retry.

```sh
xattr -d com.apple.quarantine ./ghc-proxy-go
./ghc-proxy-go version
```

## Connect clients

Under **Client configuration**, choose the file, then **Preview**, **Copy** or **Download**. The WebUI never edits your client files. Back up existing settings and merge any changes. Keep previews, copies and downloads private because settings may contain your local API key.

- **Codex CLI** — Download the model catalog and `config.toml`. Place the catalog beside `~/.codex/config.toml` with its original filename. Merge the TOML snippet, check `model_catalog_json` and run `codex debug models`. Download both files again after changing ports.
- **Claude Code** — Merge the downloaded `env` fields into `~/.claude/settings.json`. They set `ANTHROPIC_BASE_URL` to the server root and `ANTHROPIC_AUTH_TOKEN` to the local key.
- **OpenAI SDK** — Set the base URL to `http://127.0.0.1:8313/v1` and the API key to the contents of `api-key.txt` in the proxy config directory. Choose a model listed for `/responses` or `/chat/completions` as appropriate. A Responses-only model must use Responses.

### Image generation and editing

Check **Models** for an exact model ID that lists `/v1/images/generations`. With the OpenAI Python client configured as above, use the following example if your catalog lists Flare.

```python
result = client.images.generate(
    model="gpt-image-2.5-flare", prompt="A watercolor of a lighthouse at dawn",
    size="1024x1024", n=1,
)
```

`POST /v1/images/generations` requires a JSON body with `model` and `prompt`. The proxy forwards options such as `quality`, `output_format` and `response_format` to Copilot. Supported options depend on the model. Read `result.data[0].b64_json` or `result.data[0].url` according to the upstream response.

For edits, first check that the same model advertises **`/v1/images/edits`**. For example, with a local PNG file and the same client:

```python
with open("source.png", "rb") as source:
    result = client.images.edit(
        model="gpt-image-2.5-flare", image=source,
        prompt="Make the lighthouse green.", n=1, output_format="png",
    )
```

`POST /v1/images/edits` accepts a multipart form with `model`, `prompt` and 1–16 files under `image` or `image[]`. The proxy sends JSON to Copilot. Each source becomes an `images` entry such as `{"image_url":"data:image/png;base64,<base64 bytes>"}`. It preserves the image bytes and order and drops filenames and part headers. Clients can also submit this JSON format directly. The proxy accepts inline Base64 or data URLs, never fetches remote images, and rejects remote references. An optional PNG `mask` maps to a separate inline `image_url` object. **Mask behavior is unverified**. Omit it unless you have confirmed support.

Local input limits are 64 MiB per file, 32 megapixels (32 × 1024² pixels) per decoded PNG or JPEG, and the configured request limit for both the upload and the converted JSON. WebP receives structural checks only. Allow for Base64 expansion. Image results have a 256 MiB response limit and a 64 MiB limit per inline image. The proxy returns the original successful response bytes.

### Native decisions

Use your local API key as a bearer token and send JSON to the **exact path** advertised by `GET /v1/models/full/`. The model summaries also include `supported_endpoints` for image and decision models. Availability depends on the active account. These non-streaming routes require exact IDs and endpoint matches, with no aliases, Chat fallback, redirects or client-supplied account and authentication overrides.

**Microsoft** — `POST /v1/systemone` with `microsoft-decision-1` or `microsoft-decision-1-1` when listed. The native spelling for a yes/no question is `noul`. Use text, a JSON object or an array of objects as `state`.

```json
{
  "model": "microsoft-decision-1",
  "state": "Blue circle.",
  "questions": {
    "q0": {"type": "noul", "instructions": "Is the circle blue?"},
    "q1": {"type": "choice", "instructions": "What color?", "criteria": {"blue": null, "red": null}},
    "q2": {"type": "score", "instructions": "How round?", "criteria": ["low", "high"]}
  }
}
```

**Luna** — `POST /v1/decisions` with `gpt-6-luna-decisions` when listed. This separate protocol uses `input` and a named question array. Choice questions use `choices` with `value`, and score questions use `levels` with `label`.

```json
{
  "model": "gpt-6-luna-decisions",
  "input": "Blue circle.",
  "questions": [{"name": "q0", "type": "predicate", "instructions": "Is the circle blue?"}]
}
```

The request shapes come from Copilot SDK 2.0.16 calls to a local mock service. The SDK operation `decisions.ask` is not a proxy route. The proxy applies local guards based on the SDK's 1–32 questions, 2–10 options or levels, 262,144 bytes and JSON depth 32. The SDK also reports 32,768 tokens for Microsoft state plus one question. The proxy does not estimate this from bytes. Live service limits, answers and mask support need separate verification. Successful native JSON and its `usage` pass through unchanged. Missing usage does not establish zero consumption.

## CLI and configuration

```sh
./ghc-proxy-go login --account-type business
./ghc-proxy-go serve --host 127.0.0.1 --port 8313 --account-type business --log-level info
./ghc-proxy-go --config-dir ./local-config --port 8320
./ghc-proxy-go --upstream-proxy http://127.0.0.1:10808
```

`serve` is the default command. For terminal login, run `login` before starting the server, using the same config directory and account type. An occupied port causes startup to fail. Select another with `--port`. Log levels are `debug`, `info`, `warn` and `error`.

Configuration directory precedence is `--config-dir`, then `GHC_PROXY_GO_CONFIG_DIR`, then `~/.ghc-proxy-go` on every platform. CLI flags override settings from optional `config.json`. A minimal example follows.

```json
{
  "host": "127.0.0.1",
  "port": 8313,
  "account_type": "individual",
  "require_api_key": true,
  "recent_requests": 30,
  "media_optimization": {
    "enabled": true,
    "target_mib": 28,
    "preview_edge": 1280,
    "jpeg_quality": 82
  }
}
```

- `account_type` accepts `individual`, `business` or `enterprise`. See [config defaults and model mappings](internal/config/config.go).
- **Upstream proxy** in the dashboard turns an `http`, `https`, `socks5` or `socks5h` proxy for GitHub and Copilot traffic on or off without a restart. New requests switch route at once, and running streams finish on their current route. The dashboard saves `upstream_proxy` (the URL) and `upstream_proxy_enabled` to `config.json`. `--upstream-proxy URL` turns the proxy on for one run and overrides the saved values. When the proxy is off, the server uses `HTTPS_PROXY` and `NO_PROXY` from the environment it was started in. A background launcher may not inherit your shell's proxy variables.
- Upstream requests use HTTP/1.1 with one connection per concurrent stream. `"upstream_http2": true` multiplexes every stream over one connection instead. On a lossy link, packet loss on that connection stalls all streams at once.
- Model requests that arrive while the startup model catalog is still loading wait for it. If loading fails, Responses requests go to Copilot unchecked, and the catalog retries at most every 30 seconds.
- `GHC_PROXY_GO_GITHUB_TOKEN` takes precedence over `github_token.txt` at startup. Unset it before restarting if you want a logout to persist. The proxy ignores `GITHUB_TOKEN`.
- `api-key.txt` is the local client key, generated on first use by default. Keep the default loopback binding. The server speaks plain HTTP, and any local process can access management and export endpoints. Non-loopback listening requires the API key. The WebUI and management calls require a loopback connection. Exports assume IPv4 loopback.

## Build and test

Use Go 1.27 and the standard library. Run from the repository root.

```sh
go build ./cmd/ghc-proxy-go
pwsh -NoProfile -File scripts/check.ps1
```

On macOS and Linux, run `go vet ./...` and `GHC_E2E=1 go test -race -count=1 ./...` for the test suite. See [release instructions](docs/RELEASE.md) for packaging.

For browser assertions, set `GHC_TEST_BROWSER` to a Chromium executable that supports headless `--dump-dom`, then run `go test -count=1 -v ./internal/webui`. This uses an isolated profile and synthetic API responses.

To update the bundled Codex CLI 0.177.4 template, capture `codex debug models --bundled | jq '.models'` as UTF-8 in a new versioned JSON file under `internal/codex`. Check its SHA-256, update the embed path, checksum and version references, then rerun the checks. Verify the exported pair with `codex debug models` in an isolated `CODEX_HOME` before shipping.

See the [V1 plan](docs/PLAN-v1.md) for protocol coverage, limitations and pending real-device checks.
