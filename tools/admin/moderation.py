#!/usr/bin/env python3
"""Review registry sweep findings and moderation history."""
import argparse
import ast
import hashlib
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
import json
import math
import os
from pathlib import Path
import re
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request

PROD = "https://registry.modelcontextprotocol.io"
PROJECTS = {PROD: "mcp-registry-prod",
            "https://staging.registry.modelcontextprotocol.io": "mcp-registry-staging"}
REASONS = {"HIT": "malware", "WEBSITE": "website-malware", "UNCHECKED": "unchecked", "MISSING": "missing-package",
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
                      + ' AND textPayload =~ "^REGISTRY_MALWARE_SWEEP_(HIT|WEBSITE|MISSING|UNCHECKED|NO_FILES) "')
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


def sync(url, token, days, *, reuse_checkpoint=False):
    project = PROJECTS.get(url)
    if project is None:
        raise ValueError("Log sync requires the hosted production or staging REGISTRY_URL")
    progress = None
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
    if reuse_checkpoint and progress and timestamp(progress) == timestamp(reports[-1]["timestamp"]):
        return reports[-1], report_findings(reports[-1], project, days)
    for record in reports:
        entries = report_findings(record, project, days)
        for start in range(0, max(1, len(entries)), 100):
            api(url, token, "sweep-findings", {"observedAt": record["timestamp"],
                                             "finalBatch": start + 100 >= len(entries),
                                             "findings": entries[start:start + 100]})
        report = record["jsonPayload"]
        if not report["complete"] or report.get("existence_incomplete"):
            print(f'Partial sweep coverage at {record["timestamp"]}', file=sys.stderr)
    return reports[-1], entries


def read_pages(url, token, command, all_findings=False, finding_id=None):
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
        yield page
        rows = page[key]
        if len(rows) < 100:
            return
        last = rows[-1]["id"]


def pages(url, token, command, all_findings=False, finding_id=None):
    for index, page in enumerate(read_pages(url, token, command, all_findings, finding_id)):
        if command == "history" and index == 0:
            print(json.dumps({"versionsTakenDown": page["versionsTakenDown"]}))
        for row in page["entries" if command == "history" else "findings"]:
            print(json.dumps(row))


def finding_key(evidence):
    return tuple(evidence[k] for k in ("server", "version", "reason", "registry_type", "package", "package_version"))


def timestamp(value):
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def sweep_summary(url, token):
    latest, entries = sync(url, token, None, reuse_checkpoint=True)
    findings = {finding_key(row["evidence"]): row for page in read_pages(url, token, "queue", True)
                for row in page["findings"]}
    reviewed_ids = set()
    last_review = None
    for page in read_pages(url, token, "history"):
        for review in page["entries"]:
            if review["action"] == "review":
                reviewed_ids.add(review["findingId"])
                at = timestamp(review["at"])
                if last_review is None or at > last_review:
                    last_review = at
    counts = dict(new=0, reopened=0, stillOpen=0, alreadyHandled=0)
    open_counts = dict(new=0, reopened=0, stillOpen=0)
    latest_keys = {finding_key(entry) for entry in entries}
    if not latest_keys.issubset(findings):
        raise ValueError("Latest sweep is missing findings from the shared queue; run queue to sync again")
    for key, row in findings.items():
        if row["reviewed"]:
            state = "alreadyHandled"
        elif row["id"] in reviewed_ids:
            state = "reopened"
        elif last_review is None or timestamp(row["firstSeen"]) > last_review:
            state = "new"
        else:
            state = "stillOpen"
        if key in latest_keys:
            counts[state] += 1
        if not row["reviewed"]:
            open_counts[state] += 1
    report = latest["jsonPayload"]
    return {"registry": url, "latestSweepAt": latest["timestamp"],
            "lastReviewAt": last_review.isoformat() if last_review else None,
            "sweepSinceLastReview": timestamp(latest["timestamp"]) > last_review if last_review else None,
            "coverageComplete": report["complete"] and not report["existence_incomplete"],
            "existenceUnknown": report["existence_unknown"], "versionsScanned": report["versions"],
            "packagesScanned": report["packages"], "reportedFindings": report["to_review"],
            "latestFindings": counts, "openFindings": open_counts, "totalOpen": sum(open_counts.values())}


