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
