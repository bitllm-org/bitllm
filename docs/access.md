# Credits, access and accounts

How serving earns credits, who gets served first, how to serve only people you choose, and how to link nodes to one account.

## Credits for serving

Every job you serve earns credits (prompt tokens / 4 + completion tokens), recorded in a receipt:
the client signs what it received (model, token counts, SHA-256 of the exact response bytes),
your node checks it against what it sent and countersigns, and the receipt is gossiped to the
whole network.

Receipts are self-reported. Both sides sign, but two keys can belong to one person, so a receipt
does not prove the work happened.

The client signs with one key per server, rotated every 30 days. That server can link your jobs to
each other, but other nodes cannot link you across servers. A receipt shows which server did the
work, not who asked for it.

Credits must equal the token formula, and each node accepts at most 120 receipts a minute per
server (600 overall) from gossip. Any node can verify both signatures and add up the credits from
the receipts it has heard, so totals can differ between nodes:

```bash
curl localhost:7778/credits      # credits per serving peer, from every receipt this node has seen
```

Receipts are stored in `~/.bitllm/receipts.jsonl`; a new node catches up from its bootstrap
peers. What credits will be worth is not decided yet. Which receipts count will be published
before it is: serving yourself through fake clients or serving a model other than the one named
will not count.

## How access works

Invites set priority, not entry. Three rules:

1. An invite gets you served on any free slot. Uninvited nodes are served only when a server is idle, unless its owner opens it to everyone.
2. There is no daily quota by default. A server owner can set one.
3. Sharing makes you a contributor: 10 invites instead of 3 once your nodes have served, and no quota on a server that asked your node for a job in the last 7 days.

If you are not a member yet, you can still use the network: you are served whenever a server is
idle, and a server started with `--open` serves you like a member. To become a member, ask a
member to invite your Ethereum address, then link this node to that address in the dashboard
("Link wallet" or `bitllm account link`). Linking is public, see [Accounts](#accounts). You do not
need a wallet to use the network, only an
address if you want an invite or a quota.

A member is the root account or anyone a member invited. Once your nodes have served a job you
have 10 invites for good. That limit reads public receipts, which are self-reported. Owners can set
a daily quota per member (`--free-daily`). Quota exemption does not read public receipts. It comes
from what a server has seen itself: your node did a job that server asked for within the last 7
days. A server that never asks peers for jobs exempts nobody.

A root can revoke an account (`bitllm invite --revoke`). That account and everyone it invited drop
to the uninvited tier, so they can still get idle slots. Everyone it invited can be invited again
by someone else.

Invites are signed with an Ethereum account and gossiped, so there is no membership server. Members
converge as signed items spread, and nodes can disagree for a while. Servers look up the requesting
node's account through its claim (below).

```bash
bitllm invite 0xADDRESS           # invite with a recovery-words account
bitllm invite --code              # or: make a ready account, invite it, print an invite code
bitllm accept bitllm-invite-...   # your friend, with their node running: join with that code
```

An invite code is a secret: it holds the key of the new account, so send it privately. Whoever made
the code can also use that account. `bitllm accept` saves the recovery words to `account.words` in
the data directory instead of printing them.

With a browser wallet, use the Invite box in the dashboard instead.

### Serving only people you choose (`--allow`)

To share only with a few people, list their node ids (each node prints its id at startup, and
`curl -s 127.0.0.1:7778/status` shows it as `id`):

```bash
bitllm --upstream http://localhost:8000/v1 --model ... \
  --allow 12D3KooW...friend1 --allow 12D3KooW...friend2
```

- Listed nodes are served on any free slot, like members, whether or not they were invited.
  `--free-daily` still applies to them.
- Every other node is refused, members included, with
  `403 not allowed: this server serves only the peers its owner listed with --allow. Your node is
  12D3KooW...; send that id to the owner to be added`. Their gateway skips your server and tries
  others for the model at once; if yours is the only one, they get that message right away, not
  after a wait.
- Your model still appears in everyone's `/v1/models`, because the list is not announced.
- To refuse one node while everyone else is served as before, use `--deny PEER_ID` (repeatable).
  See [docs/abuse.md](abuse.md).
- Without `--allow` or `--deny` nothing changes: the three rules above apply.
- The list is read at startup; restart the node to change it.

### Accounts

Credits are earned by nodes. To add up the credits of all your machines, link each node to one
Ethereum address. It is only a signature (personal_sign): no transaction, no gas, no RPC, nothing
on chain. A claim is signed by both the owner's wallet and the node's key, so nobody can claim
your node, and the newest claim per node wins.

**Linking is public.** It publishes this node's id with your wallet address and display name to
every node on the network. Decide whether you want that before you run these steps:

```bash
bitllm account new --name alice     # new 12-word account, links this node
bitllm account link --name alice    # link another machine to the same account
bitllm account                      # show who owns this node
```

Or click "Link wallet" in the dashboard to sign with a browser wallet (MetaMask, Rabby...).
Smart-contract wallets are not supported yet (their signatures need a chain to verify).

Separately, each node keeps a private ledger of work exchanged with each peer
(`~/.bitllm/ledger.json`), kept as data.
