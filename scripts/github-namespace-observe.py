#!/usr/bin/env python3
"""Read GitHub login observations for private review. Never produces an import file."""
import argparse
import csv
from datetime import datetime, timezone
import json
import os
import re
import subprocess


def observe(names):
    fields = 'login ...on User{databaseId createdAt} ...on Organization{databaseId createdAt}'
    query = 'query{' + ' '.join(
        f'a{i}:repositoryOwner(login:{json.dumps(name.removeprefix("io.github."))}){{{fields}}}' for i, name in enumerate(names)
    ) + '}'
    reply = subprocess.run(['gh', 'api', '--hostname', 'github.com', 'graphql', '--input', '-'],
                           input=json.dumps({'query': query}), text=True, capture_output=True, timeout=60)
    # A missing login can produce partial GraphQL data and a nonzero gh exit.
    # Preserve the other observations only when every error maps to a null alias.
    if not reply.stdout:
        raise SystemExit('GitHub lookup failed. Check sign-in and quota before retrying.')
    result = json.loads(reply.stdout)
    data = result.get('data') or {}
    errors = result.get('errors') or []
    if (reply.returncode and not errors) or set(data) != {f'a{i}' for i in range(len(names))}:
        raise SystemExit('Incomplete GitHub reply. Discard this run.')
    for error in errors:
        path = error.get('path') or []
        if error.get('type') != 'NOT_FOUND' or len(path) != 1 or path[0] not in data or data[path[0]] is not None:
            raise SystemExit('Unexpected GitHub error. Discard this run.')
    at = datetime.now(timezone.utc).isoformat()
    for i, name in enumerate(names):
        account = data[f'a{i}'] or {}
        yield name, account.get('login'), account.get('databaseId'), account.get('createdAt'), at


def review(row, listing, previous):
    name, login, account_id, created, _ = row
    if not login or not account_id or not created:
        return 'unresolved'
    if 'io.github.' + login.lower() != name:
        return 'login mismatch'
    if datetime.fromisoformat(created) > datetime.fromisoformat(listing['first_published_at']):
        return 'account newer than first publication'
    if int(listing['case_variants']) != 1:
        return 'case variants'
    if listing['recorded_spelling'] != 'io.github.' + login:
        return 'spelling mismatch'
    if listing['has_holds'] != 'f':
        return 'moderation review'
    if previous is None:
        return 'first observation'
    prior = previous.get(name)
    if not prior or prior['observed_id'] != str(account_id) or prior['returned_login'] != login:
        return 'new or changed account'
    if prior['created_at'] != created:
        return 'inconsistent creation date'
    return 'same account observed twice'


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('inventory')
    parser.add_argument('output')
    parser.add_argument('--previous', help='Earlier observation CSV for comparison')
    args = parser.parse_args()
    with open(args.inventory, newline='', encoding='utf-8') as f:
        inventory = list(csv.DictReader(f))
    names = [row['namespace'] for row in inventory]
    if not names or len(set(names)) != len(names) or not all(
            re.fullmatch(r'io\.github\.[a-z0-9-]+', name) for name in names):
        parser.error('Expected distinct lowercase GitHub namespaces')
    previous = None
    if args.previous:
        with open(args.previous, newline='', encoding='utf-8') as f:
            prior = list(csv.DictReader(f))
        previous = {row['namespace']: row for row in prior}
        if len(previous) != len(prior):
            parser.error('Duplicate namespace in previous observations')
    rows = []
    for start in range(0, len(names), 200):
        rows.extend(observe(names[start:start + 200]))
    report = [(*row, review(row, listing, previous)) for row, listing in zip(rows, inventory, strict=True)]
    os.umask(0o077)
    with open(args.output, 'x', newline='', encoding='utf-8') as f:
        writer = csv.writer(f)
        writer.writerow(['namespace', 'returned_login', 'observed_id', 'created_at', 'observed_at', 'comparison'])
        writer.writerows(report)


if __name__ == '__main__':
    main()
