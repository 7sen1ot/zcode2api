<div align="center">

<img src="https://raw.githubusercontent.com/7sen1ot/zcode2api/main/src/web/favicon.svg" alt="zcode2api" width="80" height="80">

# zcode2api

[简体中文](README.md) · English · [日本語](README.JP.md)

**A “毒鸡蛋” reverse proxy for ZCode (Zhipu / Z.ai) that manages free accounts, retries requests and claims quota cards.**

[![Go](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Docker](https://img.shields.io/badge/Docker-supported-2496ED?logo=docker&logoColor=white)](#quick-start)
[![Platform](https://img.shields.io/badge/Platform-Windows%20%7C%20macOS%20%7C%20Linux-555)](#quick-start)
[![License](https://img.shields.io/badge/License-Apache_2.0-orange?logo=apache&logoColor=white)](LICENSE)

[Features](#features) · [Screenshots](#screenshots) · [Quick start](#quick-start) · [Client setup](#client-setup) · [Configuration (Chinese)](docs/configuration.md) · [Changelog (Chinese)](CHANGELOG.md) · [Disclaimer (Chinese)](SECURITY.md)

</div>

zcode2api connects clients to ZCode through a single gateway. It supports OpenAI Chat Completions, OpenAI Responses and Anthropic Messages (recommended).

## Features

- **Accounts and quotas** — Register, import and group accounts, authorize access with OAuth, check balances and claim quota cards manually or on a schedule.
- **Requests and usage** — Distribute requests across accounts, set API key quotas and review usage and request logs by model or key.
- **Proxies and updates** — Configure outbound proxies and node subscriptions. Check for new versions and install updates from the console on supported deployments.

## Screenshots

<table>
  <tr>
    <td width="50%"><img src="docs/仪表盘.png" alt="Dashboard" width="100%"></td>
    <td width="50%"><img src="docs/设置.png" alt="Settings" width="100%"></td>
  </tr>
</table>

### `subagent` request examples

Choose `main` (the default) or `subagent` under **设置 → 请求模板** (Settings → Request Templates).

Prompt changes apply to client requests forwarded by the gateway. The upstream service independently handles content moderation, risk controls and account enforcement. Follow the provider's terms of service. Abuse may lead to an account ban, and users are responsible for the consequences.

<table>
  <tr>
    <td width="50%"><img src="docs/subagent2.png" alt="Model response shown in the client" width="100%"></td>
    <td width="50%"><img src="docs/subagent1.png" alt="Safety block notice shown in the client" width="100%"></td>
  </tr>
</table>

## Quick start

The console and standard inference requests work without Node.js, a browser runtime or Python on the server. See [Optional dependencies (Chinese)](docs/configuration.md#可选功能与依赖) for card verification, account registration, proxy subscriptions and grammar validation.

| Method | Go required? | Notes |
| --- | --- | --- |
| Full release package | No | Download, extract and run the prebuilt application |
| Run from source (Windows / Linux / macOS) | Go 1.26+ | The Windows startup script builds the source automatically |
| Docker Compose | No | Docker Compose builds and runs the application |

### Prebuilt binaries

Download the full release package for your platform from [Releases](https://github.com/7sen1ot/zcode2api/releases) (not `Source code`). Extract it and run the application from the package root.

**Windows (PowerShell)**

```powershell
.\zcode2api.exe --root .
```

**Linux / macOS**

```sh
chmod +x ./zcode2api
./zcode2api --root .
```

### Run from source

Install Go 1.26+ and get the source with Git, or download and extract **Code → Download ZIP**.

```sh
git clone https://github.com/7sen1ot/zcode2api.git
cd zcode2api
```

On Windows, run the PowerShell scripts from the project root. The startup script builds the application and runs it in the background.

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\start.ps1  # Start
powershell -NoProfile -ExecutionPolicy Bypass -File .\scripts\stop.ps1   # Stop
```

On any platform, use `go run . --root .` to run in the foreground. Press `Ctrl+C` to stop.

### Docker Compose

Install Docker Compose, get the source and run the following commands from the project root.

```sh
docker compose build
docker compose up -d
```

The default Compose file mounts only `./data`. To use a host-side `config.json`, mount it separately at `/app/config.json`. See [Docker mounts and build options (Chinese)](docs/network.md#docker).

### Access and configuration

Open the console at [http://127.0.0.1:6789](http://127.0.0.1:6789). If you haven't set an admin password, the gateway generates one on first launch and saves it in `data/admin-password.txt`.

## Client setup

1. Add an account under **账号** (Accounts) in the console and complete OAuth authorization.
2. Create a gateway API key under **密钥** (Keys).
3. Enter the following settings in your client.

   | Setting | Value |
   | --- | --- |
   | OpenAI Base URL | `http://127.0.0.1:6780/v1` |
   | Anthropic Base URL | `http://127.0.0.1:6780` |
   | API key | The gateway key created in the console |
   | Model | Use a model ID returned by `/v1/models`, such as `GLM-5.3-Flash` |

**Example request**

Replace `YOUR_API_KEY` with your gateway API key.

```sh
curl http://127.0.0.1:6780/v1/chat/completions \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"GLM-5.3-Flash","messages":[{"role":"user","content":"Hello"}]}'
```

## Detailed documentation

| Document | Contents |
| --- | --- |
| [Configuration and retries (Chinese)](docs/configuration.md) | Environment variables, optional dependencies, updates, balance refresh, scheduled claims, request scheduling and logs |
| [Proxies and security verification (Chinese)](docs/network.md) | Node selection and failover, [card verification](docs/network.md#领卡验证), browser runtime, Docker and [troubleshooting](docs/network.md#故障排查) |
| [Protocol compatibility (Chinese)](docs/protocol-compatibility.md) | Tool calls, grammar validation, system prompt deduplication and instruction conversion limitations |

## References

- The frontend UI draws on [workbuddy-manager](https://github.com/ithtelab/workbuddy-manager), [Leibox](https://leibox.pantoria.cn/components) and [Board UI](https://www.boardui.com/zh-hans/components).
- The built-in jailbreak prompt draws on [kimik3.1.md](https://github.com/togg53192-cmd/jailbreaks/blob/main/Moonshot%20AI/kimik3.1.md) and [《巴别语》 by 洺熙师傅](https://mp.weixin.qq.com/s/WQohsXHbB8dUJisEpfm22g).

## Contributing

You are welcome to report problems and suggest improvements through **Issues**, or help develop and improve the project through **Pull Requests (PRs)**.

**How to contribute**

1. **Fork** this repository and create a new development branch.
2. **Commit your changes**, keeping the code clear and consistent with the project's conventions. Add explanations where needed.
3. **Open a PR**, describe your changes and their purpose, and wait for review and merging.

Whether you fix a bug, improve a feature or update the documentation, every contribution is appreciated.

If this project helps you, consider giving it a **Star** to support its continued maintenance and development!

## Security and disclaimer

This is an unofficial project with no affiliation with or endorsement from ZCode, Zhipu, Z.ai or BigModel. Only connect accounts you own or are explicitly authorized to use, and comply with the third-party service terms.

Restrict access to `data/` and keep secure backups. It may contain the database, master key, admin password, plaintext cookies and account credentials. Redact passwords, verification links and request data before sharing registration logs.

Upstream APIs, promotions, quotas and account restrictions may change. The gateway cannot guarantee that requests or card claims will succeed. This project is open source under the [Apache License 2.0](LICENSE) and the software is provided “AS IS”. Warranty disclaimers and limitations of liability are subject to Sections 7 and 8 of the license and applicable law. See the [full disclaimer (Chinese)](SECURITY.md).
