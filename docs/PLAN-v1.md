# ghc-proxy-go V1 专家评估与实施计划

- 日期：2026-12-19
- 事项：General-AgentManager item 467（PM 任务 task_9f6fe7d4c814）
- 一手规范：`docs/reference/copilot-spec-reference.md`（由 m365-proxy-rust commit `330c801` 只读提取，下文简称「规范」，引用写作 §章节）
- 授权：Keyuan 已在 item 467 确认路线、仓库名和 V1 范围（e5162、e5169），并于 2026-12-19 16:59 +08 授权端到端并行推进到 GitHub 合并与 Release（item 467 e5198）。

## 1. 复述目标与问题

**目标**：在 `keyuanwu_microsoft/ghc-proxy-go` 用纯 Go（`CGO_ENABLED=0`）写一个只连 `github.com` GitHub Copilot 的本地代理。在 Windows 上一次交叉编译出 macOS ARM64、Windows、Linux 的 Release。Keyuan 在 Mac 上下载后可直接运行，让 Claude Code、Codex CLI 和 OpenAI SDK 通过它使用 Copilot 模型。

**问题**：现有 m365-proxy-rust 依赖 Windows 专属组件，且 Rust 版不能在 Windows 上合规交叉编译到 macOS（需要 Apple SDK 和 `ring` 的 C 工具链）。EMU 私有仓库又不能用 GitHub 托管 runner。所以需要一个无 C 依赖、只保留 Copilot 核心协议的新实现。

## 2. 四个专家问题

### 2.1 顶级专家会问、但还没人问的问题

| # | 问题 | 本计划的回答 |
| --- | --- | --- |
| Q1 | 从浏览器下载的 Mac 二进制会被 Gatekeeper 拦吗？ | 会。Go 链接器会给 darwin/arm64 产物自动加 ad-hoc 签名（已实测有 `LC_CODE_SIGNATURE`），所以不会因无签名被内核 SIGKILL。但浏览器下载会带 `com.apple.quarantine` 属性，未公证的程序首次运行会被拦。README 写明两种用法：用 `curl`/`gh release download` 下载（不带隔离属性），或运行 `xattr -d com.apple.quarantine ./ghc-proxy-go`。这是 Keyuan 真机手测项 M2。 |
| Q2 | `CGO_ENABLED=0` 时 Mac 上 DNS 和根证书还能走系统设置吗？ | 实测交叉编译产物链接了 `libSystem`、`libresolv`、`CoreFoundation`、`Security`。Go 在 darwin 上不经 cgo 也调用系统解析器和系统证书验证。因此 VPN 分流 DNS 和钥匙串里的企业根证书预计可用。此为推断，属手测项 M3。 |
| Q3 | 普通开发者常设的 `GITHUB_TOKEN` 会不会悄悄覆盖登录？ | 会。规范 §1.2 让环境变量优先，而 `GITHUB_TOKEN` 常是没有 Copilot 权限的 PAT。V1 只读专用变量 `GHC_PROXY_GO_GITHUB_TOKEN`，不读 `GITHUB_TOKEN`。 |
| Q4 | Go 标准库的默认值会不会弄坏长流式响应？ | 会，有五个坑：(1) `http.Client.Timeout` 会截断长流，不能设；(2) `http.Server.WriteTimeout` 同理，不能设；(3) `bufio.Scanner` 默认 64 KiB 行上限会在大的加密推理帧上报错，已在骨架 `internal/sse` 用无上限读取（32 MiB 保护）并测试 3 MiB 帧；(4) 转发客户端 `Accept-Encoding` 会让上游返回压缩流，改写 SSE 时就读不懂，必须删掉，由 Go 传输层自行处理；(5) `encoding/json` 默认把数字解成 float64，大整数会失真，改写请求时一律用 `httpx.Decode`（`UseNumber`）。 |
| Q5 | 改写 JSON 会不会改变字段顺序或内容，导致上游拒绝或缓存失效？ | `map[string]any` 重新序列化会按字母排序键。Copilot 不依赖键顺序，但 prompt cache 依赖消息内容，不依赖 JSON 键序，因此可接受。规则：不需要改写时原样转发原始字节；只在需要时解码改写。 |
| Q6 | 端口冲突时自动换端口安全吗？ | 不安全。导出的 Codex/Claude 配置里写死了端口，自动顺移会让客户端连到别的服务（本机 8314、8315 已被占用，已实测）。V1 默认 `127.0.0.1:8313`，被占用就报错退出并提示 `--port`。 |
| Q7 | 能否不靠真机证明 Mac 产物正确？ | 只能证明一部分。能证明：Mach-O 64 位 ARM64、可执行类型、含签名命令、只依赖系统库、`go vet` 在 darwin 目标下通过。不能证明：在 Mac 上能启动、登录和转发。后者全部标为「not verified; waiting for Keyuan's manual test」。 |
| Q8 | `go test -race` 在这台机器上能跑吗？ | 不能直接跑：Windows 上 `-race` 需要 cgo 和 C 编译器，本机没有 gcc/clang（已实测 `command not found`）。替代：并发代码写确定性的并发测试（多 goroutine + 计数断言）；由测试员尝试在本机 WSL Ubuntu 中跑 `-race`。若仍做不到，在报告中写明未运行。 |
| Q9 | 用 GitHub CLI 的公开 Client ID 和 VS Code 的编辑器头冒充官方客户端，有账号风险吗？ | 这是 m365-proxy-rust 现有做法，Keyuan 已在用。风险不因换语言改变。本计划不新增冒充面，也不扩大调用频率。 |
| Q10 | 只读 `models` 时 Codex 版本漂移怎么办？ | 本机实测 `codex-cli 0.177.4`，与内嵌模板版本一致。模板文件逐字节复制并记录 sha256；Codex 升级后需刷新模板（README 写明步骤）。 |

