#!/usr/bin/env python3
"""Adds to a node's GET /network whether each model answers, and how fast.

    scripts/network-probe.py GATEWAY_URL PREVIOUS_SNAPSHOT OUT_FILE

Free slots are what each server says about itself, and nobody can check them.
A short request is the check: this sends one to each model through a client
node's gateway, as any user would, and writes the snapshot to OUT_FILE with

    "probe": {"at": "2026-12-15T20:00:00Z", "state": "ok", "ms": 1300}

on each model it has tried. state is "ok", "busy" (every server was full),
"closed" (it answers only nodes that pay, are invited or are on its list) or "failed". PREVIOUS_SNAPSHOT is the last published snapshot: a good result is
kept for PROBE_EVERY, so a model gets a few requests an hour and not one per
snapshot. A missing or unreadable previous snapshot is the same as none.

The result says that something answered under that name. It does not say that
the model is the one its name promises; that is what audits are for.
"""

import datetime
import json
import random
import re
import sys
import time
import urllib.error
import urllib.request

PROBE_EVERY = 14 * 60  # seconds a good or busy result stands
KEEP = 60 * 60         # seconds after which an old result is not shown at all
MAX_PER_RUN = 12       # model names are free to announce, so a run has a limit
ROUNDS = 3             # a server we could not reach is tried again after the others
PAUSE = 5              # seconds between rounds
BUDGET = 110           # seconds after which no new request starts
TIMEOUT = 20           # seconds for one request
MAX_REPLY = 1 << 20
DIAG = 2500

UTC = datetime.timezone.utc


def age(probe, now):
    """Seconds since the probe, or None if it is not one we can read."""
    if not isinstance(probe, dict) or probe.get("state") not in ("ok", "busy", "closed", "failed"):
        return None
    try:
        at = datetime.datetime.fromisoformat(str(probe["at"]).replace("Z", "+00:00"))
        return max(0.0, (now - at).total_seconds())
    except (KeyError, ValueError, TypeError):
        return None


def carried(view, previous, now):
    """The earlier results that still stand, by model id."""
    out = {}
    models = previous.get("models") if isinstance(previous, dict) else None
    ids = {m["id"] for m in view["models"]}
    for m in models if isinstance(models, list) else []:
        if not isinstance(m, dict) or m.get("id") not in ids:
            continue
        a = age(m.get("probe"), now)
        if a is not None and a < KEEP:
            out[m["id"]] = m["probe"]
    return out


def due(view, old, now):
    """Models to try in this run: never tried first, then the oldest result.
    A failed model is tried again in the next run."""
    waiting = []
    for m in view["models"]:
        p = old.get(m["id"])
        a = float("inf") if p is None else age(p, now)
        if p is None or p["state"] == "failed" or a >= PROBE_EVERY:
            waiting.append((-a, m["id"]))
    return [i for _, i in sorted(waiting)[:MAX_PER_RUN]]


def redacted(text):
    """An error for the job's public log, without peer ids or addresses."""
    text = re.sub(r"/(ip4|ip6|dns[a-z0-9]*)/[^/ ]+", r"/\1/X", text)
    text = re.sub(r"12D3Koo\w+", "PEER", text)
    text = re.sub(r"(\d{1,3}\.){3}\d{1,3}", "X", text)
    return " ".join(text.split())