def dismissal_request(url, token, row, apply=False):
    body = {"revision": row["revision"]}
    if apply:
        body["apply"] = row
    try:
        result = api(url, token, f"sweep-findings/{row['id']}/dismissal", body)
    except urllib.error.HTTPError as error:
        if error.code == 409:
            return {"id": row["id"], "status": "changed or already reviewed"}
        if not apply and (error.code == 429 or error.code >= 500):
            return {"id": row["id"], "status": f"lookup failed (HTTP {error.code})"}
        raise
    except OSError as error:
        if apply:
            raise
        return {"id": row["id"], "status": "lookup failed", "error": str(error)}
    if not result["reason"]:
        return {"id": row["id"], "status": "still needs review"}
    return {key: result[key] for key in ("id", "revision", "reason", "evidence")}


def preview_dismissals(url, token, filename):
    candidates = []
    skipped = []
    rows = (row for page in read_pages(url, token, "queue") for row in page["findings"])
    with ThreadPoolExecutor(max_workers=6) as pool:
        for result in pool.map(lambda row: dismissal_request(url, token, row), rows):
            if "status" in result:
                skipped.append(result)
            else:
                candidates.append(result)
    plan = {"format": 1, "registry": url, "findings": candidates, "skipped": skipped}
    rendered = json.dumps(plan, indent=2)
    with open(filename, "x", encoding="utf-8", opener=lambda path, flags: os.open(path, flags, 0o600)) as output:
        print(rendered, file=output)
    print(rendered)
    print(f"Preview saved to {filename}: {len(candidates)} eligible, {len(skipped)} skipped.", file=sys.stderr)


def apply_dismissals(url, token, filename):
    plan = json.loads(filename.read_text(encoding="utf-8"))
    if not isinstance(plan, dict) or plan.get("format") != 1 or plan.get("registry") != url:
        raise ValueError("Expected a dismissal preview for the selected registry")
    rows = plan.get("findings")
    if not isinstance(rows, list):
        raise ValueError("Invalid dismissal preview: missing findings")
    ids = set()
    for row in rows:
        if (not isinstance(row, dict) or set(row) != {"id", "revision", "reason", "evidence"}
                or type(row["id"]) is not int or row["id"] < 1 or row["id"] in ids
                or type(row["revision"]) is not int or row["revision"] < 1
                or not isinstance(row["reason"], str) or not row["reason"] or not isinstance(row["evidence"], dict)):
            raise ValueError("Invalid or duplicate finding in dismissal preview")
        ids.add(row["id"])

    def apply_one(row):
        try:
            result = dismissal_request(url, token, row, apply=True)
            return {"id": row["id"], "status": result.get("status", "dismissed")}
        except (OSError, ValueError, KeyError) as error:
            return {"id": row["id"], "status": "error", "error": str(error)}

    with ThreadPoolExecutor(max_workers=6) as pool:
        results = list(pool.map(apply_one, rows))
    print(json.dumps(results, indent=2))
    if any(row["status"] != "dismissed" for row in results):
        raise ValueError("Some saved findings could not be dismissed. See the per-finding results.")



