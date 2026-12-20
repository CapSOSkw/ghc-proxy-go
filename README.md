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

### Continue after a large image or audio history triggers HTTP 413

Retry the failed turn in the same Codex conversation. The proxy first sends the full Responses request. If the provider rejects its size with HTTP 413 or a structured size error before any output, the proxy can retry once on the same connection to the client. It replaces the oldest eligible inline images and audio clips with text markers in the outgoing copy. It keeps the latest user message, text, tool calls, call IDs and pending tool results. The original conversation stays on the client.

The retry aims for the smaller of 28 MiB and 87.5% of the rejected body. Actual provider limits vary. **Recent requests** shows the size change and how many attachments were omitted. The model cannot inspect the omitted media on that turn. Reattach a smaller copy if needed. If the current message or text alone is too large, reduce it before retrying. The local `max_body_bytes` limit still applies before forwarding.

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
  "recent_requests": 30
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
