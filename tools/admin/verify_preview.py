#!/usr/bin/env python3
"""Rehearse the moderation policy against a signed snapshot. No apply mode."""
import argparse
import contextlib
from collections import Counter
import datetime as dt
import functools
import http.client
import ipaddress
import json
import os
import re
import socket
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

from moderation import NoRedirect, PROD, PROJECTS, api, read_pages, timestamp

HOLD = "would-hold"
EDIT = "would-remove-reference"
CLOSE = "would-dismiss"
REVIEW = "review"
WAIT = "wait"
NETWORK_ERRORS = (OSError, ValueError, KeyError, TypeError, AttributeError, http.client.HTTPException)


def quote(value):
    return urllib.parse.quote(value, safe="")


@functools.lru_cache(maxsize=256)
def public_json(url):
    # No bearer token, cookies or redirects on external requests.
    req = urllib.request.Request(url, headers={"Accept": "application/json", "Cache-Control": "no-cache"})
    try:
        with urllib.request.build_opener(NoRedirect()).open(req, timeout=15) as response:
            payload = response.read(8 * 1024 * 1024 + 1)
            if len(payload) > 8 * 1024 * 1024:
                raise ValueError("Oversized metadata")
            return response.status, json.loads(payload)
    except urllib.error.HTTPError as error:
        return error.code, {}


def confirmed_missing(f):
    name = quote(f["package"])
    pin = quote(f["package_version"])
    if f["registry_type"] == "npm":
        code, data = public_json("https://registry.npmjs.org/" + name)
        gone = code in (404, 410) or (code == 200 and data.get("time", {}).get("unpublished")
                                     and not data.get("versions"))
        return bool(gone) and public_json(f"https://registry.npmjs.org/{name}/{pin}")[0] in (404, 410)
    if f["registry_type"] != "pypi":
        return False
    code, data = public_json(f"https://pypi.org/pypi/{name}/json")
    release, files = public_json(f"https://pypi.org/pypi/{name}/{pin}/json")
    if f["reason"] == "missing-package":
        return code in (404, 410) and release in (404, 410)
    return (code == 200 and isinstance(data.get("releases"), dict)
            and data["releases"].get(f["package_version"], []) == []
            and (release in (404, 410) or (release == 200 and files.get("urls") == [])))


def affected_versions(f):
    """Require a current advisory that explicitly lists this release."""
    ecosystem = {"npm": "npm", "pypi": "PyPI"}[f["registry_type"]]
    versions = set()
    for advisory in f.get("osv", []):
        if not re.fullmatch(r"MAL-[0-9]{4}-[0-9]+", advisory):
            continue
        code, record = public_json("https://api.osv.dev/v1/vulns/" + advisory)
        if code != 200 or record.get("id") != advisory or record.get("withdrawn"):
            continue
        for item in record["affected"]:
            pkg = item["package"]
            if pkg["ecosystem"] == ecosystem and pkg["name"] == f["package"]:
                versions.update(item.get("versions", []))
    return versions


def exact_reference(server, f):
    for pkg in server.get("packages", []):
        if (pkg["registryType"], pkg["identifier"], pkg.get("version")) != (
                f["registry_type"], f["package"], f["package_version"]):
            continue
        bases = {"npm": {"", "https://registry.npmjs.org"},
                 "pypi": {"", "https://pypi.org", "https://pypi.org/simple"}}
        if pkg.get("registryBaseUrl", "").rstrip("/") in bases.get(f["registry_type"], set()):
            return pkg
    return None


def public_target(url):
    u = urllib.parse.urlsplit(url)
    if (u.scheme != "https" or not u.hostname or u.port not in (443, None)
            or u.username is not None or any(c in url for c in "?#{}\\")
            or any(ord(c) < 33 for c in url)):
        raise ValueError("Ineligible remote URL")
    addresses = [ipaddress.ip_address(a[4][0]) for a in socket.getaddrinfo(u.hostname, 443, type=socket.SOCK_STREAM)]
    if not addresses or any(not a.is_global or a.is_multicast or a.is_reserved for a in addresses):
        raise ValueError("Ineligible remote address")
    return u, str(addresses[0])


