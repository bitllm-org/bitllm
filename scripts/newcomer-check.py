#!/usr/bin/env python3
"""Asks each model for one short answer through a node that just joined.

    scripts/newcomer-check.py GATEWAY_URL MODEL...

Prints one line per model and exits 1 if any of them cannot be used. A server
that is full ("busy") was reached, so it passes. The node must have a new
identity: the network map's probe has a known one, and the servers let it in
when they turn strangers away.
"""

import importlib.util
import pathlib
import sys
import time

LISTED = 120  # seconds for the model's announce to arrive
TRIES = 3
PAUSE = 10

spec = importlib.util.spec_from_file_location("probe", pathlib.Path(__file__).with_name("network-probe.py"))
probe = importlib.util.module_from_spec(spec)
spec.loader.exec_module(probe)


def free_slots(gateway, model):
    """The model's free slots, or None if no server announces it."""
    try:
        view = probe.network(gateway)
    except (OSError, ValueError):
        return None
    return next((m.get("free", 0) for m in view.get("models") or [] if m["id"] == model), None)


def check(gateway, model, deadline):
    while free_slots(gateway, model) is None:
        if time.monotonic() > deadline:
            return False, "no server announces it"
        time.sleep(3)
    state = ""
    for n in range(TRIES):
        if n:
            time.sleep(PAUSE)
        state, ms = probe.ask(gateway, model)
        if state == "ok":
            return True, f"answered in {ms} ms"
        if state == "busy":
            return True, "busy"
    # Not "busy" for an unreached server: being turned away looks like this.
    if state == "failed" and free_slots(gateway, model) == 0:
        return True, "busy"
    return False, {"closed": "its servers turn new nodes away", "unreached": "a new node cannot connect to its server"}.get(state, "no answer")


def main(gateway, models):
    gateway = gateway.rstrip("/")
    deadline = time.monotonic() + LISTED
    good = True
    for model in models:
        ok, why = check(gateway, model, deadline)
        good = good and ok
        print(f"- `{model}`: {why}", flush=True)
    return 0 if good else 1


if __name__ == "__main__":
    if len(sys.argv) < 3:
        sys.exit("usage: newcomer-check.py GATEWAY_URL MODEL...")
    sys.exit(main(sys.argv[1], sys.argv[2:]))
