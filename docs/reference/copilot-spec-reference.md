# GitHub Copilot Proxy 技术参考规范（提取自 `m365-proxy-rust`）

- **提取基线**：`m365-proxy-rust` commit `330c801`（只读代码审查，未修改仓库文件，未读取本机任何真实凭证或密钥）
- **适用目标**：新项目 `ghc-proxy-go`（Go 全平台、纯 `github.com` GitHub Copilot V1）的 PM 架构设计与拆单输入
- **严格排除范围**：Microsoft LLMApi、Loki、GHE (`*.ghe.com`)、Windows 托盘/自启/DPAPI/WAM/本地自签 HTTPS CA

---

## 1. GitHub Copilot Device Flow 登录与 Session Token 管理

### 1.1 OAuth Device Flow 常量与端点（代码已证实）

| 项目 | 值 | 源文件与行号 |
| --- | --- | --- |
| OAuth Client ID | `01ab8ac9400c4e429b23`（GitHub CLI 公开 Client ID） | `crates/ghc-core/src/config.rs:23`, `crates/ghc-auth/src/copilot_auth.rs:30` |
| OAuth Scope | `read:user copilot` | `crates/ghc-auth/src/copilot_auth.rs:292` |
| 获取设备码端点 | `POST https://github.com/login/device/code` | `crates/ghc-auth/src/copilot_auth.rs:282-295` |
| 轮询换取 Access Token 端点 | `POST https://github.com/login/oauth/access_token` | `crates/ghc-auth/src/copilot_auth.rs:380-409` |
| `grant_type` | `urn:ietf:params:oauth:grant-type:device_code` | `crates/ghc-auth/src/copilot_auth.rs:402-405` |
| 请求编码与必需头 | `application/x-www-form-urlencoded`；`Accept: application/json`；单次超时 `30s` | `crates/ghc-auth/src/copilot_auth.rs:288-294, 398-407` |

**设备码响应字段**（`crates/ghc-auth/src/copilot_auth.rs:323-349`）：
- 必填非空：`device_code`（敏感值，严禁打印到日志或暴露给前端）、`user_code`、`verification_uri`。
- 默认值：`expires_in` 默认 `900` 秒，`interval` 默认 `5` 秒。

**轮询循环与错误处理规则**（`crates/ghc-auth/src/copilot_auth.rs:389-475`）：
1. 每次轮询前先等待 `interval` 秒；总耗时超过 `expires_in` 返回超时错误。
2. 网络错误、非 2xx 状态码、非法 JSON 响应均视为可重试，继续下一轮等待。
3. 响应 JSON 含 `error` 字段时的状态转移：
   - `authorization_pending`：继续等待。
   - `slow_down`：`interval = interval + 5` 秒（防溢出），继续等待。
   - `expired_token` / `access_denied` / 其他 OAuth 错误：立即终止轮询并返回失败（展示 `error_description`，缺失时回退错误码）。
4. 响应 JSON 含非空 `access_token`：轮询成功，返回长期 GitHub OAuth Token。

**非阻塞 WebUI 会话状态机**（`crates/ghc-auth/src/copilot_auth.rs:931-1297`）：
- 状态流转：`idle -> starting -> pending -> completing -> success | error`。
- 并发幂等：处于 `starting`、`completing` 或未过期的 `pending` 时，重复调用启动接口直接复用当前会话状态。
- 取消/登出防护：维护单调递增 `generation`；取消或登出时递增 `generation` 并中止后台轮询任务，防止过期轮询回调覆盖新状态。
- 安全边界：`PublicDeviceFlowStatus` 类型层面不包含 `device_code`，对外仅返回 `status`, `user_code`, `verification_uri`, `expires_in`, `interval`, `started_at`, `expires_at`, `completed_at`, `error`, `message`。

### 1.2 GitHub Token 存储、加载优先级与导入方式（代码已证实）

- **默认配置目录**（`crates/ghc-core/src/paths.rs:10, 44-57, 163-179`）：
  - 覆盖顺序：CLI `--config-dir` > 环境变量 `GHC_API_CONFIG_DIR` > 默认路径（Windows `%APPDATA%\ghc-api-llmapi`，macOS/Linux `~/.ghc-api-llmapi`）。
- **Token 加载优先级**（`crates/ghc-auth/src/copilot_auth.rs:33-36, 114-132`）：
  1. 环境变量 `GITHUB_TOKEN`（非空 trim 后，`source = "environment"`）。
  2. 文件 `<config_dir>/github_token.txt`（trim 后，`source = "file"`）。
- **可选扩展登录方式**：
  - `gh` CLI 导入：执行 `gh auth token --hostname github.com`（超时 `10s`，`crates/ghc-auth/src/copilot_auth.rs:1902-1945`）。
  - 手动提交 Token：先调用 Copilot Token 换取接口验证成功，再落盘写入 `github_token.txt`；验证失败则回滚内存状态（`crates/ghc-server/src/routes/dashboard.rs:690-724`）。
- **已知安全坑点（建议 Go 版改进）**：`m365-proxy-rust` 写 `github_token.txt` 使用普通 `fs::write`（`crates/ghc-auth/src/copilot_auth.rs:68-74`），未像 `api-key.txt` 那样在 Unix 设置 `0600`。`ghc-proxy-go` 应对两者统一使用 `0600`（owner-only）权限落盘。

### 1.3 Copilot Session Token 换取、刷新与 401/403 恢复（代码已证实）

| 项目 | 值 | 源文件与行号 |
| --- | --- | --- |
| 换取端点 | `GET https://api.github.com/copilot_internal/v2/token` | `crates/ghc-core/src/config.rs:20`, `crates/ghc-auth/src/copilot_auth.rs:786-789` |
| 超时 | `30s` | `crates/ghc-auth/src/copilot_auth.rs:792` |
| 默认 `refresh_in` | `1800` 秒（上游缺失或非法时回退） | `crates/ghc-auth/src/copilot_auth.rs:42, 862-866` |
| 提前刷新窗口 | `60` 秒（`now >= token_expires_at - 60` 即触发刷新） | `crates/ghc-auth/src/copilot_auth.rs:39, 582-585, 771` |
| Token 格式校验 | 仅接受非空可见 ASCII 字符（`is_ascii_graphic`），防止注入非法 HTTP Header | `crates/ghc-auth/src/copilot_auth.rs:604-606, 845-850` |

**换取请求必需 Header**（`crates/ghc-auth/src/copilot_auth.rs:148-182`）：
```text
Content-Type: application/json
Accept: application/json
Authorization: token <github_token>
Editor-Version: vscode/1.93.0
Editor-Plugin-Version: copilot-chat/0.26.7
User-Agent: GitHubCopilotChat/0.26.7
X-GitHub-Api-Version: 2025-04-01
X-VSCode-User-Agent-Library-Version: electron-fetch
```
默认版本常量见 `crates/ghc-core/src/config.rs:26-32`：`DEFAULT_VSCODE_VERSION = "1.93.0"`、`DEFAULT_COPILOT_VERSION = "0.26.7"`、`DEFAULT_API_VERSION = "2025-04-01"`。

**并发控制与状态语义**（`crates/ghc-auth/src/copilot_auth.rs:608-623, 665-755, 757-924`）：
- 单飞互斥锁（`refresh_lock`）串行化换取请求，持有缓存代际号 `generation`。
- 计算配置指纹 `context_fingerprint(github_token, source, github_api_base_url, copilot_api_base_url, account_type)`：换取结束写回前二次比对指纹，若期间发生登出/切换账号则丢弃结果。
- 区分临时失败与凭证失效（`crates/ghc-core/src/state.rs:86-97`）：
  - `needs_sign_in()` 仅在 `last_error == "signed_out"` 或 Token 端点返回 HTTP `401/403/404` 且**无**限流等待头（`Retry-After` / `X-RateLimit-Reset`）时为 `true`。
  - 网络错误、5xx、429 或带限流等待头的 403 不清除登录态。

