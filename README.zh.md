<a href="https://bitllm.org">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/banner-dark.png">
    <img alt="BitLLM：人和人之间的智能。开放模型，由运行它们的人分享。" src="docs/images/banner-light.png" width="100%">
  </picture>
</a>

<p align="center">
  <a href="https://bitllm.org"><b>bitllm.org</b></a> ·
  <a href="#快速开始">快速开始</a> ·
  <a href="#使用模型">使用模型</a> ·
  <a href="#分享模型">分享模型</a> ·
  <a href="#怎么运作">怎么运作</a> ·
  <a href="#文档">文档</a> ·
  <a href="README.md">English</a>
</p>

<p align="center">
  <a href="https://github.com/bitllm-org/bitllm/actions/workflows/test.yml"><img alt="test" src="https://github.com/bitllm-org/bitllm/actions/workflows/test.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/bitllm-org/bitllm/releases"><img alt="release" src="https://img.shields.io/github/v/release/bitllm-org/bitllm?color=1c3f94"></a>
  <a href="LICENSE"><img alt="MIT" src="https://img.shields.io/badge/license-MIT-1c3f94"></a>
</p>

BitLLM 把在自己机器上跑开放模型的人连在一起。跑一个二进制，本机 `127.0.0.1:7778` 就有一个兼容
OpenAI 和 Anthropic 的接口：你请求哪个模型，它就找正在分享这个模型的节点回答。把它指向你自己的
vLLM、SGLang、llama.cpp、Ollama、LM Studio 或 MLX 服务，你的模型也就分享给了所有人。

- **不需要账号，中间没有公司。** 节点通过 Kademlia DHT 和 gossip 互相发现，能直连就直连，两边都在
  NAT 后面时走中继加打洞。
- **直接接你已经在用的 agent。** Claude Code、Codex、Cline、Continue、OpenCode、Aider，以及任何
  OpenAI 客户端。
