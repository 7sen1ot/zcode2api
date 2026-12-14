# 代理与上游安全验证

[返回 README](../README.md) · [配置与重试](configuration.md) · [协议兼容](protocol-compatibility.md)

## 出站代理

在「设置 → 出站代理」选择来源、加载节点并保存：

- 手填模式支持 HTTP/HTTPS 地址，每行一个，可带用户名和密码，最多填写 64 个地址。
- 订阅由服务端直接通过 HTTPS 获取，响应体上限为 2 MiB。支持 URI 或 Base64 URI 列表中的 VLESS TCP/WS（含 Reality）、Hysteria2 和 HTTP/HTTPS。筛选并去重后超过 64 个节点会报错。[订阅读取](../internal/server/proxy_subscription.go) · [节点解析](../internal/proxy/subscription.go)

账号固定代理优先于全局代理池；账号未设代理且全局代理关闭时直连。程序不读取 Windows 系统代理。推理优先使用指定节点，否则选第一个可用节点，正常请求保持当前节点；手填池中的领卡使用独立游标逐次选择可用出口，不改变推理的粘性出口。

将以下字段合并进 `config.json`：

```json
{
  "outbound_proxy": {
    "enabled": true,
    "source": "manual",
    "urls": ["http://127.0.0.1:7890"],
    "subscription_url": "",
    "mihomo_path": "mihomo",
    "preferred_node": "",
    "refresh_interval_sec": 3600
  }
}
```

未配置 `outbound_proxy` 时，旧 `proxy_url` 会迁移为单地址代理。旧 `rotation_enabled`、`rotation_interval_sec` 不再控制轮换；配置文件仍兼容 `subscription_filter`，界面保存时清除此字段。

### 出口故障与切换

以下节点隔离与自动切换仅适用于已启用的全局代理池；账号固定代理没有备用节点池。

