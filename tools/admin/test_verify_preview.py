import datetime as dt
from email.message import Message
import io
import json
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import verify_preview as check


class PreviewVerification(unittest.TestCase):
    def setUp(self):
        self.now = dt.datetime.now(dt.timezone.utc).isoformat()
        self.args = SimpleNamespace(handshake_url=[], remote_host=["trusted.example"], max_holds=20, max_edits=100, pause=False, manual=[])
        self.evidence = dict(registry_type="npm", package="demo", package_version="1.0.0",
                             server="com.example/demo", version="1", reason="missing-package")
        self.row = dict(id=1, revision=2, evidence=self.evidence, observed=True,
                        recommendation=check.HOLD, reason="missing")
        self.plan = dict(observedAt=self.now, decisions=[self.row], coverageComplete=True, paused=[])
        self.queue = {1: self.row}
        self.pkg = {"registryType": "npm", "identifier": "demo", "version": "1.0.0"}
        self.server = {"name": "com.example/demo", "version": "1", "packages": [self.pkg]}
        self.current = {"server": self.server, "_meta": {"io.modelcontextprotocol.registry/official":
                        {"status": "active", "updatedAt": self.now}}}

    def run_plan(self):
        return check.rehearse(check.PROD, "token", self.plan, self.queue, self.args)

    def test_expanded_advisory_includes_sibling_releases_and_counts_them_against_limit(self):
        self.row["recommendation"] = "verify-malware"
        self.evidence.update(reason="malware", osv=["MAL-2026-1"])
        advisory = {"id": "MAL-2026-1", "affected": [{"package": {"name": "demo", "ecosystem": "npm"},
                                                      "versions": ["1.0.0", "1.0.1"]}]}
        more = dict(self.server, version="2", packages=[dict(self.pkg, version="1.0.1")])
        clean = dict(self.server, version="3", packages=[dict(self.pkg, version="1.0.2")])
        self.args.max_holds = 1
        with patch.object(check, "public_json", side_effect=[
                (200, advisory), (200, {"servers": [self.current], "metadata": {"nextCursor": "next"}}),
                (200, {"servers": [{"server": more}, {"server": clean}], "metadata": {}})]):
            result = self.run_plan()
        self.assertEqual(result["counts"], {check.HOLD: 1})
        self.assertEqual(result["additionalAffectedVersions"], [("com.example/demo", "2")])
        self.assertTrue(result["needsAttention"])
        self.assertTrue(result["paused"])
        for changed in [dict(advisory, withdrawn=self.now), dict(advisory, affected=[])]:
            with patch.object(check, "public_json", return_value=(200, changed)):
                self.assertEqual(self.run_plan()["counts"], {check.REVIEW: 1})

    def test_only_option_and_ambiguous_evidence(self):
        with patch.object(check, "public_json", side_effect=[(404, {}), (404, {}), (200, self.current)]):
            self.assertEqual(self.run_plan()["counts"], {check.HOLD: 1})
        for result in [(403, {}), (429, {}), (503, {}), (200, {"versions": {"1.0.0": {}}})]:
            with patch.object(check, "public_json", return_value=result):
                self.assertEqual(self.run_plan()["counts"], {check.REVIEW: 1})
        with patch.object(check, "public_json", side_effect=TimeoutError()):
            self.assertTrue(self.run_plan()["needsAttention"])

    def test_removal_preview_requires_preserved_and_reachable_remote(self):
        self.row["recommendation"] = check.EDIT
        self.server["remotes"] = [{"url": "https://trusted.example/mcp"}]
        for status in (200, 401, 405, None):
            with patch.object(check, "public_json", side_effect=[(404, {}), (404, {}), (200, self.current)]), \
                 patch.object(check, "hosted_status", return_value=status), \
                 patch.object(check, "api", return_value={"revision": "abc", "remaining":
                              {"remotes": self.server["remotes"]}}) as api:
                self.assertEqual(self.run_plan()["counts"], {check.EDIT if status == 200 else check.REVIEW: 1})
                self.assertEqual(api.call_args.args[2], "package-removal")
                self.assertEqual(set(api.call_args.args[3]), {"server", "version", "package"})

    def test_never_connect_to_private_or_unapproved_hosts(self):
        with patch.object(check.socket, "getaddrinfo", return_value=[(0, 0, 0, "", ("127.0.0.1", 443))]), \
             patch.object(check.socket, "create_connection") as connect:
            for url in ["https://trusted.example/mcp", "https://other.example/mcp", "http://trusted.example",
                        "https://trusted.example:8080/", "https://user@trusted.example", "https://trusted.example/?token"]:
                self.assertFalse(check.hosted_status(url, ("trusted.example",)))
            connect.assert_not_called()

    def test_recheck_dismissal_without_apply_and_respect_revisions(self):
        self.row["recommendation"] = check.CLOSE
        with patch.object(check, "api", return_value={"evidence": self.evidence, "reason": "gone"}) as api:
            self.assertEqual(self.run_plan()["counts"], {check.CLOSE: 1})
            api.assert_called_once_with(check.PROD, "token", "sweep-findings/1/dismissal", {"revision": 2})
            self.queue[1] = dict(self.row, revision=3)
            self.assertEqual(self.run_plan()["counts"], {check.REVIEW: 1})
            self.queue.clear()
            self.assertEqual(self.run_plan()["counts"], {"handled": 1})
            api.assert_called_once()

    def test_operator_pause_and_unseen_findings(self):
        self.row["recommendation"] = check.WAIT
        self.assertFalse(self.run_plan()["needsAttention"])
        self.args.pause = True
        self.queue[2] = {}
        result = self.run_plan()
        self.assertEqual(result["newOpenIds"], [2])
        self.assertTrue(result["needsAttention"])
        self.assertEqual(result["paused"], ["operator pause"])

    def test_manual_group_does_not_consume_unrelated_budget(self):
        manual = [dict(self.row, id=i+2, requiresApproval=True) for i in range(526)]
        self.plan["decisions"] = manual + [self.row]
        self.queue.update({row["id"]: row for row in manual})
        with patch.object(check, "verify", return_value=(check.HOLD, "confirmed", {})) as verify:
            result = self.run_plan()
        verify.assert_called_once()
        self.assertEqual(result["counts"], {check.REVIEW: 526, check.HOLD: 1})
        self.assertTrue(result["needsAttention"])
        self.assertEqual(result["paused"], [])

    def test_fileless_pin_and_manual_override(self):
        self.evidence.update(registry_type="pypi", reason="pinned_release_has_no_files")
        self.pkg["registryType"] = "pypi"
        for policy, expected in (([], check.HOLD), (["broken"], check.REVIEW)):
            self.args.manual = policy
            with patch.object(check, "public_json", side_effect=[(200, {"releases": {"1.0.0": []}}),
                                                                   (200, {"urls": []}), (200, self.current)]):
                self.assertEqual(self.run_plan()["counts"], {expected: 1})
        with patch.object(check, "public_json", side_effect=[(200, {"releases": {}}), (200, {"urls": ["file"]})]):
            self.assertFalse(check.confirmed_missing(self.evidence))

    def test_incomplete_or_late_snapshot_pauses_even_when_empty(self):
        self.plan["coverageComplete"] = False
        self.plan["observedAt"] = (dt.datetime.now(dt.timezone.utc) - dt.timedelta(days=2)).isoformat()
        self.plan["decisions"] = []
        self.queue = {}
        self.assertCountEqual(self.run_plan()["paused"], ["incomplete coverage", "late sweep"])

    def test_exact_handshake_approval(self):
        url = "https://trusted.example/mcp"
        self.row["recommendation"] = check.EDIT
        self.server["remotes"] = [{"type": "streamable-http", "url": url}]
        self.args.handshake_url = [url]
        for result, action in [((200, "2025-11-25"), check.EDIT), ((401, ""), check.REVIEW), ((0, ""), check.REVIEW)]:
            with patch.object(check, "public_json", side_effect=[(404, {}), (404, {}), (200, self.current)]), \
                 patch.object(check, "hosted_status") as head, \
                 patch.object(check, "handshake_status", return_value=result) as handshake, \
                 patch.object(check, "api", return_value={"revision": "abc", "remaining": {"remotes": self.server["remotes"]}}):
                decision = self.run_plan()["decisions"][0]
                self.assertEqual(action, decision["recommendation"])
                if action == check.EDIT:
                    self.assertEqual(decision["hostedProtocols"], ["2025-11-25"])
                handshake.assert_called_once_with(url, (url,))
                head.assert_not_called()

    def test_handshake_does_not_contact_other_paths_or_private_hosts(self):
        url = "https://trusted.example/mcp"
        with patch.object(check.socket, "getaddrinfo", return_value=[(0, 0, 0, "", ("127.0.0.1", 443))]), \
             patch.object(check, "connect") as connect:
            for endpoint in [url + "?key=x", url + "#fragment", url, "https://user@trusted.example/mcp"]:
                self.assertEqual((0, ""), check.handshake_status(endpoint, (endpoint,)))
            self.assertEqual((0, ""), check.handshake_status(url + "/other", (url,)))
            connect.assert_not_called()

    def test_session_and_streamed_tool_list(self):
        url = "https://stream.example/mcp"
        init = {"protocolVersion": "2025-06-18", "capabilities": {"tools": {}},
                "serverInfo": {"name": "example", "version": "1"}}
        tools = [{"name": "example", "inputSchema": {"type": "object"}}]
        responses = [
            (200, "application/json", json.dumps({"jsonrpc": "2.0", "id": 1, "result": init})),
            (202, "", ""),
            (200, "text/event-stream", "data:\n\n: ping\n\ndata: " +
             json.dumps({"jsonrpc": "2.0", "id": 2, "result": {"tools": tools}}) + "\n\n"),
        ]
        clients = []
        for status, media, body in responses:
            response = io.BytesIO(body.encode())
            response.headers = Message()
            response.getheader = response.headers.get
            response.headers["Content-Type"] = media
            response.status = status
            if not clients:
                response.headers["Mcp-Session-Id"] = "test-session"
            client = Mock()
            client.getresponse.return_value = response
            clients.append(client)
        with patch.object(check, "public_target", return_value=(check.urllib.parse.urlsplit(url), "192.0.2.1")), \
             patch.object(check, "connect", side_effect=clients):
            self.assertEqual((200, "2025-06-18"), check.handshake_status(url, (url,)))
        for client, method in zip(clients, ["initialize", "notifications/initialized", "tools/list"]):
            call = client.request.call_args
            self.assertEqual(call.args, ("POST", "/mcp"))
            self.assertEqual(json.loads(call.kwargs["body"])["method"], method)
            self.assertNotIn("Authorization", call.kwargs["headers"])
            if method != "initialize":
                self.assertEqual(call.kwargs["headers"]["Mcp-Session-Id"], "test-session")
                self.assertEqual(call.kwargs["headers"]["MCP-Protocol-Version"], "2025-06-18")