- **分享能赚积分**，记在双方签名的收据里，显示在[排行榜](https://bitllm.org/#leaderboard)上。想收钱的分享者可以通过
  [pool](https://github.com/bitllm-org/bitllm-gateway/blob/main/PROVIDERS.md) 卖 token。
- **加密模型。** 名字以 `tee/` 开头的模型，请求在你的机器上就封装好，只发给你的节点亲自验证过的
  TEE，中间转发的机器读不到你的 prompt。

内测阶段，MIT 许可，网络已经在线：现在有哪些模型，看 [bitllm.org](https://bitllm.org)。

## 快速开始

用 AI agent 帮你装？把这段话粘贴给 Claude Code、Codex、Cursor 或任何编程 agent：

```text
Set up BitLLM on this computer by following https://bitllm.org/llms.txt. Ask me first whether I want to use models from the network, share my own model server, or both.
```

或者自己装。脚本会选对你机器的版本、校验 checksum、装到 `~/.local/bin`（不用 sudo，不用端口转发，
不用配置）：

```bash
# macOS（Apple 芯片）、Linux（x86-64、arm64）
curl -fsSL https://bitllm.org/install.sh | sh
~/.local/bin/bitllm
```

```powershell
# Windows（PowerShell）：装到 %LOCALAPPDATA%\bitllm
irm https://bitllm.org/install.ps1 | iex
& "$env:LOCALAPPDATA\bitllm\bitllm.exe"
```

下面的例子都写 `bitllm`；如果 `~/.local/bin` 不在 PATH 里，就用完整路径（安装脚本会告诉你）。节点在前台运行。打开 http://127.0.0.1:7778，选一个模型，复制给你 agent 的配置，发一条测试消息。
想手动下载？从 [Releases](https://github.com/bitllm-org/bitllm/releases) 下载对应系统的文件；macOS
上请用 curl 下载，不要用浏览器，以免被加上隔离标记。关掉终端后也想让它继续跑，见
[让它一直运行](docs/reference.zh.md#让它一直运行)。新手一步步的说明见 [docs/JOIN.zh.md](docs/JOIN.zh.md)。

## 使用模型

每个节点，分不分享都一样，都有一个网关 `http://127.0.0.1:7778/v1`：

```bash
bitllm models --test        # 另开一个终端：哪些模型现在能用
curl localhost:7778/v1/chat/completions \
  -d '{"model":"deepseek-v4.1-flash-1214-uncensored","stream":true,"messages":[{"role":"user","content":"你好"}]}'
```

网关同时说 OpenAI（`/v1/chat/completions`、`/v1/completions`）和 Anthropic（`/v1/messages`），
Claude Code 直接能用：

```bash
M=deepseek-v4.1-flash-1214-uncensored   # /v1/models 里的任何名字，tee/ 开头的也行
ANTHROPIC_BASE_URL=http://127.0.0.1:7778 ANTHROPIC_AUTH_TOKEN=bitllm ANTHROPIC_API_KEY= ANTHROPIC_MODEL=$M \
ANTHROPIC_DEFAULT_OPUS_MODEL=$M ANTHROPIC_DEFAULT_SONNET_MODEL=$M ANTHROPIC_DEFAULT_HAIKU_MODEL=$M \
CLAUDE_CODE_SUBAGENT_MODEL=$M claude
```

OpenAI 兼容客户端（Cline、Continue、OpenCode、Aider 等）：Base URL 填 `http://127.0.0.1:7778/v1`，API key 随便填。

- **哪些模型在线：** `curl localhost:7778/v1/models`，或者看 [bitllm.org](https://bitllm.org) 上的实时表格。
  在线不等于连得上，`bitllm models --test` 会实际测一下。
- **谁来回答：** 你的节点先找有空闲名额的节点，再优先选最快的。响应头 `X-Bitllm-Peer` 告诉你是哪个节点回答的。
- **你自己分享的模型留在本机。** 你分享的模型由你自己的服务回答，免费。
- **加密模型：** 请求 `tee/` 开头的名字时，只会发给 TEE 已经被你的节点验证过的服务方，绝不会明文发送。
  它保护什么、不保护什么，见[加密模型](docs/sealed-models.md)。

更多：[使用网络](docs/reference.zh.md#使用网络)。

## 分享模型

你需要在本机跑一个 OpenAI 兼容服务。把节点指向它：

```bash
bitllm --name yourname --upstream http://localhost:8000/v1 --concurrency 2
```

- 你的服务列出的每个模型都按它报告的 id 分享，之后新加的模型不用重启也会出现。公开模型请用它在
  Hugging Face 上的完整 repo id，这样请求才能找到你：见[模型命名](docs/reference.zh.md#模型命名)。
- `--concurrency` 是同时服务几个请求，其余的在你节点的队列里等。
- `--name` 是[排行榜](https://bitllm.org/#leaderboard)上显示的公开名字。`--location LAT,LON`
  只在地图上公布一个约 150 公里的格子，不会公布具体位置。
- 节点可以在 NAT 后面。其他节点通过中继加打洞找到它，不需要端口转发。
- 你服务的每个任务都会赚积分（prompt token / 4 + completion token），记在双方签名的收据里。想收钱，
  就设个价格，通过 [pool](https://github.com/bitllm-org/bitllm-gateway/blob/main/PROVIDERS.md)
  卖你的 token：每周结算，USDC 或 ETH，只收开放权重的模型。

`bitllm share off` 停止接其他节点的请求，但节点不停；`bitllm top` 实时显示连接、交换的工作量和日志。
所有参数见[分享模型](docs/reference.zh.md#分享模型)；专门托管 GPU 的机器按 [host-a-gpu.md](docs/host-a-gpu.md) 的清单来。

## 怎么运作

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/flow-dark.png">
  <img alt="请求从你的 agent 到你节点的网关 127.0.0.1:7778，穿过网络直连或经中继加打洞到分享者的节点，再到分享者的模型服务。seed 或公网中继只负责首次接触。" src="docs/images/flow-light.png" width="100%">
</picture>

每个节点跑同一个二进制。新节点先解析 `_dnsaddr.bootstrap.bitllm.org` 找到 seed，之后模型在哪个节点上、
怎么连过去、哪些公网节点能做中继，都由 DHT 和 gossip 负责。DNS 不通时，它直接连程序里写好的两个
seed；还是不通，就自己起一个网络并打印 join code。

只有三样东西是集中托管的，而且都不在推理链路上：

| 部分 | 做什么 | 挂了会怎样 |
|---|---|---|
| DNS 种子列表，`_dnsaddr.bootstrap.bitllm.org` | 首次接触时告诉节点有哪些 seed | 有 join code、或者能连上程序里 seed 地址的节点照样能加入 |
| bitllm.org（Cloudflare Worker） | 网站、`install.sh`、`llms.txt` | 已安装的节点照常运行；可以从 GitHub 手动安装 |
| GitHub Releases | 下载、校验和、带签名的自动更新 | 新安装和更新暂停 |

任何有公网地址的人都能用 `--public` 增加中继容量。完整的结构，包括 seed 和协议，见
[网络如何运作](docs/reference.zh.md#网络如何运作)。

## 谁先被服务

邀请决定优先级，不决定能不能加入。三条规则：

1. 有邀请，任何空闲名额都能用。没被邀请的节点，只在服务方空闲时才会被服务，除非服务方选择对所有人开放。
2. 默认没有每日额度限制，服务方可以自己设置。
3. 分享算力就是贡献者：节点服务过任务后，邀请名额从 3 个变成 10 个；最近 7 天内让你的节点干过活的服务方，不会用额度限制你。

用网络不需要账号，也不需要钱包。邀请、额度、`--allow` 名单，以及把多个节点关联到一个账户，见
[访问规则](docs/reference.zh.md#访问规则)。

## 需要知道的事

这里是简短版，完整的见[中文参考](docs/reference.zh.md#需要知道的事)。

- **服务你的节点能看到你的 prompt**，和任何推理服务商一样，`tee/` 模型除外。传输是加密的
  （Noise/TLS/QUIC），但服务方机器读到的是明文。不要发机密。
- **直连的节点能看到你的 IP**，服务你的节点能看到你的节点 ID。如果这在你所在的地方有风险，请通过 VPN
  或能跑 Tor 的 VPS 使用。你分享模型时，你服务的客户端也能看到你的 IP。
- **服务方可能记录它服务过谁。** 开了 `--attribution-log` 的服务方会把每张收据背后的节点 ID、地址和
  token 数写进本地文件。不记 prompt，也不记回答。
- **不要用这个网络攻击你没有授权测试的系统**，也不要用来伤害别人。服务方决定服务谁，可以拒绝任何节点
  （`--deny`），见 [docs/abuse.md](docs/abuse.md)。
- **节点可能声称跑一个模型，实际跑另一个。** `--audit` 会抽查回答你的节点，一直不通过的节点 24 小时内
  不会再收到这个模型的请求。抽查不是证明，默认的审计节点由维护者运行：
  [docs/audit.md](docs/audit.md) 写了它能发现什么、发现不了什么。
- **收据是自己上报的。** 双方都签名，但两把钥匙可能属于同一个人，所以收据不能证明活真的干了。
- **IPv6 会暴露 p2p 端口**（4001，不是网关）：机器有公网 IPv6 地址时任何人都能连到它。`--ipv6=false`
  只监听 IPv4，代价是更多流量走中继。`--upnp`（默认开）会请路由器转发 p2p 端口。

## 文档

| 文档 | 内容 |
|---|---|
| [中文参考](docs/reference.zh.md) | 下面英文各页的中文版：使用、分享、管理节点、积分和访问、seed、协议 |
| [新手加入](docs/JOIN.zh.md) | 一步步加入网络 |
| [Using the network](docs/using.md) | `/v1/models`、怎么选节点、单独测一台服务方的请求头 |
| [Sealed models](docs/sealed-models.md) | `tee/` 模型，E2EE v2 和 v2.1 各保护什么，`--e2ee-only`、`--tee-policy` |
| [Sharing a model](docs/sharing.md) | 所有服务参数、请求收窄、图片上限、模型命名 |
| [Running a node](docs/running-a-node.md) | `bitllm top`、`bitllm share`、systemd 和 tmux、签名更新、数据文件 |
| [Credits, access and accounts](docs/access.md) | 收据、邀请、额度、`--allow`、把节点关联到钱包 |
| [How the network works](docs/architecture.md) | 角色、哪些是集中托管的、运行 seed 或公网中继、协议 |
| [Host a GPU](docs/host-a-gpu.md) | 作为 GPU 主机加入的清单 |
| [Audits](docs/audit.md)、[abuse](docs/abuse.md)、[network map](docs/network-map.md) | 抽查、拒绝节点、`--location` 地图 |
| [Bootstrap](docs/bootstrap.md)、[seed handoff](docs/seed-handoff.md)、[compatibility](docs/compat.md)、[releasing](docs/releasing.md) | 给运营者和维护者 |
| [llms.txt](https://bitllm.org/llms.txt) | 给 AI agent 的安装说明 |

## 构建和贡献

Go 1.26 或更新（`mise.toml` 固定工具链）。没有 C 依赖，一个二进制。

```bash
go build -o bitllm ./cmd/bitllm
go vet ./...
go test -race ./...              # 127.0.0.1 上真实的 libp2p 节点；30 到 60 秒
```

Bug、修复和小功能都欢迎。[CONTRIBUTING.md](CONTRIBUTING.md) 说明 issue 和 PR 怎么处理；改代码前先读
[AGENTS.md](AGENTS.md)，里面有目录结构和容易踩的规则。改了网络、访问或者网关之后，跑一遍 external
test workflow（`.github/workflows/external-test.yml`），它会加入线上网络并发送真实请求。品牌资源在
[bitllm-org/branding](https://github.com/bitllm-org/branding)。

## 许可证

MIT，见 [LICENSE](LICENSE)。控制台内置 JetBrains Mono 和 Arimo 字体，采用 SIL Open Font License 1.1 许可；
版权声明和许可证全文见 [internal/assets/fonts.css](internal/assets/fonts.css)。
