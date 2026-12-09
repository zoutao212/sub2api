# Vertex Meta MaaS 403 整号误杀与兼容修复说明

## 一、文档定位

本文记录 `meta-muse-ember-1.1-gcp`（Vertex AI 上的 Meta Muse Ember 1.1 模型）接入 `/v1/responses` 时出现 `403` → `503 No available accounts` 故障的排查结论、根因拆解与修复方案。

- 配合阅读的源文件：
  - `backend/internal/service/ratelimit_service.go`（`handle403`、`isRegionUnavailable403`）
  - `backend/internal/service/gemini_vertex_meta.go`（`buildVertexMetaResponsesURL`、`vertexMaaSRoundTrip`、`forwardVertexMetaResponses`）
  - `backend/internal/service/account_test_service.go`（`buildGeminiServiceAccountRequest`、`processGeminiStream`）
- 相关文档：与 [GEMINI_RESPONSES_COMPAT.md](./GEMINI_RESPONSES_COMPAT.md) 互补（后者说明 Responses × Gemini 兼容总链路，本文聚焦 Vertex 第三方 Meta MaaS 的 403 生命周期保护、无状态参数对齐与测试端点修复）。

---

## 二、为什么需要它（现象与根因）

### 1. 触发症状

客户端（如 Qoder CN）请求 `POST /v1/responses`（`model: "meta-muse-ember-1.1-gcp"`，渠道仅单台 `platform=gemini, type=service_account` 账号）时出现两段式报错：

1. 首轮请求返回 `403`，日志记录：
   - `[HandleUpstreamErrorRaw] account_id=4 platform=gemini type=service_account status=403 request_id=req_... upstream_msg=This resource is not available in your region raw_body={"error":{"message":"This resource is not available in your region","type":"permission_error","param":null,"code":"permission_denied"}}`
   - `account_disabled_auth_error acc=4 error=Access forbidden (403): This resource is not available in your region`
2. 紧接着所有后续请求（包括其他正常模型）全部变为：
   - `HTTP 503: {"error":{"code":"api_error","message":"No available accounts: no available accounts"}}`
3. 同时日志里伴随：
   - `Warning: inflight reservation cannot price model="meta-muse-ember-1.1-gcp" group=...; request admitted without reservation (fail-open, throttled log)`

### 2. 症状背后的真相（已确认事实）

- **主链路 URL 与模型映射没有错**：`ops_error_logs` 中该请求明确记录 `inbound_endpoint=/v1/responses`、`upstream_endpoint=/publishers/meta/v1/responses`，说明确实命中了 `IsVertexThirdPartyMaaSModel` → `isVertexMetaMaaSModel` → `forwardVertexMetaResponses`，打向了 `https://aiplatform.googleapis.com/v1/projects/<PROJECT_ID>/locations/global/publishers/meta/v1/responses`，请求体 `model` 归一化为 `muse-ember-1.1`。
- **真缺陷 1（故障放大器）：`handle403` 无差别判死 Vertex 账号**：`RateLimitService.handle403` 此前已有 Cloudflare 1010、Antigravity、CN 并发/配额、OpenAI HTML 等豁免，唯独没有对 `PlatformGemini` 区分“单模型/地域限制 403”与“凭据/项目失效 403”。一次地域限制 403 直接调用 `handleAuthError` 把整号永久置为 `status='error', schedulable=false`，在单账号场景直接瘫痪全组。
- **真缺陷 2（协议缺失）：`forwardVertexMetaResponses` 未强制 `store=false`**：Google Cloud 对 Meta Muse Ember 1.1 明确要求使用无状态 Responses API（`store: true is not supported`）。同文件的 ChatCompletions / Anthropic / Native 三条桥接链均由 `apicompat` 显式写入了 `store: false`，唯独 Responses 近透传入口未覆写 `Store`。
- **真缺陷 3（诊断盲区）：`vertexMaaSRoundTrip` 提前 return 吞掉 URL 日志**：收到 `>= 400` 时若属于 failover 状态码（401/403/429/5xx），`vertexMaaSRoundTrip` 会直接返回 `&UpstreamFailoverError`，导致 `forwardVertexMetaResponses` 后方的 `vertex meta responses upstream error`（含 `target_url` 与 `upstream_resp`）永远打不出来，误导排查以为“Meta 分支未执行”。
- **真缺陷 4（后台测试接口断链）：`AccountTestService` 未分流 Meta / Anthropic MaaS**：`buildGeminiServiceAccountRequest` 遇 `IsVertexThirdPartyMaaSModel` 时固定发往 `/endpoints/openapi/chat/completions` 并使用 `meta/muse-ember-1.1` + `messages` 格式，`processGeminiStream` 也只解析 ChatCompletions/Gemini SSE，在后台点击测试 Meta 或 Anthropic 模型会打错端点。

