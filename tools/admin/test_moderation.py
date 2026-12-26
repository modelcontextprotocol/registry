import io
import json
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch
from urllib.error import HTTPError

import moderation as mod


def finding(i, first="2026-12-10T01:00:00Z", reviewed=False):
    return {"id": i, "revision": 1, "reviewed": reviewed, "firstSeen": first,
            "evidence": {"server": "com.example/tools", "version": str(i), "registry_type": "npm",
                         "package": "example", "package_version": str(i), "reason": "missing-package"}}


class SweepCommandsTest(unittest.TestCase):
    def test_truncated_website_finding_preserves_advisories_and_revision(self):
        record = {"jsonPayload": {"truncated": True, "to_review": 1},
                  "resource": {"labels": {"pod_name": "demo"}}}
        line = ('REGISTRY_MALWARE_SWEEP_WEBSITE server="com.example/demo" version="1" status="active" '
                'registry_type="pypi" package="demo" package_version="" osv="MAL-2026-1,MAL-2026-2" '
                'website_revision="' + "a" * 64 + '"')
        with patch.object(mod, "read_logs", return_value=[{"textPayload": line}]) as logs:
            entry, = mod.report_findings(record, "project", 1)
        self.assertIn("WEBSITE", logs.call_args.args[1])
        self.assertEqual(entry["reason"], "website-malware")
        self.assertEqual(entry["website_revision"], "a" * 64)
        self.assertEqual(entry["osv"], ["MAL-2026-1", "MAL-2026-2"])
        self.assertEqual(entry["package_version"], "")

    def test_approval_is_explicit_and_never_switches_rules(self):
        cmd = ["cli", "automation-approve", "--run", "15", "42", "43"]
        for extra in [[], ["--apply", "reviewed", "--reason", "verified"]]:
            body = {"runId": 15, "findingIds": [42, 43]}
            if extra:
                body.update(revision="reviewed", reason="verified")
            with patch.object(mod, "api", return_value={"previewOnly": not extra}) as api, \
                 patch("sys.argv", cmd + extra), patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), \
                 redirect_stdout(io.StringIO()) as out:
                mod.main()
                api.assert_called_once_with(mod.PROD, "test", "automation-approval", body)
                self.assertEqual(json.loads(out.getvalue())["previewOnly"], not extra)
        for extra in [["--apply", "abc"], ["--reason", "no preview"], ["42"], ["0"],
                      ["--apply", "", "--reason", "verified"], ["--apply", "abc", "--reason", "  "]]:
            with patch.object(mod, "api") as api, patch("sys.argv", cmd + extra), \
                 patch.dict("os.environ", REGISTRY_TOKEN="test"), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                mod.main()
            api.assert_not_called()

    def test_bundle_preview_is_read_only_and_groups_versions(self):
        issue = dict(server="demo", version="1", registryType="mcpb", identifier="url",
                     reason="missing-release", updatedAt="date", recommendation="review-alternatives")
        check = dict(issue=0, bundleIssues=[0, 1], recommendation="would-remove-reference",
                     reason="MCP verified", hostedProtocols=["2025-11-25"])
        plan = dict(observedAt="now", coverageComplete=True,
                    coverage=dict(omitted=0, issues=[issue, dict(issue, identifier="url2"),
                                  dict(issue, version="2"), dict(issue, version="3", recommendation="wait")]),
                    verification=dict(coverageChecks=[check], policy=dict(maxEdits=0)))
        with patch.object(mod, "api", return_value=plan) as api, patch("sys.argv", ["cli", "bundle-preview"]), \
             patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), redirect_stdout(io.StringIO()) as out:
            mod.main()
            api.assert_called_once_with(mod.PROD, "test", "sweep-preview")
        result = json.loads(out.getvalue())
        self.assertTrue(result["previewOnly"])
        self.assertEqual(result["counts"], {"would-remove-reference": 1, "review": 1, "wait": 1})
        self.assertEqual(result["versions"][0]["checkedIssues"], [0, 1])
        self.assertEqual([r["url"] for r in result["versions"][0]["remove"]], ["url", "url2"])
        self.assertEqual(result["warnings"], ["would-remove-reference exceeds maxEdits"])

    def test_image_preview_links_audit_and_never_applies(self):
        image = dict(server="demo", version="1", registryType="oci", identifier="docker.io/demo/app:1",
                     reason="missing-release", updatedAt="date", recommendation="review-alternatives",
                     imageControl="docker.io/demo/app:2")
        plan = dict(observedAt="date", coverageComplete=True,
                    coverage=dict(omitted=0, issues=[image, dict(image, version="2"), dict(image, version="3")]),
                    verification=dict(coverageChecks=[
                        dict(issue=i, imageIssues=[i], recommendation="would-hold", reason="confirmed")
                        for i in range(3)], policy=dict(maxHolds=20)),
                    coverageUpdates=[dict(issue=0, historyId=42, state="held"), dict(issue=1, historyId=43, state="changed")])
        with patch.object(mod, "api", return_value=plan) as api, patch("sys.argv", ["cli", "image-preview"]), \
             patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), redirect_stdout(io.StringIO()) as out:
            mod.main()
            api.assert_called_once_with(mod.PROD, "test", "sweep-preview")
        result = json.loads(out.getvalue())
        self.assertTrue(result["previewOnly"])
        self.assertEqual(result["counts"], {"resolved": 1, "review": 1, "would-hold": 1})
        self.assertEqual(result["versions"][0]["references"][0]["update"]["historyId"], 42)
        self.assertEqual(result["versions"][2]["references"][0]["control"], image["imageControl"])
        with patch("sys.argv", ["cli", "image-preview", "--apply"]), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            mod.main()

    def test_coverage_reads_only_signed_preview(self):
        with self.assertRaisesRegex(ValueError, "no ecosystem preview"):
            mod.show_coverage({}, False)
        row = dict(total=3, verified=1, skipped=1, inconclusive=1, awaiting=0, confirmed=0,
                   review=0, osvChecked=0, integrityChecked=1, integrityUnknown=0, deferred=1, cacheHits=0)
        plan = {"observedAt": "2026-12-17T19:40:00Z", "coverage": {"ecosystems": {"oci": row},
                "issues": [], "omitted": 0}, "verification": {"runId": 10, "coverageChecks": []}}
        for args in (["coverage"], ["coverage", "--details"]):
            with patch.object(mod, "api", return_value=plan) as api, patch("sys.argv", ["cli"] + args), \
                 patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), redirect_stdout(io.StringIO()) as out:
                mod.main()
                api.assert_called_once_with(mod.PROD, "test", "sweep-preview")
                self.assertIn("oci", out.getvalue())
                if "--details" in args:
                    self.assertEqual(json.loads(out.getvalue())["ecosystems"]["oci"], row)
                else:
                    self.assertIn("Deferred artifact checks 1", out.getvalue())

    def test_summary_separates_latest_report_from_backlog(self):
        rows = [finding(1, first="2026-12-11T00:00:00Z"), finding(2), finding(3), finding(4, reviewed=True), finding(5)]
        record = {"timestamp": "2026-12-11T00:00:00.123456789Z",
                  "jsonPayload": {"complete": True, "existence_incomplete": True, "existence_unknown": 3,
                                  "versions": 18, "packages": 20, "to_review": 4}}
        reviews = [{"action": "review", "findingId": 2, "at": "2026-12-10T12:00:00Z"}]
        with patch.object(mod, "sync", return_value=(record, [r["evidence"] for r in rows[:4]])), \
             patch.object(mod, "read_pages", side_effect=[[{"findings": rows[:3]}, {"findings": rows[3:]}],
                                                          [{"entries": reviews}]]):
            out = mod.sweep_summary(mod.PROD, "token")
        self.assertEqual(out["latestFindings"], {"new": 1, "reopened": 1, "stillOpen": 1, "alreadyHandled": 1})
        self.assertEqual(out["openFindings"], {"new": 1, "reopened": 1, "stillOpen": 2})
        self.assertEqual(out["totalOpen"], 4)
        self.assertTrue(out["sweepSinceLastReview"])
        self.assertFalse(out["coverageComplete"])

    def test_preview_and_apply_only_the_saved_set(self):
        seen = []
        def api(url, token, path, body):
            i = int(path.split("/")[1])
            seen.append((i, "apply" in body))
            if i == 3:
                raise HTTPError(path, 503, "lookup failed", {}, None)
            if i == 4 or (i == 5 and "apply" in body):
                raise HTTPError(path, 409, "changed", {}, None)
            return {"id": i, "revision": 1, "reason": "" if i == 2 else "Listing is gone.",
                    "evidence": finding(i)["evidence"], "$schema": "response metadata"}
        with TemporaryDirectory() as d, redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()), \
             patch.object(mod, "api", side_effect=api), \
             patch.object(mod, "read_pages", return_value=[{"findings": [finding(i) for i in range(1, 6)]}]) as reads:
            file = Path(d) / "preview.json"
            mod.preview_dismissals(mod.PROD, "token", file)
            plan = json.loads(file.read_text())
            self.assertEqual([x["id"] for x in plan["findings"]], [1, 5])
            self.assertEqual([x["id"] for x in plan["skipped"]], [2, 3, 4])
            self.assertFalse(any(apply for _, apply in seen))
            seen.clear()
            with self.assertRaises(ValueError):
                mod.apply_dismissals("https://staging.example", "token", file)
            self.assertFalse(seen)
            with self.assertRaisesRegex(ValueError, "Some saved findings"):
                mod.apply_dismissals(mod.PROD, "token", file)
            self.assertCountEqual(seen, [(1, True), (5, True)])
            reads.assert_called_once()
            plan["findings"].append(plan["findings"][0])
            file.write_text(json.dumps(plan))
            seen.clear()
            with self.assertRaises(ValueError):
                mod.apply_dismissals(mod.PROD, "token", file)
            self.assertFalse(seen)

    def test_switch_preview_is_read_only(self):
        current = {"revision": 4, "rules": {"broken": False, "pause": True}}
        output = io.StringIO()
        with patch.dict(mod.os.environ, REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), \
                patch.object(mod, "api", return_value=current) as api, \
                patch("sys.argv", ["moderation", "automation-rule", "broken", "on"]), redirect_stdout(output):
            mod.main()
        api.assert_called_once_with(mod.PROD, "test", "automation-policy")
        self.assertEqual(json.loads(output.getvalue())["proposed"], {"broken": True, "pause": True})

    def test_switch_change_requires_revision_and_reason(self):
        args = ["moderation", "automation-rule", "pause", "on", "--apply-revision", "9"]
        with patch.dict(mod.os.environ, REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), \
                patch.object(mod, "api", return_value={}) as api, redirect_stdout(io.StringIO()):
            with patch("sys.argv", args), redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                mod.main()
            api.assert_not_called()
            with patch("sys.argv", args + ["--reason", "emergency"]):
                mod.main()
        api.assert_called_once_with(mod.PROD, "test", "automation-policy",
                                    {"revision": 9, "rule": "pause", "enabled": True, "reason": "emergency"})
