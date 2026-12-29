"""One-shot setup preview. No registry access, shell, installer or tool calls."""
import gzip
import hashlib
import http.client
import io
import json
import os
from pathlib import Path
import platform
import re
import resource
import signal
import subprocess
import sys
import tarfile
import tempfile
from urllib.parse import urlsplit

MAX_ARCHIVE = 32 << 20
MAX_BINARY = 64 << 20
MAX_LINE = 128 << 10
NAME = r"[a-z][a-z0-9_-]{0,62}"
CDN = "release-assets.githubusercontent.com"


class Inconclusive(ValueError):
    """Only fixed, local diagnostic strings may be returned."""


def require(condition, reason):
    if not condition:
        raise Inconclusive(reason)


def archive_for(issue, target):
    cli = issue["setup"]["cli"]
    owner, slug = issue["server"].split("/")
    repo, tag, exe = cli["repository"], cli["tag"], cli["executable"]
    require(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9-]{0,38}/[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,99}", repo)
            and owner.lower() == "io.github." + repo.split("/")[0].lower()
            and re.fullmatch(NAME, slug) and re.fullmatch(NAME, exe)
            and re.fullmatch(NAME, issue["identifier"]), "identity-mismatch")
    require(re.fullmatch(r"v?[0-9]+\.[0-9]+\.[0-9]+", tag)
            and issue["version"] in (tag.lstrip("v"), "v" + tag.lstrip("v"))
            and issue["pin"] == tag.lstrip("v"), "version-mismatch")
    info = cli["archives"].get(target)
    require(info and 0 < info["size"] <= MAX_ARCHIVE and re.fullmatch(r"[a-f0-9]{64}", info["sha256"]),
            "no-verified-build")
    return f"/{repo}/releases/download/{tag}/{exe}-{target}.tar.gz", info


def download(path, info):
    # Fixed public origins. Never forward cookies, credentials or signed URLs.
    for host in ("github.com", CDN):
        conn = http.client.HTTPSConnection(host, timeout=6)
        try:
            conn.request("GET", path, headers={"User-Agent": "MCP-Registry-Setup-Preview"})
            res = conn.getresponse()
            require(not any(res.getheader(k) is not None for k in ("Retry-After", "Content-Range", "Content-Encoding"))
                    and int(res.getheader("X-RateLimit-Remaining", "100")) > 10
                    and not re.search(r"(^|,)\s*0\b", res.getheader("RateLimit-Remaining", "")), "provider-unavailable")
            if host == "github.com" and res.status in (302, 307):
                dest = urlsplit(res.getheader("Location", ""))
                require(dest.scheme == "https" and dest.netloc == CDN and not dest.fragment
                        and dest.path.startswith("/github-production-release-asset/"), "unexpected-redirect")
                path = dest.path + ("?" + dest.query if dest.query else "")
                continue
            require(res.status == 200 and int(res.getheader("Content-Length", "-1")) == info["size"],
                    "download-inconclusive")
            body = res.read(info["size"] + 1)
            require(len(body) == info["size"] and hashlib.sha256(body).hexdigest() == info["sha256"],
                    "checksum-mismatch")
            return body
        finally:
            conn.close()
    raise Inconclusive("download-inconclusive")


def unpack(data, name):
    # Read a single plain tar member. No filesystem extraction, symlinks,
    # extended headers, extra executables or archive-selected destinations.
    with gzip.GzipFile(fileobj=io.BytesIO(data)) as stream:
        member = tarfile.TarInfo.frombuf(stream.read(512), "utf-8", "strict")
        require(member.type in (tarfile.REGTYPE, tarfile.AREGTYPE) and member.name in (name, "./" + name)
                and not member.linkname and member.mode & 0o111 and 0 < member.size <= MAX_BINARY, "unsafe-archive")
        binary = stream.read(member.size)
        padding = stream.read((64 << 10) + 1)
        require(len(binary) == member.size and 1024 <= len(padding) <= 64 << 10 and not any(padding),
                "unsafe-archive")
        return binary


def sandbox(directory):
    require(os.geteuid() != 0, "root-not-supported")
    binary = directory / "program"
    work = directory / "empty"
    if sys.platform == "darwin" and Path("/usr/bin/sandbox-exec").is_file():
        # The executable cannot fork, write files, read user data or access
        # the network. Only a fixed temporary path enters this profile.
        require(re.fullmatch(r"/private/tmp/mcp-check-[a-z0-9_]+", str(directory)), "unsafe-path")
        profile = f"""(version 1)
(deny default)
(import "dyld-support.sb")
(allow process-exec (literal "{binary}"))
(allow file-read* file-map-executable (subpath "/usr/lib") (subpath "/System/Library")
 (subpath "/Library/Apple") (literal "{binary}") (subpath "{work}")
 (literal "/dev/null") (literal "/dev/urandom") (literal "/dev/random"))
(allow file-read-metadata file-test-existence (literal "/private") (literal "/private/tmp")
 (literal "/tmp") (literal "/usr") (literal "{directory}"))
(allow sysctl-read)"""
        return "macos-universal", ["/usr/bin/sandbox-exec", "-p", profile, str(binary)], str(work)
    if sys.platform.startswith("linux") and Path("/usr/bin/bwrap").is_file():
        arch = platform.machine()
        require(arch in ("x86_64", "aarch64"), "unsupported-architecture")
        command = ["/usr/bin/bwrap", "--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent",
                   "--new-session", "--cap-drop", "ALL", "--clearenv", "--setenv", "HOME", "/empty",
                   "--setenv", "TMPDIR", "/empty", "--ro-bind", str(binary), "/program",
                   "--ro-bind", str(work), "/empty", "--chdir", "/empty"]
        for path in ("/usr/lib", "/lib", "/lib64"):
            if Path(path).is_dir():
                command += ["--ro-bind", path, path]
        return "linux-" + arch, command + ["--remount-ro", "/", "--", "/program"], "/empty"
    raise Inconclusive("sandbox-unavailable")