### 2.2 一手原始材料

1. 规范全文（§1–§7），尤其 §1.3 令牌刷新与 401/403 恢复、§3 三条端点、§4 Codex 清单、§5 本地安全、§6.2 裁剪议题。
2. m365-proxy-rust `330c801` 源码（只读），特别是 `crates/ghc-server/src/codex-0.177.4.json`（已逐字节复制，sha256 `305c733b…bcf5`）和 `crates/ghc-core/src/config.rs:362-388` 默认模型映射。
3. 本机实测：`go version go1.27.5 windows/amd64`；4 个目标交叉编译结果与 Mach-O 解析结果（见 §8）。
4. 知识库（只读，2026-12-19 复核）：`IKnew/Outputs/m365-proxy-rust macOS ARM64 可行性评估.md`（2026-12-19）、`IKnew/Outputs/m365-proxy-rust 加 CI 的条件调查.md`（2026-12-08，EMU 私有仓禁用托管 runner，Keyuan 决定不做 CI）、`IKnew/Outputs/m365-proxy-rust TSG.md`（2026-12-14，Codex 清单必需字段与 ultra/persistent）、`IKnew/Wiki/Systems/m365-proxy-rust.md`（2026-12-14，codex-catalog 下载会创建 api-key.txt 的坑）。

### 2.3 适用的专家方法与工具

- **契约先行、按包切块**：骨架固定 `internal/core` 接口和各包公开签名，各块只改自己的目录，因此可并行且无文件冲突。
- **假上游（httptest）黑盒测试**：每个协议块用 `httptest.Server` 模拟 Copilot，录制合成的 SSE 样本（不含真实 token），做黄金样本对比。
- **表驱动测试 + Go 原生模糊测试**：用于 SSE 解析、JSON 改写、shim 顺序。
- **确定性并发测试**：单飞刷新、设备流代际号、keepalive 写入互斥。
- **跨目标静态检查**：`GOOS=<target> go vet ./...` 和交叉 `go build`（`scripts/check.ps1`）。
- **二进制格式校验**：用 Go 标准库 `debug/macho`、`debug/pe`、`debug/elf` 写的 `tools/verifybin` 检查产物。
- **真实浏览器验收**：Playwright 驱动 Edge 跑 WebUI。
- **独立审查**：高风险路径由不写代码的 reviewer 审一轮，只有失败测试或具体故障场景能阻塞。

### 2.4 什么客观证据能证明结果正确

