<a href="https://bitllm.org">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/banner-dark.png">
    <img alt="BitLLM. Intelligence, person to person. Open models, shared by the people who run them." src="docs/images/banner-light.png" width="100%">
  </picture>
</a>

<p align="center">
  <a href="https://bitllm.org"><b>bitllm.org</b></a> ·
  <a href="#quick-start">Quick start</a> ·
  <a href="#use-models">Use models</a> ·
  <a href="#share-a-model">Share a model</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="#docs">Docs</a> ·
  <a href="README.zh.md">中文</a>
</p>

<p align="center">
  <a href="https://github.com/bitllm-org/bitllm/actions/workflows/test.yml"><img alt="test" src="https://github.com/bitllm-org/bitllm/actions/workflows/test.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/bitllm-org/bitllm/releases"><img alt="release" src="https://img.shields.io/github/v/release/bitllm-org/bitllm?color=1c3f94"></a>
  <a href="LICENSE"><img alt="MIT" src="https://img.shields.io/badge/license-MIT-1c3f94"></a>
</p>

BitLLM connects people who run open models on their own machines. Run one binary and you get an
OpenAI and Anthropic compatible endpoint at `127.0.0.1:7778` that answers from whichever peer
serves the model you ask for. Point it at your own vLLM, SGLang, llama.cpp, Ollama, LM Studio or MLX
server and you share that model with everyone else.

- **No account, no company in the middle.** Peers find each other through a Kademlia DHT and gossip,
  connect directly when they can, and go through a relay and hole punching when both are behind NAT.
- **Works with the agents you already use.** Claude Code, Codex, Cline, Continue, OpenCode, Aider
  and any OpenAI client.