**上游模型请求 401/403 单次自动恢复**（`crates/ghc-upstream/src/dispatch.rs:169-331, 344-457`）：
1. 每个逻辑客户端请求进入时创建单次恢复预算（`copilot_request_scope`），最多触发一次强制刷新重发。
2. 仅在**响应头阶段**（未向客户端写出任何流式字节前）拦截上游 401/403。
3. 基于标准响应头分类拒绝原因（不解析响应体文案）：
   - `WWW-Authenticate: Bearer error="insufficient_scope"` -> `insufficient_scope`（**不刷新**，直接透传）
   - `X-GitHub-SSO: required; ...` -> `sso_required`（**不刷新**，直接透传）
   - `status == 403` 且存在未来 `Retry-After` 或 `X-RateLimit-Remaining: 0` + 未来 `X-RateLimit-Reset` -> `rate_limited`（**不刷新**，透传并将等待秒数写入 `Retry-After`）
   - `error="invalid_token"` 或未分类 401/403 -> 调用 `refresh_after_rejection(lease)`：
     - 若并发请求已完成刷新（`generation` 已变且新 token 未过期且不同于旧 token），直接复用新 token。
     - 否则强制刷新一次，拿到不同 token 后用新 token 重发原请求一次；重发失败或拿不到新 token 则原样返回首次 401/403 响应。

### 1.4 Copilot API Base URL 与模型请求必需 Header（代码已证实）

**Base URL 推导规则**（`crates/ghc-core/src/models.rs:1366-1377`, `crates/ghc-core/src/config.rs:71`）：
- `account_type == "individual"`（默认）-> `https://api.githubcopilot.com`
- `account_type == "business"` -> `https://api.business.githubcopilot.com`
- `account_type == "enterprise"` -> `https://api.enterprise.githubcopilot.com`
- 允许显式配置 `copilot_api_base_url` 覆盖（去除尾部 `/`）。

**发往 Copilot API 的通用 Header**（`crates/ghc-auth/src/copilot_auth.rs:186-227`, `crates/ghc-upstream/src/dispatch.rs:33-39, 366-387`）：
1. **必须先剥离客户端凭据头**（大小写不敏感）：`authorization`, `x-api-key`, `api-key`, `cookie`, `proxy-authorization`。
2. 注入以下固定/动态 Header：
```text
Authorization: Bearer <copilot_session_token>
Content-Type: application/json
Copilot-Integration-Id: vscode-chat
Editor-Version: vscode/<vscode_version>
Editor-Plugin-Version: copilot-chat/<copilot_version>
User-Agent: GitHubCopilotChat/<copilot_version>
OpenAI-Intent: conversation-panel
X-GitHub-Api-Version: <api_version>
X-Request-Id: <uuid-v4>
X-VSCode-User-Agent-Library-Version: electron-fetch
```
3. **条件 Header**：
   - `Copilot-Vision-Request: true`：仅当请求体含图像（或 Anthropic->Responses 桥接含 `document`）时设置。
   - `X-Initiator: user | agent`：计费与配额归因关键头（详见第 3 节各端点差异）。
   - Anthropic 直连路径额外透传 `anthropic-version`（默认 `2023-06-01`）和 `anthropic-beta`（`crates/ghc-server/src/routes/anthropic.rs:386-407`）。

---

## 2. 模型列表拉取、过滤映射与 `/v1/models` 输出

### 2.1 上游 `/models` 拉取（代码已证实）

- **请求**：`GET <copilot_base>/models`，超时 `30s`，携带 1.4 节全部 Copilot Editor Headers + `Authorization: Bearer <copilot_token>`（`crates/ghc-upstream/src/dispatch.rs:42, 704-773`）。
- **解析与过滤**：读取 JSON 顶层 `data` 数组，仅保留为对象且拥有字符串 `id` 字段的条目；为每条记录打标 `"provider": "copilot"`（`crates/ghc-core/src/models.rs:915-923`）。
- **失败容错**：未登录、换取 token 失败、网络错误或非 2xx 时返回空列表（非致命，不阻塞服务启动）。
- **触发时机**：
  - 服务启动初始化时拉取一次（`crates/ghc-cli/src/lib.rs:701-704`）。
  - Device Flow 登录成功、手动 token 登录成功、登出后自动刷新（`crates/ghc-auth/src/copilot_auth.rs:1115-1119`, `crates/ghc-server/src/routes/dashboard.rs:668, 714`）。
  - 首次请求 `GET /v1/models` 且内存目录为空时懒加载刷新（`crates/ghc-server/src/routes/openai.rs:83-86`）。
  - 手动调用 `POST /v1/models/full/refresh` 强制刷新（`crates/ghc-server/src/routes/openai.rs:173-176`）。

### 2.2 元数据增强与模型名映射规则（代码已证实）

1. **`chat_completions_model_support` 端点补齐**（`crates/ghc-core/src/config.rs:420-425`, `crates/ghc-core/src/models.rs:842-888`）：
   - 默认规则：前缀匹配 `gpt-`（大小写不敏感）。
   - 若命中模型的 `supported_endpoints` 缺少 `/v1/chat/completions`，则注入该项并记录为「由配置注入」（用于后续判断该模型是否需要走 Responses Chat Bridge，见 3.1 节）。
2. **入站模型名映射 `model_mappings`**（`crates/ghc-core/src/config.rs:325-389`, `crates/ghc-core/src/state.rs:378-392`）：
   - **已存在于目录的模型 ID 永不改写**。
   - 不在目录中时，先查 `exact` 精确映射，再查 `prefix` 前缀映射。
   - 典型用途：兼容 Claude Code 短别名（`opus`/`sonnet`/`haiku`）及带日期后缀的 Claude ID（如 `claude-sonnet-4-5-20250929`）。

### 2.3 对外模型端点输出格式（代码已证实）

| 路由 | 输出格式 | 源文件与行号 |
| --- | --- | --- |
| `GET /v1/models`, `GET /models` | `{"object": "list", "data": [ ... ], "has_more": false}` | `crates/ghc-server/src/routes/openai.rs:62-63, 82-136` |
| `GET /v1/models/{model_id}`, `GET /models/{model_id}` | 命中返回单个模型对象；缺失返回 `404` + OpenAI `model_not_found` 错误体 | `crates/ghc-server/src/routes/openai.rs:68-69, 138-162` |
| `GET /v1/models/full/`, `GET /models/full/` | `{"object": "list", "data": [ <原始 Copilot 模型对象> ]}`（保留 `supported_endpoints`, `capabilities.limits`, `capabilities.supports.reasoning_effort` 等完整元数据） | `crates/ghc-server/src/routes/openai.rs:64-65, 164-171`, `crates/ghc-core/src/models.rs:823-828` |
| `POST /v1/models/full/refresh` | 强制重新拉取并返回最新完整目录（仅限本机 loopback 调用） | `crates/ghc-server/src/routes/openai.rs:66-67, 173-176`, `crates/ghc-server/src/middleware.rs:140` |

**`/v1/models` 单项 JSON 字段**（`crates/ghc-server/src/routes/openai.rs:92-109`）：
```json
{
  "id": "gpt-4o",
  "object": "model",
  "type": "model",
  "created": 0,
  "created_at": "1970-01-01T00:00:00Z",
  "owned_by": "Azure OpenAI",
  "display_name": "GPT-4o",
  "provider": "copilot"
}
```
注：同时提供 `object`/`created`/`owned_by`（OpenAI SDK 必需）和 `type`/`created_at`/`display_name`（Anthropic SDK `/v1/models` 兼容）。

