#!/usr/bin/env python3
"""Review registry sweep findings and moderation history."""
import argparse
import ast
from datetime import datetime, timedelta, timezone
import json
import math
import os
import re
import subprocess
import sys
import urllib.error
import urllib.request

PROD = "https://registry.modelcontextprotocol.io"
PROJECTS = {PROD: "mcp-registry-prod",
            "https://staging.registry.modelcontextprotocol.io": "mcp-registry-staging"}
REASONS = {"HIT": "malware", "UNCHECKED": "unchecked", "MISSING": "missing-package",
           "NO_FILES": "pinned_release_has_no_files"}
MARKER = "REGISTRY_MALWARE_SWEEP_"
FIELD = re.compile(r' ([a-z_]+)=("(?:[^"\\]|\\.)*")')
SOURCE = ('resource.type="k8s_container" AND resource.labels.container_name="malware-sweep" '
          'AND resource.labels.namespace_name="default" AND labels."k8s-pod/app"="registry-malware-sweep"')


def finding_from_line(line):
    """The sweep writes fields with Go %q, including escaped quotes and whitespace."""
    marker, _, _ = line.partition(" ")
    reason = REASONS[marker.removeprefix(MARKER)]
    values = {}
    pos = len(marker)
    while pos < len(line):
        match = FIELD.match(line, pos)
        if not match:
            raise ValueError(f"Malformed {marker} field at offset {pos}")
        values[match[1]] = ast.literal_eval(match[2])
        pos = match.end()
    note = values.pop("reason", None)
    if note:
        values["note"] = note
    if "osv" in values:
        values["osv"] = values["osv"].split(",")
    return dict(values, reason=reason)


def read_logs(project, expression, days):
    since = (datetime.now(timezone.utc) - timedelta(days=days)).isoformat()
    query = SOURCE + " AND timestamp >= " + json.dumps(since) + " AND " + expression
    result = subprocess.run(["gcloud", "logging", "read", query,
                             "--project", project,
                             "--format=json", "--order=asc"], check=True, stdout=subprocess.PIPE)
    return json.loads(result.stdout)


