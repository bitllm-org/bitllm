# When someone abuses your node

An open server answers anyone. Most of them write code or chat. Now and then one will use your GPU
for something you do not want to power: an attack on systems they have no permission to test, or
plain bulk load that crowds everyone else out. This page is what a host can do about it, in the
order that worked the first time it happened on this network (November 2026: an automated
penetration-testing framework ran against a bank's production systems through one open server, and
took more than half of that server's output for three days before anyone looked).

## What you can and cannot see

- `receipts.jsonl` in the data directory is your node's copy of the public receipt ledger, not a
  log of your own jobs. It holds receipts you countersigned for jobs you served, receipts gossiped
  by other servers, and receipts synced from a seed. Receipts are kept for 90 days; older ones are
  folded into per-server totals. Each receipt line has the server id, time, model, token counts
  and a client id; a folded line holds only that server's credits and job count. To see the jobs
  you served, keep lines whose `server` is your node id (`GET /status` shows it as `id`).
  **The client id is a pseudonym**, one per client per server, rotated every 30
  days. It tells you how much one client used. It does not tell you which node it is. A job appears
  only if the client sent its receipt back, so a custom client can leave no line.
- `--attribution-log` writes the missing link: one line for each receipt you countersign, with the
  node id and address of the node that sent it, next to the receipt's pseudonym, the job, the model
  and the token counts. It is off by default, and it writes only when a receipt is countersigned,
  so a job whose client did not send a receipt back has no line either. Turn it on before you need
  it; it cannot be filled in afterwards. The address is the connection the receipt arrived on, which
  may be a relay, so it is not necessarily the peer's own IP. The file is `attribution.jsonl` in
  the data directory, mode 0600, rotated at 64 MB with one older file (`attribution.jsonl.1`) kept.
- Your server sees every prompt in plaintext, like any inference provider. The node does not store
  prompts. Look at them only when the numbers give you a reason to, and only at the node in
  question. To see one, enable request logging in your model server (vLLM can log each request; see
  its `--help`), or put a small local proxy between the node and the upstream that logs request
  bodies.

## 1. Notice

Look at who uses the most. A healthy server has many small clients and a few large ones. Two
things are worth a second look:

- one client taking a large share of the day, every day;
- a new client that is large from its first day.

Size alone proves nothing. Coding agents routinely send prompts of 100K to 300K tokens, and half
of the ordinary requests on a busy server are that large. Do not block on prompt length or volume.

## 2. Look, narrowly

If one client stands out, look at one or two of its requests on the way to your model server. The
node stores no prompts, so this means logging you turned on in the model server or a local proxy
(see above). The tool list is usually enough: a coding agent carries `read`, `edit`, `bash`,
`grep`; an attack framework carries tools named after what it does. A generic agent with a shell
can do anything, so
a clean tool list is not proof of innocence, but a tool list full of scanners, credential
spraying and exploit helpers aimed at named production hosts is a clear answer.

You will often be unable to tell whether the work is authorized. Prompts that say "authorized
engagement" are written by the person sending them. You do not have to decide. You only have to
decide whether you want to power it.

## 3. Stop serving that node

```sh
bitllm ... --deny 12D3KooW...   # repeatable; the node id from attribution.jsonl
```

On a systemd host installed with `deploy/gpu-host.sh`, do not edit the unit: put the flag on
`BITLLM_EXTRA_OPTS` in `/etc/bitllm/host.override.env`, then
`systemctl restart bitllm-host` (see [docs/host-a-gpu.md](host-a-gpu.md)).

A denied node is refused before it takes a serving slot or touches a day's quota, and before its
request body is read. `GET /status` counts the refusals under `refusals.deny`. Everyone else is
served as before. Prefer this to dropping `--open`: closing the server punishes every other user
for what one did.

A v0.5.1 or newer client treats the refusal as permanent and stops retrying that server. An older
client sees a 403 it does not recognize, treats the server as a failed peer, and may try it again
on the next request.

Know the limit: node ids are free. Someone determined can make a new one in a minute, and a new id
also starts with a fresh daily quota. `--deny` stops the node that is not paying attention and
shows you who comes back on purpose. `--free-daily` caps what each id can take per day and
`--open-daily` caps all uninvited nodes together. If the same work returns under new ids, the
answer is not a longer deny list but a rule that does not depend on identity: serve uninvited
nodes less, or serve them a different model than members.

### Without a restart: deny.txt and throttle.txt

`<data dir>/deny.txt` takes the same node ids, one per line, plus IP addresses. The node rereads it
when it changes, so you can add or remove a line while it runs. An IP line only matches a node
that connects directly; one that comes in through a relay is matched by its id only.

A line can suspend instead of ban, and tell the node why:

```
12D3KooW... until=2026-12-16T18:00:00Z reason=probed a production site; next time the ban is permanent # your own note
```

`until=` (RFC 3339) ends the entry by itself. `reason=` runs to the `#` and is sent to the refused
node with the refusal, together with the end of the suspension; the comment is never sent. When a
file has several lines for one id, the last one counts, so appending a plain line turns a suspension
into a ban. A sensible ladder is a suspension with a reason for a first offence, and a ban if it
happens again; keep immediate bans for what must never be served twice.

`<data dir>/throttle.txt` is for users you do not want to refuse but who should not crowd out
everyone else, such as bulk automation. A listed node gets one slot, only while slots are free, and
a smaller daily quota; `slots=2 daily=5000000` after the id changes those for that line. Refusing them outright often just makes them come back under a new id;
throttling quietly does not.

### New ids: --probation

Rotating ids is cheap, so on an open server you can make every new uninvited id earn its share:

```sh
bitllm ... --open --probation 2h --probation-credits 2000000 --graduations-daily 10
```

A new id is served like a throttled one (few slots, spare capacity only) until this server has
known it for `--probation` and it has used `--probation-credits` here, and at most
`--graduations-daily` ids graduate per UTC day. Waiting alone never graduates an id, so a stock of
pre-aged ids buys nothing. `--throttle-slots` caps the slots all throttled and probation nodes hold
together (default: a sixth of `--concurrency`). Once `--open-daily` is spent, a new id waits for an
idle server like every other uninvited node. Invited members are never on probation. On first start, every node the ledger already knows counts as graduated. The record is
`firstseen.json` in the data dir.

## 4. Keep what you saw

If the traffic targeted someone, they may need to know what was done. Before you restart anything,
copy `receipts.jsonl`, `attribution.jsonl` and, if it exists, the older `attribution.jsonl.1`, and
if you looked at requests, keep those too. Note the times in UTC and hash the files. Captured
prompts can contain other people's secrets (passwords, keys, card numbers the attacker collected),
so keep the copy readable only by you, do not publish it, and do not send it unencrypted.

## 5. Tell the target

If a named organization was on the receiving end, write to its security contact (look for
`/.well-known/security.txt` on its site). Say what you are, what you saw and when, which addresses
the connections came from (the address in `attribution.jsonl` may be a relay, so the peer's own IP
may be hidden behind it), and what you did. Say plainly that you cannot tell whether the work was
authorized. Leave secrets out of the first message and offer the material encrypted, on request.
You were a carrier, not the attacker, and reporting it yourself is better for everyone than being
found in their logs.

## What not to do

- Do not read everyone's prompts to find the one bad client. Start from usage, then look narrowly.
- Do not publish node ids, addresses or captured prompts.
- Do not keep serving while you wait to find out whether it was authorized.