- **Sharing earns credits**, recorded in signed receipts and shown on the
  [leaderboard](https://bitllm.org/#leaderboard). Sharers who want to be paid can sell tokens
  through the [pool](https://github.com/bitllm-org/bitllm-gateway/blob/main/PROVIDERS.md).
- **Encrypted models.** Names under `tee/` are sealed on your machine to a TEE your node verified
  itself, so the machine that relays them cannot read your prompts.

Beta, MIT licensed, and live now: see what is online at [bitllm.org](https://bitllm.org).

## Quick start

Using an AI agent? Paste this into Claude Code, Codex, Cursor or any coding agent:

```text
Set up BitLLM on this computer by following https://bitllm.org/llms.txt.
Ask me first whether I want to use models from the network,
share my own model server, or both.
```

Or install it yourself. The script picks the build for your machine, checks its checksum and
installs to `~/.local/bin` (no sudo, no port forwarding, no configuration):

```bash
# macOS (Apple silicon), Linux (x86-64, arm64)
curl -fsSL https://bitllm.org/install.sh | sh
~/.local/bin/bitllm
```

```powershell
# Windows (PowerShell): installs to %LOCALAPPDATA%\bitllm
irm https://bitllm.org/install.ps1 | iex
& "$env:LOCALAPPDATA\bitllm\bitllm.exe"
```

The examples below use `bitllm`; if `~/.local/bin` is not on your PATH, use the full path (the
installer tells you which). The node runs in the foreground. Open http://127.0.0.1:7778, pick a model, copy the setup for your
agent and send a test message. Prefer to download by hand? Take the file for your system from
[Releases](https://github.com/bitllm-org/bitllm/releases); on macOS use curl, not a browser, to
avoid the quarantine flag. To keep the node running after you close the terminal, see
[running a node](docs/running-a-node.md#keep-it-running).

## Use models

Every node, sharing or not, has a gateway at `http://127.0.0.1:7778/v1`:

```bash
bitllm models --test        # in another terminal: which models answer right now
curl localhost:7778/v1/chat/completions \
  -d '{"model":"deepseek-v4.1-flash-1214-uncensored","stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

The gateway speaks OpenAI (`/v1/chat/completions`, `/v1/completions`) and Anthropic
(`/v1/messages`), so Claude Code works as is:

```bash
M=deepseek-v4.1-flash-1214-uncensored   # any name from /v1/models, a tee/ one included
ANTHROPIC_BASE_URL=http://127.0.0.1:7778 ANTHROPIC_AUTH_TOKEN=bitllm ANTHROPIC_API_KEY= ANTHROPIC_MODEL=$M \
ANTHROPIC_DEFAULT_OPUS_MODEL=$M ANTHROPIC_DEFAULT_SONNET_MODEL=$M ANTHROPIC_DEFAULT_HAIKU_MODEL=$M \
CLAUDE_CODE_SUBAGENT_MODEL=$M claude
```

OpenAI clients (Cline, Continue, OpenCode, Aider...): base URL `http://127.0.0.1:7778/v1`, any API key.

- **Which models are online:** `curl localhost:7778/v1/models`, or the live table at
  [bitllm.org](https://bitllm.org). Online does not mean reachable; `bitllm models --test` checks.
- **Who answers:** your node asks a peer with a free slot first, then prefers the fastest. The
  response header `X-Bitllm-Peer` names the peer that answered.
- **Your own models stay local.** A model you share is answered by your own server, for free.
- **Sealed models:** a request for a `tee/` name goes only to a server whose TEE your node verified,
  and never in the clear. What that covers, and what it does not, is in
  [sealed models](docs/sealed-models.md).

More: [using the network](docs/using.md).

## Share a model

You need an OpenAI-compatible server on this machine. Point the node at it:

```bash
bitllm --name yourname --upstream http://localhost:8000/v1 --concurrency 2
```

- Every model your server lists is shared under the id it reports, and models you add later appear
  without a restart. A public model should use its exact Hugging Face repo id, so requests for it
  find you: see [model names](docs/sharing.md#model-names).
- `--concurrency` is how many requests you serve at once; the rest wait in your node's queue.
- `--name` is the public name the [leaderboard](https://bitllm.org/#leaderboard) shows.
  `--location LAT,LON` puts a ~150 km cell on the map, never the point.
- The node can sit behind NAT. Peers reach it through a relay and hole punching, so no port
  forwarding is needed.
- Every job you serve earns credits (prompt tokens / 4 + completion tokens) in a receipt both sides
  sign. To be paid, set a price and sell your tokens through the
  [pool](https://github.com/bitllm-org/bitllm-gateway/blob/main/PROVIDERS.md): weekly, in USDC or
  ETH, open weights only.

`bitllm share off` stops taking peers' requests without stopping the node, and `bitllm top` shows
peers, work exchanged and the log live. Every flag is in [sharing a model](docs/sharing.md); the
checklist for a dedicated GPU host is [host-a-gpu.md](docs/host-a-gpu.md).

## How it works

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/flow-dark.png">
  <img alt="A request goes from your agent to your node's gateway on 127.0.0.1:7778, across the network to a sharer's node, directly or through a relay and hole punching, and on to the sharer's model server. A seed or public relay is only the first contact." src="docs/images/flow-light.png" width="100%">
</picture>

Every node runs the same binary. A new node resolves `_dnsaddr.bootstrap.bitllm.org` to find a
seed, and from then on the DHT and gossip carry everything else: which peer serves which model, how
to reach it, and which public nodes can relay. If DNS fails it dials two seeds compiled into the
binary; if those fail too, it starts its own network and prints a join code.

Only three pieces are centrally hosted, and none of them carries inference traffic:

| piece | what it does | if it is down |
|---|---|---|
| DNS seed list, `_dnsaddr.bootstrap.bitllm.org` | names the seeds for first contact | nodes with a join code, or that reach the seeds in the binary, still join |
| bitllm.org (Cloudflare Worker) | the site, `install.sh`, `llms.txt` | installed nodes keep running; install by hand from GitHub |
| GitHub releases | downloads, checksums, signed self-update | no new installs or updates |

Anyone with a public address can add relay capacity with `--public`. The full picture, with seeds
and the protocol, is in [how the network works](docs/architecture.md).

## Who gets served

Invites set priority, not entry. Three rules:

1. An invite gets you served on any free slot. Uninvited nodes are served only when a server is idle, unless its owner opens it to everyone.
2. There is no daily quota by default. A server owner can set one.
3. Sharing makes you a contributor: 10 invites instead of 3 once your nodes have served, and no quota on a server that asked your node for a job in the last 7 days.

Using the network needs no account and no wallet. Invites, quotas, `--allow` lists and linking
several nodes to one account are in [credits, access and accounts](docs/access.md).

## What you should know

The short list. The full one is in [using the network](docs/using.md#what-you-should-know).

- **The peer that serves you sees your prompt**, like any inference provider, unless the model is a
  `tee/` one. Transport is encrypted (Noise/TLS/QUIC), but the serving machine reads the
  plaintext. Don't send secrets.
- **Peers you connect to directly see your IP address**, and the peer serving you sees your node id.
  If that matters where you live, use the network through a VPN or Tor-capable VPS. If you share a
  model, the clients you serve can see your IP too.
- **A host may keep a record of who it served.** With `--attribution-log` a server writes the node
  id and address behind each receipt it countersigns, and the token counts, to a local file. It
  does not write the prompt or the answer.
- **Don't use the network to attack systems you have no permission to test**, or to harm people. A
  host decides whom it serves and can refuse any node (`--deny`); see [docs/abuse.md](docs/abuse.md).
- **A node could serve a different model than it claims.** `--audit` spot-checks the peers that
  answer you, and a peer that keeps failing gets no requests for that model for 24 h. An audit is a
  spot check, not a proof, and the default auditor is a node the maintainers run:
  [docs/audit.md](docs/audit.md) says what it catches and what it does not.
- **Receipts are self-reported.** Both sides sign, but two keys can belong to one person, so a
  receipt does not prove the work happened.
- **IPv6 exposes the p2p port** (4001, not the gateway) on a machine with a public IPv6 address.
  `--ipv6=false` listens on IPv4 only, at the cost of more relayed traffic. `--upnp` (on by default)
  asks your router to forward the p2p port.

## Docs

| doc | for |
|---|---|
| [Using the network](docs/using.md) | `/v1/models`, peer choice, headers for testing one server |
| [Sealed models](docs/sealed-models.md) | `tee/` models, what E2EE v2 and v2.1 cover, `--e2ee-only`, `--tee-policy` |
| [Sharing a model](docs/sharing.md) | every serving flag, request narrowing, image caps, model names |
| [Running a node](docs/running-a-node.md) | `bitllm top`, `bitllm share`, systemd and tmux, signed updates, data files |
| [Credits, access and accounts](docs/access.md) | receipts, invites, quotas, `--allow`, linking nodes to a wallet |
| [How the network works](docs/architecture.md) | roles, what is centrally hosted, running a seed or public relay, protocol |
| [Host a GPU](docs/host-a-gpu.md) | the checklist for a machine that joins as a GPU host |
| [Audits](docs/audit.md), [abuse](docs/abuse.md), [network map](docs/network-map.md) | spot checks, refusing nodes, the `--location` map |
| [Bootstrap](docs/bootstrap.md), [seed handoff](docs/seed-handoff.md), [compatibility](docs/compat.md), [releasing](docs/releasing.md) | for operators and maintainers |
| [llms.txt](https://bitllm.org/llms.txt) | the setup runbook for AI agents |

## Build and contribute

Go 1.26 or newer (`mise.toml` pins the toolchain). No C dependencies, one binary.

```bash
go build -o bitllm ./cmd/bitllm
go vet ./...
go test -race ./...              # real libp2p nodes on 127.0.0.1; 30 to 60 s
```

Bug reports, fixes and small features are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) says how
issues and pull requests are handled; read [AGENTS.md](AGENTS.md) for the layout and the rules that
are easy to break before changing code. After a change to networking, access or the gateway, run
the external test workflow (`.github/workflows/external-test.yml`), which joins the live network
and sends real requests. Brand assets live in [bitllm-org/branding](https://github.com/bitllm-org/branding).

## License

MIT, see [LICENSE](LICENSE). The dashboard bundles the JetBrains Mono and Arimo fonts under the SIL Open
Font License 1.1; their notices and license are in [internal/assets/fonts.css](internal/assets/fonts.css).
