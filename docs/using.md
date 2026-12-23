# Use the network

The gateway in detail: what `/v1/models` lists, how a peer is chosen, and which headers to send, and what you should know before you send anything. The short version is in the [README](../README.md#use-models). Models under `tee/` have their own page: [sealed-models.md](sealed-models.md).

Every node, sharing or not, has a gateway at `http://127.0.0.1:7778/v1`:

```bash
bitllm                                 # use only, share nothing
bitllm models --test                   # in another terminal: which models answer right now
curl localhost:7778/v1/models
curl localhost:7778/v1/chat/completions \
  -d '{"model":"tee/deepseek/deepseek-v4.1-flash-1214","stream":true,"messages":[{"role":"user","content":"hi"}]}'
curl localhost:7778/status             # your peer id, connections, ledger
curl localhost:7778/queue              # slots, running jobs and the wait list
```

No account is needed to use the network. `/v1/models` lists what is online right now, with the
number of nodes serving each one and, when the servers state it, the `context_length`. Models that
answered this node in the last hour come first, then ones it has not tried, then ones that failed,
and last the ones whose servers say they give nothing for free; within each group, more nodes go
first. `state` says which it is: `answered`, `untested`, `failing` or `not_free`. Online does not
mean reachable: `bitllm models --test` sends each model a short request and says which answer
(`--json` for a script, or name the models to test). Slot totals on the [network
map](network-map.md) count a node once per model it serves, so adding up the models overstates
capacity.

Open `http://127.0.0.1:7778` for a dashboard with copy-paste setup for your agent and a
connection test. The gateway speaks both OpenAI (`/v1/chat/completions`, `/v1/completions`) and
Anthropic (`/v1/messages`), so Claude Code works as is:

```bash
M=tee/deepseek/deepseek-v4.1-flash-1214   # any name from /v1/models
ANTHROPIC_BASE_URL=http://127.0.0.1:7778 ANTHROPIC_AUTH_TOKEN=bitllm ANTHROPIC_API_KEY= ANTHROPIC_MODEL=$M \
ANTHROPIC_DEFAULT_OPUS_MODEL=$M ANTHROPIC_DEFAULT_SONNET_MODEL=$M ANTHROPIC_DEFAULT_HAIKU_MODEL=$M \
CLAUDE_CODE_SUBAGENT_MODEL=$M claude
```

OpenAI clients (Cline, Continue, OpenCode, Aider...): base URL `http://127.0.0.1:7778/v1`, any API key.
Anthropic requests need the serving peer's upstream to support `/v1/messages` (vLLM does).
The response header `X-Bitllm-Peer` says which peer answered. To test one server, send `X-Bitllm-Ask-Peer: <peer id>`: only that server is asked, and a server that does not serve the model is a 503 rather than another server's answer. `GET /v1/models?peers=1` lists the peer ids that serve each model.

When several peers serve a model, your node asks first one that has a free slot, then the fastest: it times every streamed answer (tokens per second, from the first token on) and prefers peers that stream at least 1.5x faster. Peers of about the same speed share the load. One request in ten goes first to a free peer it has not measured yet, so a new server gets a chance to show its speed.

A model you share stays on your machine: your gateway answers it from your own server, for free. If
your server is down, the gateway answers 503. `--peer-fallback` opts in to using peers instead, and
those peers can read the prompts.

Hosts narrow what they take from peers: known fields only, `data:` images only, one prompt per
`/completions` request, and `messages` only as a list of objects with `content` (an assistant turn that
calls tools may leave it out). If a client sends an unusual field, the host may need `--peer-field` for it.

## What you should know

- **The peer that serves you sees your prompt**, like any inference provider. Transport is
  encrypted (Noise/TLS/QUIC), but the serving machine reads the plaintext. Don't send secrets.
- **Peers you connect to directly see your IP address**, and the peer serving you sees your node id.
  If that matters where you live, use the network through a VPN or Tor-capable VPS.
- If you share a model, the clients you serve can see your IP too.
- **A host may keep a record of who it served.** With `--attribution-log` a server writes the node
  id and address behind each receipt it countersigns, and the token counts, to a local file. It
  does not write the prompt or the answer, and a job whose client does not send a receipt back
  leaves no line. A host that investigates abuse may look at requests more closely, as any
  inference provider can.
- **Don't use the network to attack systems you have no permission to test**, or to harm people.
  The models are open; the machines that run them belong to people who share them for free. A host
  decides whom it serves and can refuse any node (`--deny`). What a host does when it finds abuse
  is in [docs/abuse.md](abuse.md).
- **A node could serve a different model than it claims.** Start with `--audit` (off by default) to
  spot-check the peers that answer you: about one request in 50 to a peer is followed by a canary
  request, and another node (the auditor) scores the answer token by token; a peer that keeps
  failing gets no requests for that model for 24 h (`GET /audits` shows the results). The default
  auditor is a node run by us, the maintainers; `--auditor PEER_ID` replaces it and
  `--auditor none` drops it. An audit is a spot check, not a proof:
  - It finds a server running another model, and a coarser quant (Q4 or below) on greedy requests.
  - It does not find a server that recognizes canaries (the prompts are public in the source), a
    quant swap on sampled requests only, or a light fine-tune swap such as official weights for heretic.
  - An auditor can lie: pass a cheater, or make up bad scores for an honest server. A shuffled
    control catches only an auditor that passes everything. Trusting the seed means trusting us.
  - A server and an auditor run by the same person can pass each other. Nodes of the same claimed
    owner or /24 are never paired, but unclaimed nodes on different networks can be.
  - `--weights NAME=HASH` is what the server says it loads. The node only relays its server and
    cannot prove it.
  Numbers and details: [docs/audit.md](audit.md).
- `--upnp` (on by default) asks your router to forward the p2p port.
- **IPv6 exposes the p2p port.** With a public IPv6 address and a router that lets inbound IPv6
  through, anyone on the internet can reach port 4001 (the p2p port, not the gateway on 7778,
  which listens only on 127.0.0.1 by default). That is how peers get direct connections, but if you do not
  want an open port on that machine, start with `--ipv6=false` to listen on IPv4 only. The cost:
  IPv6-only peers can no longer dial you directly, so more of your traffic goes through relays and
  may be slower. On IPv4 nothing changes.
