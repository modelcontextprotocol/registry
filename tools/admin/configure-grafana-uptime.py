#!/usr/bin/env python3
"""Preview the external Grafana check and email alert. Use --apply to write them."""
import argparse
import json
import subprocess
import urllib.parse
import urllib.request

API = "https://monitoring.googleapis.com/v3/"
CHANNELS = {"staging": "Registry staging restore alerts", "prod": "Registry backup alerts"}
OWNER = "registry-grafana-uptime"


def uptime_check(project, host):
    return {
        "displayName": f"Registry Grafana health ({host})",
        "userLabels": {"managed_by": OWNER},
        "monitoredResource": {"type": "uptime_url", "labels": {"project_id": project, "host": host}},
        "checkerType": "STATIC_IP_CHECKERS",
        "selectedRegions": ["USA_IOWA", "EUROPE", "ASIA_PACIFIC"],
        "period": "60s", "timeout": "10s", "logCheckFailures": True,
        "httpCheck": {
            "requestMethod": "GET", "path": "/api/health", "port": 443,
            "useSsl": True, "validateSsl": True,
            "acceptedResponseStatusCodes": [{"statusValue": 200}],
        },
        "contentMatchers": [{
            "matcher": "MATCHES_JSON_PATH", "content": "ok",
            "jsonPathMatcher": {"jsonPath": "$.database", "jsonMatcher": "EXACT_MATCH"},
        }],
    }


def alert_policy(host, display_name, check_id, channel):
    return {
        "displayName": display_name,
        "userLabels": {"managed_by": OWNER},
        "enabled": True, "severity": "ERROR", "combiner": "OR",
        "notificationChannels": [channel],
        "documentation": {
            "mimeType": "text/markdown",
            "content": f"Check https://{host}/api/health and /login externally. Inspect Cloud Monitoring "
                       "uptime failures, DNS, TLS, gateway endpoints, Grafana pods and database connectivity.",
        },
        "conditions": [{
            "displayName": "At least two locations failing for two minutes",
            "conditionThreshold": {
                "filter": 'resource.type="uptime_url" AND metric.type="monitoring.googleapis.com/uptime_check/check_passed" '
                          f'AND metric.label.check_id="{check_id}"',
                # Count the latest failed location results, not repeated failures at one location.
                "aggregations": [{"alignmentPeriod": "120s", "perSeriesAligner": "ALIGN_NEXT_OLDER",
                                  "crossSeriesReducer": "REDUCE_COUNT_FALSE"}],
                "comparison": "COMPARISON_GT", "thresholdValue": 1, "duration": "120s",
                "trigger": {"count": 1},
            },
        }],
    }


def listing(request, base, collection):
    url = base + collection
    while True:
        page = request(url)
        yield from page.get(collection, [])
        if not page.get("nextPageToken"):
            return
        url = base + collection + "?" + urllib.parse.urlencode({"pageToken": page["nextPageToken"]})


def managed(items, display_name):
    matches = []
    for item in items:
        if item.get("userLabels", {}).get("managed_by") == OWNER:
            matches.append(item)
        elif item.get("displayName") == display_name:
            raise RuntimeError(f"Unmanaged resource already named {display_name}")
    if len(matches) > 1:
        raise RuntimeError(f"Multiple managed resources for {display_name}")
    return matches[0] if matches else None


def configure(request, environment, apply=False):
    project = "mcp-registry-" + environment
    host = f"grafana.{environment}.registry.modelcontextprotocol.io"
    base = f"projects/{project}/"
    channels = [c for c in listing(request, base, "notificationChannels")
                if c["type"] == "email" and c.get("displayName") == CHANNELS[environment]]
    if len(channels) != 1 or not channels[0].get("enabled", True) or channels[0].get("verificationStatus") == "UNVERIFIED":
        raise RuntimeError(f"Expected one usable email channel named {CHANNELS[environment]}")
    channel = channels[0]["name"]

    # Resolve both identities before the first write. Never adopt by display name.
    check = uptime_check(project, host)
    old_check = managed(listing(request, base, "uptimeCheckConfigs"), check["displayName"])
    policy_name = f"Registry Grafana unavailable ({host})"
    old_policy = managed(listing(request, base, "alertPolicies"), policy_name)

    def save(collection, previous, body):
        if previous:
            body["name"] = previous["name"]
        if not apply:
            return body
        if previous:
            return request(previous["name"], "PATCH", body)
        return request(base + collection, "POST", body)

    check = save("uptimeCheckConfigs", old_check, check)
    check_id = check["name"].split("/")[-1] if apply or old_check else "assigned-on-create"
    policy = alert_policy(host, policy_name, check_id, channel)
    # Keep the existing condition identity on policy updates.
    if old_policy and len(old_policy.get("conditions", [])) == 1:
        policy["conditions"][0]["name"] = old_policy["conditions"][0]["name"]
    policy = save("alertPolicies", old_policy, policy)
    return {"check": check, "policy": policy}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("environment", choices=CHANNELS)
    parser.add_argument("--apply", action="store_true")
    args = parser.parse_args()
    token = subprocess.check_output(["gcloud", "auth", "print-access-token"], text=True, timeout=30).strip()

    def request(path, method="GET", body=None):
        req = urllib.request.Request(API + path, method=method,
                                     headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"},
                                     data=None if body is None else json.dumps(body).encode())
        with urllib.request.urlopen(req, timeout=45) as response:
            return json.load(response)

    result = configure(request, args.environment, args.apply)
    if args.apply:
        print(result["check"]["name"], result["policy"]["name"], sep="\n")
    else:
        print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
