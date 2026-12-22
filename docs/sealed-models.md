# Sealed models (`tee/`)

How requests to a `tee/` model are sealed to a verified TEE, what that protects and what it does not, and how to serve such a model with `--e2ee-only`.

A model whose name starts with `tee/` runs inside a TEE (`"privacy": "tee-e2ee"` in `/v1/models`).
Its servers say so in what they announce, and nobody has to take their word for it: before
anything is sent, your gateway asks the server for the TEE's attestation, checks it itself, and
seals the request to the key the TEE proved. The server that relays the request cannot read your
messages, the system prompt, tool results or the answer, and `X-BitLLM-TEE` on the answer says
what was verified. Asking for the `tee/` name is how you require this: such a request goes to no
server whose TEE did not verify, and never in the clear. The same model under its plain name, if
anyone serves it that way, is a separate entry in the list, served by other machines.

Both APIs work with sealed models: an Anthropic request is turned into a chat request on your
machine before it is sealed, so Claude Code needs only the `tee/` name as its model.

How much is protected depends on the encryption the TEE takes, and `X-BitLLM-TEE` names it. Your
gateway reads that from the key list the TEE attested, which nobody on the way can change. When the
TEE takes the newer version, your gateway uses no other, and it never sends a request in a weaker
form after an error.

With `e2ee=v2.1`, your messages, the system prompt, tool results, the arguments of every tool call,
the model's reasoning and its answer are all sealed. The request also carries a sealed digest of
its whole body, and every answer carries a keyed checksum that only the TEE that opened your
request can make. So the relaying server can neither read these nor change a request, or an answer
that is not streamed: it cannot add or drop a message, raise `max_tokens`, take out a tool, rename
a tool call or replace an answer, and it can no longer read an answer by putting its own key in
place of yours. Three things are not covered, and the protocol says so itself:

- Tool definitions and the names of tool calls stay readable. So do a `response_format` schema,
  `stop` sequences, and everything else that is not message text: roles, the model name, sampling
  settings, token counts and the length of each sealed field. The relaying server can read them and
  cannot change them. `X-BitLLM-TEE` names the larger ones after `readable=`, for example
  `readable=tool-definitions,tool-names`; the name a message carries and `tool_choice` are readable
  too. Keep private text out of tool descriptions.
- Errors are not authenticated. The relaying server can make up a refusal, so an error tells you
  nothing certain about the TEE.
- A streamed answer comes in events, and nothing numbers them. Every event that reaches you is the
  TEE's own, unchanged, and belongs to this answer, but the relaying server can still drop one from
  the middle, repeat one or put them in another order. For text that loses or doubles some words.
  For a streamed tool call it can change the arguments, by leaving a piece of them out. The header
  says `stream=unsequenced` on every streamed answer. Your gateway does refuse a stream that ends
  without the TEE's own event that says the answer is finished. That stops a stream that is simply
  cut off, but not one where earlier events are dropped and the last ones kept. Noticing a missing
  piece takes the TEE's signed receipt, which BitLLM does not check yet. An answer that is not
  streamed has no such gap: when an agent's tool calls must reach you exactly as the model wrote
  them, ask with `"stream": false`.

A sealed v2.1 request cannot be changed on the way, so your own gateway now does what the serving
node used to do to it: it leaves out request fields that servers do not pass on, asks for one
answer, and keeps `max_tokens` within the limit the server names. It also leaves out what the
protocol would not seal and the model does not need: the `user` id, and members of a message other
than its role, content, name, reasoning, tool calls and tool call id. A server that relays for such
a TEE has to run a BitLLM that knows v2.1. If it does not, that server refuses the sealed request,
and your gateway says that the server must update and does not send the request again in any
weaker form.

With `e2ee=v2`, which is what an older TEE takes, less is covered. Tool definitions, and the name
and arguments of every tool call, are not sealed. The relaying server can read them, and could
change them: for a coding agent that includes the shell commands it runs and the text it writes to
files. When a request carries tools, `X-BitLLM-TEE` ends with `tools=unsealed` to say so; when it
carries none, an answer that comes back with a tool call is refused. An answer is also private
without being proven: the relaying server cannot read it, but it could replace it with text of its
own, sealed to your key, without knowing what you asked. If a changed answer would cost you more
than a wrong answer from any model does, use a model whose header says `e2ee=v2.1`, or count the
relaying server among the parties you trust.

To serve a model from a TEE gateway you run, start your node with `--e2ee-only`. It announces its
models as sealed, relays the gateway's attestation, and refuses any request that is not sealed.

Which TEEs a node seals to is its own decision. Every release trusts the builds listed in
`internal/aci/policy.go`, and you can add others with `--tee-policy FILE`, so a TEE needs nobody's
release to be usable by the people who trust it:

```json
{"accept": [{"name": "our lab's gateway", "mrtd": "…", "rtmr1": "…", "rtmr2": "…", "compose_hash": "…",
             "app_id": "…", "key_provider": "…"}]}
```

The first four values are the TEE's measurements in hex. `app_id` and `key_provider` say which dstack
app it is and which KMS gave it its keys. Keep them, so that the
entry stands for one deployment. You may leave them out, and then they are not checked. When a node meets a build it does not accept, the refusal and the log line end with
that build's entry, ready to paste. Your prompts are sealed to whatever you list, so add a build only
after reading the compose file its hash stands for.

A gateway's operator changes its build from time to time. For Phala's gateway (`tee.redpill.ai`) a
node does not wait for a release to catch up: it also accepts a build of that gateway, on a dstack
OS image the release lists and under Phala's KMS, while the gateway's app contract lists its
compose hash (on Ethereum mainnet since Phala's 2026-12-21 move; the old app on Base is still known). That list is the one Phala's own KMS checks before it gives the gateway its keys, and
every change to it is a public transaction. This means trusting Phala, whose multisig controls the
list, with what that gateway runs, not only bitllm's review of it. The node reads it from several public endpoints of that chain and
needs two of them to agree. Such a build shows `trust=onchain` in `X-BitLLM-TEE` and in
`GET /status` until a release has read it and lists it, which then shows `trust=reviewed`. If you
want only builds a release has reviewed, start with `--tee-reviewed-only`: a tee/ model then stops
working each time Phala rolls out a build, until you update. A new dstack OS image still needs a
release.

`X-BitLLM-TEE` starts with `verified` when every check passed. It starts with `unverified`, with
`tcb=unchecked`, when Intel's service could not be reached: the quote, the build and the key were
checked, but not whether Intel still vouches for that machine. `GET /status` shows the same as
`"verified": false`. A machine Intel answers that it does not know is refused.