def current_local_target(url, token, decision, issue):
    """Check that the exact finding and the public listing are still current."""
    rows = api(url, token, f"sweep-findings?limit=1&after={decision['id'] - 1}").get("findings", [])
    if not rows or rows[0]["id"] != decision["id"] or rows[0]["revision"] != decision["revision"] or rows[0].get("reviewed"):
        return False
    evidence = rows[0]["evidence"]
    if evidence != decision.get("evidence") or finding_key(evidence) != (
            issue["server"], issue["version"], "missing-package", "npm", issue["identifier"], issue["pin"]):
        return False
    endpoint = "/v0.1/servers/{}/versions/{}".format(
        urllib.parse.quote(issue["server"], safe=""), urllib.parse.quote(issue["version"], safe=""))
    request = urllib.request.Request(url + endpoint, headers={"Cache-Control": "no-cache"})
    with urllib.request.build_opener(NoRedirect()).open(request, timeout=6) as response:
        entry = json.load(response)
    server = entry["server"]
    meta = entry["_meta"]["io.modelcontextprotocol.registry/official"]
    packages = server.get("packages") or []
    website = server.get("websiteUrl", "")
    return (server["name"] == issue["server"] and server["version"] == issue["version"]
            and meta["status"] == "active" and timestamp(meta["updatedAt"]) == timestamp(issue["updatedAt"])
            and server["repository"]["url"].rstrip("/") == "https://github.com/" + issue["setup"]["cli"]["repository"]
            and hashlib.sha256(("setup-site\x00" + website).encode()).hexdigest() == issue["setup"]["source"]
            and not server.get("remotes") and len(packages) == 1
            and packages[0]["identifier"] == issue["identifier"] and packages[0]["version"] == issue["pin"]
            and packages[0]["registryType"] == "npm"
            and packages[0].get("registryBaseUrl", "") in ("", "https://registry.npmjs.org"))


def probe_local(url, token, decision, issue):
    if url not in PROJECTS:
        return {"status": "unsupported-registry"}
    try:
        if not current_local_target(url, token, decision, issue):
            return {"status": "changed"}
        # A separate interpreter receives no token, environment or open admin connections.
        worker = Path(__file__).with_name("local_mcp_preview.py").resolve()
        result = subprocess.run([sys.executable, "-I", "-S", str(worker)], input=json.dumps(issue),
                                env={"PATH": "/usr/bin:/bin"}, cwd="/", capture_output=True,
                                text=True, timeout=32, check=True)
        proof = json.loads(result.stdout)
        if proof["status"] == "verified" and not current_local_target(url, token, decision, issue):
            return {"status": "changed"}
        return proof
    except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError):
        return {"status": "inconclusive"}


def local_preview_ready(plan, issue):
    proof = issue["setup"]
    return (issue.get("recommendation") == "review-alternatives" and not issue.get("onlyOption")
            and issue.get("websiteCheck") == "setup-hints" and issue["registryType"] == "npm"
            and issue["reason"] == "missing-package" and proof.get("page") == "unknown"
            and proof.get("source") and timedelta() <= datetime.now(timezone.utc) - timestamp(plan["observedAt"])
            <= timedelta(hours=8))


def setup_preview(plan, verify_local=None, probe=None):
    """Report only review decisions matched to the live listing by the registry."""
    coverage = plan.get("coverage") or {}
    issues = coverage.get("issues", [])
    verification = plan.get("verification") or {}
    warnings = list(plan.get("paused") or []) + list(verification.get("paused") or [])
    if not plan.get("coverageComplete") or plan.get("existenceUnknown") or coverage.get("omitted"):
        warnings.append("Incomplete sweep evidence")
    verified = {(v["id"], v["revision"]) for v in verification.get("decisions", [])
                if v.get("recommendation") == "review" and not v.get("actionId")}
    updates = {u["issue"]: u["state"] for u in plan.get("coverageUpdates", [])}
    groups, counts = {}, {}
    blocked = (plan.get("safety") or {}).get("blocked") or {}
    for d in plan.get("decisions", []):
        i = d.get("setupIssue")
        if i is None or d["recommendation"] != "review" or not d.get("observed"):
            continue
        issue = issues[i]
        proof = issue.get("setup") or {}
        key = (issue["server"], issue["registryType"], issue["identifier"], proof.get("source"),
               proof.get("page"), proof.get("readme"))
        group = groups.setdefault(key, dict(server=key[0], registryType=key[1], package=key[2],
                                            source=key[3], page=key[4], readme=key[5], versions=[]))
        action = "review"
        extra = {}
        if proof.get("cli"):
            extra["cli"] = proof["cli"]
            extra["handshake"] = {"status": "not-checked"}
        if updates.get(i) in ("held", "reference-removed"):
            action = "resolved"
        elif not warnings and i not in updates and (d["id"], d["revision"]) in verified:
            if "github" in blocked or issue["registryType"] in blocked:
                extra["deferred"] = "Provider health check failed"
            elif proof.get("cli"):
                if d["id"] == verify_local and probe and local_preview_ready(plan, issue):
                    extra["handshake"] = probe(d, issue)
                    if extra["handshake"]["status"] == "verified":
                        action = "would-remove-reference"
            else:
                action = setup_action(issue, proof)
        counts[action] = counts.get(action, 0) + 1
        group["versions"].append(dict(finding=d["id"], revision=d["revision"], version=issue["version"],
                                      pin=issue.get("pin"), updatedAt=issue["updatedAt"],
                                      websiteCheck=issue.get("websiteCheck"), release=proof.get("release"),
                                      historical=proof.get("historical", False), recommendation=action, **extra))
    return dict(previewOnly=True, runId=verification.get("runId"), observedAt=plan["observedAt"],
                counts=counts, warnings=warnings, groups=list(groups.values()))