| 结果 | 证据 |
| --- | --- |
| 代码正确 | `scripts/check.ps1` 全绿输出（gofmt、5 组 vet、4 个交叉构建、`go test ./...`）；各块的假上游测试覆盖 §6 合同中的每条规则。 |
| 端到端可用 | 真实 Windows 二进制 + 假 Copilot 上游 + 临时端口：登录（假设备流）→ 刷新模型 → 三条端点流式/非流式各一次 → WebUI 最近请求显示；附命令与输出。 |
| WebUI 可用 | Playwright + Edge 截图与断言日志。 |
| Mac 产物格式正确 | `verifybin` 输出：magic `0xfeedfacf`、`CpuArm64`、`MH_EXECUTE`、有 `LC_CODE_SIGNATURE`、只依赖 `/usr/lib` 与 `/System/Library` 下的库。 |
| Release 完整 | 从 GitHub 重新下载全部资产，sha256 与 `SHA256SUMS.txt` 一致。 |
| Mac 真机可用 | 只能由 Keyuan 手测 M1–M6（§9）。在此之前一律写「not verified; waiting for Keyuan's manual test」。 |

## 3. 非目标（V1 不做）

LLMApi、Loki、GHE（`*.ghe.com`）、Windows 托盘/自启/DPAPI/WAM、本地 HTTPS 和自签 CA、自动更新器、请求正文落盘与请求详情页、`/v1/embeddings`、Anthropic→Responses 桥接（规范 Path 2）、Chat→Responses 桥接、客户端配置一键写入本机文件、多用户认证、局域网免密钥、GitHub Actions CI、macOS 公证（notarization）、Windows 代码签名。

## 4. §6.2 八项裁剪议题的决定

Keyuan 已授权「中间步骤随你发挥」，以下由 PM 按推荐决定，Keyuan 验收时可推翻。

| 编号 | 决定 | 理由 |
| --- | --- | --- |
| D1 端口 | 默认 `127.0.0.1:8313`；占用即报错退出，不顺移。 | 8314/8315 已占用（实测），8316 是 m365-proxy-rust 默认，8317 是 CLIProxyAPI 默认。导出配置写死端口，顺移会连错服务。 |
| D2 Anthropic 桥接 | 做 Path 1（直连 `/v1/messages` + 全部 shim + 孤立 `tool_result` 重试）和 Path 3（翻译到 `/chat/completions`，并修复末尾 `usage` 帧丢失）。不做 Path 2。只声明 `/responses` 的模型在 `/v1/messages` 上返回 400 `invalid_request_error`，提示改用 `/v1/responses`。 | Path 2 约 4000 行，是最大风险源；Claude Code 主要用 Claude 模型走 Path 1。 |
| D3 Chat→Responses 桥接 | 不做。只声明 `/responses` 的模型在 `/v1/chat/completions` 上返回 400 `unsupported_model`，提示改用 `/v1/responses`。不注入 `chat_completions_model_support`。 | Codex 用 `/v1/responses`；减少一个大桥接。 |
| D4 `/v1/responses` 的 `X-Initiator` | 发送。`input` 为数组且任一项 `role` 为 `assistant`，或 `type` 为 `function_call`、`function_call_output`、`custom_tool_call`、`custom_tool_call_output`、`reasoning` 时发 `agent`，否则发 `user`。字符串 `input` 发 `user`。 | 与 chat 和 messages 两条路径一致，避免续轮工具调用被算成用户发起的高级请求。属行为变化，列为手测观察项 M6。 |
| D5 客户端配置 | 只做「预览 + 下载 + 复制」。不写 `~/.codex` 或 `~/.claude`。 | 写用户配置是不可逆操作，V1 不需要。 |
| D6 embeddings / count_tokens | 不做 `/v1/embeddings`。做 `/v1/messages/count_tokens`，用本地轻量估算（不调上游、不引入分词库）。 | Claude Code 常调 count_tokens；估算对压缩判断足够。 |
| D7 配置目录 | `--config-dir` > `GHC_PROXY_GO_CONFIG_DIR` > `~/.ghc-proxy-go`（所有平台）。文件：`config.json`（可选）、`github_token.txt`、`api-key.txt`。 | 与 m365-proxy-rust 的 `~/.ghc-api-llmapi` 完全隔离。 |
| D8 可选登录与配置 | 保留 `account_type`（individual/business/enterprise）、`gh auth token` 导入、手动粘贴 token、`model_mappings`（默认值同 m365-proxy-rust）。 | 实现成本低。 |