def connect(target, timeout):
    u, ip = target
    context = ssl.create_default_context()
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    conn = http.client.HTTPSConnection(u.hostname, timeout=timeout, context=context)
    with socket.create_connection((ip, 443), timeout=timeout) as sock:
        conn.sock = context.wrap_socket(sock, server_hostname=u.hostname)
    return conn


@functools.lru_cache(maxsize=128)
def hosted_status(url, allowed):
    try:
        if urllib.parse.urlsplit(url).hostname not in allowed:
            return 0
        target = public_target(url)
        with contextlib.closing(connect(target, 6)) as conn:
            conn.request("HEAD", target[0].path or "/")
            return conn.getresponse().status
    except NETWORK_ERRORS:
        return 0


def rpc_result(response, request_id):
    media = response.getheader("Content-Type", "").partition(";")[0].strip().lower()
    limit = 1 << 20
    if media == "application/json":
        data = response.read(limit + 1)
        if len(data) > limit:
            raise ValueError("Oversized response")
        message = json.loads(data)
    elif media == "text/event-stream":
        data = bytearray()
        while True:
            line = response.readline(limit + 1)
            limit -= len(line)
            if not line or limit < 0:
                raise ValueError("Missing or oversized response")
            line = line.rstrip(b"\r\n")
            if line.startswith(b"data:"):
                data.extend(line[5:] + b"\n")
            if line:
                continue
            if not data.strip():
                data.clear()
                continue
            message = json.loads(data)
            if (message.get("jsonrpc") == "2.0" and message.get("method", "").startswith("notifications/")
                    and not {"id", "result", "error"}.intersection(message)):
                data.clear()
                continue
            break
    else:
        raise ValueError("Unexpected content type")
    if (message["jsonrpc"] != "2.0" or type(message["id"]) is not int or message["id"] != request_id
            or "error" in message or "method" in message or not isinstance(message["result"], dict)):
        raise ValueError("Invalid JSON-RPC response")
    return message["result"]


