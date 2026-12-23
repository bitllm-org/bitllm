# Share a model

Every flag and naming rule for a node that serves a model. The short version is in the [README](../README.md#share-a-model); the step-by-step for a dedicated GPU host is [host-a-gpu.md](host-a-gpu.md).

You need an OpenAI-compatible server on this machine. Point the node at it:

```bash
bitllm --upstream http://localhost:8000/v1 --concurrency 2
```

- Without `--model`, every model your server lists is shared under exactly the id it reports. A
  Hugging Face id such as `nvidia/GLM-5.3-Flash-NVFP4` keeps its slash and its case. The node
  re-reads the list while it runs, so a model added to vLLM later appears without restarting
  BitLLM.
- `--model local=public`: use this only when your server's local name is not the name the
  network should use. The name on the left is what your server calls the model; the name on the
  right is the network name.
- `--concurrency`: how many requests you serve at once. Extra requests wait in this node's queue,
  in order of access class, which improves one step every 20 seconds as a request waits, but never
  past the best class; after that, arrival decides, so the longest wait goes first among equals.
  A full queue answers at once, so nobody waits on a place that does not exist.
- `--max-tokens` (default 32768): the most new tokens one peer request may ask for. Peers also get one
  choice per request (`n` is dropped).
- Requests from peers are narrowed: your node forwards known fields only, `data:` images only, and
  one prompt per `/completions` request. `messages` must be a list of objects with `content` (an
  assistant turn that calls tools may leave it out). `--peer-field NAME` adds a field. Your own requests to your
  own server are not narrowed.
- Images: if your server caps images per prompt (vLLM's `--limit-mm-per-prompt`), the node learns the
  cap from the server's first refusal and from then on sends only the newest images, with a short note
  in place of each older one. Agents send every screenshot of a session again on each turn, so this
  keeps long sessions working. Nothing to set; restart the node after you change the cap.
- `--location LAT,LON` (optional): declare a coarse location for the network map. Give any point in
  your city, e.g. `--location 52.52,13.40`; the node announces only a cell of about 150 km, never the
  point. The map at bitllm.org shows only nodes that opted in. Without it your node is counted as
  "no location". Details: [docs/network-map.md](network-map.md).
- `--name NAME` (optional): a public name for your node, e.g. `--name ana-gpu`. The leaderboard at
  bitllm.org shows it. 2 to 32 letters, digits, spaces and `._-`. Every node can read it, and nobody
  checks it: anyone can choose any name.

## More flags

`bitllm --help` lists every flag. These are less common:

- `--upstream-key KEY`: API key for your model server. Also `BITLLM_UPSTREAM_KEY`, which keeps it out of the process list.
- `--upstream-timeout DURATION`: how long the node waits on your model server for one request. Default 10 minutes.
- `--peer-field NAME`: forward one more request field from peers. Repeatable.
- `--peer-fallback`: when your own server is down, answer a model you share from peers. Those peers can read the prompts.
- `--open-slots N`: with `--open`, the most slots uninvited nodes may hold at once. Default half of `--concurrency`, at least 1.
- `--open-daily N`: with `--open`, the credits all uninvited nodes together may use per UTC day, then they wait for idle slots. Default 0, no limit.
- `--paid-peer PEER_ID`: a node that pays you for its jobs, such as a pool that resells your model. Repeatable. Its requests skip every free limit (`--free-daily`, `--new-daily`, `--open-daily`, `--probation`) and go first in the queue, so free traffic cannot use up what it paid for. `--deny` and `throttle.txt` still win. The node does not check that you are paid. To sell only, add `--free-daily 1 --new-daily 1 --open-daily-hard` and leave `--open` out: other nodes are then told that the server is paid only, and lists show it last.
- `--deny PEER_ID`: refuse one node outright, before any slot or quota. Repeatable. It takes the node id, not the pseudonym in a receipt. See [docs/abuse.md](abuse.md).
- `--attribution-log`: record which node is behind each receipt you countersign, in `attribution.jsonl` in the data directory: node id, address, receipt pseudonym and token counts, never the prompt. Off by default.
- `--audit-every N`: with `--audit`, real requests to a peer between its spot checks. Default 50.
- `--audit-serve`: offer to score answers for other nodes' `--audit`, if your server returns prompt logprobs (vLLM).
- `--gateway ADDR`: the gateway's address. Default `127.0.0.1:7778`.
- `--gateway-key KEY`: key clients must send as their API key. Also `BITLLM_GATEWAY_KEY`. Needed when the gateway is on a non-loopback address; without it the node warns and the gateway is open.
- `--mdns`: find peers on the local network. On by default; `--mdns=false` turns it off.
- `--roots ADDR`: root account of the invite tree. Repeatable. Default the BitLLM root. For private networks and tests.
- `bitllm invite --revoke 0xADDRESS`: revoke an account. Roots only.

## Model names

A network name is just the `model` string clients send. Two machines that announce the same
string are interchangeable for it: the gateway picks one, and if it stops answering it tries
another. The name must identify the weights, not the machine.

1. **A public model uses its exact Hugging Face repo id.** `nvidia/GLM-5.3-Flash-NVFP4`, with the
   slash and the case as published. Independent hosts that serve the same repo match without a
   central registry, and one can replace another when it goes down.
2. **A fine-tune or quant uses the repo id of the actual weights**, if it has one; otherwise the
   base model plus a suffix that says what changed. For example the Mac Studio node shares
   `Hygaard/Inkling-2-Small-oQe-3.07bpw-MLX`; a fine-tune with no repo of its own appends
   the suffix to the base id, such as `nvidia/GLM-5.3-Flash-NVFP4-heretic`.
3. **A private or brand-new model can use any stable name.** Nothing has to be registered first:
   the node announces it, `GET /v1/models` lists it, and the dashboard lets a user pick it. Use
   `--model` only when the name the server reports locally is not the name clients should send.

The table below lists the short names the beta has used for its reference models. They are not a
gate; any id is accepted.

| network name | weights |
|---|---|
| `deepseek-v4.1-flash-1017` | DeepSeek V4.1 Flash, 1017 release, official weights |
| `deepseek-v4.1-flash-1214-uncensored` | DeepSeek V4.1 Flash, 1214 release, uncensored edit |
| `Hygaard/Inkling-2-Small-oQe-3.07bpw-MLX` | Inkling 2 Small (Thinking Machines Lab), Hygaard's oQe 3.07-bit MLX quant on Apple silicon; reasoning model, accepts images, 128K context |

Same name must mean same weights. A Hub id is the simplest way to make that true across
operators.

**How names are built:** `<model>[-<quant>][-<source>]`, joined with hyphens; the model part keeps
the case and slashes of its Hugging Face repo id.

| part | what it says | when to leave it out | examples |
|---|---|---|---|
| model | the base model and release, as its maker names it | never | `nvidia/GLM-5.3-Flash-NVFP4`, `deepseek-v4.1-flash-1017` |
| quant | the weight format, if not the maker's own release | official weights as released | `fp4`, `nvfp4`, `int4`, `q4_k_m` |
| source | who changed the weights: fine-tune name, or the group that made the quant | official weights as released | `heretic`, `Piecrust-Abliterated` |

How a server runs the model (vLLM or SGLang, context length, fixed sampling) does not change the
name; note it in the table instead. To add a reference name, open an issue with: the base model,
where the weights come from (link), the quant format and who made it, and anything a client
should know (fixed sampling, context length, image support). Your server's address is never
needed: nodes find each other on the network.
