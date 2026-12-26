import datetime as dt
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import verify_preview as check


class PreviewVerification(unittest.TestCase):
    def setUp(self):
        self.now = dt.datetime.now(dt.timezone.utc).isoformat()
        self.args = SimpleNamespace(max_holds=20, max_edits=100, pause=False, manual=[])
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

    def test_missing_release_rechecks_project_and_pin(self):
        self.evidence["reason"] = "missing-release"
        project = {"name": "demo", "versions": {"2.0.0": {"version": "2.0.0", "dist": {"tarball": "https://example.org/a"}}}}
        for status, action in [(404, check.HOLD), (200, check.REVIEW), (429, check.REVIEW)]:
            with patch.object(check, "public_json", side_effect=[(200, project), (status, {}), (200, self.current)]):
                self.assertEqual(self.run_plan()["counts"], {action: 1})
        with patch.object(check, "public_json", return_value=(404, {})):
            self.assertEqual(self.run_plan()["counts"], {check.REVIEW: 1})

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

    def test_website_blocks_old_hold_without_contacting_page(self):
        self.server["websiteUrl"] = "https://example.com/setup"
        with patch.object(check, "public_json", side_effect=[(404, {}), (404, {}), (200, self.current)]) as get:
            result = self.run_plan()
        self.assertEqual(result["counts"], {check.REVIEW: 1})
        self.assertEqual(get.call_count, 3)

    def test_removal_preview_requires_matching_signed_handshake(self):
        self.row["recommendation"] = check.EDIT
        remote = {"type": "streamable-http", "url": "https://example.com/mcp"}
        self.server["remotes"] = [remote]
        official = self.current["_meta"]["io.modelcontextprotocol.registry/official"]
        official["updatedAt"] = "2026-01-01T00:00:00.123400+00:00"
        key = "8e3d8cb25900473efd98efeaf745a10d78c4c0b5142089f12275ce80ca501f49"
        for result, action in [({}, check.REVIEW), ({"status": 200}, check.REVIEW),
                               ({"status": 401}, check.REVIEW), ({"status": 200, "protocol": "bad"}, check.REVIEW),
                               ({"status": 200, "protocol": "2025-11-25"}, check.EDIT)]:
            self.plan["hosted"] = {key: result}
            with patch.object(check, "public_json", side_effect=[(404, {}), (404, {}), (200, self.current)]), \
                 patch.object(check, "api", return_value={"revision": "abc", "remaining":
                              {"remotes": self.server["remotes"]}}) as api:
                self.assertEqual(self.run_plan()["counts"], {action: 1})
                self.assertEqual(api.call_args.args[2], "package-removal")
                self.assertEqual(set(api.call_args.args[3]), {"server", "version", "package"})
        changed = dict(remote, url=remote["url"] + "/other")
        self.assertEqual((0, ""), check.hosted_result(self.plan["hosted"], self.server, official["updatedAt"], 0, changed))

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
