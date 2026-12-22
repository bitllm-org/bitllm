# Run and manage your node

Watching a node, switching sharing on and off, keeping it running, updates, and where it keeps its files.

`bitllm top` is a live view of a running node in your terminal: who you are connected to, what
you share, the work exchanged with each peer, and the tail of the log, redrawn every second.

```bash
bitllm top                     # watch 127.0.0.1:7778
bitllm top --interval 2s       # a slower refresh
bitllm top --gateway 127.0.0.1:9000
q                               # quit; the node keeps running
```

It only reads the local gateway over HTTP, so it watches a node started any way you like: from
another terminal, from tmux, or as a service, and it never touches the node's state. If the
node stops it shows why and keeps retrying, so you can leave it open while you restart. In a
pipe (`bitllm top | cat`) it prints one frame and exits, which is handy over `ssh` or in a log.

The same data is available without a terminal:

```bash
curl localhost:7778/status        # peer id, addresses, connections, serving, uptime, ledger
curl localhost:7778/logs?n=50     # the last 50 log lines the node kept in memory
curl localhost:7778/credits       # credits per serving peer
```

The node keeps its last 500 log lines in a ring buffer for `/logs`, and still writes every line
to stderr, so nothing changes for a log file, `journalctl`, or a `tee` in your terminal.

## Stop and start sharing

You can stop sharing without stopping the node, and see what each stretch of sharing did:

```bash
bitllm share        # on or off, and what this session has done so far
bitllm share off    # stop taking peers' requests, and print what the session did
bitllm share on     # share again; a new session starts
```

Off, the node keeps running: your own requests through the gateway still work, and the network
stops listing your models within one announce (10 s). A peer that still has your node from an
earlier announce gets a refusal and asks another server. Jobs already running finish, and count
in the session that just ended.

A session runs from `on` to `off`, or from the node's first start if you never switched. `off`
reports how many jobs the node finished for peers, for how many nodes and how many owners (nodes
linked to one account count once, see [Accounts](access.md#accounts)), with the tokens in and out and the
credits. The switch and the open session are kept in `~/.bitllm/share.json`, so a restart
neither undoes `off` nor loses the count. Only counts are kept, never prompts or answers.

The same switch over HTTP, for scripts and agents:

```bash
curl localhost:7778/share                              # on or off, the open session, the last one
curl -X POST localhost:7778/share -d '{"on":false}'    # off; the answer has the closed session
curl -X POST localhost:7778/share -d '{"on":true}'
```

With `--gateway-key`, curl needs `-H "Authorization: Bearer KEY"`; `bitllm share` reads
`$BITLLM_GATEWAY_KEY`.

## Keep it running

In tmux, if you want a terminal you can detach from and come back to:

```bash
tmux new -s bitllm 'bitllm 2>&1 | tee -a ~/.local/state/bitllm.log'
# ctrl-b d detaches and leaves it running; `tmux attach -t bitllm` comes back
```

On Linux, as a user service that starts at login and restarts if it stops:

```ini
# ~/.config/systemd/user/bitllm.service
[Unit]
Description=BitLLM node
After=network-online.target
[Service]
ExecStart=%h/.local/bin/bitllm
Restart=always
RestartSec=5
[Install]
WantedBy=default.target
```

```bash
systemctl --user daemon-reload && systemctl --user enable --now bitllm
loginctl enable-linger "$USER"      # keep it running after logout
journalctl --user -u bitllm -f      # the log
```

Add the sharing flags to `ExecStart` if the node also serves a model. On macOS, a LaunchAgent in
`~/Library/LaunchAgents` with `KeepAlive` does the same job.

## Updates

A release build checks for a newer release 30 seconds after it starts, and every 6 hours after
that. When there is one, it downloads the binary for this machine, checks it against the release's
`SHA256SUMS`, runs it once to confirm the version it reports, and swaps it in. If the node is
serving, it waits until no job is running and the queue is empty, then restarts itself in place:
same terminal, same systemd unit, same peer id. It waits up to 24 hours, then restarts anyway, so one
stuck client cannot hold an update back forever. `GET /status` shows `pending_restart: true` in the
meantime, and `error` when the last check or install failed. On Windows a running `.exe` cannot be replaced, so the new binary is installed and used at
the next start.

HTTPS and the checksum catch a corrupted or truncated download. Each release also publishes
`SHA256SUMS.sig`, a signature over the tag and the checksum file, made with an admin's offline key
and checked against the public keys built into the binary. A release with a missing or wrong
signature is refused: nothing is downloaded and the running binary stays as it is. `bitllm update`
prints the result, and `GET /status` shows it as `signature`: `ok`, `missing`, `bad` or `no-keys`.

`--auto-update=false` stays on the version you have. `bitllm update` runs the same check now, which
is also the way to update a node under a supervisor. `--check` only reports, and exits non-zero if
the signature is not `ok`. `bitllm update --tag vX.Y.Z` installs that one release through the same
checks, which is how to try a prerelease, since the regular check skips those. It can also go back
to an older release, but a running node with auto-update moves forward again unless it is started
with `--auto-update=false`. The replaced binary stays next to it as `bitllm.prev`, so
`mv bitllm.prev bitllm` goes back one version.
Builds from source (`dev`) and CI builds never update themselves, and `bitllm update` on one of them
still requires a signature. `bitllm --version` prints what is running, and `GET /status` shows the
last check. The updater writes in the directory that holds the binary, so a package-manager install
or a read-only mount needs `--auto-update=false`; otherwise the node logs the error and keeps running.

A release the node installed by itself has to prove itself: until it has run for 60 seconds with its
gateway up, each start counts. After three failed starts, the next start puts `bitllm.prev` back and
restarts into it. That release is not installed again, while a newer one installs as usual.
`GET /status` shows `rolled_back_from` after such a start, and the failed binary stays as
`bitllm.failed`. This needs something to start the node again, such as the systemd unit above; in a
plain terminal the count only moves when you run it again. A node started with
`--auto-update=false` never swaps its binary by itself.

## Where things live

Everything the node stores is in `~/.bitllm` (`--data` moves it): the node key, the seed it signs
receipts with, the receipt log, the ledger, and the membership and quota state. Delete the
directory to start over with a new identity.