---

## 3. 三条核心推理端点精确规范

**公共约定**（`crates/ghc-server/src/routes/common.rs:186-235`, `crates/ghc-core/src/config.rs:546-548`）：
- **SSE 响应头**：`Content-Type: text/event-stream; charset=utf-8`、`Cache-Control: no-cache`、`X-Accel-Buffering: no`。
- **默认上游读超时**：`1800` 秒（`upstream_read_timeout`）；SSE 保活间隔：`30` 秒（`sse_keepalive_interval`，设为 `0` 关闭）。
- **连接重试**：仅在可重试传输错误（connect/timeout）且未发送下游数据时按指数退避 `min(2^attempt, 8)` 秒重试（默认 `max_connection_retries = 0`）。
- **上游路径前缀差异（关键坑点）**：
  - Chat Completions -> `POST <copilot_base>/chat/completions`（**无 `/v1`**）
  - Embeddings -> `POST <copilot_base>/embeddings`（**无 `/v1`**）
  - Models -> `GET <copilot_base>/models`（**无 `/v1`**）
  - Responses -> `POST <copilot_base>/v1/responses`（**有 `/v1`**，尽管 `/models` 元数据可能写 `/responses`）
  - Anthropic Messages -> `POST <copilot_base>/v1/messages`（**有 `/v1`**）

---

### 3.1 OpenAI `POST /v1/chat/completions`（及 `/chat/completions`）

**源文件**：`crates/ghc-server/src/routes/openai.rs:476-1531`，`crates/ghc-protocol/src/openai_responses/chat_bridge.rs:1-888`。

1. **Header 判定**（`crates/ghc-server/src/routes/openai.rs:592-623`）：
   - `Copilot-Vision-Request: true`：任一 `messages[*].content` 数组包含 `type == "image_url"`。
   - `X-Initiator`：任一 `messages[*].role` 为 `"assistant"` 或 `"tool"` -> `"agent"`，否则 `"user"`。
2. **原生路径 vs Responses Bridge 路由判定**（`crates/ghc-server/src/routes/openai.rs:492-517`）：
   - 若模型在 `/models` 中原生声明 `/chat/completions`（或非配置注入的 `/v1/chat/completions`）-> 直接转发 `POST /chat/completions`。
   - 若模型仅声明 `/responses`（或 `/v1/responses`）且命中 `chat_completions_model_support` -> 走 **Chat -> Responses Bridge**（`chat_completions_to_responses_payload_for_model` 转发 `POST /v1/responses`，流式通过 `ResponsesToChatStreamTranslator` 翻译回 Chat Completions SSE，非流式通过 `responses_to_chat_completion` 转换）。
3. **流式工具调用归一化（关键坑点）**（`crates/ghc-protocol/src/openai_responses/chat_bridge.rs:505-543`, `crates/ghc-server/src/routes/openai.rs:1039`）：
   - Copilot 流式 `delta.tool_calls` 存在三个与严格 OpenAI SDK 不兼容的边界情况，必须逐 chunk 修正：
     1. `delta` 含 `tool_calls` 但缺失 `content` 键 -> 补 `"content": null`。
     2. 上游 `tool_calls[*].index` 可能稀疏跳跃（如 `0, 2, 5`）-> 维护 `tool_index_map` 按首次出现顺序压缩为连续 `0, 1, 2...`。
     3. `function` 含 `name` 但缺失 `arguments` 键 -> 补 `"arguments": ""`。
4. **流式末尾空 `choices: []` 的 `usage` 帧处理（重点核查）**：
   - **原生 `/v1/chat/completions` 流式路径**（`crates/ghc-server/src/routes/openai.rs:1037-1074`）：
     - 上游 Copilot 末尾常返回 `{"id":"...","choices":[],"usage":{"prompt_tokens":...,"completion_tokens":...,"prompt_tokens_details":{"cached_tokens":...}}}`。
     - `normalize_stream_tool_calls` 在 `choices` 为空时安全空转，**不丢弃该帧**。
     - 代理在 `choices` 处理之外独立读取 `chunk["usage"]`（提取 `prompt_tokens`, `completion_tokens`, `prompt_tokens_details.cached_tokens`），随后将完整 chunk 以 `data: {serialized}\n\n` **原样透传**给客户端，并由 `ChatResponseAccumulator::push`（`crates/ghc-protocol/src/openai_anthropic/streaming.rs:256-260`）独立记录 `usage`。
   - **流结束保底**：若上游 EOF 前未收到 `data: [DONE]` 且未发生传输错误，代理主动补发 `data: [DONE]\n\n`（`crates/ghc-server/src/routes/openai.rs:1085-1087`）。
   - **SSE 保活帧**：空闲满 `sse_keepalive_interval` 发送 `: keepalive\n\n`（`crates/ghc-server/src/routes/openai.rs:1004-1010`）。
   - **Responses Bridge 流式路径**：在收到 `response.completed` 时发出带 `finish_reason` 和 `usage` 的最后一个 chunk（合并在同一帧，不额外拆空 `choices` 帧），随后补发 `data: [DONE]\n\n`（`crates/ghc-protocol/src/openai_responses/chat_bridge.rs:774-818, 851-857`）。

---

### 3.2 OpenAI `POST /v1/responses`（及 `/responses`）

**源文件**：`crates/ghc-server/src/routes/openai.rs:1537-2727`、`crates/ghc-server/src/routes/openai/responses_relay.rs:1-205`、`crates/ghc-protocol/src/openai_responses/{tool_filters,item_id_stabilizer,pre_header_grace,pre_output_retry,encrypted_content}.rs`。

1. **入站校验与预处理**：
   - 容错 JSON 解析：直接解析失败时，尝试剔除原始字节中的 `\r`/`\n` 后二次解析（兼容个别客户端带未转义换行的请求体，`crates/ghc-server/src/routes/openai.rs:1537-1554`）。
   - 能力检查：模型必须在目录中声明 `/responses` 或 `/v1/responses`，否则返回 `400 unsupported_model`（`crates/ghc-server/src/routes/openai.rs:1659-1671`）。
   - Vision 探测：检查 `input[*].type == "input_image"` 或 `input[*].content[*].type == "input_image"`（`crates/ghc-server/src/routes/openai.rs:1556-1573`）。
   - **注意 `X-Initiator` 差异**：`m365-proxy-rust` 在原生 `/v1/responses` 路由中**未**设置 `X-Initiator`（仅调用 `get_copilot_headers(enable_vision)`，`crates/ghc-server/src/routes/openai.rs:1703, 1795`）；而在 Anthropic->Responses 桥接中设置了 `X-Initiator`（`crates/ghc-server/src/routes/anthropic.rs:1690`）。`ghc-proxy-go` PM 需确认是否保持此行为或为 `/v1/responses` 补齐基于 `input` 历史角色判断的 `X-Initiator`。
   - **工具清洗（Copilot 踩坑点）**（`crates/ghc-protocol/src/openai_responses/tool_filters.rs:15-116`）：
     1. `normalize_responses_tool_descriptions`：将顶层 `tools` 及 `input[*].tools`（递归 `namespace.tools`）中**显式为空白字符串**的 `description` 替换为 `"Tool: <name>."` 或 `"Tools in the <name> namespace."`（缺失或非空则不动）。
     2. `filter_responses_web_search_tools`：始终移除 `type == "image_generation"`；当模型名不以 `gpt-`（忽略大小写）开头时移除 `type == "web_search"`；保留 `web_search_preview` 及其他工具。

