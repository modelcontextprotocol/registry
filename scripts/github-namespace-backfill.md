# Phased GitHub namespace protection

After activation, a GitHub write needs a name permission and a numeric ID. Existing servers can retain their exact names after a GitHub login changes, as described below. Use the user's ID for personal grants, the organization's ID for its owners and the repository owner's ID for Actions. Client requests, public reads, non-GitHub permissions and moderation are unchanged.

| State | GitHub write access |
| --- | --- |
| New namespace | The first successful publish binds its ID atomically. |
| Reserved at activation or explicitly deferred | Existing login rules. No write can bind or refresh a legacy reservation. |
| Matched | Only the observed ID. Historical ownership remains unverified. |
| Explicitly paused | No GitHub writes to this name until recovery. |
| Verified | Only the verified ID, which supersedes the snapshot. |

Matching protects against **subsequent** login reuse. It cannot rule out a takeover before observation. Deferred names remain exposed. Keep the advisory open while historical exposure remains.

Use PostgreSQL 15 or newer, Python 3.11 or newer and an authenticated GitHub CLI. Set `scripts` to the absolute scripts directory. Work in a private directory outside Git.

## Activate once on upgrade

**Upgrading a populated registry requires an operator step.** Migration 028 leaves one pending row while old replicas may still be running. The existing permission checks continue, including for previously issued tokens. No names are claimed in this phase. A fresh empty database starts enforcing immediately. If a test database already ran an earlier draft of migration 028, use a fresh disposable database for this rehearsal. Do not use the empty-database path to roll over a live writer fleet.

1. Rehearse on an isolated database. Check both API versions and authentication methods. Prepare the evidence for the legacy batch in parallel.
2. Roll the new release normally. Check all replicas, jobs, direct writers and issuers. Wait for old and terminating processes to disappear. Prevent automatic rollback to an older writer. After the last possible old token issuance, allow five minutes plus clock margin. Publishers can keep working.
3. Check `SELECT count(*) FROM github_namespace_rollout`. One means pending. With zero, verify the existing state and skip activation. Never recreate the pending row. Stop direct imports and out-of-band writers that bypass the Registry transaction before activation.
4. Run `psql -X -f "$scripts/github-namespace-activate.sql"` against the primary. Check the rollback and reservation count. Repeat with `-v apply=1` after approval. The transaction waits for in-flight GitHub writes and briefly queues subsequent ones while reserving all existing names, including those published during the rollout. A lock or scan timeout rolls back. Check the row and retry at lower traffic if still pending.
5. Confirm the pending row is gone and reconcile the reservations. New names now bind on first publish. Existing names stay on login permissions until reviewed below. Keep untracked imports out of the write path. Once activated, only compatible writers may run. For an incident, stop affected writes, retain the ownership data and restore a compatible build.

## Prepare a batch privately

```sh
umask 077
psql -X -q --csv -v ON_ERROR_STOP=1 -f "$scripts/github-namespace-inventory.sql" > inventory.csv
python3 "$scripts/github-namespace-observe.py" inventory.csv first.csv
```

Include withdrawn and deprecated listings. Refresh the inventory near cutover and repeat the observation with `python3 "$scripts/github-namespace-observe.py" inventory.csv second.csv --previous first.csv`. Reconcile account age, prior IDs, changed listings, grant spelling, holds, transfers and trusted original publisher evidence. Recheck unresolved names through the user and organization APIs. A 404 can reflect restricted visibility. Two matching observations alone cannot establish historical ownership.

Create a **separate** `reviewed-cutover.csv` with header `namespace,decision,login_id,observed_at,evidence`. Never import observation or investigation exports. Include every still-pending namespace once in lowercase. Use UTC timestamps within 24 hours and private evidence references. For matches use the observation timestamp, never a later file creation time. Record the decision time for unresolved names.

| Decision | login_id | When to use |
| --- | --- | --- |
| `match` | Positive ID | Stable, reviewed identity with exact grant spelling or an approved case-only difference. |
| `defer` | Empty | Missing evidence, changed account, unresolved spelling conflict, unresolved transfer or other uncertainty. Existing access continues. |
| `review` | Empty | Only for a separately approved write pause with a recovery plan. A failed lookup alone never authorizes a pause. |

Keep an access-controlled record of the file, approvals, exceptions, reviewer and next review date. Deferred rows retain null ownership and cutover fields. Use the following query after activation to reconcile the exact pending set before and after each batch.

```sql
SELECT namespace FROM github_namespace_owners
WHERE owner_id IS NULL AND cutover_at IS NULL
ORDER BY namespace;
```

## Renames and capitalization changes

The observation script flags spelling differences for review. Check every exact server name, including withdrawn listings and keys that differ only by case. Resolve historical ownership and transfer conflicts independently. Preserve the stored keys and versions. Do not merge or rewrite them.

After a rename or capitalization change, a current GitHub publish grant can publish new versions and manage status for an exact existing server name when its numeric ID matches the verified owner or, if absent, the reviewed cutover ID. An exact grant still takes precedence. Unbound and paused rows gain no additional access. New servers require the exact current grant spelling. Edit permissions, blocks and moderation are unchanged.

Wait for all writers to support this behavior before approving a case-only match. Older replicas can reject these updates during a rollout or rollback. Publishers should sign in again after a rename. Previously issued tokens retain their ordinary grants until expiry.

## Apply a reviewed batch

1. Reconcile against the pending set after activation. Defer uncertainty and new or changed records until reviewed. Coordinate manual moderation changes with the operator for this short transaction.
2. Run `psql -X -f "$scripts/github-namespace-cutover.sql"`. The default run rolls back. Check the names and counts against the approved file. After approval, repeat with `-v apply=1`. Missing names, stale files, ID conflicts and changes to prior decisions abort the transaction. The batch also rejects new matches for blocked namespaces or listings held or updated since observation. Refresh or defer and review again.
3. Verify every matched ID and approved pause. The pending query must return exactly the explicit deferrals. Check both APIs and monitor denials. For later batches omit completed decisions. Supply a fresh decision for every remaining pending name, including continued deferrals. An exact replay within the freshness window is safe. Never automatically replace an observed ID.

## Verify or recover

Record the namespace, previous and intended IDs, evidence, approval and results. Verify current account control or organization administration. Require a trusted record linking the original registry write to its authenticated owner or an approved recovery establishing a legitimate transfer. Public events, a login, repository ID or release alone are insufficient.

A rename never transfers a reservation to another ID. Recover unresolved reservations separately. For a transfer of the same login, verify both parties or follow maintainer-approved recovery if the prior owner is unavailable.

| Operation | Script and private input |
| --- | --- |
| Verify unbound names in small batches | `github-namespace-backfill.sql` reads `verified-owners.csv` with `namespace,owner_id,evidence`. Conflicting IDs abort the batch. |
| Approved change to one existing ID | `github-namespace-recovery.sql` reads one row in `approved-transfer.csv` with `namespace,expected_id,new_id,evidence`. Supply the verified ID or, if absent, the cutover ID. An intervening ID change aborts the transfer. |

Run the selected script with `psql -X -f` first. Confirm the scope, then repeat with `-v apply=1` only after approval. Re-read the row and verify access on both API versions. Reversal requires a fresh decision with the current ID as the expected ID. Never reset a namespace to login-only access.
