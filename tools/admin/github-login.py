#!/usr/bin/env python3
"""Signs in to GitHub in the browser, for auth.sh.

Uses the authorization code flow with PKCE, and receives the code on a
port of 127.0.0.1. Prints the JSON body for POST /v0/auth/github-admin. The
registry exchanges the code, so this script never gets a GitHub token.

Usage: github-login.py CLIENT_ID
"""
import base64
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import queue
import secrets
import sys
import threading
from urllib.parse import parse_qs, urlencode, urlsplit
import webbrowser

AUTHORIZE_URL = 'https://github.com/login/oauth/authorize'
TIMEOUT = 300
# GitHub Apps need each callback URL to be registered exactly. The registry only
# accepts these too (internal/api/handlers/v0/auth/github_admin.go).
PORTS = (47821, 47822, 47823)


def challenge(verifier):
    digest = hashlib.sha256(verifier.encode()).digest()
    return base64.urlsafe_b64encode(digest).rstrip(b'=').decode()


class Callback(BaseHTTPRequestHandler):
    timeout = 5

    def do_GET(self):
        url = urlsplit(self.path)
        query = parse_qs(url.query)
        state = query.get('state', [])
        # Ignore anything that isn't the answer to this sign-in.
        if (self.headers.get('Host') != self.server.host or url.path != '/callback' or len(state) != 1
                or not hmac.compare_digest(state[0].encode(), self.server.state.encode())):
            self.reply(404, 'Not found')
            return
        code = query.get('code', [])
        if len(code) == 1 and 'error' not in query:
            result = code[0]
            self.reply(200, 'Go back to the terminal. You can close this tab.')
        else:
            result = None
            self.reply(400, 'GitHub sign-in did not finish. Go back to the terminal.')
        try:
            self.server.results.put_nowait(result)
        except queue.Full:
            pass  # Only the first answer counts.

    def reply(self, status, text):
        body = text.encode()
        self.send_response(status)
        self.send_header('Content-Type', 'text/plain; charset=utf-8')
        self.send_header('Content-Length', str(len(body)))
        self.send_header('Cache-Control', 'no-store')
        self.send_header('Referrer-Policy', 'no-referrer')
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass  # The request line holds the code.


class Server(ThreadingHTTPServer):
    # Reuse a port right after the last sign-in. On Windows, this option would
    # let another program share it.
    allow_reuse_address = os.name != 'nt'
    allow_reuse_port = False


def listen():
    for port in PORTS:
        try:
            return Server(('127.0.0.1', port), Callback)
        except OSError:
            continue
    sys.exit(f'Error: ports {PORTS[0]} to {PORTS[-1]} are all in use')


def main(client_id):
    # Browsers inherit stdout, which auth.sh reads. Keep it for the result only.
    result = os.fdopen(os.dup(1), 'w')
    os.set_inheritable(result.fileno(), False)
    os.dup2(2, 1)

    verifier = secrets.token_urlsafe(64)
    with listen() as server:
        server.host = f'127.0.0.1:{server.server_port}'
        server.state = secrets.token_urlsafe(32)
        server.results = queue.Queue(maxsize=1)
        redirect_uri = f'http://{server.host}/callback'
        url = AUTHORIZE_URL + '?' + urlencode({
            'client_id': client_id,
            'redirect_uri': redirect_uri,
            'state': server.state,
            'code_challenge': challenge(verifier),
            'code_challenge_method': 'S256',
            'prompt': 'select_account',
        })
        print(f'Sign in with GitHub in your browser, on this computer. If it does not open, go to:\n{url}', file=sys.stderr)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        # Some browsers block until they are closed.
        threading.Thread(target=webbrowser.open, args=(url,), daemon=True).start()

        try:
            code = server.results.get(timeout=TIMEOUT)
        except queue.Empty:
            sys.exit('Error: GitHub sign-in timed out')
        if code is None:
            sys.exit('Error: GitHub sign-in was canceled or failed')
    print(json.dumps({'code': code, 'code_verifier': verifier, 'redirect_uri': redirect_uri}), file=result, flush=True)
    os._exit(0)  # Don't wait for the browser.


if __name__ == '__main__':
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    main(sys.argv[1])