def ask(gateway, model):
    """One short request. Returns (state, milliseconds). state "unreached" means
    that this node could not connect to a server, which can be our own fault."""
    # A new number each time, so that a cached answer does not count.
    body = {
        "model": model,
        "messages": [{"role": "user", "content": f"Reply with the number {random.randrange(10**5, 10**6)} and nothing else."}],
        "max_tokens": 16,
    }
    req = urllib.request.Request(
        gateway + "/v1/chat/completions",
        json.dumps(body).encode(),
        {"Content-Type": "application/json"},
    )
    start = time.monotonic()
    try:
        with urllib.request.urlopen(req, timeout=TIMEOUT) as r:
            reply = json.loads(r.read(MAX_REPLY))
        took = round((time.monotonic() - start) * 1000)
        if isinstance(reply, dict) and reply.get("choices"):
            return "ok", took
        return "failed", None
    except urllib.error.HTTPError as e:
        with e:
            why = e.read(4000).decode("utf-8", "replace")
        if "failed to dial" in why or "no peer serves" in why:
            return "unreached", None
        if e.code == 403 and "not allowed: " in why and "declines requests" not in why:
            return "closed", None
        print(f"probe: {json.dumps(model)} {e.code} after {time.monotonic() - start:.1f} s: {redacted(why)[:DIAG]}")
        return ("busy" if e.code == 429 else "failed"), None
    except (OSError, ValueError) as e:
        print(f"probe: {json.dumps(model)} after {time.monotonic() - start:.1f} s: {redacted(str(e))[:DIAG]}")
        return "failed", None


def probe(gateway, model, free):
    """Two requests: the first also pays for finding and dialing the server,
    which a node that is already running does not, so the faster one counts."""
    state, ms = ask(gateway, model)
    if state == "ok":
        again, ms2 = ask(gateway, model)
        if again == "ok":
            ms = min(ms, ms2)
    elif state in ("failed", "unreached") and free == 0:
        state = "busy"  # a full server makes us wait past our own limit
    out = {"at": datetime.datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ"), "state": state}
    if state == "ok":
        out["ms"] = ms
    return out


def network(gateway):
    with urllib.request.urlopen(gateway + "/network", timeout=10) as r:
        return json.load(r)


def not_free(gateway):
    """Models whose every server says that it answers no node for free. Such a
    server may also be hard to reach, and then this is still the reason."""
    try:
        with urllib.request.urlopen(gateway + "/v1/models", timeout=10) as r:
            return {m["id"] for m in json.load(r)["data"] if m.get("state") == "not_free"}
    except (OSError, ValueError, KeyError, TypeError):
        return set()


def main(gateway, previous_path, out_path):
    gateway = gateway.rstrip("/")
    try:
        with open(previous_path, encoding="utf-8") as f:
            previous = json.load(f)
    except (OSError, ValueError):
        previous = {}
    view = network(gateway)
    now = datetime.datetime.now(UTC)
    results = carried(view, previous, now)
    todo = due(view, results, now)
    free = {m["id"]: m.get("free", 0) for m in view["models"]}
    last = {}
    start = time.monotonic()
    # One at a time: a node that just started reaches most servers through the
    # same two or three relays, and parallel dials there time each other out.
    for n in range(ROUNDS):
        if n and todo:
            time.sleep(PAUSE)
        again = []
        for model in todo:
            if time.monotonic() - start > BUDGET:
                print(f"probe: {json.dumps(model)} skipped, out of time")
                # One failed dial from a new node means little, two are a result.
                if n >= 2:
                    results[model] = last[model]
                continue
            res = probe(gateway, model, free[model])
            print(f"probe: {json.dumps(model)} {res['state']} {res.get('ms', '')}".rstrip())
            if res["state"] == "unreached":
                again.append(model)
                res["state"] = "failed"
                last[model] = res
                if n < ROUNDS - 1:
                    continue
            results[model] = res
        todo = again
    closed = not_free(gateway)
    for model, res in results.items():
        if model in closed and res["state"] != "ok":
            res["state"] = "closed"
    view = network(gateway)  # the probes took a while; publish what is true now
    for m in view["models"]:
        if m["id"] in results:
            m["probe"] = results[m["id"]]
    with open(out_path, "w", encoding="utf-8") as f:
        json.dump(view, f, separators=(",", ":"))


if __name__ == "__main__":
    if len(sys.argv) != 4:
        sys.exit("usage: network-probe.py GATEWAY_URL PREVIOUS_SNAPSHOT OUT_FILE")
    main(*sys.argv[1:])