## 5. 架构

单个二进制 `ghc-proxy-go`，只用 Go 标准库（V1 不引入第三方依赖；确需时先问 PM）。

```text
cmd/ghc-proxy-go        CLI：serve（默认）、login、version                     [D]
internal/core           跨块接口与类型（TokenSource、Upstream、Catalog…）      [骨架]
internal/config         配置目录、config.json、0600 原子写密钥文件               [骨架]
internal/sse            SSE 读写（无 64 KiB 行限）                               [骨架]
internal/httpx          错误信封、JSON 限长限深读取、凭据头剥离、Retry-After    [骨架]
internal/buildinfo      版本号（-ldflags -X 注入）                               [骨架]
internal/auth           设备流、GitHub token 存取、gh 导入、Copilot token 刷新   [A]
internal/upstream       Copilot HTTP 客户端、标准头、401/403 单次恢复            [B1]
internal/models         模型目录、映射、/v1/models 系列路由                       [B1]
internal/openai         /v1/chat/completions、/v1/responses                       [B2]
internal/anthropic      /v1/messages、/v1/messages/count_tokens                   [B3]
internal/codex          Codex 清单、config.toml、Claude 设置导出与路由           [C1]
internal/security       api-key、Host 防重绑定、Origin/CSRF、仅本机策略          [C2]
internal/server         组装、/health、/api/* 管理路由                            [D]
internal/reqlog         内存最近请求（默认及上限 30 条，只存元数据）                   [D]
internal/webui          内嵌单页 HTML（无外部 CDN）                                [D]
scripts/check.ps1       合并门禁（骨架）
scripts/build-release.ps1、tools/verifybin、docs/RELEASE.md                         [E]
```

中间件顺序（外到内）：`security.Guard`（Host → /health 放行 → 非 LLM 路由仅本机 → Origin/Sec-Fetch-Site → API key）→ `reqlog`（记录元数据、注入 `core.RequestMeta`、套用 `httpx.ApplyRetryAfterPolicy`）→ `ServeMux`。

## 6. 跨块合同（实现必须遵守）

每条规则的原始依据见规范对应章节。以下只写 Go 版的决定和差异。

### A — auth（规范 §1.1–§1.3）

- A1 设备流：Client ID `01ab8ac9400c4e429b23`，scope `read:user copilot`，端点用 `cfg.GitHubBaseURL`（测试可指向假服务）。轮询规则、`slow_down` +5 s、默认 `expires_in=900`、`interval=5` 同 §1.1。`device_code` 不得出现在日志、状态或任何响应中。
- A2 WebUI 状态机 `idle → starting → pending → completing → success | error`，并发幂等，取消/登出递增代际号，丢弃过期回调（§1.1）。
- A3 token 来源：`GHC_PROXY_GO_GITHUB_TOKEN` > `<dir>/github_token.txt`。不读 `GITHUB_TOKEN`。写文件只用 `config.WriteSecretFile`。
- A4 Copilot token：`GET {GitHubAPIBaseURL}/copilot_internal/v2/token`，8 个头见 §1.3（版本取 `cfg`）。提前 60 s 刷新；单飞；配置指纹校验；`refresh_in` 缺省 1800 s；token 只接受可见 ASCII。
- A5 `NeedsSignIn` 语义同 §1.3（只有 signed_out 或无限流等待头的 401/403/404 才算需要重新登录）。
- A6 `SubmitToken` 和 `ImportFromGH` 先换取 Copilot token 验证，成功后再落盘；失败保持原状态。`gh` 调用超时 10 s。

### U — upstream 与 models（规范 §1.3–§2.3、§3 公共约定）