| 情况 | 处理 |
| --- | --- |
| 明确的代理拨号、DNS 或认证失败（`proxy_connection_failed` / `proxy_auth_failed`） | 隔离至少 30 秒，立即选择下一个可用节点 |
| `upstream_waf_blocked` | 全局代理池记录出口拦截及冷却截止时间，并遵守上游返回的 `Retry-After`。业务请求与后台探测分别计算冷却时间；共享上游请求的冷却单独记录 |
| `3012` / `upstream_risk_blocked` | 按账号风控处理，本次请求跳过该账号，可换其他可用账号；不剔除代理或自动禁用账号，也不据此判定永久封禁 |
| `captcha_risk_blocked` / `F001` | SDK 风控拒绝，不提供账号或代理故障证据，不换节点 |
| 鉴权、额度、参数、并发暂忙、普通限流、响应中断等 | 不剔除节点；账号调度和请求重试见[配置说明](configuration.md#调度与重试) |
| 没有可用节点 | 返回 `proxy_pool_exhausted`；节点均被上游拦截时返回 `proxy_upstream_blocked`，不回退直连 |

故障切换记录节点名称与原因。尚未输出的推理可在原有次数和时间预算内换节点重试；管理请求更新后续选路，不自动重放领取等业务操作。验证及携票请求固定使用原入口，进行中的请求不会中途换节点；外部代理自行轮换公网 IP 时，需在提供商端配置固定出口或粘性会话。

隔离截止时间持久化到 SQLite 的 `proxy_state`，重启后恢复尚未到期的状态；配置及订阅刷新移除不再存在节点的状态。手填池定期进行匿名探测，可清除已恢复的连接隔离，但不会清除 WAF 拦截，也不会用迟到结果覆盖更新的故障。到期节点可重新参与选路，但当前节点健康时不主动切回。

### Mihomo

订阅模式需要 Mihomo。在「设置 → 出站代理」填写已有程序路径，或点击「安装 Mihomo」。在线安装会下载 `v1.19.33`，校验 SHA-256 后解压到数据目录的 `tools/mihomo/`，支持 Windows、Linux、macOS 的 amd64/arm64。[Mihomo 官方发行页](https://github.com/MetaCubeX/mihomo/releases/tag/v1.19.33)

默认命令 `mihomo` 依次从 PATH、数据目录托管版本和 `--root` 目录查找。自定义相对路径以 `--root` 为基准。设置页显示检测到的程序路径。在线安装完成后会填入新路径，点击「保存设置」使其生效。

每个节点使用独立的本机 HTTP 入口。订阅按需刷新，旧入口保留至进行中的请求结束；同一订阅与运行参数下刷新失败，旧进程仍存活则继续沿用。停止服务或切换配置后清理闲置子进程及运行文件。

### 连通性检测

「检测当前代理配置」使用表单当前值，无需保存。代理开关关闭时检测直连，开启时逐个检测该配置中的节点。探测不携带账号令牌，也不消耗模型额度。结果中的 `transport_reachable` 表示收到 HTTP 响应，`reachable` 还要求状态为预期的 401 且未识别到拦截。账号授权和模型可用性需单独确认。[连通性检测](../internal/server/proxy_health.go)

代理地址和订阅链接不写入浏览器草稿，节点凭据保存在管理员配置及私有运行目录。

## 安全验证

普通推理通过 HTTP 转发，不运行验证 SDK，也不预取验证票据。「设置 → 上游安全验证」中的服务端浏览器配置供领卡和账号注册使用。上游要求人工验证时，请按官方页面或客户端的提示操作。

### 领卡验证

活动是否要求验证由上游决定。活动未启用验证时可直接提交。

| 入口 | 需要验证时的行为 |
| --- | --- |
| 网页单张领取 | 先由服务端处理。如页面提示「浏览器验证」，请保持领卡页面在前台并完成官方验证。 |
| 网页「全部领取」 | 按队列处理，遇到人工验证时回到当前页面操作。可跳过当前账号或停止剩余任务。 |
| 每日定时领取 | 服务端按计划执行并记录结果。需要人工处理的项目可回到领卡中心查看。执行与重启恢复规则见[领卡行为](configuration.md#领卡行为)。 |

每份验证票据只能使用一次。页面提示「结果待确认」表示领取请求可能已经送达上游。请先刷新领取状态，核对账号是否已持有该卡，避免重复提交。

### 依赖与配置

服务端使用 Node.js 18+ 和 Playwright，以无头模式启动 Chromium、Chrome 或 Edge。控制台的「设置 → 上游安全验证 → 领卡与注册」会显示环境检测结果。使用控制台安装 Playwright 驱动时还需要 npm。账号注册另有 [Python 依赖](configuration.md#可选功能与依赖)。

[`config.example.json`](../config.example.json) 中的 `http.captcha` 支持以下字段。

| 字段 | 默认值 | 用途 |
| --- | --- | --- |
| `node_path` | `node` | Node.js 可执行文件名或路径 |
| `playwright_path` | 空字符串 | Playwright 驱动目录，留空自动检测 |
| `browser_path` | 空字符串 | 浏览器可执行文件路径，留空自动检测 |
| `timeout_ms` | `30000` | 领卡验证超时，单位为毫秒，范围为 5000–120000。注册任务有独立的超时设置 |

**从旧版升级**时，可以删除 `http.captcha` 下的 `mode`、`claim_runtime`、`jsdom_path`、`simulate_canvas_webgl`、`ticket_ttl_ms`、`browser_backend`、`browser_headless` 和 `browser_display`。当前版本忽略这些旧配置，也无需安装 jsdom。

### Docker

仓库的 [compose.yaml](../compose.yaml) 默认只将宿主机的 `./data` 挂载到 `/app/data`。若使用文件配置，请先在宿主机创建 `config.json`，将下列挂载合并到原服务中，保留已有的构建、端口和其他设置。

```yaml
services:
  zcode2api:
    volumes:
      - ./data:/app/data
      - ./config.json:/app/config.json:ro
```

修改挂载后执行 `docker compose up -d` 使变更生效。文件内容在服务启动时读取。控制台保存的同名设置仍然优先，详见[配置方式](configuration.md#配置方式)。

从源码构建镜像时，可在 `docker compose build` 后添加一个或多个 `--build-arg`。以下选项在 [Dockerfile](../Dockerfile) 中均默认为 `0`。

| 构建参数 | 镜像包含的额外组件 |
| --- | --- |
| `--build-arg PROXY_RUNTIME=1` | 订阅代理使用的 Mihomo |
| `--build-arg GRAMMAR_RUNTIME=1` | 用于 [grammar 校验](protocol-compatibility.md#grammar-实际校验)的 Python 虚拟环境和 LLGuidance |
| `--build-arg CAPTCHA_RUNTIME=1` | 仅安装 Node.js。npm、Playwright、浏览器及浏览器所需的系统库均需另行准备 |

这些构建参数只影响自行构建的镜像。启用 grammar 校验也不会安装账号注册所需的 Python 客户端依赖。

## 故障排查

网关在密钥鉴权或请求转换阶段拒绝请求时，客户端会收到 HTTP 错误，此时还没有推理调用记录。已进入推理的请求可在「日志」中查看 `error_code`、`error_message` 及已记录的上游信息。排查时保留 HTTP 状态、错误码和可用的 `request_id`、`trace_id`。[日志保存与筛选](configuration.md#日志保存与筛选)

遇到 0 Token 时，结合错误码和请求详情中的「上游结束原因」判断。Token 用量显示 `—` 表示输入和输出用量均无记录。

遇到 403 或 405 时，结合具体错误码判断原因。代理故障、WAF、`3012` 和 `F001` 的分类见[出口故障与切换](#出口故障与切换)。

| 错误码 / 提示 | 含义与处理方式 |
| --- | --- |
| `gateway_storage_unavailable`（HTTP 503） | 网关暂时无法从 SQLite 读取 API 密钥。可按 `Retry-After` 重试，持续出现时查看服务端数据库错误日志 |
| `invalid_api_key`（HTTP 401 / 403） | 401 表示缺少密钥或密钥不存在。403 表示密钥已禁用或过期，检查控制台的 API 密钥状态 |
| `quota_exceeded`（HTTP 429） | 当前网关密钥已用完配置的 Token 配额，检查密钥用量和上限 |
| `ip_not_allowed` / `model_not_allowed`（HTTP 403） | 请求来源 IP 或解析后的模型未获当前密钥授权，检查该密钥的白名单 |
| `3008` / `3009` / `3010` | 上游账号并发暂忙，按[调度与重试](configuration.md#调度与重试)等待或使用其他可用账号 |
| `account_busy` | 网关等待账号槽位超时；检查账号数量、并发占用和排队时长 |
| `rate_limit_error` / 请求频率受限 | 遵守等待时间和重试窗口，不因此认定代理损坏 |
| `authentication_error` / `insufficient_quota` | 分别为上游凭据失效、账号额度不足；重新授权或补充可用额度，本次请求可使用其他账号 |
| `coding_plan_security_verification_required`，或带明确验证提示的 `3007` | 上游要求安全验证，请按官方提示处理。单独的 `3007` 也可能表示请求频率受限 |
| `captcha_ip_rate_limited` / `F010` | SDK 出口访问频率受限，按出口作用域冷却 |
| `captcha_device_rate_limited` / `F011` | SDK 设备访问频率受限，按设备作用域冷却 |
| `captcha_expired` / `F019` | 验证票据已失效，需要新票据 |
| `F008` / `F018` / `captcha_duplicate_result` | 验证票据重复提交，不能复用已提交的结果 |
| `captcha_playwright_missing` / `captcha_browser_missing` | 服务端未找到驱动或浏览器，见[依赖与配置](#依赖与配置) |
| `captcha_browser_launch_failed` / `captcha_browser_timeout` | 浏览器启动失败或准备超时。请检查服务端浏览器路径和系统依赖 |
| `captcha_runtime_error` / `captcha_timeout` | 验证运行异常或超时，请查看领卡记录中的错误详情 |
| `first_token_timeout` / `stream_idle_timeout` / `inference_timeout` | 分别为首个有效输出、流式输出空闲、整轮推理超时 |
| `upstream_content_refusal` | 上游拒绝生成内容。收到 `stop_reason=refusal` 时，调用记录标为失败并保留记录的 Token 用量，请求详情显示 `refusal`。客户端仍可能收到 HTTP 200 |
| `upstream_usage_missing` / `upstream_usage_zero` | 已收到内容，但上游提供的 Token 用量不完整，或报告的输出 Token 为 0。调用记录保留成功状态并显示对应说明 |
| `proxy_subscription_auth_failed` | 订阅令牌可能错误或已失效，重新复制有效订阅链接 |

SDK 不可用时先查看设置页的环境检测结果和依赖路径；需要人工验证时使用官方组件，或在 ZCode 客户端完成领取后刷新余额。

接口依据[阿里云客户端文档](https://help.aliyun.com/zh/captcha/captcha2-0/user-guide/new-architecture-for-web-and-h5-client-access)和[一次性票据约束](https://help.aliyun.com/zh/captcha/captcha2-0/user-guide/server-access)实现；参考项目：[liu5269/zcode2api](https://github.com/liu5269/zcode2api)。