def unique_keys(items):
    result = dict(items)
    require(len(items) == len(result), "duplicate-key")
    return result


def handshake(reader, writer, name, version):
    def send(message):
        writer.write(json.dumps(dict(jsonrpc="2.0", **message)).encode() + b"\n")
        writer.flush()

    def response(expected):
        line = reader.readline(MAX_LINE + 1)
        require(len(line) <= MAX_LINE and line.endswith(b"\n"), "invalid-output")
        msg = json.loads(line.decode("utf-8"), object_pairs_hook=unique_keys)
        require(isinstance(msg, dict) and msg.get("jsonrpc") == "2.0" and type(msg.get("id")) is int
                and msg["id"] == expected and set(msg) == {"jsonrpc", "id", "result"}
                and isinstance(msg["result"], dict), "invalid-response")
        return msg["result"]

    send(dict(id=1, method="initialize", params=dict(protocolVersion="2025-06-18", capabilities={},
                                                   clientInfo=dict(name="registry-setup-preview", version="1"))))
    init = response(1)
    info = init.get("serverInfo") or {}
    require(init.get("protocolVersion") in ("2025-06-18", "2025-11-25")
            and isinstance(init["capabilities"]["tools"], dict)
            and info.get("name") == name and info.get("version") == version, "identity-mismatch")
    send(dict(method="notifications/initialized"))
    send(dict(id=2, method="tools/list", params={}))
    tools = response(2).get("tools")
    require(isinstance(tools, list) and 0 < len(tools) <= 256, "invalid-tools")
    names = set()
    for tool in tools:
        require(isinstance(tool, dict) and re.fullmatch(r"[A-Za-z0-9_.-]{1,128}", tool.get("name", ""))
                and tool["name"] not in names and tool["inputSchema"]["type"] == "object", "invalid-tools")
        names.add(tool["name"])
    return dict(status="verified", protocol=init["protocolVersion"], tools=len(names))


def limits():
    if sys.platform.startswith("linux"):
        resource.setrlimit(resource.RLIMIT_AS, (768 << 20, 768 << 20))
    for key, limit in ((resource.RLIMIT_CORE, 0), (resource.RLIMIT_FSIZE, 0),
                       (resource.RLIMIT_NOFILE, 64), (resource.RLIMIT_CPU, 5),
                       (resource.RLIMIT_NPROC, 32)):
        resource.setrlimit(key, (limit, limit))


def deadline(*_):
    raise Inconclusive("timeout")


def verify(issue):
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(20)
    try:
        with tempfile.TemporaryDirectory(prefix="mcp-check-", dir="/tmp") as tmp:
            directory = Path(tmp).resolve()
            work = directory / "empty"
            work.mkdir(mode=0o700)
            target, command, root = sandbox(directory)
            path, info = archive_for(issue, target)
            binary = directory / "program"
            data = unpack(download(path, info), issue["setup"]["cli"]["executable"])
            # Accept native executables only, even when the asset and checksum agree.
            magic = b"\xca\xfe\xba\xbe" if target == "macos-universal" else b"\x7fELF\x02"
            require(data.startswith(magic), "unsupported-binary")
            binary.write_bytes(data)
            del data
            binary.chmod(0o500)
            # Ignore all publisher-provided arguments, environment and paths.
            signal.alarm(7)
            with subprocess.Popen(command + ["mcp", "--root", root, "--disable-run"], cwd=work,
                                  env={"HOME": root, "TMPDIR": root, "PATH": "/usr/bin:/bin"},
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                  preexec_fn=limits, start_new_session=True) as proc:
                try:
                    result = handshake(proc.stdout, proc.stdin, issue["identifier"], issue["pin"])
                    proc.stdin.close()
                    require(proc.stdout.read(1) == b"" and proc.wait() == 0, "unexpected-exit")
                    return dict(result, platform=target, sha256=info["sha256"])
                finally:
                    if proc.poll() is None:
                        proc.kill()
    finally:
        signal.alarm(0)


if __name__ == "__main__":
    try:
        report = verify(json.load(sys.stdin))
    except Inconclusive as exc:
        report = dict(status=str(exc))
    except Exception:
        # Child output, URLs and exception text must stay out of reports.
        report = dict(status="inconclusive")
    print(json.dumps(report))