- U1 `Do`：剥离客户端凭据头（`httpx.StripClientCredentials`），删除 `Accept-Encoding`，注入 §1.4 的 10 个头（含新的 UUID `X-Request-Id`），合并 `req.Header`。在写给客户端任何字节之前（即 `Do` 返回前）处理 401/403：按 §1.3 分类，`insufficient_scope`、`sso_required`、`rate_limited` 不刷新直接返回；其余调用 `RefreshAfterRejection` 一次并重发一次；拿不到新 token 或重发失败就返回首个响应。`rate_limited` 时把等待秒数写入响应的 `Retry-After`。记录 `LastRejection`。
- U2 路径照抄 `req.Path` 拼到 `cfg.CopilotBaseURL()`，不加不减 `/v1`。
- U3 `NewHTTPClient`：`Proxy` 默认 `http.ProxyFromEnvironment`，配置 `upstream_proxy` 时改用该地址；默认只用 HTTP/1.1（每个空闲主机最多保留 32 个连接），`upstream_http2` 为 true 时才开启 HTTP/2，无 `Client.Timeout`，`ResponseHeaderTimeout` 用 `cfg.UpstreamReadTimeout`；响应体空闲超过 `UpstreamReadTimeout` 时中止。不跟随跨主机重定向。
- U4 连接重试：仅在 connect 类错误、尚未发出请求体时，按 `min(2^n, 8)` s 退避；默认 0 次（同 §3）。
- M1 目录：`GET /models`，只保留有字符串 `id` 的对象，`Raw` 加 `"provider":"copilot"`；失败保留旧目录。启动、登录成功后、`EnsureLoaded`（目录为空时第一次 `/v1/models`）和手动刷新时拉取；登出清空。
- M2 `Resolve`：目录内 ID 不改写；否则 exact，再最长 prefix。
- M3 路由输出格式同 §2.3（`/v1/models` 单项含 `id/object/type/created/created_at/owned_by/display_name/provider`；未找到返回 404 `model_not_found`；`/v1/models/full/` 返回原始对象；`POST /v1/models/full/refresh` 强制刷新，仅本机由 C2 保证）。

### B2 — openai（规范 §3.1、§3.2）

- O1 chat：模型经 `Resolve`。模型声明 `/chat/completions` 才转发 `POST /chat/completions`；只声明 `/responses` 时返回 400 `unsupported_model`（D3）。目录里找不到模型时照常转发，由上游判定。
- O2 chat 头：`Copilot-Vision-Request`、`X-Initiator` 规则同 §3.1。
- O3 chat 流：逐帧修正 `tool_calls`（补 `content:null`、压缩稀疏 `index`、补 `arguments:""`）；`choices:[]` 的末尾 `usage` 帧原样透传并记入 `RequestMeta.SetUsage`；上游 EOF 前没有 `[DONE]` 且无传输错误时补发；空闲满 `SSEKeepaliveInterval` 发 `: keepalive`。非流式响应也提取 usage。
- O4 responses：容错解析（去 `\r`/`\n` 再试）；模型须声明 `/responses`，否则 400 `unsupported_model`；Vision 检测同 §3.2；`X-Initiator` 按 D4；工具清洗（描述补全、`image_generation` 恒删、非 `gpt-` 模型删 `web_search`）。
- O5 responses 流：机制 A `ItemIdStabilizer`（必做）、B 前置宽限窗（默认 0.5 s，上限 5 s 且不超过 keepalive 间隔；已提交 200 后的上游错误用平铺 `event: error`，绝不伪造 `response.failed`）、C 前输出期静默重试一次（缓冲上限 256 KiB）。机制 D（encrypted_content 恢复）V1 不做。首个终态事件即记 usage，之后客户端断开不算取消。
- O6 客户端断开时取消上游请求（context 传递）。

### B3 — anthropic（规范 §3.3）

