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

    def test_endpoint_watch_requires_a_reviewed_revision(self):
        cmd = ["cli", "endpoint-preview", "org.example/tools", "1.0", "--remote-index", "0",
               "--incident", "2048", "--reason", "verified"]
        for extra in [[], ["--watch", "reviewed"]]:
            body = {"server": "org.example/tools", "version": "1.0", "remoteIndex": 0,
                    "incident": 2048, "days": 90, "reason": "verified"}
            if extra:
                body.update(revision="reviewed")
            with patch.object(mod, "api", return_value={"previewOnly": True}) as api, \
                 patch("sys.argv", cmd + extra), patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), \
                 redirect_stdout(io.StringIO()) as out:
                mod.main()
                api.assert_called_once_with(mod.PROD, "test", "endpoint-preview", body)
                self.assertTrue(json.loads(out.getvalue())["previewOnly"])

    def test_endpoint_mode_requires_explicit_apply(self):
        for mode, extra in [("enforce", []), ("enforce", ["--apply", "reviewed"]), ("preview", ["--apply", "reset"])]:
            cmd = ["cli", "endpoint-mode", "42", mode, "--reason", "confirmed"] + extra
            body = {"watchId": 42, "enforce": mode == "enforce", "reason": "confirmed"}
            if extra:
                body.update(revision=extra[1])
            with patch.object(mod, "api", return_value={}) as api, \
                 patch("sys.argv", cmd), patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), \
                 redirect_stdout(io.StringIO()):
                mod.main()
                api.assert_called_once_with(mod.PROD, "test", "endpoint-mode", body)

    def test_protected_report_excludes_raw_evidence(self):
        proof = {"evidence": {"discovery": "d" * 64, "token": "private-fixture",
                              "issuer": "https://issuer.example.com/", "publisher": "not-a-boolean"}}
        plan = {"decisions": [dict(finding(1), oauthPreview=proof)],
                "verification": {"decisions": [{"id": 1, "reason": "internal reason"}]}}
        with patch.object(mod, "api", return_value=plan), \
             patch("sys.argv", ["cli", "oauth-preview"]), \
             patch.dict("os.environ", REGISTRY_TOKEN="registry-fixture", REGISTRY_URL=mod.PROD), \
             redirect_stdout(io.StringIO()) as out:
            mod.main()
        for value in ("d" * 64, "private-fixture", "registry-fixture", "issuer.example.com",
                      "internal reason", "not-a-boolean"):
            self.assertNotIn(value, out.getvalue())
        self.assertEqual(json.loads(out.getvalue())["decisions"][0]["checks"],
                         dict(discovery=True, publisher=False, authenticated=False,
                              continuity=False, repeated=False))

    def test_oauth_preview_requires_all_signals_and_never_applies(self):
        evidence = {"discovery": "a" * 64, "publisher": True, "continuity": True, "authenticated": True}
        row = dict(finding(1), observed=True, recommendation="would-remove-reference",
                   oauthPreview={"repeated": True, "evidence": evidence})
        check = {"id": 1, "revision": 1, "server": "com.example/tools", "version": "1", "hostedStatus": [401], "recommendation": "review",
                 "listingUpdatedAt": "before", "removalRevision": "b" * 64}
        issue = dict(server="com.example/tools", version="1", registryType="npm", identifier="example",
                     pin="1", reason="missing-package", updatedAt="before", recommendation="review-alternatives")
        plan = {"observedAt": "now", "coverageComplete": True, "decisions": [row],
                "coverage": {"issues": [dict(issue, pin="2"), issue]},
                "verification": {"observedAt": "now", "runId": 10, "decisions": [check]}}
        with patch.object(mod, "api", return_value=plan) as api, \
             patch("sys.argv", ["cli", "oauth-preview"]), \
             patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), \
             redirect_stdout(io.StringIO()) as out:
            mod.main()
            api.assert_called_once_with(mod.PROD, "test", "sweep-preview")
            report = json.loads(out.getvalue())
            self.assertTrue(report["previewOnly"])
            self.assertEqual(report["decisions"][0]["recommendation"], "would-remove-reference")
        for obj, key, value in [(evidence, k, False) for k in evidence] + [
                (row["oauthPreview"], "repeated", False), (plan, "coverageComplete", False),
                (check, "revision", 2), (check, "hostedStatus", [429]), (check, "version", "2"),
                (check, "server", "other"), (plan, "observedAt", "stale"),
                (plan, "safety", {"blocked": {"npm": "throttled or quota exhausted"}}),
                (plan, "existenceUnknown", 1), (plan["coverage"], "omitted", 1),
                (plan["coverage"], "issues", []), (plan["coverage"], "issues", [issue, issue]),
                (issue, "recommendation", "wait"), (issue, "updatedAt", "after"),
                (issue, "identifier", "another"), (issue, "onlyOption", True),
                (row, "requiresApproval", True), (check, "removalRevision", None)]:
            with patch.dict(obj, {key: value}):
                self.assertEqual(mod.protected_alternative_report(plan)["decisions"][0]["recommendation"], "review", key)
        for state, expected in [("changed", "review"), ("held", "resolved"), ("reference-removed", "resolved")]:
            with patch.dict(plan, coverageUpdates=[{"issue": 1, "state": state}]):
                self.assertEqual(mod.protected_alternative_report(plan)["decisions"][0]["recommendation"], expected)
        with patch.dict(plan, coverageUpdates=[{"issue": 0, "state": "changed"}], safety={"blocked": {"pypi": "timeout"}}):
            self.assertEqual(mod.protected_alternative_report(plan)["decisions"][0]["recommendation"], "would-remove-reference")
        del row["oauthPreview"]
        self.assertEqual(mod.protected_alternative_report(plan)["decisions"][0]["recommendation"], "review")

    def test_repository_preview_filters_observed(self):
        follow = {"migrations": [{"recommendation": "would-deprecate"}],
                  "escalations": [{"reason": "owner-changed"}], "notices": []}
        plan = {"observedAt": "now", "repositoryFollowUp": follow, "repositories": {"checks": [
            {"recommendation": "review"}, {"recommendation": "observed"}]}}
        with patch.object(mod, "api", return_value=plan) as api, \
             patch("sys.argv", ["cli", "repository-preview"]), \
             patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), \
             redirect_stdout(io.StringIO()) as out:
            mod.main()
            api.assert_called_once_with(mod.PROD, "test", "sweep-preview")
            report = json.loads(out.getvalue())
            self.assertTrue(report["previewOnly"])
            self.assertEqual(report["repositories"]["checks"], [{"recommendation": "review"}])
            self.assertEqual(report["followUp"], follow)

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

    def test_setup_preview_groups_65_reviews_without_approving(self):
        issues, decisions = [], []
        for i in range(65):
            local = i < 44
            proof = dict(source="site", historical=i != 0, page="unpinned",
                         readme="local-app" if local else "unpinned",
                         release="installer" if local else "no-assets")
            issues.append(dict(server="org.one/demo" if local else "org.two/demo",
                               identifier="demo", registryType="npm" if local else "pypi",
                               version=str(i), pin=str(i % 14 if local else i), updatedAt="date",
                               websiteCheck="setup-hints", setup=proof,
                               reason="missing-package" if local else "pinned_release_has_no_files",
                               recommendation="wait" if local else "review-alternatives"))
            decisions.append(dict(setupIssue=i, id=i+1, revision=1, recommendation="review", observed=True))
        plan = dict(observedAt="now", coverageComplete=True, decisions=decisions,
                    coverage=dict(issues=issues), verification=dict(decisions=decisions))
        with patch.object(mod, "api", return_value=plan) as api, patch("sys.argv", ["cli", "setup-preview"]), \
             patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), redirect_stdout(io.StringIO()) as out:
            mod.main()
            api.assert_called_once_with(mod.PROD, "test", "sweep-preview")
        result = json.loads(out.getvalue())
        self.assertTrue(result["previewOnly"])
        self.assertEqual(result["counts"], {"wait": 44, "would-hold": 21})
        self.assertEqual([len(g["versions"]) for g in result["groups"]], [44, 21])
        for issue in issues:
            issue["recommendation"] = "review-alternatives"
        self.assertEqual(mod.setup_preview(plan)["counts"], {"would-remove-reference": 44, "would-hold": 21})
        for guard in (dict(coverageComplete=False), dict(existenceUnknown=1), dict(paused=["stale report"]),
                      dict(verification={}), dict(coverage=dict(issues=issues, omitted=1))):
            self.assertEqual(mod.setup_preview(dict(plan, **guard))["counts"], {"review": 65})
        plan["coverageUpdates"] = [dict(issue=0, state="changed"), dict(issue=44, state="held")]
        self.assertEqual(mod.setup_preview(plan)["counts"],
                         {"review": 1, "resolved": 1, "would-remove-reference": 43, "would-hold": 20})
        self.assertTrue(all(d["recommendation"] == "review" for d in decisions))

    def test_setup_proposals_require_agreeing_evidence(self):
        issue = dict(recommendation="review-alternatives", reason="pinned_release_has_no_files",
                     registryType="pypi", version="1", pin="1", websiteCheck="setup-hints")
        proof = dict(source="site", historical=True, page="unpinned", readme="unpinned", release="no-assets")
        for change in (dict(historical=False), dict(page="exact-pin"), dict(readme="other-pin"),
                       dict(release="other-assets"), dict(release=None), dict(readme="local-app")):
            self.assertEqual(mod.setup_action(issue, dict(proof, **change)), "review")
        for change in (dict(version="2"), dict(onlyOption=True), dict(websiteCheck="unavailable"),
                       dict(recommendation="review"), dict(reason="missing-package")):
            self.assertEqual(mod.setup_action(dict(issue, **change), proof), "review")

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

    def test_bundle_outage_preview_needs_a_current_listing(self):
        issue = dict(server="demo", version="1", registryType="mcpb", identifier="url",
                     reason="missing-release", updatedAt="date", recommendation="review-bundle-outage",
                     bundleEvidence="repository-unavailable")
        plan = dict(observedAt="now", coverageComplete=True, coverage=dict(omitted=0, issues=[issue]))
        self.assertEqual(mod.artifact_preview(plan, "mcpb")["counts"], {"review": 1})
        plan["verification"] = dict(coverageChecks=[dict(issue=0, bundleIssues=[0],
                                                        recommendation="would-hold", reason="Preview only")])
        result = mod.artifact_preview(plan, "mcpb")
        self.assertTrue(result["previewOnly"])
        self.assertEqual(result["counts"], {"would-hold": 1})
        self.assertTrue(result["versions"][0]["outagePreview"])
        self.assertNotIn("actionId", result["versions"][0])
        for incomplete in (dict(coverageComplete=False), dict(paused=["operator pause"]),
                           dict(safety={"blocked": {"github": "rate limited"}})):
            self.assertEqual(mod.artifact_preview({**plan, **incomplete}, "mcpb")["counts"], {"review": 1})
        plan["coverageUpdates"] = [dict(issue=0, state="held", historyId=42)]
        self.assertEqual(mod.artifact_preview(plan, "mcpb")["counts"], {"resolved": 1})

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
        plan["coverage"]["imagesRechecked"] = True
        plan["safety"] = {"blocked": {"docker": "quota exhausted"}}
        plan["verification"]["coverageChecks"][0].update(rule="image-hold", actionId=75)
        plan["verification"]["coverageChecks"][2].update(rule="image-hold", deferred="Manual review requested")
        with patch.object(mod, "api", return_value=plan) as api, patch("sys.argv", ["cli", "image-preview"]), \
             patch.dict("os.environ", REGISTRY_TOKEN="test", REGISTRY_URL=mod.PROD), redirect_stdout(io.StringIO()) as out:
            mod.main()
            api.assert_called_once_with(mod.PROD, "test", "sweep-preview")
        result = json.loads(out.getvalue())
        self.assertTrue(result["previewOnly"])
        self.assertTrue(result["imagesRechecked"])
        self.assertIn("Provider check deferred for docker (quota exhausted)", result["warnings"])
        self.assertEqual(result["applied"], 1)
        self.assertEqual(result["versions"][0]["actionId"], 75)
        self.assertEqual(result["versions"][0]["rule"], "image-hold")
        self.assertEqual(result["versions"][2]["deferred"], "Manual review requested")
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