@functools.lru_cache(maxsize=128)
def handshake_status(url, approved):
    # Approval is per exact URL. All three messages use the same validated IP.
    if url not in approved:
        return 0, ""
    deadline = time.monotonic() + 6
    headers = {"Accept": "application/json, text/event-stream", "Content-Type": "application/json"}
    messages = [
        {"jsonrpc": "2.0", "id": 1, "method": "initialize",
         "params": {"protocolVersion": "2025-11-25", "capabilities": {},
                    "clientInfo": {"name": "mcp-registry", "version": "1"}}},
        {"jsonrpc": "2.0", "method": "notifications/initialized"},
        {"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}},
    ]
    try:
        target = public_target(url)
        for msg in messages:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return 0, ""
            with contextlib.closing(connect(target, remaining)) as conn:
                conn.request("POST", target[0].path or "/", body=json.dumps(msg).encode(), headers=dict(headers))
                response = conn.getresponse()
                if not 200 <= response.status < 300:
                    return response.status, ""
                if "id" not in msg:
                    if response.status != 202 or response.read(1):
                        return 0, ""
                    continue
                if response.status != 200:
                    return 0, ""
                result = rpc_result(response, msg["id"])
                if msg["id"] == 1:
                    if (result["protocolVersion"] not in ("2025-11-25", "2025-06-18", "2025-03-26")
                            or not isinstance(result["capabilities"]["tools"], dict)
                            or not all(isinstance(result["serverInfo"][k], str) and result["serverInfo"][k]
                                       for k in ("name", "version"))):
                        return 0, ""
                    headers["MCP-Protocol-Version"] = result["protocolVersion"]
                    sessions = response.headers.get_all("Mcp-Session-Id", [])
                    if sessions:
                        if len(sessions) != 1 or not re.fullmatch(r"[!-~]{1,2048}", sessions[0]):
                            return 0, ""
                        headers["Mcp-Session-Id"] = sessions[0]
                elif (not isinstance(result["tools"], list) or not result["tools"]
                      or not all(isinstance(t["name"], str) and t["name"].strip()
                                 and t["inputSchema"]["type"] == "object" for t in result["tools"])):
                    return 0, ""
        if time.monotonic() <= deadline:
            return 200, headers["MCP-Protocol-Version"]
    except NETWORK_ERRORS + (RecursionError,):
        pass
    return 0, ""


def server_path(name):
    return "/v0.1/servers/" + quote(name) + "/versions"


def malware_check(url, f):
    affected = affected_versions(f)
    if not affected:
        return REVIEW, "No explicit current advisory match", {}
    path = url + server_path(f["server"]) + "?limit=100"
    matches = set()
    seen = set()
    while path not in seen and len(seen) < 100:
        seen.add(path)
        code, page = public_json(path)
        if code != 200:
            break
        for item in page["servers"]:
            server = item["server"]
            for pkg in server.get("packages", []):
                if (server["name"] == f["server"] and pkg.get("version") in affected
                        and exact_reference({"packages": [pkg]}, dict(f, package_version=pkg["version"]))):
                    matches.add((server["version"], pkg["version"]))
        cursor = page["metadata"].get("nextCursor")
        if not cursor:
            detail = {"affectedListings": sorted(matches)}
            if (f["version"], f["package_version"]) in matches:
                return HOLD, "Exact release confirmed by a current malware advisory", detail
            return REVIEW, "Flagged release no longer matches", detail
        path = url + server_path(f["server"]) + "?limit=100&cursor=" + quote(cursor)
    return REVIEW, "Incomplete version inventory", {}


def verify(url, token, row, hosts, observed_at, handshake_urls=()):
    f = row["evidence"]
    action = row["recommendation"]
    if action == CLOSE:
        check = api(url, token, f"sweep-findings/{row['id']}/dismissal", {"revision": row["revision"]})
        if check.get("reason") and check["evidence"] == f:
            return CLOSE, check["reason"], {}
        return REVIEW, "Dismissal eligibility changed", {}
    if action == "verify-malware":
        return malware_check(url, f)
    if action not in (HOLD, EDIT):
        return (WAIT if action == WAIT else REVIEW), row["reason"], {}
    if not row["observed"] or not confirmed_missing(f):
        return REVIEW, "Missing release could not be reconfirmed", {}
    code, response = public_json(url + server_path(f["server"]) + "/" + quote(f["version"]))
    if code != 200:
        return REVIEW, "Listing unavailable", {}
    server = response["server"]
    official = response["_meta"]["io.modelcontextprotocol.registry/official"]
    ref = exact_reference(server, f)
    if (server["name"] != f["server"] or server["version"] != f["version"] or not ref
            or len(server["packages"]) != 1 or official["status"] != "active"
            or timestamp(official["updatedAt"]) > timestamp(observed_at)):
        return REVIEW, "Listing changed or package ambiguous", {}
    if action == HOLD and not server.get("remotes"):
        return HOLD, "Only installation option still missing", {}
    if action != EDIT or not server.get("remotes"):
        return REVIEW, "Installation options changed", {}
    package = {k: ref[k] for k in ("registryType", "identifier", "version", "registryBaseUrl") if k in ref}
    # Intentionally omit revision. The server validates the resulting listing without applying it.
    removal = api(url, token, "package-removal",
                  {"server": f["server"], "version": f["version"], "package": package})
    if removal["remaining"].get("packages") or removal["remaining"].get("remotes") != server["remotes"]:
        return REVIEW, "Removal would change other installation options", {}
    statuses, protocols = [], []
    for remote in server["remotes"]:
        endpoint = remote["url"]
        if remote.get("type") == "streamable-http" and endpoint in handshake_urls:
            status, protocol = handshake_status(endpoint, handshake_urls)
        else:
            status, protocol = hosted_status(endpoint, hosts), ""
        statuses.append(status)
        protocols.append(protocol)
    detail = {"hostedStatus": statuses, "removalRevision": removal["revision"]}
    if any(protocols):
        detail["hostedProtocols"] = protocols
        return EDIT, "Removal preserves hosted URLs and MCP initialization and tool discovery succeeded", detail
    if any(status and 200 <= status < 300 for status in statuses):
        return EDIT, "Removal preserves hosted URLs and a trusted HTTPS endpoint responded", detail
    if 401 in statuses:
        return REVIEW, "Hosted alternative requires authentication", detail
    return REVIEW, "Hosted alternative unverified", detail


def rehearse(url, token, plan, queue, args):
    decisions = []
    pauses = list(plan["paused"])
    now = dt.datetime.now(dt.timezone.utc)
    if now - timestamp(plan["observedAt"]) > dt.timedelta(hours=26):
        pauses.append("late sweep")
    if not plan["coverageComplete"] and "incomplete coverage" not in pauses:
        pauses.append("incomplete coverage")
    snapshot_ids = set()
    targets = set()
    related = set()
    for row in plan["decisions"]:
        key = row["id"]
        snapshot_ids.add(key)
        current = queue.get(key)
        f = row["evidence"]
        if not current:
            action, reason, detail = "handled", "Already reviewed", {}
        elif current["revision"] != row["revision"] or current["evidence"] != f:
            action, reason, detail = REVIEW, "Evidence changed", {}
        elif row.get("requiresApproval"):
            # The signed proposal keeps the exact targets. The rehearsal
            # must never count them as eligible or spend its budget on them.
            action, reason, detail = REVIEW, "Oversized group requires admin approval", {}
        else:
            try:
                action, reason, detail = verify(url, token, row, tuple(args.remote_host), plan["observedAt"], tuple(args.handshake_url))
            except NETWORK_ERRORS:
                action, reason, detail = REVIEW, "Recheck failed or returned ambiguous evidence", {}
        rule = {"verify-malware": "malware", HOLD: "broken", EDIT: "remove", CLOSE: "dismiss"}.get(row["recommendation"])
        if action in (HOLD, EDIT, CLOSE) and rule in args.manual:
            action, reason = REVIEW, f"Manual review requested for {rule}"
        if action == HOLD:
            targets.add((f["server"], f["version"]))
        for version, _ in detail.get("affectedListings", []):
            related.add((f["server"], version))
        decisions.append(dict(id=key, revision=row["revision"], recommendation=action, reason=reason,
                              server=f["server"], version=f["version"], **detail))
    counts = Counter(d["recommendation"] for d in decisions)
    additional = sorted(related - targets)
    unseen = sorted(set(queue) - snapshot_ids)
    if len(targets | related) > args.max_holds or counts[EDIT] > args.max_edits:
        pauses.append("policy limit exceeded")
    if args.pause:
        pauses.append("operator pause")
    return {"previewOnly": True, "policy": {"maxHolds": args.max_holds, "maxEdits": args.max_edits,
                                             "trustedHosts": args.remote_host, "handshakeURLs": args.handshake_url, "manual": args.manual}, "observedAt": plan["observedAt"], "paused": pauses,
            "counts": dict(counts), "additionalAffectedVersions": additional, "newOpenIds": unseen,
            "needsAttention": bool(pauses or additional or unseen or counts[REVIEW] or related),
            "decisions": decisions}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--remote-host", action="append", default=[], help="Trusted HTTPS host for a HEAD check")
    parser.add_argument("--handshake-url", action="append", default=[], help="Exact trusted HTTPS URL for MCP initialization and tool discovery")
    parser.add_argument("--max-holds", type=int, default=20)
    parser.add_argument("--max-edits", type=int, default=100)
    parser.add_argument("--pause", action="store_true")
    parser.add_argument("--manual", action="append", default=[], choices=("malware", "broken", "remove", "dismiss"),
                        help="Route a rule to individual review even when the evidence is conclusive")
    args = parser.parse_args()
    url = os.environ.get("REGISTRY_URL", PROD).rstrip("/")
    token = os.environ.get("REGISTRY_TOKEN")
    if url not in PROJECTS or not token or min(args.max_holds, args.max_edits) < 0:
        parser.error("Use a hosted registry, admin token and nonnegative limits")
    plan = api(url, token, "sweep-preview")
    queue = {f["id"]: f for p in read_pages(url, token, "queue") for f in p["findings"]}
    result = rehearse(url, token, plan, queue, args)
    if api(url, token, "sweep-preview")["observedAt"] != plan["observedAt"]:
        sys.exit("A newer sweep arrived during verification. Run the preview again.")
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    try:
        main()
    except NETWORK_ERRORS as error:
        sys.exit(f"Preview verification unavailable ({type(error).__name__})")
