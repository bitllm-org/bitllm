"""Tests for scripts/network-probe.py against a gateway on 127.0.0.1.

    python3 -m unittest discover -s deploy -p 'test_*.py'
"""

import collections
import contextlib
import datetime
import http.server
import importlib.util
import io
import json
import pathlib
import tempfile
import threading
import types
import unittest
from unittest import mock

SCRIPT = pathlib.Path(__file__).resolve().parent.parent / "scripts" / "network-probe.py"
spec = importlib.util.spec_from_file_location("network_probe", SCRIPT)
np = importlib.util.module_from_spec(spec)
spec.loader.exec_module(np)
np.PAUSE = 0


def ago(seconds):
    at = datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(seconds=seconds)
    return at.strftime("%Y-%m-%dT%H:%M:%SZ")


class Gateway(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, status, value):
        body = json.dumps(value).encode()
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/v1/models":
            if self.server.states is None:  # a node from before the field
                return self.reply(404, {})
            return self.reply(200, {"data": [{"id": m["id"], "state": self.server.states.get(m["id"], "untested")}
                                             for m in self.server.models]})
        self.reply(200, {"cells": [], "nodes": 1, "models": self.server.models})

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.asked[req["model"]] += 1
        self.server.prompts.append(req["messages"][0]["content"])
        answer = self.server.answers.get(req["model"], (200, {"choices": [{}]}))
        if isinstance(answer, list):
            answer = answer.pop(0) if answer else (200, {"choices": [{}]})
        self.reply(*answer)


class ProbeTest(unittest.TestCase):
    def setUp(self):
        self.srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Gateway)
        self.srv.states = None
        self.srv.asked, self.srv.answers, self.srv.prompts = collections.Counter(), {}, []
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.addCleanup(self.srv.server_close)
        self.addCleanup(self.srv.shutdown)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = pathlib.Path(tmp.name)

    def run_probe(self, ids, previous=None, free=1):
        self.srv.models = [{"id": i, "nodes": 1, "free": free, "max": 1} for i in ids]
        prev, out = self.dir / "prev.json", self.dir / "network"
        if previous is not None:
            prev.write_text(previous if isinstance(previous, str) else json.dumps(previous))
        with contextlib.redirect_stdout(io.StringIO()):
            np.main(f"http://127.0.0.1:{self.srv.server_port}/", str(prev), str(out))
        view = json.loads(out.read_text())
        self.assertIn("cells", view)
        return {m["id"]: m.get("probe") for m in view["models"]}

    def test_states(self):
        self.srv.answers = {
            "full": (429, {}),
            "broken": (502, {}),
            "empty": (200, {"choices": []}),
            "odd": (200, []),
        }
        got = self.run_probe(["good", "full", "broken", "empty", "odd"])
        self.assertEqual({k: v["state"] for k, v in got.items()},
                         {"good": "ok", "full": "busy", "broken": "failed", "empty": "failed", "odd": "failed"})
        self.assertIsInstance(got["good"]["ms"], int)
        self.assertNotIn("ms", got["broken"])
        self.assertEqual(self.srv.asked["good"], 2)
        self.assertEqual(self.srv.asked["broken"], 1)
        self.assertEqual(len(set(self.srv.prompts)), len(self.srv.prompts), "a repeated prompt can be answered from a cache")

    def test_not_free_is_not_called_down(self):
        dial = (502, {"error": {"message": "all peers failed: failed to dial any server for far"}})
        self.srv.answers = {"list": (403, {"error": {"message": "all peers refused: not allowed: this server serves only"}}),
                            "denied-by-sealing": (403, {"error": {"message": "all peers refused: no"}}), "far": dial}
        self.srv.states = {"far": "not_free", "good": "not_free"}
        got = self.run_probe(["list", "denied-by-sealing", "far", "good"])
        self.assertEqual({k: v["state"] for k, v in got.items()},
                         {"list": "closed", "denied-by-sealing": "failed", "far": "closed", "good": "ok"})

    def test_a_failure_on_a_full_server_is_busy(self):
        self.srv.answers = {"m": (502, {})}
        self.assertEqual(self.run_probe(["m"], free=0)["m"]["state"], "busy")

    def test_an_unreached_server_is_tried_again(self):
        dial = (502, {"error": {"message": "all peers failed: failed to dial: context deadline exceeded"}})
        self.srv.answers = {"slow": [dial, dial, (200, {"choices": [{}]})], "gone": dial}
        got = self.run_probe(["slow", "gone", "good"])
        self.assertEqual({k: v["state"] for k, v in got.items()}, {"slow": "ok", "gone": "failed", "good": "ok"})
        self.assertEqual(self.srv.asked["gone"], np.ROUNDS)

    def test_two_failed_dials_are_a_result_when_time_runs_out(self):
        dial = (502, {"error": {"message": "all peers failed: failed to dial: context deadline exceeded"}})
        for tries, want in ((1, None), (2, "failed")):
            with self.subTest(tries):
                self.srv.asked.clear()
                self.srv.answers = {"gone": dial}
                # The budget runs out once the model was asked that many times.
                clock = types.SimpleNamespace(
                    sleep=lambda s: None, monotonic=lambda: np.BUDGET * 2 if self.srv.asked["gone"] >= tries else 0)
                with mock.patch.object(np, "time", clock):
                    got = self.run_probe(["gone"])["gone"]
                self.assertEqual(got and got["state"], want)

    def test_recent_results_are_kept_and_others_tried_again(self):
        fresh = {"at": ago(60), "state": "ok", "ms": 7}
        previous = {"models": [
            {"id": "fresh", "probe": fresh},
            {"id": "old", "probe": {"at": ago(np.PROBE_EVERY + 60), "state": "ok", "ms": 7}},
            {"id": "failed", "probe": {"at": ago(60), "state": "failed"}},
            {"id": "gone", "probe": fresh},
        ]}
        got = self.run_probe(["fresh", "old", "failed"], previous)
        self.assertEqual(got["fresh"], fresh)
        self.assertEqual(set(self.srv.asked), {"old", "failed"})
        self.assertEqual(got["failed"]["state"], "ok")

    def test_an_unreadable_previous_snapshot_is_none(self):
        for previous in ("<html>", "[]", '{"models": 3}', '{"models": [1, {"id": "m", "probe": {"at": "x", "state": "ok"}}]}'):
            with self.subTest(previous):
                self.assertEqual(self.run_probe(["m"], previous)["m"]["state"], "ok")

    def test_a_flood_of_names_is_tried_a_few_at_a_time(self):
        got = self.run_probe([f"m{i}" for i in range(np.MAX_PER_RUN + 5)])
        self.assertEqual(len(self.srv.asked), np.MAX_PER_RUN)
        self.assertEqual(sum(p is None for p in got.values()), 5)


if __name__ == "__main__":
    unittest.main()