- N1 路由：模型声明 `/v1/messages` → Path 1；否则模型只声明 `/responses` → 400（D2）；否则 → Path 3。
- N2 Path 1 头：`anthropic-version`（默认 `2023-06-01`）、`anthropic-beta` 透传、Vision、`X-Initiator`。
- N3 Path 1 shim 严格按 §3.3 Step 1–6 的顺序：去推理载体 → 删 `x-anthropic-billing-header:` system 块 → thinking `enabled`→`adaptive` 与 effort 映射（仅当模型 `ReasoningEfforts` 非空）→ effort 白名单（不在列表就删整个 `output_config`）→ 顶层 15 字段白名单（规范 §3.3 写作 16 为计数错误，以 shims.rs:11-27 的 15 项为准）+ 删 `ephemeral` 的 `cache_control.scope` → `max_tokens` 兜底。
- N4 孤立 `tool_result` 重试：400 且错误体同时含 `tool_use_id` 和 `tool_result`，最多 3 次，规则同 §3.3。
- N5 流式保活用 `event: ping`。
- N6 Path 3 翻译同 §3.3，并**修复已知缺陷**：收到 `finish_reason` 时只暂存，直到末尾 `usage` 帧、`[DONE]` 或 EOF 才发 `message_delta`（带 `output_tokens`）和 `message_stop`。必须有测试：`finish_reason` 在倒数第二帧、`usage` 在 `choices:[]` 末帧时，`message_delta.usage.output_tokens` 不为 0。
- N7 `count_tokens`：本地估算，不调上游。算法：对 `system`、`messages`（text、tool_result、tool_use.input 的 JSON）、`tools`（JSON）的 UTF-8 文本，ASCII 每 4 字符记 1，非 ASCII 每字符记 1，向上取整；`tools` 非空时 `claude*` 加 346、`grok*` 加 480；非 Claude 模型乘 1.05（`grok*` 乘 1.03）。返回 `{"input_tokens": N}`。

### C1 — codex（规范 §4）

- X1 候选过滤、去重、空目录兜底（`gpt-6.1-sol`）同 §4.1。
- X2 模板匹配四级优先、字段覆写、`upgrade`/`availability_nux` 置 null 同 §4.2。
- X3 `ultra`/`persistent` 合并与 `multi_agent_reasoning_effort` 补齐同 §4.3。必须有测试：`gpt-6.3-astra` 输出含 `shell_type`、`ultra`、`persistent`、`xhigh`、`multi_agent_version:"v2"`、`model_messages`。
- X4 `config.toml` 格式同 §4.4，provider 名 `ghc-proxy-go`，`base_url = "http://127.0.0.1:<port>/v1"`。Claude 设置：`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:<port>","ANTHROPIC_AUTH_TOKEN":"<key>"}}`。
- X5 路由：`GET /api/client-configs/export` 返回三项内容（预览直接用此返回，不再请求）；`GET /api/client-configs/download/{target}` 带 `Content-Disposition`。两者 `Cache-Control: no-store`。
- X6 如有条件，用本机 `codex debug models` 在隔离的 `CODEX_HOME` 里验证导出文件可解析（不碰 `~/.codex`）。

### C2 — security（规范 §5）

- S1 `api-key.txt`：32 字节随机数的 64 位小写 hex，`RequireAPIKey` 时缺失才生成，`config.WriteSecretFile` 落盘。
- S2 取 key 顺序：`Authorization: Bearer`（空值不回退）> `x-api-key` > `x-goog-api-key`；`subtle.ConstantTimeCompare`。失败时 `/v1/messages*` 用 Anthropic 信封，其余用 OpenAI 信封，`code: local_authentication_error`。
- S3 管道顺序同 §5.2 第 1–5 步。Host 白名单：`localhost`、`127.0.0.1`、`::1`、本机主机名、本机网卡 IP、`cfg.AllowedHosts`。非 LLM 路由（`/`、`/api/*`、`/v1/models/full/refresh`）只许 loopback 对端。浏览器同源（loopback 对端且 `Origin` 等于 `http://<Host>`，或 `Sec-Fetch-Site: same-origin` 且 `Referer` 同源）访问 LLM 路由免 key，跨站一律 403。
- S4 `CheckStartup`：非 loopback 监听且 `RequireAPIKey=false` 时拒绝启动。
- S5 `IsLLMPath`：`/v1/`、`/chat/completions`、`/responses`、`/models` 前缀（不含 `/v1/models/full/refresh` 的仅本机属性，它两者都要满足）。

### D — server、reqlog、webui、cmd