2. **四大流式稳定性机制（Copilot + Codex CLI 踩平的关键坑点）**：
   - **机制 A — `ItemIdStabilizer`（Copy-on-Write ID 稳定化）**（`crates/ghc-protocol/src/openai_responses/item_id_stabilizer.rs:13-141`）：
     - **原因**：Copilot 后端对每帧的 `item.id` / `item_id` 重新加密，导致同一 `output_index` 在 `added` / `delta` / `done` / `completed` 帧中 ID 变化，Codex CLI 等客户端会错乱。
     - **做法**：按 `output_index` 记录首次出现的非空字符串 ID，后续涉及该 `output_index` 的 `response.output_item.added/done`（`item.id`）、事件顶层 `item_id` 以及终态 `response.completed/incomplete/failed` 的 `response.output[index].id` 统一重写为首个 ID；未变化时直接零拷贝透传原始字节。
   - **机制 B — Pre-header Grace Window（D1–D6）**（`crates/ghc-protocol/src/openai_responses/pre_header_grace.rs:6-123`, `crates/ghc-server/src/routes/openai.rs:1697-1784, 2099-2356`）：
     - 仅当 `stream: true` 且 `sse_keepalive_interval > 0` 时启用；有效等待时长 `min(clamp(responses_pre_header_grace, 0.0, 5.0), sse_keepalive_interval)`，默认 `0.5s`。
     - 若在窗口内收到上游 `2xx`：直接流式透传（不发多余 keepalive）。
     - 若在窗口内收到上游 `4xx/5xx`：保留真实 HTTP 状态码与错误体返回给客户端。
     - 若窗口超时仍未收到响应头：立即向下游提交 HTTP `200 text/event-stream` 并发送 `: keepalive\n\n` 防止客户端首字节超时，后台继续等待上游并周期发 keepalive；若客户端提前断开则取消上游请求。
     - 若提交 HTTP 200 后上游才返回 HTTP 错误或传输错误：发送平铺格式 `event: error\ndata: {"type":"error","code":"upstream_error","message":"...","param":null,"sequence_number":0,"status":<http_code>,"retry_after":"..."}\n\n`（绝不伪造 `response.failed`）。
   - **机制 C — `PreOutputRetryState`（前输出期静默重试）**（`crates/ghc-protocol/src/openai_responses/pre_output_retry.rs:10-331`, `crates/ghc-server/src/routes/openai.rs:2442-2712`）：
     - 仅缓存前导无实质输出事件（`response.created`, `response.in_progress`, `response.queued`），总缓冲上限 `256 KiB`；一旦出现其他事件或超限立即提交刷出并进入直通模式。
     - 若提交前收到无 `output` 的 `response.failed`（且非 `invalid_request_body` / `invalid_request_error` 且未收到独立 `error` 事件），可在重试预算内静默重放一次上游请求；重放失败则刷出原始缓冲错误。
   - **机制 D — 可选 `encrypted_content` 解密失败恢复**（`crates/ghc-protocol/src/openai_responses/encrypted_content.rs:11-274`，默认关闭 `auto_remove_encrypted_content_on_parse_error: false`）：
     - 仅在 HTTP 400 或前输出 SSE 错误精确匹配 `code == "invalid_request_body"` 且文案匹配两类解密失败句式时触发一次。
     - 递归深度上限 32：对 `*_call_output` 原地剥离 `encrypted_content`（若清空则填占位符避免孤立）；对其他含 `encrypted_content` 项（如 `reasoning` 或 `*_call`）直接删除，并二次遍历删除对应 `call_id` 的配对输出。
   - **流终态与客户端早断处理**（`crates/ghc-server/src/routes/openai/responses_relay.rs:138-204`）：
     - 收到首个上游终态事件（`response.completed`, `response.incomplete`, `response.failed`, `error`）即记录 token 用量与状态；即使客户端在终态帧发送后立刻断开，也视为完成而非 `499` 取消（commit `85f7f1e`）。

---

### 3.3 Anthropic `POST /v1/messages`（及 `/v1/messages/count_tokens`）

**源文件**：`crates/ghc-server/src/routes/anthropic.rs:83-3496`、`crates/ghc-protocol/src/anthropic_direct/{shims,content_filters,orphaned_tools}.rs`、`crates/ghc-protocol/src/wire_profiles.rs`、`crates/ghc-protocol/src/openai_anthropic/{translator,streaming}.rs`、`crates/ghc-protocol/src/anthropic_responses/{request,response,sse_translator}.rs`。

#### 路由三分流决策树（`crates/ghc-server/src/routes/anthropic.rs:457-555`）

```text
POST /v1/messages (严格 JSON 校验 + 模型名映射)
  ├─ 1. 模型声明 supported_endpoints 包含 "/v1/messages" 且 !redirect_anthropic
  │     └─> 【Path 1: Direct Anthropic】POST <copilot_base>/v1/messages (含 Copilot Shims)
  ├─ 2. 否则，模型声明 "/responses" 或 "/v1/responses" 且 anthropic_responses.compat_enabled
  │     └─> 【Path 2: Anthropic -> Responses Bridge】POST <copilot_base>/v1/responses
  └─ 3. 否则（仅支持 Chat Completions 的模型）
        └─> 【Path 3: Anthropic -> Chat Completions 翻译】POST <copilot_base>/chat/completions
```

#### Path 1: Direct Anthropic `/v1/messages`（Copilot Claude 模型主力路径）

**核心事实**：对 Copilot Provider，`native_passthrough` 永远为 `false`（`crates/ghc-server/src/routes/anthropic.rs:516-520`）。Copilot 的 `/v1/messages` 端点比官方 Anthropic API 更严格，**必须**按以下精确顺序执行预处理：

1. **请求头**（`crates/ghc-server/src/routes/anthropic.rs:386-407, 578-601`）：
   - 继承 Copilot 通用 Header。
   - `anthropic-version`：默认 `"2023-06-01"`，客户端有传非空值则覆盖。
   - `anthropic-beta`：客户端有传非空值则原样透传。
   - `Copilot-Vision-Request: true`：任一 `messages[*].content[*].type == "image"`。
   - `X-Initiator`：任一 `messages[*].role == "assistant"` -> `"agent"`，否则 `"user"`。