---

## 三、方案是什么

| 问题点 | 修复措施 | 生效范围 |
|---|---|---|
| 单模型地域 403 误杀整号 | `handle403` 对 `PlatformGemini` 增加 `isRegionUnavailable403` 与 `isHTMLResponse` 豁免，记录告警并返回 `false`，不禁用整号 | `ratelimit_service.go` |
| Responses 未强制无状态 | `forwardVertexMetaResponses` 在序列化前强制设置 `store: false`；`buildVertexMetaResponsesURL` 统一复用 `vertexAPIHost(location)` | `gemini_vertex_meta.go` |
| Failover 错误缺 URL 日志 | `vertexMaaSRoundTrip` 在返回 `UpstreamFailoverError` 前输出 `vertex maas upstream failover error`（含 `target_url`、`status_code`、`request_id`、`upstream_resp`） | `gemini_vertex_meta.go` |
| 后台连接测试打错端点 | `buildGeminiServiceAccountRequest` 区分 `isVertexMetaMaaSModel` / `isVertexAnthropicMaaSModel` / OpenAI-compat；`processGeminiStream` 支持解析 Responses 与 Anthropic SSE delta | `account_test_service.go` |
| 预留定价缺失告警 | 在本地运行时定价覆写文件补齐 `meta-muse-ember-1.1-gcp` / `publishers/meta/models/muse-ember-1.1` / `muse-ember-1.1` 定价（文件在 `.gitignore` 内） | `backend/data/model_pricing_overrides.json`（本地数据） |

---

## 四、候选方案与误判对照

1. **排除：把账号或 `vertex_model_locations` 改为 `us-central1`**
   - *排除原因*：Google Cloud 文档明确指出 Meta Muse Ember 1.1 在 Vertex AI 上走 `locations/global/publishers/meta/v1/responses`，且本次实测恢复账号并保持 `location="global"` 后，非流式与流式均稳定返回 HTTP 200。此外修改账号级 `location` 为多区域（`us`/`eu`）时，`resolveVertexModelLocation` 对不在 `vertexModelLocations` 表内的模型仍会回落为 `global`。
2. **排除：靠 `custom_error_codes` 配置忽略 403**
   - *排除原因*：`Account.IsCustomErrorCodesEnabled()` 仅对 `AccountTypeAPIKey` 生效，对 `service_account` 无效，无法通过纯配置绕过 `handle403` 的永久禁用分支。
3. **澄清误判：“没有 `vertex meta` 日志 = 没走 Meta 分支”**
   - *实测依据*：调用栈与 `ops_error_logs.upstream_endpoint` 已证实进入了 `forwardVertexMetaResponses`；缺日志是因为 `vertexMaaSRoundTrip` 在 403 failover 路径提前返回，已在本次一并补齐日志。

---

## 五、完整流程与接入点

主链路（`/v1/responses` → Vertex Meta Responses）：

```text
GatewayHandler.Responses
  └─ GeminiMessagesCompatService.ForwardAsResponses
       ├─ account.GetMappedModel("meta-muse-ember-1.1-gcp") -> "publishers/meta/models/muse-ember-1.1"
       ├─ IsVertexThirdPartyMaaSModel == true
       └─ forwardVertexThirdPartyResponses
            ├─ isVertexMetaMaaSModel == true
            └─ forwardVertexMetaResponses
                 ├─ vertexMetaTargetURL -> https://aiplatform.googleapis.com/v1/projects/<PROJECT_ID>/locations/global/publishers/meta/v1/responses
                 ├─ upstreamModel = "muse-ember-1.1", Store = false
                 └─ vertexMaaSRoundTrip
                      ├─ >= 400: handleGeminiUpstreamError -> handle403
                      │    └─ PlatformGemini + (isRegionUnavailable403 || isHTMLResponse) -> 告警跳过，不置 error
                      └─ failover 前打印含 target_url 的 WARN 日志
```

---

## 六、配置与环境前提

1. **账号配置（Vertex Service Account）**：
   - `location`: `"global"`（勿改多区域；仅在确有区域迁移需求时才通过 `vertex_model_locations` 按映射后模型名覆盖）。
   - `model_mapping`: `"meta-muse-ember-1.1-gcp": "publishers/meta/models/muse-ember-1.1"`。