- W1 管理路由（全部 `no-store`，仅本机由 C2 保证）：`GET /api/providers/status`（`auth.Status` + `upstream.LastRejection` + 目录数量与上次刷新时间与错误 + 版本 + 监听地址）、`POST /api/auth/copilot/github/device-login`（202）、`POST /api/auth/copilot/github/cancel`、`POST /api/auth/copilot/github/logout`、`POST /api/auth/copilot/github/token`（body `{"token":"..."}`）、`POST /api/auth/copilot/github/import-gh`、`GET /api/requests/recent?limit=N`。
- W2 WebUI 单页：状态卡（登录态、token 过期时间、最近错误）、登录（设备流显示 user_code 和链接、倒计时、取消、登出、gh 导入）、模型（列表 + 刷新按钮 + 端点/上下文上限）、最近请求（表格，自动刷新）、客户端配置（Codex 清单/config.toml/Claude 设置预览、下载、复制）。无外部 CDN；所有动态文本用 `textContent`，不用 `innerHTML` 拼接。
- W3 reqlog 只存 `core.RequestRecord` 元数据，不存正文、token 或 key。
- W4 CLI：`serve`（默认，`--host --port --config-dir --account-type --log-level`）、`login`（终端设备流）、`version`。启动日志打印 WebUI 地址。

### E — 发布工具

- R1 `scripts/build-release.ps1 -Version vX.Y.Z`：`CGO_ENABLED=0 -trimpath -ldflags "-s -w -X …Version=… -X …Commit=…"` 构建 darwin/arm64、windows/amd64、linux/amd64、linux/arm64；打包 `ghc-proxy-go_<ver>_darwin_arm64.tar.gz`、`…_windows_amd64.zip`、`…_linux_amd64.tar.gz`、`…_linux_arm64.tar.gz`（tar 内文件为可执行权限 0755）和 `SHA256SUMS.txt`；输出到 `dist/`。拒绝在脏工作区或未打 tag 的提交上构建正式版本（可加 `-AllowDirty` 用于测试）。
- R2 `tools/verifybin`：检查 Mach-O（magic `0xfeedfacf`、`CpuArm64`、`MH_EXECUTE`、有 `LC_CODE_SIGNATURE`、依赖库只在 `/usr/lib/` 或 `/System/Library/`）、PE（AMD64、控制台子系统）、ELF（静态、对应架构），并校验 `SHA256SUMS.txt`。在 tar 内的 0755 权限也要检查。
- R3 `docs/RELEASE.md`：发布与回滚步骤（§10）。

## 7. 拆单、依赖与并行

| 块 | 只能改的路径 | 依赖 | 高风险 |
| --- | --- | --- | --- |
| S 骨架（PM） | 全部初始文件 | 无 | 是 |
| A | `internal/auth/**` | S | 是 |
| B1 | `internal/upstream/**`、`internal/models/**` | S | 是 |
| B2 | `internal/openai/**` | S | 是 |
| B3 | `internal/anthropic/**` | S | 是 |
| C1 | `internal/codex/**` | S | 否 |
| C2 | `internal/security/**` | S | 是 |
| D | `internal/server/**`、`internal/reqlog/**`、`internal/webui/**`、`cmd/**`、`README.md` | S | 是（server） |
| E | `scripts/build-release.ps1`、`tools/verifybin/**`、`docs/RELEASE.md` | S | 是 |
| T 集成测试 | `e2e/**`（新目录） | A–E 全部合并 | 否 |
| O 发布 | 无代码；GitHub tag 与 Release | T 通过 + 审查 + Operator Gate | 是（对外） |

规则：

- A–E 共 8 块在骨架推送后同时开工，各自独立子工作区、分支和 PR，基于 PM 分支 `keyuanwu_microsoft/ghc-proxy-go-pm`，PR 目标 `main`。
- 各块只依赖 `internal/core` 接口和骨架签名，测试用假实现，不等别的块。
- 不改 `go.mod`（不加依赖）、不改 `internal/core`、`internal/config`、`internal/sse`、`internal/httpx`。确需改动时问 PM，由 PM 单独提 PR。
- 骨架 PR 用 merge commit 合入（保留提交号），子分支因此无冲突。

## 8. 验证门禁

### 8.1 每个 PR（合并前）

1. 实施者本地运行 `pwsh -NoProfile -File scripts/check.ps1`，附完整输出（无 CI，按 Keyuan 2026-12-09 决定）。
2. 新增代码必须带测试，覆盖 §6 对应合同的每一条规则；流式路径用假上游。
3. 在 `.orca/high-risk-paths` 命中时（`Test-ReviewNeeded.ps1`），派独立 reviewer（antigravity / gemini-4-neon-high）审一轮；只有失败测试或具体故障场景能阻塞；作者修复后由 PM 复核。
4. PM 按本计划做意图验收后合并。