2. **请求体预处理与 Shims 精确顺序**（`crates/ghc-server/src/routes/anthropic.rs:318-384, 507-523, 610-629`）：
   - **Step 1 — 清除推理载体**：`strip_reasoning_carriers_from_messages_payload_owned`（仅当跨桥接历史会话混用时防泄露）。
   - **Step 2 — System Prompt 清洗**（`crates/ghc-protocol/src/anthropic_direct/content_filters.rs:11, 94-175`）：
     - **关键**：当 `system` 为数组时，必须删除所有 `type == "text"` 且 `text` 以 `"x-anthropic-billing-header:"` 开头的块（Claude Code CLI 自动注入，Copilot 上游会拒绝或异常）。
     - 按需应用 `system_prompt_remove` / `system_prompt_add` / `tool_result_suffix_remove`。
   - **Step 3 — Thinking 协议转换**（`crates/ghc-protocol/src/anthropic_direct/shims.rs:78-124`）：
     - 条件：从 `/models` 元数据查得当前模型的 `capabilities.supports.reasoning_effort` **非空**，且请求包含 `thinking.type == "enabled"`。
     - 动作：
       1. 将 `thinking` 替换为 `{"type": "adaptive"}`。
       2. 若 `output_config.effort` 缺失或为 `null`，按 `thinking.budget_tokens` 映射并写入：
          - `0 < budget < 4096` -> `"low"`
          - `budget == 0`（或省略）或 `4096 <= budget < 16384` -> `"medium"`
          - `budget >= 16384` -> `"high"`
          （客户端已显式提供非空 `output_config.effort` 时保留客户端值。）
       3. 若 `budget > 0` 且 `max_tokens <= budget`，将 `max_tokens` 抬升至 `budget + min(16384, budget)`。
   - **Step 4 — Effort 策略白名单过滤**（`crates/ghc-protocol/src/anthropic_direct/shims.rs:39-57`）：
     - 若存在非空 `output_config.effort`，检查该值是否**精确**存在于模型的 `supported_reasoning_efforts` 列表中；若不存在，**直接删除整个 `output_config` 顶层键**（不做降级改写）。
   - **Step 5 — Copilot 顶层字段白名单与 `cache_control.scope` 清洗**（`crates/ghc-protocol/src/anthropic_direct/shims.rs:11-27, 126-213`）：
     - 顶层仅保留 16 个字段：`model`, `messages`, `max_tokens`, `system`, `metadata`, `stop_sequences`, `stream`, `temperature`, `top_p`, `top_k`, `tools`, `tool_choice`, `thinking`, `service_tier`, `output_config`（其余未知字段全部丢弃）。
     - 遍历 `tools[*]`、`system[*]`、`messages[*].content[*]`：若对象含 `cache_control` 且 `cache_control.type == "ephemeral"`，**删除 `cache_control.scope` 键**（Copilot 不支持 Anthropic 新增的 `scope` 属性，会报 400）。
   - **Step 6 — `max_tokens` 头寸兜底**（`crates/ghc-protocol/src/anthropic_direct/shims.rs:224-242`）：
     - 若仍保留 `thinking.budget_tokens > 0` 且 `max_tokens <= budget_tokens`，再次将 `max_tokens` 设为 `budget + min(16384, budget)`。

3. **错误恢复与流式转发**：
   - **孤立 `tool_result` 自动清理重试**（最多 3 次，`crates/ghc-server/src/routes/anthropic.rs:605, 888-901`, `crates/ghc-protocol/src/anthropic_direct/orphaned_tools.rs:14-150`）：
     - 命中条件：`HTTP 400` 且错误体同时包含 `tool_use_id` 和 `tool_result`。
     - 提取被拒 ID（先匹配 `"unexpected \`tool_use_id\` found in \`tool_result\` blocks: "` 后标识符，失败则扫描全部 `toolu_[A-Za-z0-9_-]+`）。
     - 从所有 `role == "user"` 数组消息中移除匹配的 `tool_result` 块（若导致消息 `content` 为空则删除整条消息），重新发送请求。
   - **不重试其他 4xx/5xx**：直接返回上游状态码和原始 JSON。
   - **流式保活与透传**：等待响应头超时（`sse_keepalive_interval`）或流空闲时发送 Anthropic 标准心跳帧 `event: ping\ndata: {"type": "ping"}\n\n`（`crates/ghc-server/src/routes/anthropic.rs:81, 650-714, 1035, 1257-1263`）。

#### Path 2: Anthropic -> OpenAI Responses 桥接（Copilot GPT/Grok 跑 Claude Code）

- **线协议选择**（`crates/ghc-core/src/models.rs:1190-1217`, `crates/ghc-protocol/src/wire_profiles.rs:103-139, 206-225`）：
  - `grok-*` -> `copilot_public_responses`（`tools_in_input: false`, `supports_temperature: false`, `supports_top_p: false`, `stable_ids: false`, `reasoning_efforts: [low, medium, high, xhigh]`）。
  - 其他 Copilot 模型 -> `copilot_responses_lite`（`tools_in_input: true`, `native_server_tools_in_input: false` 即 `web_search` 必须留顶层 `tools`, `supports_prompt_cache_breakpoint: false`, `supports_temperature: false`, `supports_top_p: false`, `supports_message_phase: true`, `supports_reasoning_context: true`, `default_text_verbosity: "low"`, `stable_ids: false`, `reasoning_efforts: [none, low, medium, high, xhigh, max]`）。
- **Thinking/Effort 映射**（`crates/ghc-protocol/src/anthropic_responses/request.rs:949-1078`）：
  - 优先采用客户端 `output_config.effort`（若在 profile 支持列表中）。
  - 否则映射 `thinking`：`disabled -> none/low`，`adaptive|auto -> high`，`enabled` 按 `budget_tokens` 映射：`>=30000 -> max`, `>=16000 -> xhigh`, `>=8000 -> high`, `>=3000 -> medium`, 否则 `low`。
- **`cache_control` 处理**（`crates/ghc-protocol/src/anthropic_responses/request.rs:77-130`）：`copilot_responses_lite` 不支持显式 cache breakpoint（记为 sidecar 告警并省略）；`copilot_public_responses` 转为 `prompt_cache_breakpoint: {"mode": "explicit"}`。
- **`tool_use` / `tool_choice`**：支持 `auto -> "auto"`, `any -> "required"`, `none -> "none"`, `tool -> {"type": "function", "name": ...}`，并对超长或非法字符工具名/call_id 通过 `IdentifierCodec` 做双向编码映射（`crates/ghc-protocol/src/anthropic_responses/request.rs:1080-1155`）。

#### Path 3: Anthropic -> OpenAI Chat Completions 翻译回退（及已发现坑点）

- 请求转换（`crates/ghc-protocol/src/openai_anthropic/translator.rs:81-313`）：`system` 剥离含 `x-anthropic-billing-header` 块后转 `role: "system"`；`tool_result` 拆为独立 `role: "tool"` 消息；`tool_use` 转为 `assistant.tool_calls`（`input` JSON 序列化为 `arguments`）；`thinking` 块合并进文本；`tool_choice.type == "any"` 映射为 `"required"`。
- 非流式响应转换（`crates/ghc-protocol/src/openai_anthropic/translator.rs:316-422`）：`finish_reason` 映射 `stop -> end_turn`, `length -> max_tokens`, `tool_calls -> tool_use`, `content_filter -> refusal`；`input_tokens = prompt_tokens - cached_tokens`，`cache_read_input_tokens = cached_tokens`。
- **已证实坑点（`m365-proxy-rust` 存量缺陷，Go 版必须修复）**：
  - 在 `crates/ghc-protocol/src/openai_anthropic/streaming.rs:73-79, 209-231` 中，`translate_chunk_to_anthropic_events` 在 `choices` 为空时直接返回空事件列表，且在收到 `finish_reason` 帧时立刻发出 `message_delta` + `message_stop`。
  - 当 Copilot `/chat/completions` 将 `finish_reason` 放在倒数第二帧、将 `usage` 放在末尾 `choices: []` 帧时，服务端统计层（`crates/ghc-server/src/routes/anthropic.rs:3408-3422`）能记到 token，但发给 Anthropic 客户端的 `message_delta.usage.output_tokens` 会丢失为 `0`。
  - **Go 版建议**：在 Anthropic<-Chat 流式翻译器中，收到 `finish_reason` 时暂存 `stop_reason` 并延迟发送 `message_delta` + `message_stop` 直到后续末尾 `usage` 帧到达或收到 `[DONE]` / EOF。

#### `POST /v1/messages/count_tokens`（代码已证实）

- 纯本地估算（不请求 Copilot 上游，`crates/ghc-server/src/routes/anthropic.rs:101-227`）：基于模型 BPE 分词统计 `system` + `messages`（`text`/`tool_result`/`tool_use.input`）+ `tools`（非空时 `claude*` 加 346、`grok*` 加 480 基础开销）；非 Anthropic 厂商乘以系数（`grok*` ×1.03，其余 ×1.05）。返回 `{"input_tokens": N}`。

---

## 4. Codex Model Catalog JSON 导出格式与关键字段

