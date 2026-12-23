# Node map

Every node can report a live picture of the network: roughly where the serving nodes are and what
they serve. This page says where that data comes from and what it does not reveal. The map at
bitllm.org is a snapshot of one node's `GET /network`, published about every twenty minutes.

## Where the location comes from

Only from the node operator, and only if they ask for it:

```sh
bitllm --upstream http://localhost:8080/v1 --location 52.52,13.40
```

`--location` takes any point in your city as `LAT,LON` (or a geohash). Before anything leaves your
machine, the node turns it into a 3-character [geohash](https://en.wikipedia.org/wiki/Geohash)
cell, about 156 km by 156 km, and announces only that cell (field `loc` in the announce gossip).
The point you typed is never sent. Without `--location` your node is counted on the map as "location
not shared" and nothing else.

Locations are **not** guessed from IP addresses, on purpose:

- It would place people who never asked to be placed. Some operators run nodes where that matters.
- It is often wrong anyway: most home nodes are reached through relays, so the address a seed sees
  belongs to the relay, not to the node.

A location is what the operator says, not something proven. Treat the map as a picture of the
network, not as evidence about any node.

## What a node aggregates: `GET /network`

Every node can answer `GET http://127.0.0.1:7778/network` with what it hears in the announce
gossip, its own announce included:

```json
{
  "updated": "2026-11-03T20:00:00Z",
  "nodes": 3,
  "free": 9,
  "max": 16,
  "unlocated": 1,
  "cell_km": 156,
  "models": [{"id": "deepseek-v4.1-flash-1214-uncensored", "nodes": 2, "free": 9, "max": 16}],
  "cells": [{"cell": "u33", "lat": 52.73, "lon": 13.36, "nodes": 2,
             "models": {"deepseek-v4.1-flash-1214-uncensored": 2}}],
  "versions": {"v0.2.1": 3}
}
```

- Only nodes that serve something right now are counted (client-only nodes do not announce).
- `free` and `max` are what each server says about itself. Nothing checks them, and a changed node can
  say anything up to 256, so do not read them as the capacity of the network. Routing uses only
  whether a server says it has a free slot. bitllm.org does not show them.
- `free` and `max` under `models` count a node once per model it serves. A node's slots are shared
  by all its models, so adding up the models overstates capacity.
- `lat`/`lon` are the middle of the cell, not of any node.
- No peer ids and no addresses, so a published copy cannot link a node's identity to its region.
  (Peer ids and their cells do travel in the gossip itself; anyone running a node can see them.)
- A cell with a single node still says "someone in this region serves model X". That is what the
  operator opted into with `--location`.
- The map never shows the name a node chose with `--name`. The leaderboard does, next to its models, so
  a node that sets both a name and a location can be matched to its cell by the models it serves.

Old nodes ignore the `loc` field; nodes from this version ignore a `loc` they cannot read and
cut finer cells down to 3 characters, so the format can change later without breaking anyone.

## Does a model answer?

The published snapshot has one thing a node's own `GET /network` does not: a `probe` on each model.

```json
{"id": "deepseek-v4.1-flash-1017", "nodes": 4, "free": 9, "max": 16,
 "probe": {"at": "2026-12-15T20:00:00Z", "state": "ok", "ms": 1300}}
```

`scripts/network-probe.py` sends each model a short request through the client node's gateway, as any
user would. `state` is `ok`, `busy` (every server was full), `closed` (it
answers only nodes that pay, are invited or are on its list) or `failed`, and `ms` is the time for a
16-token answer. A model that answered is asked again after about fifteen minutes, one that failed in
the next run, and at most twelve are asked in a run.

It is one client's view from one place, and it names no server. It shows that something answered under
the model's name, not that it is the model the name promises: that is what
[audits](audit.md) are for. The node uses the same identity in every run, so a server could treat it
better than other clients.

## Publishing it

The `network-map` workflow in [bitllm-org/bitllm](https://github.com/bitllm-org/bitllm) starts a
client node, waits until it hears the live announces, and copies its `GET /network` into Cloudflare
KV. The landing Worker's one-minute cron keeps it going: it dispatches the workflow whenever the
snapshot is more than two minutes old, and a run takes about a minute, so a new snapshot lands every
three minutes. The workflow's own GitHub schedule has never fired in this repository. That is about
480 map writes a day, plus a probe key every fifteen minutes, well under the free tier limit of
1,000.

An always-on node can publish the same key instead:

```sh
CLOUDFLARE_ACCOUNT_ID=... CLOUDFLARE_API_TOKEN=... \
  scripts/network-kv.sh http://127.0.0.1:7778 NAMESPACE_ID
```

Without a third argument the script loops every two minutes; pass `once` to publish one snapshot
and exit. Run one uploader at a time.

The Worker behind bitllm.org answers `/network.json` from the `network` key in that namespace.
The uploader never accepts inbound requests, and the token only needs Workers KV Storage:Edit.
The key expires an hour after the last write. The landing page fetches the snapshot once a minute;
if the key is empty it shows an empty network instead of failing, so a stopped uploader does not
leave an old map up.

The landing page source is
[bitllm-org/landing-page](https://github.com/bitllm-org/landing-page).
