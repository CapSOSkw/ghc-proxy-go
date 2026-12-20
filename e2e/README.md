# V1 end-to-end acceptance

Run from the repository root with Go 1.27. The suite is skipped during
`scripts/check.ps1` unless you set `GHC_E2E=1`.

```powershell
$env:GHC_E2E = '1'
go test -count=1 -v ./e2e
```

The test builds the real proxy with `CGO_ENABLED=0`, starts it on an ephemeral
loopback port, and points all three upstream URLs at an in-process fake. The
proxy creates its API key and saves the fake login in a temporary configuration
directory. The test stops the proxy and removes the directory at cleanup.

The HTTP assertions cover device login, updating the model catalog, JSON and
SSE for Chat, Responses, and Messages, local token counting, recorded usage,
client exports, and logout. The fake checks that the proxy sends Copilot
credentials without forwarding the local API key. Negative checks reject
missing keys, foreign Host headers, and Chat requests for Responses-only models
before those requests reach the fake.

To include the browser run, install Node.js 20+ and Microsoft Edge. Install only
the test package; Playwright uses the installed Edge (`msedge`).

```powershell
npm ci --prefix e2e --ignore-scripts --no-audit --no-fund
$env:GHC_E2E = '1'
$env:GHC_E2E_EDGE = '1'
go test -count=1 -v ./e2e
```

The browser run uses the same binary and a fresh instance of the fake. It
authorizes the displayed device code in a local browser tab, refreshes the
models, generates requests from the dashboard origin, and checks the Codex
catalog preview. The four screenshots in [artifacts](artifacts/) show the device
code and signed-in dashboard at 1280 px and 390 px. Rerunning Edge replaces them.