**源文件**：`crates/ghc-server/src/client_configs.rs:130-141, 251-274, 330-385, 685-713, 750-983`、`crates/ghc-server/src/codex-0.177.4.json`、`crates/ghc-server/tests/client_configs_v2_tests.rs:600-652`（commit `313ce89` 修复）。

### 4.1 候选模型过滤规则（代码已证实）

1. **厂商筛选** `is_codex_gpt_model(id)`（`crates/ghc-server/src/client_configs.rs:132-141`）：
   - 仅保留前缀为 `gpt-`、`o1`、`o3`、`o4`、`codex`（忽略大小写）的模型。
   - 明确排除：含 `embedding` / `text-embedding`、`claude`、`gemini`、`mistral`、`codestral`、`ministral`、`grok`、`llama`、`deepseek`、`qwen`、`phi-`。
2. **协议筛选** `is_codex_catalog_candidate()`（`crates/ghc-server/src/client_configs.rs:272-274`）：
   - 必须通过 `is_codex_gpt_model`，且 `supported_endpoints` 包含 `/responses` 或 `/v1/responses`（或端点列表为空）。
3. **去重与空兜底**（`crates/ghc-server/src/client_configs.rs:878-915`）：
   - 按 `id.to_ascii_lowercase()` 去重（首次出现胜出）。
   - 若目录为空，兜底生成一条 `selected_model`（默认 `gpt-6.1-sol`）条目，保证导出的 JSON 始终有效。

### 4.2 模板快照驱动机制与 Codex 0.177.4 必需字段（代码已证实）

Codex CLI `0.177.4` 对 `model_catalog_json` 的反序列化非常严格，缺失字段（尤其是 `shell_type`）会直接解析报错。`m365-proxy-rust` 在 commit `313ce89` 中将原本手拼精简 JSON 改为**基于内嵌官方模板快照合并**：

- **内嵌快照**：`crates/ghc-server/src/codex-0.177.4.json`（由 `codex debug models --bundled | jq '.models'` 导出，含 15 个模型模板：`gpt-6.3-astra`, `gpt-6.2-sol`, `gpt-6.2-astra`, `gpt-6-astra`, `gpt-6.1-sol`, `gpt-6.1-terra`, `gpt-6-sol`, `gpt-6-luna`, `gpt-5.6-sol`, `gpt-5.6-terra`, `gpt-5.6-luna`, `gpt-daybreak-blue-latest`, `gpt-daybreak-red-latest`, `gpt-5.5`, `codex-auto-review`）。
- **模板匹配优先级**（`crates/ghc-server/src/client_configs.rs:751-794`）：
  1. `slug` 精确匹配模板 `t["slug"]`。
  2. 剥离 provider 后缀后的 `base` 精确匹配模板。
  3. 家族后缀匹配：`CODEX_FAMILY_TEMPLATES`：`-sol -> gpt-6.1-sol`、`-astra -> gpt-6-astra`、`-luna -> gpt-6-luna`、`-terra -> gpt-6.1-terra`。
  4. 通用兜底模板：`gpt-5.5`。

- **顶层输出结构**：`{"models": [ <ModelEntry>, ... ]}\n`（pretty JSON + 尾换行）。
- **关键字段与覆写规则**（`crates/ghc-server/src/client_configs.rs:797-874`）：

| 字段 | 来源与覆写规则 | 备注 / 坑点 |
| --- | --- | --- |
| `slug` | 覆写为 `model.id` | 唯一标识，决定发往代理的 `model` 字段 |
| `display_name` | 覆写为可读标签（同名冲突时追加 `(<id>)`） | — |
| `description` | 覆写为 `"<display_name> (GitHub Copilot, <id>)"` | — |
| `shell_type` | **保留自模板**（值 `"unified_exec"`） | **Codex 0.177.4 必填**，缺失报 `missing field shell_type` |
| `visibility` | 强制 `"list"` | 确保在 Codex 模型选择器中可见 |
| `supports_reasoning_summaries` | 强制 `true` | — |
| `supported_in_api` | 保留自模板（`true`） | — |
| `priority`, `support_verbosity`, `default_verbosity`, `truncation_policy`, `apply_patch_tool_type`, `web_search_tool_type`, `experimental_supported_tools`, `input_modalities`, `base_instructions`, `model_messages`, `use_responses_lite`, `tool_mode` | **全部保留自模板** | 承载 Codex 客户端工具能力、截断策略与模式指令 |
| `context_window` / `max_context_window` | 从上游 `/models` `min(max_context_window_tokens, max_prompt_tokens)` 覆写；缺失时默认 `272000` | 两字段同步写入 |
| `max_output_tokens` | 从上游 `/models` `max_output_tokens` 覆写；缺失时默认 `128000` | — |
| `upgrade`, `availability_nux` | 当 `template["slug"] != model.id` 时置 `null` | 避免非同名模型触发错误升级弹窗 |

### 4.3 `gpt-6.3-astra` 的 `ultra` 与 `persistent` 模式精确合并逻辑（代码已证实）

`crates/ghc-server/src/client_configs.rs:820-859` 与 `crates/ghc-server/tests/client_configs_v2_tests.rs:635-650`：

1. **上游 effort 过滤**：定义客户端模式集合 `is_mode = {"ultra", "persistent"}`。上游 `/models` 的 `reasoning_efforts` 若为空则回退 `["low", "medium", "high"]`；过滤掉 `is_mode` 后，优先从模板 `supported_reasoning_levels` 复制对应项（保留官方 `description`），否则生成 `{"effort": e, "description": "<e> reasoning"}`。
2. **`default_reasoning_level` 选取**：若合并列表中包含 `"medium"` 则选 `"medium"`，否则取列表第一项。
3. **`ultra` 模式依赖的线协议 effort 自动补齐（关键坑点）**：
   - 检查模板 `supported_reasoning_levels` 是否含 `"ultra"` 且模板声明了 `multi_agent_reasoning_effort`（例如 `gpt-6.3-astra` / `gpt-6-astra` 为 `"xhigh"`）。
   - 若当前 `levels` 未包含该 `multi_agent_reasoning_effort`，**必须从模板补齐该条目**（如追加 `xhigh`）。否则 Codex 0.177.4 运行 `ultra` 模式时会因找不到对应线协议 effort 而静默降级替换。
4. **追加客户端模式条目**：将模板 `supported_reasoning_levels` 中所有 `is_mode` 条目（`ultra` 以及 6.3 Astra 独有的 `persistent`）按模板顺序追加到 `levels` 末尾。
5. **保留模式指令**：模板中的 `multi_agent_version: "v2"`、`multi_agent_reasoning_effort: "xhigh"` 及 `model_messages`（含 `multi_agent`、`persistent_instructions`、`persistent_turn_budget`）保持完整，不可裁剪。

### 4.4 配套 Codex `config.toml` 格式（代码已证实）

`crates/ghc-server/src/client_configs.rs:953-983`：
```toml
model_provider = "ghc-api"
model = "<selected_codex_model>"
model_catalog_json = "<path/to/codex-model-catalog-<port>.json>"

[model_providers.ghc-api]
name = "ghc-api"
base_url = "http://127.0.0.1:<port>/v1"
wire_api = "responses"
requires_openai_auth = false
http_headers = { "x-api-key" = "<local_api_key>" }
```

---

## 5. 本地代理认证、监听策略与极简单页 WebUI 最小后端 API

### 5.1 本地 API Key 管理与鉴权规则（代码已证实）

**源文件**：`crates/ghc-auth/src/local_access.rs:22-252, 479-595`、`crates/ghc-server/src/middleware.rs:65-141, 309-677`。