def setup_action(issue, proof):
    # Only Coverage.Compare can establish a repeat. Missing metadata, a generic
    # page alone or the absence of an installer cannot establish a broken listing.
    if issue["recommendation"] == "wait":
        return "wait"
    if (issue["recommendation"] != "review-alternatives" or issue.get("onlyOption")
            or issue.get("websiteCheck") != "setup-hints" or not proof.get("source")):
        return "review"
    if (proof.get("release") == "installer" and proof.get("readme") == "local-app"
            and proof.get("page") in ("unpinned", "local-app")):
        return "would-remove-reference"
    if (proof.get("historical") and proof.get("page") == proof.get("readme") == "unpinned"
            and proof.get("release") == "no-assets" and issue["reason"] == "pinned_release_has_no_files"
            and issue["registryType"] == "pypi" and issue["version"] == issue.get("pin")):
        return "would-hold"
    return "review"


def artifact_preview(plan, kind):
    """Group signed coverage by version. This has no apply or import path."""
    coverage = plan.get("coverage")
    if not coverage:
        raise ValueError("This sweep has no ecosystem preview")
    verification = plan.get("verification") or {}
    group = "imageIssues" if kind == "oci" else "bundleIssues"
    checks = {c["issue"]: c for c in verification.get("coverageChecks", []) if c.get(group)}
    updates = {u["issue"]: u for u in plan.get("coverageUpdates", [])}
    versions = {}
    for i, issue in enumerate(coverage.get("issues", [])):
        if issue["registryType"] != kind or issue["reason"] != "missing-release":
            continue
        key = (issue["server"], issue["version"])
        row = versions.setdefault(key, {"server": key[0], "version": key[1], "updatedAt": issue["updatedAt"],
                                       "recommendation": "wait", "references": []})
        row["references"].append({"issue": i, "url": issue["identifier"], "pin": issue.get("pin"),
                                  "evidence": issue.get("bundleEvidence"), "status": issue["recommendation"]})
        if kind == "oci":
            row["references"][-1].update(control=issue.get("imageControl"), websiteCheck=issue.get("websiteCheck"))
        if i in updates:
            row["references"][-1]["update"] = updates[i]
        if i in checks:
            check = checks[i]
            for field in ("rule", "actionId", "deferred"):
                if field in check:
                    row[field] = check[field]
            row.update(recommendation=check["recommendation"], reason=check["reason"],
                       checkedIssues=check[group], verifiedPackages=check.get("verifiedPackages", []),
                       hostedProtocols=check.get("hostedProtocols", []))

    counts = {}
    for row in versions.values():
        confirmed = [ref for ref in row["references"] if ref["status"] in ("review-alternatives", "would-hold")]
        if kind == "mcpb" and any(ref["status"] == "review-bundle-outage" for ref in row["references"]):
            row["outagePreview"] = True
            blocked = plan.get("safety", {}).get("blocked", {})
            if (plan.get("paused") or verification.get("paused") or not plan.get("coverageComplete")
                    or plan.get("existenceUnknown") or coverage["omitted"] or blocked.get("github") or blocked.get("gitlab")):
                row.update(recommendation="review", reason="Incomplete or paused verification")
            elif not row.get("checkedIssues"):
                row.update(recommendation="review", reason="Repeated repository failure requires a current listing check")
        if confirmed and not row.get("checkedIssues"):
            row.update(recommendation="review", reason="No current listing check available")
        changed = [ref.get("update", {}).get("state") for ref in row["references"]]
        if any(changed):
            if all(state in ("held", "reference-removed") for state in changed):
                row.update(recommendation="resolved", reason="Verified against current listing and moderation history")
            else:
                row.update(recommendation="review", reason="Listing changed since the sweep")
        action = row["recommendation"]
        if action == "would-remove-reference":
            row["remove"] = [ref for ref in confirmed if ref["issue"] in row["checkedIssues"]]
        counts[action] = counts.get(action, 0) + 1
    policy = verification.get("policy", {})
    warnings = sorted(set(plan.get("paused", [])) | set(verification.get("paused", [])))
    for provider, reason in sorted(plan.get("safety", {}).get("blocked", {}).items()):
        warnings.append(f"Provider check deferred for {provider} ({reason})")
    if coverage["omitted"] or not plan.get("coverageComplete") or plan.get("existenceUnknown"):
        warnings.append("Incomplete evidence")
    for action, limit in (("would-hold", "maxHolds"), ("would-remove-reference", "maxEdits")):
        if counts.get(action, 0) > policy.get(limit, 0):
            warnings.append(f"{action} exceeds {limit}")
    return {"previewOnly": True, "observedAt": plan["observedAt"], "runId": verification.get("runId"),
            **({"github": coverage.get("github")} if kind == "mcpb" else {
                "imagesRechecked": coverage.get("imagesRechecked", False),
                "applied": sum(bool(row.get("actionId")) for row in versions.values())}), "warnings": warnings, "counts": counts,
            "limits": {key: policy.get(key) for key in ("maxHolds", "maxEdits")},
            "versions": list(versions.values())}


