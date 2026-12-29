import copy
from datetime import datetime, timedelta, timezone
import hashlib
import io
import json
import subprocess
import tarfile
import unittest
from unittest.mock import Mock, patch

import local_mcp_preview as local
import moderation as mod


def candidate():
    cli = dict(repository="847850277/postman-gpui", tag="v0.1.8", executable="postman-g",
               archives={"macos-universal": dict(size=120, sha256="a"*64)})
    return dict(server="io.github.847850277/postman-flow", version="0.1.8", pin="0.1.8", updatedAt="2026-12-28T05:40:17Z",
                registryType="npm", identifier="postman-flow-mcp", reason="missing-package",
                websiteCheck="setup-hints", recommendation="review-alternatives",
                setup=dict(page="unknown", source="site", cli=cli))


def sample_plan():
    decision = dict(id=2776, revision=1, setupIssue=0, observed=True, recommendation="review")
    return dict(observedAt=datetime.now(timezone.utc).isoformat(), coverageComplete=True,
                coverage=dict(issues=[candidate()]), decisions=[decision],
                verification=dict(runId=47, decisions=[decision.copy()]))


class PreviewTests(unittest.TestCase):
    def test_explicit_preview_only(self):
        plan = sample_plan()
        original = copy.deepcopy(plan)
        probe = Mock(return_value={"status": "verified"})
        self.assertEqual(mod.setup_preview(plan)["counts"], {"review": 1})
        self.assertEqual(mod.setup_preview(plan, 42, probe)["counts"], {"review": 1})
        probe.assert_not_called()
        result = mod.setup_preview(plan, 2776, probe)
        self.assertTrue(result["previewOnly"])
        self.assertEqual(result["counts"], {"would-remove-reference": 1})
        self.assertEqual(plan, original)
        probe.return_value = {"status": "timeout"}
        self.assertEqual(mod.setup_preview(plan, 2776, probe)["counts"], {"review": 1})

    def test_dont_probe_uncertain_candidates(self):
        plan = sample_plan()
        probe = Mock()
        for change in (dict(coverageComplete=False), dict(existenceUnknown=1), dict(paused=["pause"]),
                       dict(coverageUpdates=[dict(issue=0, state="changed")]),
                       dict(observedAt=(datetime.now(timezone.utc)-timedelta(hours=9)).isoformat()),
                       dict(safety=dict(blocked={"github": "quota"})), dict(safety=dict(blocked={"npm": "quota"})),
                       dict(verification=dict(decisions=[]))):
            self.assertEqual(mod.setup_preview(dict(plan, **change), 2776, probe)["counts"], {"review": 1})
        plan["coverage"]["issues"][0]["recommendation"] = "wait"
        mod.setup_preview(plan, 2776, probe)
        probe.assert_not_called()

    def test_recheck_and_keep_secrets_out_of_worker(self):
        with patch.object(mod, "current_local_target", side_effect=[False, True, False, True]), \
                patch.object(mod.subprocess, "run") as worker:
            self.assertEqual(mod.probe_local(mod.PROD, "private_token", {}, candidate())["status"], "changed")
            worker.assert_not_called()
            worker.return_value.stdout = '{"status":"verified"}'
            self.assertEqual(mod.probe_local(mod.PROD, "private_token", {}, candidate())["status"], "changed")
            self.assertNotIn("private_token", str(worker.call_args))
            self.assertEqual(set(worker.call_args.kwargs["env"]), {"PATH"})
            worker.side_effect = subprocess.TimeoutExpired("test", 32)
            self.assertEqual(mod.probe_local(mod.PROD, "private_token", {}, candidate())["status"], "inconclusive")

    def test_closed_finding_stops_before_download(self):
        with patch.object(mod, "api", return_value={"findings": []}) as api, patch.object(mod.subprocess, "run") as worker:
            result = mod.probe_local(mod.PROD, "token", {"id": 2776}, candidate())
            self.assertEqual(result["status"], "changed")
            api.assert_called_once_with(mod.PROD, "token", "sweep-findings?limit=1&after=2775")
            worker.assert_not_called()