- **密钥文件**：`<config_dir>/api-key.txt`，启动时若 `require_api_key == true` 且文件不存在则自动生成（不覆盖已有文件）。
- **格式**：32 字节密码学随机数编码为 64 位小写十六进制 `[0-9a-f]{64}`；Unix 权限 `0600`；轮换采用写入 `.tmp` 后原子替换。
- **常量时间比对**：防止时序侧信道攻击（Go 版直接用 `crypto/subtle.ConstantTimeCompare`）。
- **入站提取优先级**（`crates/ghc-auth/src/local_access.rs:177-215`）：
  1. `Authorization: Bearer <key>`（大小写不敏感匹配前缀 `bearer `；**重要**：若存在 `Authorization: Bearer   ` 空值，直接返回空字符串，**不**回退到后续 Header）。
  2. `x-api-key: <key>`
  3. `x-goog-api-key: <key>`
- **鉴权失败错误信封**（`crates/ghc-server/src/middleware.rs:504-521`）：
  - `/v1/messages*` 路径返回 `401` + `{"type": "error", "error": {"type": "authentication_error", "code": "local_authentication_error", "message": "..."}}`（Anthropic 格式）。
  - 其他路径返回 `401` + `{"error": {"type": "authentication_error", "code": "local_authentication_error", "message": "..."}}`（OpenAI 格式）。

### 5.2 请求中间件安全管道（精确执行顺序，代码已证实）

`crates/ghc-server/src/middleware.rs:309-677`：
1. **Host 头校验（防 DNS Rebinding，覆盖全部路由含 `/health`）**：剥离端口和 IPv6 方括号后小写比对，仅放行 `localhost`, `127.0.0.1`, `::1`, 本机主机名/本机网卡 IP 及配置的 `allowed_hosts`；拒绝返回 `403 host_not_allowed`。
2. **`/health` 公开探测**：通过 Host 校验后免鉴权放行。
3. **非 LLM 路径（WebUI 与管理 API）**：默认仅允许 loopback（`127.0.0.1/8`, `::1`, `::ffff:127.0.0.1`）访问；任何涉及登录/登出/凭据/导出配置/刷新模型的路由（`is_host_local_only`）强制仅限 loopback。
4. **Browser Origin / `Sec-Fetch-Site` 防 CSRF 校验**（当 `require_api_key == true` 访问 LLM 路径时）：
   - 带 `Origin` 头：仅当 peer 为 loopback 且 `Origin == "<scheme>://<host>"` 放行，否则 `403 browser_origin_rejected`。
   - 无 `Origin` 但带 `Sec-Fetch-Site`：`cross-site`/`same-site` 直接 `403`；`same-origin` 需校验 `Referer` 同源且仅 loopback 免 Key。
5. **本地 API Key 校验**：匹配失败返回 `401`。
6. **JSON 嵌套深度与请求体上限**：JSON 请求扫描原始字节限制最大嵌套 `100` 层（防栈溢出）；模型 POST 路由按可配置上限（默认 1 GiB，实例总缓冲预算 256 MiB）限流。
7. **响应后置钩子**：对 `status >= 400` 透传上游 `Retry-After`；若 `Retry-After` 为纯数字且 `> 60` 秒，附加 `x-should-retry: false`（防止 Claude Code/SDK 长时间无意义阻塞重试）。

### 5.3 默认端口与监听策略（代码已证实）

- **默认配置**（`crates/ghc-core/src/config.rs:527-529`, `crates/ghc-cli/src/args.rs:69-75`）：
  - `address`: `"127.0.0.1"`（仅本机监听）
  - `port`: `8316`（注：Keyuan 本机在运行实例通过配置指定在 `8315`，但仓库代码默认常量为 `8316`）
  - `local_access.require_api_key`: `true`
- **安全启动守卫**（`crates/ghc-cli/src/lib.rs:506-517`）：若监听非 loopback 地址且 `require_api_key == false`（且无多用户认证），拒绝启动并退出码 `1`。
- **端口占用策略**（`crates/ghc-server/src/listener.rs:198-222, 270-281`）：`m365-proxy-rust` 采用 `bind_first_free` 从目标端口起每次 `+1` 寻找空闲端口并直接持有该 listener（无 TOCTOU 竞争）。

### 5.4 极简单页 WebUI 所需的最小后端 API 端点（代码已证实来源 + 精简建议）

基于 `crates/ghc-server/src/routes/{health,dashboard,openai}.rs` 与 `crates/ghc-server/templates/dashboard.html` 的实际调用盘点，去掉 LLMApi/Loki/GHE/WAM/请求历史存储/ACP Agent/自动更新器后，极简单页 WebUI 完成「登录 -> 看模型 -> 导出配置（含 Codex 清单）」闭环仅需以下 **9 个端点**（全部管理写操作与导出接口均强制 loopback-only 且加 `Cache-Control: no-store`）：

| 方法与路径 | 用途 | 对应 `m365-proxy-rust` 参考 |
| --- | --- | --- |
| `GET /` | 返回嵌入二进制的极简单页 HTML（零外部 CDN 依赖） | `crates/ghc-server/src/routes/dashboard.rs:38, 181` |
| `GET /health` | 存活探测 + Copilot 配置/登录/模型数摘要 | `crates/ghc-server/src/routes/health.rs:27, 32-107` |
| `GET /api/providers/status` | 轮询登录态、Device Flow 状态（`user_code`/`verification_uri`/倒计时）、最近错误与 401/403 拒绝记录（**不含任何 token 或 `device_code`**） | `crates/ghc-server/src/routes/dashboard.rs:55, 339-462` |
| `POST /api/auth/copilot/github/device-login` | 启动非阻塞 GitHub Device Flow，返回 `202` + `PublicDeviceFlowStatus` | `crates/ghc-server/src/routes/dashboard.rs:68-71, 726-754` |
| `POST /api/auth/copilot/github/cancel` | 取消进行中的 Device Flow 轮询 | `crates/ghc-server/src/routes/dashboard.rs:66, 80-83, 961-983` |
| `POST /api/auth/copilot/github/logout` | 删 `github_token.txt`、清内存 token 与模型目录 | `crates/ghc-server/src/routes/dashboard.rs:67, 84-87, 1002-1025` |
| `GET /v1/models`（及 `GET /v1/models/full/`） | 展示当前可用模型及支持的端点/上下文上限 | `crates/ghc-server/src/routes/openai.rs:62-65` |
| `POST /v1/models/full/refresh` | 一键重新向 Copilot 拉取模型列表 | `crates/ghc-server/src/routes/openai.rs:66-67, 173-176` |
| `GET /api/client-configs/export` & `GET /api/client-configs/download/{target}` | 预览与下载 `codex-catalog`、`codex-config`、`claude-settings`（预览直接复用 `export` 返回的 `content`，避免额外副作用） | `crates/ghc-server/src/routes/dashboard.rs:110-114, 1179-1236`, `crates/ghc-server/src/client_configs.rs:1406-1488` |

*可选增强端点*：`POST /api/auth/copilot/github/token`（手动粘贴 token 或调用 `gh auth token` 导入，`crates/ghc-server/src/routes/dashboard.rs:72-79, 771-844`）。

---

## 6. 代码已证实事实 vs 待 PM 确认的 V1 裁剪项

### 6.1 已证实且 V1 必须保留的核心协议细节（不可省略）