def show_coverage(plan, details):
    coverage = plan.get("coverage")
    if not coverage:
        raise ValueError("This sweep has no ecosystem preview. Check delivery and the sweep image version.")
    verification = plan.get("verification") or {}
    if details:
        print(json.dumps({"observedAt": plan["observedAt"], **coverage,
                          "updates": plan.get("coverageUpdates", []), "checks": verification.get("coverageChecks", [])}, indent=2))
        return
    print(f'Ecosystem preview   {plan["observedAt"]}   Run {verification.get("runId", "pending")}')
    print(f'{"Source":<9}{"Total":>9}{"Verified":>10}{"Skipped":>9}{"Unknown":>9}'
          f'{"Waiting":>9}{"Confirmed":>11}{"Review":>8}{"OSV":>9}{"Integrity":>11}')
    fields = ("total", "verified", "skipped", "inconclusive", "awaiting", "confirmed",
              "review", "osvChecked", "integrityChecked")
    widths = (9, 10, 9, 9, 9, 11, 8, 9, 11)
    for name, row in sorted(coverage["ecosystems"].items()):
        print(f"{name:<9}" + "".join(f"{row[key]:>{width}d}" for key, width in zip(fields, widths)))
    print(f'Deferred artifact checks {sum(r.get("deferred", 0) for r in coverage["ecosystems"].values())}   '
          f'Cached integrity checks {sum(r.get("cacheHits", 0) for r in coverage["ecosystems"].values())}')
    print("OSV and integrity checks overlap availability counts.")
    print(f'OCI tag changes {len(coverage.get("tagChanges", []))}   '
          f'Inconclusive integrity checks {sum(r["integrityUnknown"] for r in coverage["ecosystems"].values())}   '
          f'Details omitted {coverage["omitted"]}')
    images = artifact_preview(plan, "oci")["counts"]
    if images:
        print("Image preview   " + "   ".join(f"{key} {count}" for key, count in sorted(images.items())))
    if coverage.get("digestsOmitted"):
        print("Image digests omitted from this run.")
    print("Use --details for evidence and proposed actions. This command never applies changes.")