class SandboxTests(unittest.TestCase):
    def test_asset_binding(self):
        path, _ = local.archive_for(candidate(), "macos-universal")
        self.assertEqual(path, "/847850277/postman-gpui/releases/download/v0.1.8/postman-g-macos-universal.tar.gz")
        for key, value in (("tag", "v0.1.7"), ("executable", "../../other"), ("repository", "owner/other")):
            issue = candidate()
            issue["setup"]["cli"][key] = value
            with self.assertRaises(local.Inconclusive):
                local.archive_for(issue, "macos-universal")

    def test_download_fails_closed(self):
        info = dict(size=3, sha256=hashlib.sha256(b"abc").hexdigest())
        with patch.object(local.http.client, "HTTPSConnection") as factory:
            response = factory.return_value.getresponse.return_value
            response.status = 200
            response.read.return_value = b"abc"
            response.getheader.side_effect = {"Content-Length": "3"}.get
            self.assertEqual(local.download("/path", info), b"abc")
            response.read.return_value = b"xxx"
            with self.assertRaises(local.Inconclusive):
                local.download("/path", info)
            response.read.return_value = b"abc"
            for status, headers in ((200, {"Retry-After": "5"}), (429, {}), (206, {}),
                                    (200, {"RateLimit-Remaining": "0"}), (200, {"X-RateLimit-Remaining": "0"}),
                                    (302, {"Location": "https://example.net/other"})):
                response.status = status
                response.getheader.side_effect = dict(headers, **{"Content-Length": "3"}).get
                with self.assertRaises(local.Inconclusive):
                    local.download("/path", info)

    def test_only_one_executable(self):
        def archive(*names):
            data = io.BytesIO()
            with tarfile.open(fileobj=data, mode="w:gz") as tar:
                for name in names:
                    member = tarfile.TarInfo(name)
                    member.mode = 0o755
                    member.size = 3
                    if name == "link":
                        member.type = tarfile.SYMTYPE
                        member.linkname = "/etc/passwd"
                    tar.addfile(member, io.BytesIO(b"abc"))
            return data.getvalue()
        self.assertEqual(local.unpack(archive("demo"), "demo"), b"abc")
        for names in (("demo", "extra"), ("../demo",), ("link",)):
            with self.assertRaises(local.Inconclusive):
                local.unpack(archive(*names), "link" if names[0] == "link" else "demo")

    def test_handshake_identity_and_tools(self):
        init = dict(protocolVersion="2025-06-18", capabilities={"tools": {}},
                    serverInfo=dict(name="postman-flow-mcp", version="0.1.8"))
        tool = dict(name="run", inputSchema={"type": "object"})

        def exchange(hello, tools):
            reader = io.BytesIO(b"".join(json.dumps(dict(id=i, jsonrpc="2.0", result=result)).encode()+b"\n"
                                         for i, result in enumerate((hello, dict(tools=tools)), 1)))
            writer = io.BytesIO()
            result = local.handshake(reader, writer, "postman-flow-mcp", "0.1.8")
            self.assertEqual([json.loads(line)["method"] for line in writer.getvalue().splitlines()],
                             ["initialize", "notifications/initialized", "tools/list"])
            return result
        self.assertEqual(exchange(init, [tool])["status"], "verified")
        for hello in (dict(init, protocolVersion="unknown"), dict(init, serverInfo=dict(init["serverInfo"], version="0.1.7")),
                      dict(init, serverInfo=dict(init["serverInfo"], name="other"))):
            with self.assertRaises(local.Inconclusive):
                exchange(hello, [tool])
        for tools in ([], [tool, tool], [dict(tool, inputSchema={"type": "string"})]):
            with self.assertRaises(local.Inconclusive):
                exchange(init, tools)
        for data in (b'{"id":1,"id":1}\n', b"X"*(local.MAX_LINE+1), b'{"jsonrpc":"2.0","id":1,"method":"sampling"}\n'):
            with self.assertRaises(local.Inconclusive):
                local.handshake(io.BytesIO(data), io.BytesIO(), "demo", "1")