1. **GitHub Device Flow**：Client ID `01ab8ac9400c4e429b23`、scope `read:user copilot`、`slow_down` 步进 `+5s`、绝不暴露 `device_code`。
2. **Copilot Token 换取与 Header**：`GET /copilot_internal/v2/token` 的 8 个 Header；推理请求的 9 个基础 Header + `Copilot-Vision-Request: true` + 剥离客户端敏感头；60s 提前刷新 + 单飞锁 + 401/403 响应头分类单次恢复。
3. **上游路径差异**：`/models`, `/chat/completions`, `/embeddings` 无 `/v1`；`/v1/responses`, `/v1/messages` 有 `/v1`。
4. **Chat Completions 流式修复**：`normalize_stream_tool_calls`（补 `content: null`、密集 `index`、补空 `arguments`）+ 保留并透传末尾空 `choices: []` 的 `usage` 帧 + 补发 `[DONE]`。
5. **Responses 流式保护**：`ItemIdStabilizer`（必做，否则 Copilot 重加密 ID 会打断 Codex）、`normalize_responses_tool_descriptions` + `filter_responses_web_search_tools`、Pre-header grace + `: keepalive\n\n`、`PreOutputRetryState`。
6. **Anthropic Direct Shims（Copilot 必做）**：移除 `x-anthropic-billing-header:` system 块、`thinking: enabled -> adaptive` + `output_config.effort` 映射与白名单裁剪、顶层 16 字段白名单、移除 `ephemeral cache_control.scope`、`max_tokens > budget_tokens` 调整、400 孤立 `tool_result` 清理重试。
7. **Codex Catalog 导出**：必须基于 `codex-0.177.4.json` 模板合并（含 `shell_type: "unified_exec"`、`model_messages` 及 `gpt-6.3-astra` 的 `ultra`/`persistent` + 自动补齐 `multi_agent_reasoning_effort`）。
8. **本地安全底线**：64 位 hex `api-key.txt`（Unix `0600`）、常量时间比对、Host 防 DNS Rebinding、管理/导出 API 严格 loopback-only + `no-store`。

### 6.2 待 PM 确认的 V1 裁剪与决策项

| 编号 | 议题 | `m365-proxy-rust` 现实现状 | 供 PM 拍板的选项 |
| --- | --- | --- | --- |
| D1 | **默认监听端口与冲突策略** | 默认 `127.0.0.1:8316`，冲突时 `+1` 顺移（`bind_first_free`）；本机运行实例在 `8315` | 确定 `ghc-proxy-go` 默认端口（避免与 `8315`/`8316` 冲突，如 `8318` 或由用户指定），并决定端口冲突时**直接报错退出**还是自动顺移 |
| D2 | **Anthropic -> Responses 完整桥接（Path 2）** | 约 4000+ 行复杂协议桥接（`anthropic_responses/*`，支持用 Claude Code 调 Copilot 的 GPT/Grok Responses-only 模型） | **推荐 V1 裁剪或分阶段**：V1 优先保障 Claude 模型走 Path 1（Direct `/v1/messages` + Shims），评估 V1 是否需要 Path 2（GPT 跑 Claude Code）及 Path 3（Chat Completions 翻译回退，若保留须修复末尾空 `choices` `usage` 帧丢失缺陷） |
| D3 | **Chat Completions -> Responses 桥接** | 为 Responses-only 的 `gpt-*` 模型合成 `/v1/chat/completions` 支持 | 确认 V1 是否需要为仅支持 `/responses` 的 GPT 模型提供 `/v1/chat/completions` 桥接 |
| D4 | **原生 `/v1/responses` 的 `X-Initiator` 头** | `m365-proxy-rust` 在原生 `/v1/responses` 未发送 `X-Initiator`（仅在 `/chat/completions` 和 `/v1/messages` 发送） | 确认 V1 是否保持不发，还是按 `input` 中是否含 assistant/tool 项设置 `X-Initiator: agent/user` |
| D5 | **客户端配置一键本地写入 (`apply`) vs 纯导出下载** | `m365-proxy-rust` 同时提供 `/download/{target}` 和 `/apply/{client}`（自动备份并改写 `~/.claude/settings.json` / `~/.codex/config.toml`） | 确认 V1 WebUI 仅做「预览 + 下载 + 复制命令」，还是包含一键本地写入 |
| D6 | **`/v1/embeddings` 与 `/v1/messages/count_tokens`** | 均已实现（`count_tokens` 依赖本地 BPE tokenizer） | 确认 V1 是否包含 `/v1/embeddings`；`count_tokens` 是否用轻量字符/tiktoken-go 估算实现（Claude Code 经常调用该端点，**建议保留**） |
| D7 | **配置目录名与环境变量名** | `~/.ghc-api-llmapi`、`GHC_API_CONFIG_DIR` | 确认 `ghc-proxy-go` 独立目录名（如 `~/.ghc-proxy-go`）与环境变量，避免与运行中的 `m365-proxy-rust` 冲突 |
| D8 | **可选登录与配置能力** | 支持 `gh auth token` 导入、手动粘贴 Token、`account_type`（`individual`/`business`/`enterprise`）切换、`model_mappings` 自定义 | 确认 V1 是否保留 `account_type` 与 `gh` CLI 导入（实现成本极低，建议保留） |

---

## 7. 反证核查记录（交付前自检）

1. **反证场景 1 — 流式末尾空 `choices: []` 的 `usage` 帧是否在所有 Chat Completions 消费路径都安全处理？**
   - **核查命令与对象**：逐行检查 `crates/ghc-server/src/routes/openai.rs:1037-1074`、`crates/ghc-protocol/src/openai_responses/chat_bridge.rs:510-543`、`crates/ghc-protocol/src/openai_anthropic/streaming.rs:68-83, 209-262`、`crates/ghc-protocol/tests/openai_anthropic_tests.rs:119-184`。
   - **结果**：**部分反证成立**。原生 `/v1/chat/completions` 流式转发与 `ChatResponseAccumulator` 能正确提取并透传空 `choices: []` 的 `usage` 帧；但 `/v1/messages` -> `/chat/completions` 翻译路径的 `translate_chunk_to_anthropic_events`（`streaming.rs:73-79`）在 `choices` 为空时直接提前返回，且在 `finish_reason` 帧即关闭流，会导致末尾独立 `usage` 帧的 `output_tokens` 无法写入下游 `message_delta`。已在 3.3 节明确记录该坑点与 Go 版修复方案。
2. **反证场景 2 — 上游 Copilot 路径前缀是否统一，以及 `/v1/responses` 是否发送 `X-Initiator`？**
   - **核查命令与对象**：全仓搜索非测试 `.rs` 源码中的 `X-Initiator` 与上游路径，核对 `crates/ghc-upstream/src/dispatch.rs:684-724, 912-931`、`crates/ghc-upstream/src/llmapi.rs:478-486`、`crates/ghc-server/src/routes/openai.rs:304, 621, 679, 889, 1703-1709, 1795-1799`、`crates/ghc-server/src/routes/anthropic.rs:403, 660, 1690, 3052`。
   - **结果**：**反证发现两处关键非对称实现**——(a) `CopilotClient` 不会重写路径，实际发往 Copilot 的路径为 `/models`, `/chat/completions`, `/embeddings`（无 `/v1`）与 `/v1/responses`, `/v1/messages`（有 `/v1`）；(b) 原生 `/v1/responses` 未附带 `X-Initiator` 头，而 `/v1/chat/completions` 与 `/v1/messages` 均附带。两项均已写入正文与待 PM 确认项 D4。
3. **未验证项声明**：
   - 未对运行中的 `8315 ghc-apiw.exe` 或线上 `api.githubcopilot.com` 发送任何真实网络探针（遵循只读与不干扰现网原则）；所有结论均为 `m365-proxy-rust` commit `330c801` 静态代码实证结果。
   - 知识库索引 `agent-team-index.md` 中关于 `v1.1.6` Codex 0.177.4 `shell_type` 及 `codex-catalog` 下载触发 `api-key.txt` 的线索均已在代码中二次核实。