### 8.2 合并后集成（T）

1. `main` 上 `scripts/check.ps1` 全绿。
2. 端到端：构建 Windows 二进制，用假 Copilot 上游（设备流、token、models、chat、responses、messages 全模拟）和临时端口（避开 8313、8315 和 8318）启动，覆盖登录 → 刷新模型 → 三条端点流式与非流式 → 最近请求。
3. WebUI：Playwright + Edge，断言状态、设备流 user_code 显示、模型刷新、最近请求、配置预览；附截图。
4. 尝试在 WSL 中跑 `go test -race ./...`；做不到就写明原因。

### 8.3 交叉编译与产物

- 已实测（2026-12-19，本 PM，临时目录探针，非仓库代码）：`CGO_ENABLED=0` 下 darwin/arm64、windows/amd64、linux/amd64、linux/arm64 均构建成功；darwin/arm64 产物 `magic=0xfeedfacf cpu=CpuArm64 type=Exec`，`LC_CODE_SIGNATURE: true`，依赖 `/usr/lib/libSystem.B.dylib`、`/usr/lib/libresolv.9.dylib`、`CoreFoundation`、`Security`。
- Release 前对正式产物重跑 `verifybin`。

## 9. Keyuan 真机手测项（Apple Silicon Mac）

在 Keyuan 手测前，以下各项状态均为「not verified; waiting for Keyuan's manual test」。

| # | 手测项 | 通过标准 |
| --- | --- | --- |
| M1 | 解压后 `./ghc-proxy-go version` | 打印 v0.1.0 |
| M2 | 浏览器下载的包首次运行 | 若被 Gatekeeper 拦，`xattr -d com.apple.quarantine` 后可运行；`gh release download` 下载的包直接可运行 |
| M3 | `./ghc-proxy-go` 启动后打开 `http://127.0.0.1:8313/`，设备流登录 | 显示 user_code，授权后状态变为已登录，模型列表非空（验证 DNS/证书/代理环境） |
| M4 | Codex：下载清单与 config.toml 后 `codex debug models` 和一次真实对话 | 清单可解析；`gpt-6.3-astra` 的 ultra/persistent 可选；对话成功 |
| M5 | Claude Code：设置 `ANTHROPIC_BASE_URL` 与 token 后对话（含工具调用） | 成功；WebUI 最近请求显示 token 用量 |
| M6 | `/v1/responses` 续轮发 `X-Initiator: agent`（D4）后的计费表现 | Copilot 用量页无异常（观察项） |

## 10. 发布与回滚

- 发布前：T 通过；E 的 PR 已审查；Operator Gate 记录（approval = item 467 e5198，review = 对 E 与发布脚本的独立审查结论，rollback = 本节步骤）经 `scripts/Test-OperatorGate.ps1` 校验通过；dispatcher 另行核对原始来源。
- 发布：在 `main` 的合并提交上打 `v0.1.0` tag，`build-release.ps1 -Version v0.1.0`，`verifybin`，`gh release create v0.1.0 dist/* --title v0.1.0 --notes-file …`（标注 macOS 未经真机验证），再 `gh release download` 到临时目录逐个校验 sha256。
- 回滚：Release 有问题时 `gh release delete v0.1.0 --yes --cleanup-tag`（首个版本，无旧 Latest 可回退）；代码有问题时 revert 对应合并提交并另发补丁版本。不改写 `main` 历史。

## 11. 未验证项

- macOS 真机行为（M1–M6）。
- `go test -race`（本机无 C 编译器）。
- 真实 Copilot 上游是否接受 D4 的 `X-Initiator` 和 count_tokens 估算精度对 Claude Code 压缩的影响。
- Linux 产物只做格式校验，未在 Linux 上运行（可选：WSL 冒烟）。

## 12. 留给 Keyuan 验收时拍板的小决定

1. D4：`/v1/responses` 发送 `X-Initiator`（已按发送实现）。
2. D1：默认端口 8313。
3. D7：配置目录 `~/.ghc-proxy-go`，不读 `GITHUB_TOKEN`。
4. 是否需要 linux/arm64 包（已顺带产出）。
5. 后续是否做 Anthropic→Responses 桥接（Path 2）以便用 GPT 模型跑 Claude Code。