def report_findings(record, project, days):
    report = record["jsonPayload"]
    entries = report.get("entries", [])
    if report["truncated"]:
        pod = record["resource"]["labels"]["pod_name"]
        expression = ('resource.labels.pod_name=' + json.dumps(pod)
                      + ' AND textPayload =~ "^REGISTRY_MALWARE_SWEEP_(HIT|MISSING|UNCHECKED|NO_FILES) "')
        # The report can finish just inside the selected window after earlier
        # per-finding lines fell outside it. Read the whole pod's run.
        entries = [finding_from_line(row["textPayload"])
                   for row in read_logs(project, expression, days + 1)]
    if len(entries) != report["to_review"]:
        raise ValueError("Sweep finding count differs from the report for " + record["timestamp"])
    return entries


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def api(url, token, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json"}
    request = urllib.request.Request(url + "/v0.1/admin/" + path, data=data, headers=headers)
    with urllib.request.build_opener(NoRedirect()).open(request, timeout=60) as response:
        payload = response.read()
        return json.loads(payload) if payload else None


def sync(url, token, days):
    project = PROJECTS.get(url)
    if project is None:
        raise ValueError("Log sync requires the hosted production or staging REGISTRY_URL")
    if days is None:
        progress = api(url, token, "sweep-findings?limit=1").get("importedThrough")
        days = 7
        if progress:
            elapsed = datetime.now(timezone.utc) - datetime.fromisoformat(progress.replace("Z", "+00:00"))
            # Re-read an overlapping day for delayed log delivery and concurrent imports.
            days = max(1, math.ceil(elapsed.total_seconds() / 86400) + 1)
    reports = read_logs(project, 'jsonPayload.event="REGISTRY_MALWARE_SWEEP_REPORT"', days)
    if not reports:
        raise ValueError("No sweep reports found in the selected window")
    for record in reports:
        entries = report_findings(record, project, days)
        for start in range(0, max(1, len(entries)), 100):
            api(url, token, "sweep-findings", {"observedAt": record["timestamp"],
                                             "finalBatch": start + 100 >= len(entries),
                                             "findings": entries[start:start + 100]})
        report = record["jsonPayload"]
        if not report["complete"] or report.get("existence_incomplete"):
            print(f'Partial sweep coverage at {record["timestamp"]}', file=sys.stderr)


def pages(url, token, command, all_findings=False, finding_id=None):
    history = command == "history"
    path = "moderation-history" if history else "sweep-findings"
    key = "entries" if history else "findings"
    cursor = "before" if history else "after"
    last = 0
    while True:
        params = f"{cursor}={last}&limit=100"
        if finding_id is not None:
            params += f"&findingId={finding_id}"
        if all_findings:
            params += "&all=true"
        page = api(url, token, path + "?" + params)
        if history and not last:
            print(json.dumps({"versionsTakenDown": page["versionsTakenDown"]}))
        rows = page[key]
        for row in rows:
            print(json.dumps(row))
        if len(rows) < 100:
            return
        last = rows[-1]["id"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    queue = commands.add_parser("queue", help="Import hosted sweep reports and list open findings")
    queue.add_argument("--days", type=int, help="Override the import lookback in days")
    queue.add_argument("--no-sync", action="store_true", help="Only read the shared queue")
    queue.add_argument("--all", action="store_true", help="Include reviewed findings")
    history = commands.add_parser("history", help="Read recorded decisions and count distinct versions taken down")
    history.add_argument("--finding", type=int, help="Show decisions for a particular finding ID")
    decide = commands.add_parser("review", help="Record a decision on the exact revision reviewed")
    decide.add_argument("id", type=int)
    decide.add_argument("revision", type=int)
    decide.add_argument("outcome", choices=("actioned", "dismissed"))
    decide.add_argument("reason")
    remove = commands.add_parser("remove-package", help="Preview removal or apply a reviewed revision")
    remove.add_argument("server")
    remove.add_argument("listing_version")
    remove.add_argument("registry_type", choices=("npm", "pypi"))
    remove.add_argument("identifier")
    remove.add_argument("package_version")
    remove.add_argument("--registry-base-url", default="")
    remove.add_argument("--apply", metavar="REVISION")
    remove.add_argument("--reason")
    args = parser.parse_args()
    url = os.environ.get("REGISTRY_URL", PROD).rstrip("/")
    token = os.environ.get("REGISTRY_TOKEN")
    if not token:
        parser.error("Sign in with tools/admin/auth.sh and export REGISTRY_TOKEN")
    if args.command == "queue":
        if args.days is not None and args.days < 1:
            parser.error("--days must be positive")
        if not args.no_sync:
            sync(url, token, args.days)
        pages(url, token, args.command, args.all)
    elif args.command == "history":
        pages(url, token, args.command, finding_id=args.finding)
    elif args.command == "review":
        api(url, token, f"sweep-findings/{args.id}/review",
            {"revision": args.revision, "outcome": args.outcome, "reason": args.reason})
    else:
        body = {"server": args.server, "version": args.listing_version,
                "package": {"registryType": args.registry_type, "identifier": args.identifier,
                            "registryBaseUrl": args.registry_base_url, "version": args.package_version}}
        if args.apply is not None:
            if not args.apply or not args.reason:
                parser.error("--apply requires the preview revision and --reason")
            body.update(revision=args.apply, reason=args.reason)
        print(json.dumps(api(url, token, "package-removal", body), indent=2))


if __name__ == "__main__":
    try:
        main()
    except urllib.error.HTTPError as error:
        sys.exit(f"HTTP {error.code}: {error.read().decode(errors='replace')}")
    except (OSError, KeyError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(str(error))
