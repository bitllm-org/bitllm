# How the network works

How the pieces fit together, what is centrally hosted, and how to run a seed or a public relay. The short version is in the [README](../README.md#how-it-works).

## How the network fits together

Four jobs, one binary:

```
   your node                 public relay / seed           GPU host
  127.0.0.1:7778            DHT, relay, receipts          vLLM / Ollama
        │                          ▲                          ▲
        │  first contact           │                          │
        └──────────────────────────┘                          │
        │                                                     │
        └──────── direct, or relay + hole punch ──────────────┘
```

- **Your node** runs the same binary as everyone else. Its gateway listens on
  `127.0.0.1:7778` and speaks OpenAI and Anthropic, so an agent points at it
  like any API. By default nothing on the internet can call the gateway.
- **A serving node** is your node plus `--upstream`, pointed at a model server
  you already run. It can be behind NAT: peers reach it through a relay and
  hole punching, so no port forwarding is needed.
- **A public relay** is a node with inbound TCP and UDP 4001: start it with
  `--public`. It answers DHT queries and relays for NATed peers, but still
  joins the default seeds, so it needs no DNS record. Its announce carries
  `relay=true`; autorelay adds it as a candidate, so a NATed node reserves on
  the seed and on public relays instead of only on the seed. Before v0.5.0 it
  must serve a model, because only a serving node announces. From v0.5.0 it needs
  no model, once the seeds run v0.5.0 and can pass its announce on.
- **A seed** is a public relay that is also listed in
  `_dnsaddr.bootstrap.bitllm.org` and starts alone (`--dht-server`). It is the
  first contact for a fresh install. One seed is enough to join; public relays
  are what make relay capacity grow with the network.

Discovery has two steps. The binary resolves `_dnsaddr.bootstrap.bitllm.org`
to get seed addresses, then the DHT and gossip carry everything else: which
peer serves which model, how to reach it, and which public nodes can relay. If
the name does not resolve, it dials two seeds by the addresses compiled into
it; if that fails too, the node starts alone and prints a join code that another machine
can pass to `--bootstrap`.

Only these pieces are centrally hosted, and none of them carries inference
traffic:

| piece | where | what it does | if it is down |
|---|---|---|---|
| DNS seed list | Cloudflare DNS, `_dnsaddr.bootstrap.bitllm.org` | names the seeds for first contact | a node with a join code still joins; so does one that can dial the seed addresses in the binary |
| site and installers | Cloudflare Worker, bitllm.org | the page, `install.sh`, `llms.txt` | installed nodes keep running; install by hand from GitHub |
| release binaries | GitHub | downloads, checksums, self-update | no new installs or updates |

Everything else is peer to peer: no coordinator, no database, no KV store.
Cloudflare serves DNS and the static site, not inference. DNS is used only to find
the first peer; an inference request goes from your gateway to the serving
peer, directly or through a relay. Public relays are not centrally hosted:
any operator with a public address can run one.

### What each piece depends on

| piece | needs | does not need |
|---|---|---|
| node and gateway | outbound internet; a seed or a join code to meet others | inbound ports, an account, a wallet |
| serving node | a local OpenAI-compatible server (vLLM, SGLang, llama.cpp, Ollama, LM Studio, MLX) | a public IP, a port forward, a seed role |
| public relay | a public address; inbound TCP and UDP 4001 | a DNS record, a GPU, a model |
| seed | a public relay listed in DNS; always on | a GPU, a model, a database |
| DNS seed list | a DNS zone for bitllm.org (Cloudflare here) and TXT records | a Worker or any runtime |
| site and installers | a Cloudflare Worker with static assets | KV, a database, the Mac mini |
| self-update | GitHub releases and `SHA256SUMS` | a package manager |

The seed is deliberately small and separate from the GPUs: a GPU that trains,
renders or switches off must not take first contact with it. A GPU host with
inbound can still be a public relay (`PUBLIC=1`), which adds relay capacity
without adding a DNS record. One seed is enough for a new node to join; a
second public relay, in DNS or not, keeps the network reachable when the seed
is busy. [docs/bootstrap.md](bootstrap.md) explains the model and
[docs/seed-handoff.md](seed-handoff.md) is the deployment checklist.

## Run a seed

A seed is the first peer a new node dials. It answers DHT queries, relays for NATed peers until
they hole-punch a direct connection, and serves the receipt history a node syncs on join. A node
that shares a model syncs the whole history; one that only uses the network gets the latest few
thousand receipts (about 1 MB), so its credits table is partial and the dashboard says so. It is a
public relay that is also listed in `_dnsaddr`; it does not answer inference requests or decide
membership.

Keep the first seed separate from the GPUs. A small always-on VPS, or any machine with a public
address, is the usual choice, so a GPU that is training, rendering or switched off cannot take
first contact with it. One seed is enough for a new node to join.

```bash
bitllm --dht-server --port 4001 \
  --announce /ip4/203.0.113.10/tcp/4001 \
  --announce /ip4/203.0.113.10/udp/4001/quic-v1
```

A public host that should help but does not need to be a first contact runs as a **public relay**:

```bash
bitllm --public --port 4001 \
  --upstream http://localhost:8000/v1 \
  --announce /ip4/203.0.113.11/tcp/4001 \
  --announce /ip4/203.0.113.11/udp/4001/quic-v1
```

It joins the default seeds, answers DHT queries and relays, and needs no `_dnsaddr` record. Its
announce carries `relay=true`, so NATed nodes use it as an additional relay; this is how relay
capacity grows without adding DNS entries. Before v0.5.0 it must serve a model, because only a
serving node announces. From v0.5.0 it needs no model, once the seeds run v0.5.0 and can pass its
announce on. `deploy/gpu-host.sh` with `PUBLIC=1` installs a serving node this way.

Open TCP and UDP 4001. On a fresh Ubuntu VM, `deploy/bootstrap-vps.sh` installs the systemd unit
and prints the DNS records to publish. A home host can be a public relay too, with a port forward
or UPnP, but most home hosts are ordinary serving nodes: they join through a seed and peers reach
them by relay or hole punching.

Both `--dht-server` and `--public` force public reachability, so turn them on only when inbound
actually works. Otherwise the node advertises addresses nobody can dial. Only the first seed uses
`--dht-server`, because it has to start without the DNS list it is about to be published in; every
later public host uses `--public`, which joins the default seeds. A second seed needs a live one:
`bitllm --dht-server --bootstrap /dnsaddr/bootstrap.bitllm.org`.

[docs/host-a-gpu.md](host-a-gpu.md) is the step-by-step for a machine that serves a model,
including the check that decides whether it can also be a public relay. `deploy/gpu-host.sh`
installs the service next to the model server.

The default list is a DNS seed list at `_dnsaddr.bootstrap.bitllm.org`. Publish it with
`deploy/seed-dns.py`, and a new node joins through any of the records. Adding or retiring a seed is
a DNS change, not a release. When neither that list nor the two seed addresses in the binary
answer, a default node starts its own network and prints a join code; nothing fails. The failure
behavior is in [docs/bootstrap.md](bootstrap.md).

No public IP? Put it behind an HTTPS tunnel that passes WebSockets (Cloudflare Tunnel, free):
`bitllm --dht-server --ws-port 4002 --announce /dns4/boot.example.org/tcp/443/wss` and point
the tunnel at `http://127.0.0.1:4002`. Others join with
`--bootstrap /dns4/boot.example.org/tcp/443/wss/p2p/<peer id>`. This puts Cloudflare in the
connection path, so use it as a fallback, not as the primary seed.

Announce a restart before you do it. Nodes redial a lost seed every 15 seconds, but a request
already streaming through your relay is cut when it goes down, and the user's agent may not retry it.

## Protocol

Protocol: `/bitllm/infer/1.1.0` (one JSON request line, zero or more `202` position lines while
the request waits for a slot, then one `200` header and the upstream body verbatim) next to the
older `/bitllm/infer/1.0.0`, which a client falls back to when a server does not know `1.1.0`.
Nodes find a model's servers through the DHT under a key derived from the model name, ask a provider
for its current announce over `/bitllm/hello/1.0.0`, and keep gossip (`bitllm/announce/1`) as the
fast path for free slots.
