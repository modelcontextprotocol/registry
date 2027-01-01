from pathlib import Path
import runpy
import unittest
from unittest.mock import Mock

configure = runpy.run_path(str(Path(__file__).with_name("configure-grafana-uptime.py")))["configure"]


def channel(environment):
    return {"name": f"projects/mcp-registry-{environment}/notificationChannels/1",
            "type": "email", "enabled": True,
            "displayName": "Registry backup alerts" if environment == "prod" else "Registry staging restore alerts"}


class GrafanaUptimeTests(unittest.TestCase):
    def test_preview_reads_only_and_checks_public_health(self):
        for env in ("staging", "prod"):
            with self.subTest(env=env):
                request = Mock(side_effect=[{"nextPageToken": "a+b"}, {"notificationChannels": [channel(env)]}, {}, {}])
                preview = configure(request, env)
                self.assertEqual(len(request.call_args_list), 4)
                for call in request.call_args_list:
                    self.assertEqual(len(call.args), 1)
                    self.assertTrue(call.args[0].startswith(f"projects/mcp-registry-{env}/"))
                self.assertIn("pageToken=a%2Bb", request.call_args_list[1].args[0])
                check = preview["check"]
                self.assertEqual(check["monitoredResource"]["labels"]["host"], f"grafana.{env}.registry.modelcontextprotocol.io")
                self.assertEqual((check["period"], check["timeout"]), ("60s", "10s"))
                self.assertEqual(len(set(check["selectedRegions"])), 3)
                self.assertEqual(check["httpCheck"], {
                    "path": "/api/health", "requestMethod": "GET", "port": 443, "useSsl": True,
                    "validateSsl": True, "acceptedResponseStatusCodes": [{"statusValue": 200}]})
                self.assertEqual(check["contentMatchers"], [{
                    "content": "ok", "matcher": "MATCHES_JSON_PATH",
                    "jsonPathMatcher": {"jsonPath": "$.database", "jsonMatcher": "EXACT_MATCH"}}])
                policy = preview["policy"]
                self.assertEqual(policy["notificationChannels"], [channel(env)["name"]])
                threshold = policy["conditions"][0]["conditionThreshold"]
                self.assertEqual(threshold["aggregations"], [{"alignmentPeriod": "120s",
                    "perSeriesAligner": "ALIGN_NEXT_OLDER", "crossSeriesReducer": "REDUCE_COUNT_FALSE"}])
                self.assertEqual((threshold["comparison"], threshold["thresholdValue"], threshold["duration"]),
                                 ("COMPARISON_GT", 1, "120s"))

    def test_create_and_update_use_server_assigned_ids(self):
        base = "projects/mcp-registry-prod/"
        db = {"notificationChannels": [channel("prod")], "uptimeCheckConfigs": [], "alertPolicies": []}
        writes = []

        def request(path, method="GET", body=None):
            if method == "GET":
                return db
            collection = path.split("/")[2]
            writes.append((method, path))
            if method == "POST":
                body["name"] = path + "/id-1"
                if collection == "alertPolicies":
                    body["conditions"][0]["name"] = body["name"] + "/conditions/abc"
            db[collection] = [body]
            return body

        for method, suffix in (("POST", ""), ("PATCH", "/id-1")):
            result = configure(request, "prod", apply=True)
            self.assertEqual(writes[-2:], [(method, base + key + suffix) for key in ("uptimeCheckConfigs", "alertPolicies")])
            condition = result["policy"]["conditions"][0]
            self.assertIn('metric.label.check_id="id-1"', condition["conditionThreshold"]["filter"])
            self.assertTrue(condition["name"].endswith("/conditions/abc"))

    def test_unusable_or_ambiguous_destinations_block_writes(self):
        email = channel("prod")
        for channels in ([], [email, email], [dict(email, enabled=False)], [dict(email, verificationStatus="UNVERIFIED")]):
            request = Mock(return_value={"notificationChannels": channels})
            with self.assertRaises(RuntimeError):
                configure(request, "prod", apply=True)
            self.assertEqual(request.call_count, 1)

    def test_existing_unmanaged_alert_blocks_check_creation(self):
        unmanaged = {"displayName": "Registry Grafana unavailable (grafana.prod.registry.modelcontextprotocol.io)"}
        request = Mock(side_effect=[{"notificationChannels": [channel("prod")]}, {}, {"alertPolicies": [unmanaged]}])
        with self.assertRaisesRegex(RuntimeError, "Unmanaged"):
            configure(request, "prod", apply=True)
        self.assertEqual(request.call_count, 3)