def protected_alternative_report(plan):
    """Project the signed plan onto public listing identifiers and boolean checks.

    Never serialize the raw proof, credentials or the verification response.
    """
    verification = plan.get("verification") or {}
    verified = {row["id"]: row for row in verification.get("decisions", [])}
    coverage = plan.get("coverage") or {}
    blocked = (plan.get("safety") or {}).get("blocked") or {}
    updates = {u["issue"]: u["state"] for u in plan.get("coverageUpdates", [])}
    # Match the checked revision and exact pin. A version can have several issues.
    issues = {}
    for i, issue in enumerate(coverage.get("issues", [])):
        key = tuple(issue.get(k) for k in ("server", "version", "registryType", "identifier",
                                           "pin", "reason", "updatedAt"))
        issues[key] = (i, issue) if key not in issues else (None, {})
    rows = []
    for decision in plan.get("decisions", []):
        check = verified.get(decision["id"], {})
        proof = decision.get("oauthPreview") or {}
        if not proof and 401 not in check.get("hostedStatus", []):
            continue
        evidence = proof.get("evidence", {})
        checks = {"discovery": bool(evidence.get("discovery")),
                  "publisher": evidence.get("publisher") is True,
                  "continuity": evidence.get("continuity") is True,
                  "repeated": proof.get("repeated") is True,
                  "authenticated": evidence.get("authenticated") is True}
        finding = decision["evidence"]
        key = tuple(finding.get(k) for k in ("server", "version", "registry_type", "package",
                                             "package_version", "reason")) + (check.get("listingUpdatedAt"),)
        index, issue = issues.get(key, (None, {}))
        valid = (all(key) and issue.get("recommendation") == "review-alternatives"
                 and not issue.get("onlyOption") and finding["registry_type"] not in blocked
                 and index not in updates and not (coverage.get("omitted") or plan.get("existenceUnknown"))
                 and plan.get("coverageComplete") and decision.get("observed") and verification.get("runId")
                 and plan.get("observedAt") and verification.get("observedAt") == plan["observedAt"]
                 and check.get("server") == finding["server"] and check.get("version") == finding["version"]
                 and not (plan.get("paused") or verification.get("paused") or decision.get("requiresApproval"))
                 and decision.get("recommendation") == "would-remove-reference"
                 and check.get("revision") == decision["revision"] and check.get("hostedStatus") == [401]
                 and check.get("recommendation") == "review" and check.get("removalRevision")
                 and not (check.get("actionId") or check.get("deferred")))
        recommendation = "would-remove-reference" if valid and all(checks.values()) else "review"
        if updates.get(index) in ("held", "reference-removed"):
            recommendation = "resolved"
        if not (type(decision["id"]) is int and isinstance(finding["server"], str)
                and isinstance(finding["version"], str)):
            raise ValueError("Invalid listing identifiers in protected alternative report")
        rows.append({"id": decision["id"], "server": finding["server"], "version": finding["version"],
                     "checks": checks, "recommendation": recommendation})
    return {"previewOnly": True, "runId": verification.get("runId"), "observedAt": plan.get("observedAt"),
            "decisions": rows}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    queue = commands.add_parser("queue", help="Import hosted sweep reports and list open findings")
    queue.add_argument("--days", type=int, help="Override the import lookback in days")
    queue.add_argument("--no-sync", action="store_true", help="Only read the shared queue")
    queue.add_argument("--all", action="store_true", help="Include reviewed findings")
    commands.add_parser("summary", help="Summarize the latest hosted sweep and current review decisions")
    coverage = commands.add_parser("coverage", help="Read the signed ecosystem coverage preview")
    coverage.add_argument("--details", action="store_true", help="Show JSON evidence and preview checks")
    setup = commands.add_parser("setup-preview", help="Group website and release evidence for manual review only")
    setup.add_argument("--verify-local", type=int, metavar="FINDING_ID",
                       help="Test one matching tagged CLI in an offline sandbox. Never applies changes.")
    commands.add_parser("image-preview", help="Preview Docker tag cleanup and later admin actions without applying changes")
    commands.add_parser("bundle-preview", help="Preview MCPB cleanup by listing version without applying changes")
    commands.add_parser("oauth-preview", help="Inspect protected hosted alternatives without applying changes")
    commands.add_parser("automation-preview", help="Read the last automatic sweep plan without syncing or applying it")
    approve = commands.add_parser("automation-approve", help="Preview selected verified actions or apply an exact preview")
    approve.add_argument("--run", type=int, required=True, help="Latest signed run ID")
    approve.add_argument("finding_ids", type=int, nargs="+", metavar="FINDING_ID")
    approve.add_argument("--apply", metavar="REVISION", help="Revision from the selection preview")
    approve.add_argument("--reason", help="Private audit reason required when applying")
    commands.add_parser("repository-preview", help="Review repository and inconclusive image evidence")
    watch = commands.add_parser("endpoint-preview", help="Preview literal reuse or register a preview-only watch")
    watch.add_argument("server")
    watch.add_argument("version")
    watch.add_argument("--remote-index", type=int, required=True, help="Zero-based remote number")
    watch.add_argument("--incident", type=int, required=True, help="Registry issue number")
    watch.add_argument("--days", type=int, default=90)
    watch.add_argument("--reason", required=True)
    watch.add_argument("--watch", metavar="REVISION", help="Register the reviewed preview without enforcing it")
    switch = commands.add_parser("endpoint-mode", help="Review or apply enforcement for one exact watch")
    switch.add_argument("watch_id", type=int)
    switch.add_argument("mode", choices=("preview", "enforce"))
    switch.add_argument("--reason", required=True)
    switch.add_argument("--apply", metavar="REVISION")
    commands.add_parser("endpoint-incidents", help="Show current endpoint matches by incident")
    revoke = commands.add_parser("endpoint-revoke", help="Retire one endpoint watch and stop enforcement")
    revoke.add_argument("watch_id", type=int)
    revoke.add_argument("--reason", required=True)
    commands.add_parser("automation-policy", help="Read the current policy and revision")
    rule = commands.add_parser("automation-rule", help="Preview one switch, or apply with the reviewed revision")
    rule.add_argument("rule", choices=("malware", "broken", "remove", "dismiss", "publish", "image-hold", "image-remove", "pause"))
    rule.add_argument("state", choices=("on", "off"))
    rule.add_argument("--apply-revision", type=int)
    rule.add_argument("--reason")
    runs = commands.add_parser("automation-runs", help="Read archived decisions, exceptions and action IDs")
    runs.add_argument("--before", type=int)
    runs.add_argument("--limit", type=int, default=7)
    undo = commands.add_parser("automation-undo", help="Undo an unchanged automatic action and reopen its finding when applicable")
    undo.add_argument("action_id", type=int)
    undo.add_argument("--reason", required=True)
    dismiss = commands.add_parser("dismiss-stale", help="Preview or apply stale finding dismissals")
    mode = dismiss.add_mutually_exclusive_group(required=True)
    mode.add_argument("--preview", type=Path, metavar="FILE", help="Print and save the exact eligible findings")
    mode.add_argument("--apply", type=Path, metavar="FILE", help="Recheck and dismiss only the saved findings")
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
    elif args.command == "automation-approve":
        ids = args.finding_ids
        if args.run < 1 or len(ids) > 100 or min(ids) < 1 or len(ids) != len(set(ids)):
            parser.error("Choose a positive run ID and 1 to 100 distinct positive finding IDs")
        body = {"runId": args.run, "findingIds": ids}
        if args.apply is not None:
            if not args.apply.strip() or not (args.reason or "").strip():
                parser.error("--apply requires the selection revision and --reason")
            body.update(revision=args.apply, reason=args.reason.strip())
        elif args.reason is not None:
            parser.error("--reason is only used with --apply")
        print(json.dumps(api(url, token, "automation-approval", body), indent=2))
    elif args.command == "repository-preview":
        plan = api(url, token, "sweep-preview")
        report = plan.get("repositories")
        if report:
            report["checks"] = [c for c in report.get("checks", []) if c.get("recommendation") != "observed"]
        print(json.dumps({"observedAt": plan["observedAt"], "previewOnly": True,
                          "paused": plan.get("paused", []), "repositories": report,
                          "followUp": plan.get("repositoryFollowUp")}, indent=2))
    elif args.command == "endpoint-preview":
        body = {"server": args.server, "version": args.version, "remoteIndex": args.remote_index,
                "incident": args.incident, "days": args.days, "reason": args.reason.strip()}
        if args.watch is not None:
            if not args.watch.strip():
                parser.error("--watch requires the reviewed revision")
            body["revision"] = args.watch
        print(json.dumps(api(url, token, args.command, body), indent=2))
    elif args.command == "endpoint-mode":
        body = {"watchId": args.watch_id, "enforce": args.mode == "enforce", "reason": args.reason.strip()}
        if args.apply is not None:
            if not args.apply.strip():
                parser.error("--apply requires the reviewed revision")
            body["revision"] = args.apply
        print(json.dumps(api(url, token, args.command, body), indent=2))
    elif args.command == "endpoint-incidents":
        print(json.dumps(api(url, token, args.command), indent=2))
    elif args.command == "endpoint-revoke":
        api(url, token, args.command, {"watchId": args.watch_id, "reason": args.reason.strip()})
        print(f"Retired endpoint watch {args.watch_id}.")
    elif args.command == "automation-policy":
        print(json.dumps(api(url, token, "automation-policy"), indent=2))
    elif args.command == "automation-rule":
        enabled = args.state == "on"
        if args.apply_revision is None:
            current = api(url, token, "automation-policy")
            print(json.dumps({"current": current, "proposed": {**current["rules"], args.rule: enabled}}, indent=2))
        else:
            if not (args.reason or "").strip():
                parser.error("--reason is required for policy changes")
            print(json.dumps(api(url, token, "automation-policy", {
                "revision": args.apply_revision, "rule": args.rule, "enabled": enabled, "reason": args.reason
            }), indent=2))
    elif args.command == "automation-runs":
        path = f"automation-runs?limit={args.limit}"
        if args.before is not None:
            path += f"&before={args.before}"
        print(json.dumps(api(url, token, path), indent=2))
    elif args.command == "automation-undo":
        api(url, token, "automation-undo", {"actionId": args.action_id, "reason": args.reason})
        print(f"Reversed action {args.action_id}. Any associated finding was reopened for review.")
    elif args.command == "coverage":
        show_coverage(api(url, token, "sweep-preview"), args.details)
    elif args.command == "setup-preview":
        if args.verify_local is not None and args.verify_local < 1:
            parser.error("Choose one positive finding ID")
        plan = api(url, token, "sweep-preview")
        print(json.dumps(setup_preview(plan, args.verify_local,
                                       lambda d, issue: probe_local(url, token, d, issue)), indent=2))
    elif args.command in ("bundle-preview", "image-preview"):
        kind = "oci" if args.command == "image-preview" else "mcpb"
        print(json.dumps(artifact_preview(api(url, token, "sweep-preview"), kind), indent=2))
    elif args.command == "oauth-preview":
        plan = api(url, token, "sweep-preview")
        print(json.dumps(protected_alternative_report(plan), indent=2))
    elif args.command == "automation-preview":
        print(json.dumps(api(url, token, "sweep-preview"), indent=2))
    elif args.command == "summary":
        print(json.dumps(sweep_summary(url, token), indent=2))
    elif args.command == "dismiss-stale":
        if args.preview is not None:
            preview_dismissals(url, token, args.preview)
        else:
            apply_dismissals(url, token, args.apply)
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