2. **网络代理与出口地区**：
   - `httpUpstream` 在账号未绑定 `proxy_id` 时使用直连（**不读取**系统代理与 `HTTP_PROXY`/`HTTPS_PROXY` 环境变量）。若本地依靠 TUN 分流，一旦 `aiplatform.googleapis.com` 被路由至非美区/非开放地区节点，Meta 后端仍会拒绝返回 `403 This resource is not available in your region`。建议在代理波动环境下为账号显式绑定固定美区代理。
3. **定价覆写文件**：
   - `backend/data/model_pricing_overrides.json` 位于 `.gitignore`（`backend/data/`），不随 Git 仓库分发；新增模型别名需在部署环境的该文件内同步维护（`muse-ember-1.1` 标准价为输入 `7e-08` / 输出 `3.5e-07` / 缓存读取 `2e-09` USD/token；2026-12-08 至 12-15 为 GCP \$0 限时体验期）。

---

## 七、实测证据（2026-12-09，branch `custom`）

1. **单元测试（通过）**：
   - 命令：`go test -tags=unit -v -run "TestRateLimitService_HandleUpstreamError_.*403|TestVertexMeta|TestBuildGeminiServiceAccountRequest|TestForwardAsResponses_VertexThirdPartyMaaS|TestVertexAnthropic" ./internal/service`
   - 结果：30 个用例全部 `PASS`（耗时 `0.481s`），覆盖 Gemini Vertex 地域 403 免禁用、真实权限 403 仍禁用、`store: true` 强制改写为 `false`、`buildVertexMetaResponsesURL` 多区域主机以及 `AccountTestService` Meta 测试请求构建。
2. **构建与实时联调（通过）**：
   - 执行 `go build -tags embed -trimpath` 并重启服务，`/health` 返回 `200`。
   - 恢复 `account_id=4` 为 `active` 后，实测 `POST /v1/responses`（`model="meta-muse-ember-1.1-gcp"`）：
     - 非流式 `stream=false`：`HTTP/1.1 200 OK`，返回完整 `response` JSON，数据库 `usage_logs` 正常入账，无 `inflight reservation cannot price` 告警，4 号账号保持 `active / schedulable=t`。
     - 流式 `stream=true`：正常输出 `response.created`、`response.output_text.delta`、`response.completed` 与 `data: [DONE]`，`usage_logs` 正常入账。
     - 同组 `gemini-3.8-flash-gcp` 同步返回 `HTTP/1.1 200 OK`。

---

## 八、局限与注意事项

- `handle403` 豁免后，当某台账号确实因出口 IP 地区受限返回地域 403 时，**账号不会再被永久禁用**，但在仅有一台可用账号的分组中，当次受限请求仍会按 failover 耗尽错误返回给客户端，需确保出口线路位于 Meta 支持地区并已在对应 GCP 项目的 Model Garden 点击 Enable。
- `AccountTestService` 中新增的 Meta / Anthropic 分流已在 `buildGeminiServiceAccountRequest` 路径有单测覆盖，但 `processGeminiStream` 的 SSE 增量解析改动仅经代码审阅与编译验证，尚未在 Web 管理台触发实时点击测试。

---

## 九、代码地图

| 想看什么 | 定位符号（行号随版本变化） | 文件 |
|---|---|---|
| Gemini 地域/HTML 403 不禁用整号 | `RateLimitService.handle403` / `isRegionUnavailable403` | `backend/internal/service/ratelimit_service.go` |
| Vertex Meta URL 主机拼接 | `buildVertexMetaResponsesURL` | `backend/internal/service/gemini_vertex_meta.go` |
| Failover 错误补打 `target_url` | `GeminiMessagesCompatService.vertexMaaSRoundTrip` | `backend/internal/service/gemini_vertex_meta.go` |
| `/v1/responses` Meta 强制 `store=false` | `GeminiMessagesCompatService.forwardVertexMetaResponses` | `backend/internal/service/gemini_vertex_meta.go` |
| 后台测试连接分流 Meta / Anthropic | `AccountTestService.buildGeminiServiceAccountRequest` / `processGeminiStream` | `backend/internal/service/account_test_service.go` |
| 403 / Meta / 后台测试单测 | `TestRateLimitService_HandleUpstreamError_GeminiVertex*` / `TestVertexMeta_*` / `TestBuildGeminiServiceAccountRequest_VertexThirdPartyMaaS` | `backend/internal/service/ratelimit_service_403_test.go`, `gemini_vertex_meta_test.go`, `gemini_vertex_third_party_test.go` |
