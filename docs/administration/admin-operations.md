# Admin Operations

This is a brief guide for admins and moderators managing content on the registry. All actions should be taken in line with the [moderation policy](../modelcontextprotocol-io/moderation-policy.mdx).

## Prerequisites

- `registry-admins` role in the [access repository](https://github.com/modelcontextprotocol/access#add-or-remove-a-registry-admin), and an @modelcontextprotocol.io account for registries that still use Google sign-in
  - If you are a maintainer and need access, ask in the Discord
- `gcloud` CLI installed and configured
- `curl`, `jq` and Python 3 installed
- `kubectl` installed with `gke-gcloud-auth-plugin` (for database access)

A takedown made with global registry edit permission places a hold on the affected versions. A moderator can also place a hold on a previously withdrawn version by setting its status to `deleted` again. Restoring the version clears the hold. A publisher's bulk status change fails in full if any targeted version is held. New versions are evaluated separately.

## Authentication

```bash
# Run this, then run the export command it outputs
./tools/admin/auth.sh
```

Where the stack file in `deploy/` has a `githubAdminClientId`, the script signs you in with GitHub in your browser, and the registry checks that you are in the `registry-admins` team. Otherwise it uses `gcloud`. Run it from an up-to-date checkout.

Set `REGISTRY_URL` to use another registry, such as staging. For one that isn't hosted by us, set `GITHUB_ADMIN_CLIENT_ID` to its own GitHub app, and only do this for a registry you trust, because it receives your sign-in code. Without that setting, the script uses `gcloud`, and only for a registry on this computer. Run the script on the computer where your browser is, and finish one sign-in before you start another.

## Moderation history and sweep review

Sign in with `tools/admin/auth.sh` and export `REGISTRY_TOKEN`. To review hosted sweep reports, the signed-in gcloud account also needs read access to that environment’s sweep logs.

```bash
./tools/admin/moderation.py queue
./tools/admin/moderation.py history
./tools/admin/moderation.py history --finding 42
```

`queue` imports the last seven days on its first run. Subsequent runs resume from the shared registry checkpoint with a day of overlap. Use `queue --days 30` to import older retained reports, `queue --no-sync` to read the stored queue, and `--all` to include reviewed findings. Production and staging have separate queues. Set `REGISTRY_URL` to select staging.

The importer checks each report’s finding count, reads individual pod log entries for truncated reports, and warns about incomplete sweep coverage. An open finding stays open until a moderator or an enabled automation rule records a decision. Verify the current listing and upstream evidence before taking action, including when reviewing older reports.

After acting or deciding to dismiss a finding, record the ID and revision shown in the queue:

```bash
./tools/admin/moderation.py review 42 1 actioned "Removed the version after confirming the OSV advisory"
./tools/admin/moderation.py review 43 2 dismissed "Verified a working distribution for this pin"
```

Repeating a sweep with the same evidence preserves the decision. A new advisory, changed status or changed recommendation reopens the finding with a new revision. A different package or pin gets its own finding. A stale decision returns HTTP 409. Marking a finding reviewed records the decision only; use the corresponding moderation operation to change a listing.

`history` lists committed admin status changes, edits, package removals, namespace changes and review decisions. The first output line counts distinct server versions placed on a moderation hold since history recording began. Retries and subsequent restores do not increase that count. It excludes actions taken before rollout and direct SQL changes. Existing clients can supply `X-Moderation-Reason` on status, edit and namespace operations. The namespace-block script accepts the same reason via `MODERATION_REASON`. A status message also supplies the audit reason when the header is omitted. Review decisions and package removals require a reason.

### Review endpoint reuse and enforce an exact watch

Global editors can watch a confirmed endpoint across publishers. A report, takedown or shared hostname never registers a watch. Check the original listing and independent evidence first. Select its zero-based remote index, including on a withdrawn version. Keep URLs, tokens and sensitive evidence out of the audit reason.

```bash
./tools/admin/moderation.py endpoint-preview org.example/tools 1.0.0 --remote-index 0 --incident 123 --reason "Confirmed incident"
```

The first call is read-only. It uses the indexed literal URL lookup across every version and returns the hostname, fingerprint, installation option counts, status and last moderation action. Review the matches and repeat the same command with `--watch REVISION` to register the watch. A changed selection requires a new preview. A watch lasts 90 days by default. Use `--days 1` through `--days 365` on both calls to change that. Registration and revocation record the reviewer and reason in moderation history.

```bash
./tools/admin/moderation.py endpoint-incidents
./tools/admin/moderation.py automation-preview
./tools/admin/moderation.py endpoint-revoke 42 --reason "Review complete"
```

Use the watch ID for revocation. Registration enables **preview only**. It cannot reject a publication, edit a listing, place a hold or block an account. Use the existing audited moderation operations for any approved corrections or withdrawals. Revoking a watch stops matching immediately and leaves separate moderation decisions intact.

Publication, editing and restoration compare stored remotes in the write transaction. The eight-hour sweep compares all listed remotes, including remote-only versions, against signed hash hints without probing endpoints. It rechecks current revisions on the registry. The `endpoints` section of `automation-preview` reports counts and new exact matches by incident. A missing section means there was no endpoint report, which can occur with no watches, unavailable hints, an incomplete sweep or an oversized submission. Newly discovered exact matches produce one grouped moderation alert after a successful sweep. Repeated observations of the same version are suppressed.

`endpoint-incidents` groups current matches by issue and watch. Exact HTTPS matches normalize DNS case, a trailing DNS dot and port 443 while preserving path and query. Different paths, templates with a fixed host and other tenants on the same host only prompt review. Dynamic hosts cannot be matched. A sole exact remote can suggest `would-hold`. A single verified package alternative can suggest `would-remove-reference` for up to nine hours. Mixed options, restored listings with a recorded restoration, ambiguous cases and groups over 100 require review. Deleted versions appear only in historical lookup.

Lookups, signed candidate lists and the dashboard each return at most 1,000 versions. A truncated lookup has no registration revision. Check `total` and `omitted` before interpreting results. Exact candidates take priority over host variants. The watch list is limited to 1,000 active endpoints.

#### Enable or disable enforcement for one watch

Only global editors can change a watch. First review the exact matches, current revisions, alternatives and other tenants in the response. Repeat the command with the returned revision and the same reason. A stale selection, different reviewer or incomplete dashboard prevents activation.

```bash
./tools/admin/moderation.py endpoint-mode 42 enforce --reason "Confirmed incident"
./tools/admin/moderation.py endpoint-mode 42 enforce --reason "Confirmed incident" --apply "$REVISION"
```

Activation rejects publications, edits and restores that include the exact watched HTTPS endpoint in any namespace. Removing it is allowed. No existing listing changes during activation. A subsequent complete signed sweep can hold an active version whose only installation option is that exact endpoint. A watch change, stale listing, omitted candidate, unverified sweep, restoration, alternative option or incident with over 100 matches prevents a hold. The normal verification window, publish lock, audit history and shared daily hold limit apply. Check `endpoints.holds` for action IDs. A candidate without an action ID was not applied.

The global pause suspends both write rejection and automatic holds. To stop enforcing one watch, run `endpoint-mode 42 preview --reason "Under review"` and repeat with `--apply` and its new revision. Expiry and revocation also stop enforcement. Undo each applicable hold separately with `automation-undo ACTION_ID --reason "Incident cleared"` after disabling the watch. This leaves namespace blocks and the other rule switches unchanged.

### Review repository availability

Run `./tools/admin/moderation.py repository-preview` to see the latest exceptions and coverage. The full `automation-preview` includes healthy samples. A missing repository section means no evidence was delivered. Repository checks are preview only. They never create actionable findings, change listings, reject writes or switch a policy.

- **Image repositories.** After the ordinary image sample, check up to 24 distinct Docker Hub or GHCR repositories with ambiguous manifests or missing tags lacking a control. Use anonymous credentials scoped to one repository and read only bounded tag metadata. The extra pass has eight seconds and shares the existing provider limits. A plain 404, 401, 403, timeout, provider throttle or missing tag cannot establish repository loss.
- **GitHub sources.** Sample up to eight distinct public GitHub source URLs per sweep, using the most recently updated active version per source. Four of the existing 32 GitHub metadata requests are reserved when sources exist. A single move to a numeric GitHub API repository URL is allowed. Check `sourceChecked` against `sourceTotal`. A GitHub 404 can mean private access. A source outage alone never justifies removing an installation.
- **Confirmation.** Require the same unchanged listing in consecutive complete samples 6–36 hours apart with two distinct healthy repositories on the same provider in each. For an image, both manifest and repository must return explicit `NAME_UNKNOWN` errors and no sibling image can be healthy. Confirmed means publicly unavailable. Private access and deletion can look alike.
- **Continuity.** Compare GitHub repository and owner IDs, canonical names, and sampled OCI ownership labels. Changed identities, moves and reappearance trigger review. An image label is a publisher declaration. It cannot establish account ownership. The baseline tracks up to 8,192 keys and expires after 90 days without observation.
- **Alternatives.** Reuse package verification and the bounded MCP handshake budget, with existing findings first. A single verified alternative can support a reference-removal preview. A historical version with only the unavailable image can suggest a hold. A latest version without an alternative, website setup, multiple options and ambiguous evidence require review.

The signed report is capped at 512 repository rows and 64 retry hints. Check `imageInconclusive` and `omitted` before interpreting the sample. Incomplete evidence interrupts confirmation. The eight-hour schedule is unchanged.

### Publisher history and revalidation

Use the public status message for a safe explanation of a hold or deprecation.
For a listing edit or package removal, send an optional `X-Publisher-Message`
header with a short explanation of the correction (up to 500 characters).
Keep private context in `X-Moderation-Reason` or the package removal reason.
The publisher view excludes actors, internal notes, finding reviews and
before-images. It shows a standard explanation, any publisher message and
changed coordinates recorded with the write. A takedown lists the references
on the version. It does not imply that each reference was individually unsafe.

A publisher's `revalidation-request` appears in the existing admin history.
Check the current hold, publisher identity and independent evidence before
restoring anything. The request has no authority to undo an action. Duplicate
requests for the same listing revision return the same history entry.

Only an unchanged hold written by `broken` or `image-hold` can participate in
the reinstatement preview. The standard recovery rotation takes priority.
Older requested actions can use remaining slots for one check within seven
days, under the same 48-target limit and provider cooldowns. Requests cannot
supply probe destinations. A fresh positive result raises the existing
recovery alert and appears as a candidate for up to 36 hours. A missing or
inconclusive result is never proof of recovery. Changed listings supersede
the request. Manual holds (including MCPB), malware and blocked endpoints
always require moderator review.

### Review repository moves and publisher notices

Run `./tools/admin/moderation.py repository-preview` and inspect `followUp`. These previews have no action IDs. They cannot change a listing or block publication.

- **Migrations.** When a sampled GitHub source redirects to another listed source, the sweep tries to check both within the same request budget. Both server names must match the repository paths under the same GitHub namespace. The repository and owner IDs must agree. The destination must have a newer active latest version. Subfolders, conflicting IDs and more than 20 active original versions disqualify the proposal.
- **Deprecation preview.** Inspect `migrations[].versions`, `replacement` and `statusMessage`. A verified installation option other than MCPB is required to progress from `review` to `wait`. Two consecutive complete samples 6–36 hours apart with unchanged versions can yield `would-deprecate`. Verify publisher intent independently before using the admin status workflow for each original version. Leave the replacement versions untouched.
- **GitHub username changes.** A `username-changed` check means the repository name stayed the same and the owner ID matches either the verified original namespace or an earlier direct observation of the same repository and owner IDs. Namespace matching ignores case. A redirect or a legacy cutover record alone cannot prove continuity. The preview advises checking the repository URL and installation references. It does not update a listing, grant permissions or propose a deprecation.
- **Security review.** Inspect `escalations` for ownership transfers, changed identities and conflicts with a namespace binding. These trigger a moderation warning and suppress migration proposals while the risk remains in the repository history.
- **Publisher notices.** The preview retains all distinct `notices` about repeated availability failures, moves and possible migrations from the bounded sweep samples. Older reports may include `omittedNotices` for notices beyond the former 100-notice limit. Authenticated online validation can show up to five warnings for the same server while the affected versions remain active and unchanged. Notices expire with the next comprehensive report or after 36 hours, whichever comes first. No email or webhook is sent.

### Sweep summary

Run `./tools/admin/moderation.py summary` with the same credentials as `queue`. It imports hosted reports, prints the latest sweep time and coverage, and compares it with the most recent review decision by any moderator in that registry. `sweepSinceLastReview` is null before the first decision. A partial sweep or unanswered package checks are visible in `coverageComplete` and `existenceUnknown`.

`latestFindings` counts distinct findings in the latest report. Each appears once:

| Field | Current review state |
| --- | --- |
| `new` | Open, never reviewed, first seen after the last review (or before any reviews exist). |
| `reopened` | Open again after a previous review decision on that finding. |
| `stillOpen` | Open, first seen before or at the last review, with no previous decision on that finding. |
| `alreadyHandled` | Already reviewed at its current revision. |

`openFindings` and `totalOpen` include the backlog from earlier reports. A repeat summary can therefore show an empty queue alongside findings in the latest report.

### Ecosystem coverage dashboard

Open **Registry Sweep Coverage** in Grafana or run these read-only commands after signing in.

```bash
./tools/admin/moderation.py coverage
./tools/admin/moderation.py coverage --details
```

Coverage panels use the latest signed preview in the selected window. Compare its run ID with the CLI.
Provider traffic panels show the most recent job, even when it could not deliver a signed report.
Look for throttled responses, retries and deferred requests before interpreting a sudden drop in coverage.
A missing report or an older release can leave the dashboard empty. Always check the observation time.
The CLI reads the latest signed report directly. The admin API returns the same data in `coverage`
on the sweep preview and archived runs. No coverage command applies changes.

Each row counts active package references across listing versions, including older versions. Repeated transports for the same package on one version count once. A version can use several packages. The existing `coverageComplete` flag describes the original OSV and project sweep. Check these additional counters separately.

| Column | Meaning |
| --- | --- |
| Verified | The exact release or artifact was available. This alone says nothing about safety or ownership. |
| Skipped | An unsupported reference, an ineligible source, or work outside the current batch or time budget. |
| Unknown | No trustworthy answer, including authentication errors, timeouts, rate limits and incomplete metadata. |
| Waiting | A missing project, pin, image or bundle awaits confirmation. A large upstream loss stays here for review. |
| Confirmed | Identical missing evidence for the unchanged listing in consecutive complete observations 6 to 36 hours apart. |
| Review | A malware match, yanked crate, known unlisted release, digest mismatch or missing or changed ownership label. |

These six columns sum to the active reference count. OSV checks and sampled integrity checks overlap these totals.
Deferred artifact checks are included in skipped or unknown. A cached integrity check still needs a fresh
availability response. Cached checks are counted separately from newly verified hashes and labels.
Every eight hours the sweep rotates through older images and bundles, prioritizing recent publications
and previously flagged artifacts. A missing observation during rotation cannot confirm a previous issue.
OCI and MCPB have no OSV coverage. Digest changes on mutable image tags appear separately in `tagChanges`.
Review those changes with the publisher before interpreting them as a compromise.

Use `--details` to see listing versions, package identifiers and evidence. Each entry in `checks` refers to
the zero-based `issue` index in `issues`. For confirmed missing references the preview suggests holding a sole install
or reviewing the alternatives. With one package and verified hosting, a supplemental check can suggest removing
just the reference. The MCPB preview groups multiple installation options by listing version. The extra checks also revalidate explicitly named
Cargo and NuGet malware releases. Inconclusive checks never authorize cleanup. Review omitted counts before assuming
the displayed examples cover an entire incident.

### Review missing GitHub bundles during widespread failures

When at least 50 sampled GitHub repositories have missing downloads and their share exceeds 10%, normal bundle confirmation stops. The `bundle-preview` command can still show a potential hold marked `outagePreview`. These observations remain in the waiting totals and produce no findings, publisher notices or automatic actions.

This preview requires a majority of healthy repositories, at most 10% unknown results, two successful download controls and a successful GitHub API control. The sweep checks repositories with a sole installation option within the existing metadata budget. It prioritizes repositories shared by multiple versions for half the sample and rotates both groups across pairs of sweeps. Throttling, low quota or a failed control suppresses the preview. A public repository with a missing release alone does not qualify.

Two consecutive complete reports 6–36 hours apart must agree on the exact listing, missing download and unavailable repository. The registry then rechecks the active listing. A changed listing, another installation option or a different source repository prevents a hold suggestion. A 404 may indicate a private project. Verify public availability again before applying a temporary hold through the admin workflow.

### Confirm missing npm releases

The registry creates a `missing-release` finding when the same exact npm release is absent
in two consecutive complete signed sweeps 6 to 36 hours apart. Both sweeps must include all
missing npm references and pass the provider health checks. The active listing must be
unchanged and have one public npm package, no remotes and no setup website. Versions
with alternatives stay in the coverage preview. Log imports cannot create these findings.

Before a hold, the registry fetches fresh npm metadata for both the project and the pinned
release. The project must still list other valid releases, the pin must be absent, and the
release endpoint must return 404 or 410. Conflicting results, rate limits and connection
failures leave the finding for review. The `broken` rule controls these holds. Check the
verified decision and action ID in `automation-runs` and use the standard undo workflow.

### Review website setup options

A version can legitimately provide [manual setup instructions](../reference/server-json/official-registry-requirements.md#installation-or-connection-information) through `websiteUrl` alone. The signed sweep samples setup websites, including website-only listings. It prioritizes sites shared by versions of a server with a current malware hit. When a package is missing and a website is the remaining option, the registry routes the finding to `review` from the first observation. This also applies to the MCPB preview once missing bundles are confirmed.

Read `websiteCheck` in `coverage --details`. The sweep looks for MCP setup instructions in public page text. A `setup-hints` result suggests a possible installation path. Check that the instructions work for this server and version. A generic homepage, a login prompt, a failed request or an unvisited page leaves the result uncertain. None of these outcomes authorizes a hold or package removal.

A `website-malware` finding means a setup command or MCP client example mentions a package covered by an active OSV malware advisory. Check the listing’s current website, command, package name and linked advisory before deciding whether to place a hold. A pinned release must appear explicitly in the advisory. An empty `package_version` means the command did not identify an exact release. The registry version cannot establish which package release users would receive.

These matches count separately under `website_matches`. They always require manual review, even with enforcement enabled. The approval workflow cannot apply them. A skipped page, failed request or later sweep without a match does not dismiss an existing alert.

The registry rechecks the listing before approving or applying a broken-package hold, including for reports produced before website checks were available. Confirmed malware still follows the advisory rules. A verified hosted endpoint can still support removal of a broken package while preserving the website.

### Preview setup alternatives

Run `python3 tools/admin/moderation.py setup-preview` to read the latest signed
plan. The command groups website reviews by server, package, setup page and
installation instructions. Each group lists exact finding IDs, revisions,
listing versions, package pins and evidence. Older reports without setup
evidence have no groups. There is no apply option.

- `wait` needs a repeat in another complete, healthy sweep 6–36 hours later.
- `would-remove-reference` suggests preserving the website when the tagged
  README describes local app setup and GitHub lists a matching installer.
  Check the publisher's instructions and the working alternative before
  removing a package. A publisher may still advertise the missing launcher.
- `would-hold` suggests withdrawing a historical PyPI version whose exact
  pin has no files, when both guides install an unpinned package and the
  matching GitHub release has no assets. Check for other setup routes first.
- `review` covers ambiguous, conflicting, stale and incomplete evidence.
  `resolved` indicates a later admin action on that version.

These suggestions leave the underlying decision in manual review. They cannot
authorize automation or approval. The signed sweep never executes release files.

#### Preview a local CLI alternative

Use `./tools/admin/moderation.py setup-preview` to inspect `cli` on each version.
For a missing npm package, the sweep can recognize a different executable when
the publisher's GitHub setup page and the same README at the listing's release
tag both name it in a literal MCP client registration. The listing must point
to that repository's `blob/main/.../README.md`, match the publisher namespace,
have no remote, and use the same release version as the missing npm pin.
Both guides must document `--disable-run`. The sweep checks GitHub's release
digests against the tagged `SHA256SUMS` file and records eligible archives.
It checks at most two such candidates within the existing time, rate and
document budgets. Missing evidence leaves the finding in review.

To test one eligible finding, use the following read-only command on a
disposable machine with a supported sandbox. Replace `FINDING_ID` with its
numeric ID.

```bash
./tools/admin/moderation.py setup-preview --verify-local FINDING_ID
```

This opt-in check runs third-party code. Use an unprivileged account on
macOS with `sandbox-exec` or Linux with Bubblewrap and permitted unprivileged
user namespaces. Keep host security controls enabled. If isolation is
unavailable, the check stops. The ordinary preview does not run binaries.

A healthy repeat within the latest report is required. The report must be
at most eight hours old. The admin client checks the open finding revision
and active public listing before and after a successful probe. The worker
receives no registry token. It downloads one matching macOS universal or
Linux x86_64/aarch64 tarball, checks its size and SHA-256, and accepts a
single native executable only. The executable runs offline with an empty
workspace, fixed arguments and a seven-second timeout. The client sends
`initialize`, `notifications/initialized` and `tools/list` only.

A matching server identity, exact version and valid tools can yield
`would-remove-reference` in this local preview. The result is not persisted.
Checksums and MCP discovery do not establish that software is safe to use.
A failed or inconclusive probe cannot produce a takedown recommendation.
Review the setup guide before making any separate admin edit.

### Outbound limits for hosted endpoints and websites

Publishing and authenticated online validation share a PostgreSQL budget
across API replicas. Migration 036 adds the reservation table. The budget
covers optional MCP discovery and setup page checks. Package ownership,
malware screening and required address validation remain independent.

| Scope | Maximum reserved HTTP requests per rolling minute |
| --- | ---: |
| Hostname across all paths and addresses | 12 |
| Pinned IP address across all hostnames | 24 |
| Publisher namespace across servers and versions | 30 |
| All replicas combined | 120 |

The API reserves three requests for MCP discovery or one for a website
before contacting the destination. It resolves public HTTPS destinations
once per probe and charges the IP it will dial. It suppresses another
probe with the same method, host and path for five minutes across publishers,
including during the first probe. A website GET and an MCP POST at the
same URL can both run under the shared quotas. It never shares responses or credentials.
Reservations contain only fingerprints, counts and times. Subsequent
admissions prune expired rows.

HTTP 429, 5xx or a Retry-After header starts a cooldown for both the
hostname and address. A 403, 404 or 410 with zero remaining quota in
`RateLimit-Remaining` or `X-RateLimit-Remaining` has the same effect.
The API waits at least one minute and honors longer
retry hints up to ten minutes. A shared IP can affect unrelated tenants.
A missed reservation or an unavailable budget leaves the check inconclusive.
Look for `publication probe deferred` and `budget_error` in the API logs.
A cooldown write failure logs `publication probe cooldown unavailable`.
The original reservation still counts against all limits.

The comprehensive sweep uses an independent allowance so publications
cannot exhaust its checks. Its existing probe limits still apply. MCP,
website and OAuth requests together can start at most 64 HTTP requests per
host and 64 per pinned IP per run. A throttle stops both destinations for
the remainder of the run. Skipped probes cannot verify an installation or
justify a takedown.

### Preview hosted alternatives that require OAuth

Run `python3 tools/admin/moderation.py oauth-preview` with the usual admin
credentials to read the latest comprehensive sweep. This command makes one
admin read. It never imports findings, contacts a publisher or applies edits.

A protected endpoint can return HTTP 401 even when it works. For a broken
npm or PyPI pin and one streamable HTTP endpoint without custom headers,
the report shows five checks.

1. The Bearer challenge points to same-origin protected resource metadata.
   The exact resource, issuer metadata and S256 support agree.
2. The endpoint matches the publisher's reverse DNS namespace or an operator
   has verified the publisher and configured an exact grant. GitHub namespaces
   always need an explicit grant.
3. Another active version of this server already uses the exact endpoint as
   its sole remote and has no packages or custom remote headers.
4. Two consecutive complete sweeps 6–36 hours apart agree on the finding,
   listing revision, discovery fingerprint and evidence.
5. An authorized MCP client completed initialization and listed valid tools.
   The sweep never invokes a tool.

Only a matching, unpaused verification with a package-removal revision and
all five checks can show `would-remove-reference` in this report. The exact
package, pin and listing revision must have confirmed coverage. A provider
block, even one recorded during verification, or a later listing change
keeps the case in review. A recorded hold or removal of that reference
appears as `resolved`. This diagnostic cannot authorize automatic edits
or `automation-approve`. The usual public handshake requirements still apply.

#### Optional publisher grants

By default the sweep has no credentials. Public discovery accepts only
an issuer under the same registrable domain. To attest to a publisher,
independently verify it controls the endpoint and trusts the issuer.
Mount a read-only JSON secret on the comprehensive sweep worker only and
set `MCP_REGISTRY_SWEEP_OAUTH_GRANTS_FILE` to its path. This expired example
illustrates a publisher binding without credentials.

```json
[
  {
    "server": "io.github.example/demo",
    "endpoint": "https://mcp.example.com/",
    "issuer": "https://login.example.com",
    "expiresAt": "2020-01-01T00:00:00Z"
  }
]
```

An optional `token` must be a dedicated bearer token scoped to discovery on
that exact resource. Set `expiresAt` within one hour and no later than token
expiry. Never supply registry credentials or personal tokens. The worker
does not acquire or refresh tokens. Rotate the secret before each sweep.
One short-lived grant cannot cover two qualifying observations.
The worker sends a token only on MCP requests to
the granted URL. Metadata requests are anonymous. The signed OAuth evidence
contains a fingerprint and check results, never tokens or tool contents.

The signed comprehensive sweep shares checks across versions of a server
and caps extra work at eight server and endpoint pairs, eight seconds and
16 HTTP requests total. It starts at most two requests per second and
allows up to six per hostname and six per pinned IP across aliases.
The worker interleaves endpoints with eligible operator grants and public
discovery. It keeps the order stable for two scheduled observations, then
rotates priority to give later candidates a turn. Throttling stops further
requests to that host and IP. A timeout, missing evidence or exhausted
budget cannot justify an edit.

### Preview missing container tags

Run `python3 tools/admin/moderation.py image-preview` with the same admin credentials as
`coverage`. The output groups references by server and version. The command only reads
the latest sweep. Image checks have no finding ID, so `automation-approve` cannot select
them. The independent `image-hold` and `image-remove` switches default to off, including
when `broken` or `remove` is already on. Inspect `rule`, `deferred` and `actionId` on each
version. Use the action ID to [reverse an applied change](#review-and-recover).

A confirmed tag needs two complete signed sweeps 6 to 36 hours apart with an unchanged
listing. Each sweep requires an anonymous pull grant, an explicit `MANIFEST_UNKNOWN`
response to GET, a healthy separate tag in the same repository and a final 404 from HEAD.
A missing control, incomplete digest index, omitted evidence, provider throttle or exhausted
quota prevents confirmation. The next sweep reserves space for repeat checks and
prioritizes other listed tags in the same repository. A skipped or inconclusive tag
can retain priority, but confirmation still requires two consecutive qualifying reports.
An older tag without a priority hint may take several sweeps to enter the sample.

After security checks, the registry shares live listing checks among container images,
MCPB bundles and other packages. A confirmed tag without a current listing check stays
in manual review. Its preview can change once the registry verifies the remaining options.

For Docker Hub and GHCR the coordinated job also checks a bounded tag list, even
when the sample includes a healthy sibling. The list must not contradict the absence.
The job verifies a distinct version tag separately with a successful HEAD and a valid digest.
The tag list cannot establish absence. The sibling proves the repository is reachable
and never counts as an alternative installation or a replacement for the missing tag.

- `would-hold` requires a historical active version with a single missing image and no remote or website.
- `would-remove-reference` lists the exact references proposed for removal. Check the retained
  package indices or verified hosted protocols. The remaining listing must pass validation.
- `review` includes website-based setup, current versions without an alternative and
  ambiguous cases. A public setup page returning 404 or 410 appears as `not-found`.
  Check the publisher's repository for manual installation instructions.
- `wait` means the evidence is insufficient. A missing sample does not count as confirmation.
- `resolved` means the latest matching admin action after the sweep and the current listing
  agree on a hold or removal. Each reference links to its moderation history ID. An unrelated
  edit or restore sends the version back to review.

The admin read also exposes these updates in `coverage --details`. The signed evidence and
archived decisions stay unchanged. Automatic actions are limited to explicit numeric
or `v`-prefixed version tags on Docker Hub and GHCR. Immediately before signing, the
sweep repeats HEAD for those tags under the same provider limits. The job refreshes
expiring anonymous pull tokens by repository. A failed refresh, an authorization
error or a recovered tag invalidates that tag’s evidence. A throttle or exhausted quota
on either provider prevents all image actions for that run. Older reports without
`imagesRechecked` stay in preview.

Within two minutes of signing, the registry locks each listing and verifies its revision,
moderation history and complete set of affected references. A competing finding, restore
or undo blocks the change. Holds additionally require a different active latest version.
Image removal requires a verified non-MCPB package or a successful hosted MCP handshake.
If the only verified alternatives are MCPB bundles, the sweep reports `review` even when
their checksums match. Missing repository diagnostics and changes in ownership or image
digest remain review-only.

### Preview MCPB cleanup

Run `python3 tools/admin/moderation.py bundle-preview` with the same admin credentials as
`coverage`. The command reads the latest signed preview once. It has no apply mode.
It groups missing bundles by server and version, lists the affected URLs and pins, and
shows the exact proposed removals. Check the observation time, warnings, policy limits
and listing revisions before reviewing any group.

A GitHub bundle must fail both HEAD and GET at the original URL. The sweep counts
distinct repositories to detect widespread outages. It also checks downloads from two
other healthy repositories and looks up the affected repository or release in the
GitHub API. A 404 can mean a private repository. It establishes public unavailability
only. A conflicting asset record, low API quota, missing controls or incomplete checks
cannot produce a confirmed proposal. Confirmation requires two matching complete
observations 6 to 36 hours apart. Earlier HEAD-only snapshots cannot qualify.

The preview re-reads the active listing and verifies its revision. It suggests a hold
only when every listed installation option is a confirmed missing bundle. For an edit
it validates the remaining listing and requires a verified package or a successful MCP
handshake with tool discovery. A sibling bundle needs a matching hash and an image
needs a matching ownership label. An unverified option stays in place. The package
indexes and protocol positions refer to the original listing, starting at zero.
Unconfirmed rows wait. Confirmed rows outside the remaining verification budget
or without a verified alternative stay in review. Recheck the live listing before
making any change.

MCPB observations stay in preview and cannot trigger enforcement or supply action IDs.
Existing OSV and missing-project findings can appear independently in the normal queue.
Inspect the [deployment settings and limits](../../deploy/README.md#ecosystem-coverage-preview) when coverage drops.

### Automatic moderation preview

When [signed delivery](../../deploy/README.md#automatic-moderation-preview) is enabled, each sweep imports its full findings and saves a snapshot of the open queue. Run `./tools/admin/moderation.py automation-preview` as a registry admin to read the latest snapshot. This needs no Cloud Logging access. The endpoint returns 404 before the first delivery.

Check `observedAt`, `paused` and each decision's `requiresApproval` flag first. The plan flags incomplete coverage, a report older than 36 hours and excessive proposals. Each decision includes the finding ID, revision, evidence, whether the latest report included it, and the reason for the recommendation.

If one server or package project accounts for more than 20 proposed broken-version holds, 100 reference removals or 100 dismissals, its cleanup proposals require admin approval. PyPI spelling variants count together. The original proposals stay visible, and verification routes them to `review` even if an upstream check fails or the group later shrinks. This restriction follows each open finding revision. Unrelated proposals still face the aggregate limits and all other safety checks.

A sweep proposing more than 20 new missing npm release holds routes the entire group to individual review. The same finding revisions stay manual on later runs. Unrelated rules still run within the usual aggregate limits.

For these groups, compare the affected versions with current upstream releases and installation options. The registry checks fileless PyPI releases against the install index and release metadata together. This supplemental evidence is for review only. Use the existing admin operations on the exact approved versions and record their finding revisions. There is no automatic approval on a later sweep. Always inspect the audit history before retrying a partially completed set.

| Recommendation | Meaning |
| --- | --- |
| `verify-malware` | Check the current advisory and exact affected versions. The advisory can change after the sweep. |
| `review` | Missing evidence, an ambiguous package, or other installation options need inspection. |
| `wait` | A broken npm or PyPI pin needs a second matching observation in consecutive complete sweeps 6 to 36 hours apart. A listing update resets confirmation. |
| `would-hold` | The repeatedly broken package is the only installation option and the listing has no setup website. |
| `would-remove-reference` | Preserve hosted URLs. Check the verified decision for evidence that discovery succeeded. |
| `would-dismiss` | The listing or flagged package reference is no longer public. |

Read the nested `verification` for the registry’s second pass. If this field is absent, verification has not completed for this report. The initial decisions remain visible for comparison. The registry checks explicit current OSV releases across all public versions of each affected server, reconfirms missing projects and pins, validates the remaining listing and checks dismissal eligibility. It compares open revisions again before saving results.

- Inspect `verification.paused` first. The registry adds a pause after 26 hours without a new observation, on an expired verification budget or when a safety limit is exceeded.
- Check `needsAttention`, `additionalAffectedVersions` and `newOpenIds` for exceptions. A confirmed malware match always requires attention.
- The signed sweep automatically checks eligible public Streamable HTTP alternatives for missing packages and releases. It sends `initialize`, `notifications/initialized` and `tools/list` without listing headers or credentials. It never calls tools. A successful result confirms tool discovery for the exact URL and listing revision in that sweep.
- `hostedStatus` follows the order of the remaining remotes. A zero means the probe was skipped or inconclusive. A successful handshake includes the negotiated version at the same index in `hostedProtocols`. HTTP reachability alone is insufficient. If no verified alternative remains, review the listing. Always request a fresh preview before a manual edit.

Reading a snapshot never applies changes. New installations start in preview mode. Automatic actions require an enabled rule and fresh signed delivery. Check `verification.applied` and individual `actionId` fields for changes made during delivery. Subsequent moderator decisions appear in `queue --no-sync`.

### Approve selected sweep actions

As a global editor, you can approve specific verified actions while automatic enforcement stays off. Read the latest signed preview and choose 1 to 100 distinct finding IDs from `verification.decisions[].id`. Use `verification.runId` for the run. For example, to preview findings 42 and 43 from run 15, run these commands.

```bash
./tools/admin/moderation.py automation-preview
./tools/admin/moderation.py automation-approve --run 15 42 43
```

Inspect each finding, server, version, proposed action and supporting evidence in `selection.actions`. Only verified holds, package removals and dismissals are eligible. Coverage observations without a finding ID, oversized groups marked `requiresApproval`, and decisions routed to individual review stay outside this flow.

The latest complete, unpaused run is eligible for up to eight hours after observation. Reference removals require signed MCP handshake evidence less than ten minutes old. Preview and apply both recheck the relevant advisory or package availability and the live listing. Neither command contacts hosted endpoints.

To proceed, set `REVISION` to the top-level `revision` from the selection you reviewed. Repeat the same selection as the same editor before `expiresAt`, at most ten minutes after preview.

```bash
./tools/admin/moderation.py automation-approve --run 15 42 43 --apply "$REVISION" --reason "Reviewed both affected releases"
./tools/admin/moderation.py history --finding 42
```

The registry applies the entire selection or none of it. A conflict requires a fresh preview. If the response is lost, check history before retrying. Each approval records the editor, private reason, run and action ID. The original signed snapshot and rule switches stay unchanged. Use the returned `decision.actionId` to [undo an individual action](#review-and-recover).

### Runtime moderation controls

Migration 025 starts every runtime switch off. No date, deployment, old report or log import activates a rule. The registry reads the shared policy without a restart. Sign in as a global editor and select the intended registry before making changes.

```bash
./tools/admin/moderation.py automation-policy
./tools/admin/moderation.py automation-runs --limit 7
./tools/admin/moderation.py automation-rule broken on
```

All three commands above are read-only. The last prints the current revision and proposed switches. Review them before repeating the command with `--apply-revision REVISION --reason "reason for change"`. Each write changes one switch. A stale revision returns 409. Inspect the new policy before retrying.

| Switch | Effect when enabled |
| --- | --- |
| `pause` | Suspend all runtime rules while keeping their settings and continuing signed verification. Use `automation-rule pause on` with the reviewed revision and reason to stop, then `pause off` to resume. |
| `malware` | Hold only an observed active listing with a current advisory naming the exact public package release. Additional affected versions pause the batch. Stale malware findings require manual review. |
| `broken` | Hold an unchanged active version whose sole install option is still unavailable after two matching complete observations and a fresh upstream check. Includes [missing npm releases](#confirm-missing-npm-releases). |
| `remove` | Remove the single broken package after validating the remaining listing and verifying a hosted alternative through a matching signed MCP handshake with tool discovery. Preserve every hosted URL and header. |
| `image-hold` | Hold a historical version whose only installation is a [confirmed missing image tag](#preview-missing-container-tags). |
| `image-remove` | Remove confirmed missing image tags together when the remaining listing is valid and retains a verified non-MCPB package or hosted MCP endpoint. |
| `dismiss` | Close a non-malware finding only if the listing or reference is still absent under the publication lock. |
| `publish` | In registry validation mode with the deployment set to report, refuse publishes and edits matching the existing OSV malware check. Explicit deployment modes `off` and `enforce` remain authoritative. An unavailable OSV service still falls back to scheduled scanning. |

Policy changes affect subsequent requests. A change during verification pauses the report. Incomplete checks, unknown package availability, new findings outside the snapshot, stale evidence and exhausted limits stop the batch. Automatic actions and explicit sweep approvals share rolling 24-hour ceilings of 20 holds, 100 edits and 100 dismissals. Lower configured limits also apply. Manual routing stays in force. Automatic delivery defers a changed listing or finding individually. Database failures roll back the entire action batch.

#### Provider safety and recovery alerts

Read `./tools/admin/moderation.py automation-preview` for the latest signed plan and
`automation-runs --limit 7` for prior decisions. The following fields are optional on older runs.

| Field | How to use it |
| --- | --- |
| `safety.blocked` | Providers with throttling, quota exhaustion, repeated failures or a failed known-good control. Wait for healthy observations before acting on missing releases. |
| `safety.checked` | Action IDs visited by the bounded recovery pass. A timeout or inconclusive result does not prove a package is still missing. |
| `safety.recovered` | Action IDs with evidence of a returning installation or explicitly withdrawn malware advisories. Review the original run and the publisher before undoing anything. |

Before applying a missing-package hold or edit, the registry checks the project and
release metadata plus npm's distribution tags or PyPI's installation index. The approval
path repeats those checks. Disagreement keeps the listing under review. Existing limits,
pauses, manual review and the 6–36 hour evidence window still apply.

Each scheduled sweep checks up to 48 unchanged, unreversed package or image actions
from the last seven days, starting with those checked least recently. The checks use
public package metadata, image manifest headers or explicit OSV withdrawals. Endpoint
blocks and dismissals are outside this check. A returning package may have changed
owners. The registry records a recovery once per action and alerts moderators for
review. It never restores a listing or unblocks a publisher automatically.

#### Review and recover

Read `automation-runs` for the private decision history since migration 025. Page backwards with `--before RUN_ID`. Check the policy, pauses, finding revisions, deferred reasons and action IDs. The original observation stays immutable. Use `history` for later policy changes and reversals. Keep the output private.

Review the exact action and confirm that restoring a previously flagged version or reference is safe. Run `./tools/admin/moderation.py automation-undo ACTION_ID --reason "reason for reversal"` to undo that one change. This restores the previous status or package data where applicable and reopens any associated finding. A subsequent edit or review revision prevents recovery with an HTTP 409. The reopened revision requires manual review, even on a later sweep. After a publication refusal, the publisher can retry once the cause is resolved.

Before enabling a rule, compare its proposals against independent checks and exercise an isolated positive case, an ambiguous case, an emergency pause and recovery. Verify alert delivery and the audit trail. Keep rules without sufficient evidence in preview.

### Rehearse moderation rules

Run `python3 tools/admin/verify_preview.py` using the same login to evaluate the latest signed preview against the open queue and current upstream evidence. This local command has no apply mode. Each decision records the exact finding and revision. The rehearsal routes `requiresApproval` entries directly to review and skips their network checks. A nonempty `paused` list stops the entire proposed batch. `needsAttention` flags malware, groups requiring approval, changed or ambiguous evidence, unrepresented open findings and paused batches.

- For malware, check explicit versions in current OSV records and compare every public version of that server. `additionalAffectedVersions` identifies listings outside the proposed holds. An advisory range alone always requires review.
- For a broken package, recheck upstream metadata and the live listing. A proposed edit also needs a successful package-removal preview. The rehearsal uses the signed snapshot’s handshake evidence for the current listing revision. It never contacts listed endpoints. Earlier snapshots without this evidence leave hosted alternatives unverified.
- For a dismissal, recheck eligibility against the saved finding revision. Skip items that a moderator has already closed.

Use `--manual malware`, `--manual broken`, `--manual remove` or `--manual dismiss` to send individual rules to review. Try smaller batch limits with `--max-holds` and `--max-edits`, or simulate a stop with `--pause`. These settings affect one rehearsal only. Keep the output private because it contains moderation evidence.

### Preview and dismiss stale findings

First run `summary` or `queue` to import the latest report. Preview the stored open queue and save it to a new file:

```bash
./tools/admin/moderation.py dismiss-stale --preview sweep-preview.json
```

The command prints the same JSON it saves. Inspect the `findings` array for the exact ID, revision, server, listing version, ecosystem, package, pin, sweep evidence and proposed dismissal reason. The `skipped` array identifies findings that still need review, changed during preview, or could not be checked. Previewing makes no review decisions.

A version that is no longer public qualifies. For a public version, a removed package qualifies, as does a fileless PyPI pin replaced by a different exact release. Equivalent package names and release spellings still match. A finding about a missing project stays open while the listing references that project at any version. Malware and unchecked findings on a public listing stay open while it still references the package. A live reference whose upstream availability might have changed needs individual review.

After inspecting the file, apply it to the same registry:

```bash
./tools/admin/moderation.py dismiss-stale --apply sweep-preview.json
```

Apply checks only the saved candidates. For each one, the registry rechecks the current listing, finding revision, evidence, and dismissal reason before recording an audited `dismissed` decision. Each decision commits separately. Changed or already reviewed items return a conflict. The command reports a result per ID and exits nonzero if any item could not be dismissed. After an interruption or partial run, create a fresh preview to see what remains. Both commands leave public listings unchanged.

### Remove one exact package reference

Copy the listing version and package fields from the current listing. The preview shows the listing that would remain and the revision needed to apply it.

```bash
./tools/admin/moderation.py remove-package com.example/tools 1.0.0 npm old-package 2.0.0
./tools/admin/moderation.py remove-package com.example/tools 1.0.0 npm old-package 2.0.0 \
  --apply "$REVISION" --reason "The npm package was unpublished; the remote endpoint works"
```

Use `--registry-base-url` when the stored reference specifies one. An empty package version is passed as `''`. Each command targets one listing version. The registry checks that exactly one reference matches and validates the remaining listing. If the listing or selection changed, preview it again. The edit and its history entry commit together.

## Block or unblock a publisher namespace

Sign in with a registry admin account and export `REGISTRY_TOKEN` as described above.
Use the publisher namespace, such as `io.github.example`, without a server name or wildcard.

```bash
./tools/admin/namespace-block.sh block io.github.example
./tools/admin/namespace-block.sh list
./tools/admin/namespace-block.sh unblock io.github.example
```

The commands use `GET /v0.1/admin/namespace-blocks` to list blocks and
`PUT` or `DELETE` on `/v0.1/admin/namespace-blocks/{namespace}` to block or unblock.
Both changes are safe to repeat and require global registry edit permission.
Set `REGISTRY_URL` to manage a different registry, and use a token issued by that registry.

Each replica reads the policy from PostgreSQL when it issues a publisher token and when it
authorizes a write using an existing token. A committed change takes effect on the next
authorization check, without a restart or release. Writes already authorized can finish.
A block applies case-insensitively to all servers in the namespace and its dotted
subnamespaces. A publisher token with overlapping permissions is refused as a whole,
including when it also carries grants for other namespaces. Global administrators retain
moderation access. Public listings remain readable. Use a version takedown separately
when an existing release should be removed.

On the first deployment, the database migration copies the previously built-in block
for `io.github.zz959397ghb`. Wait for that rollout to finish before managing the list.
Rolling back to a build from before this feature restores that build’s compiled policy.

## Edit a Specific Server Version

Use this when you need to modify details of a specific version (e.g., fix description, update status, modify packages).

### Step 1: Download Specific Version

```bash
export SERVER_NAME="<server-name>"    # e.g., "com.example/my-server"
export VERSION="<version-string>"     # e.g., "1.0.0" (optional, defaults to latest)

# URL encode the server name (replace / with %2F)
ENCODED_SERVER_NAME=$(echo "$SERVER_NAME" | sed 's|/|%2F|g')

# Get specific version
curl -s "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/versions/${VERSION}" > server.json

# Or get the latest version (use the special version "latest")
curl -s "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/versions/latest" > server.json
```

### Step 2: Make Changes

Open `server.json` and edit the specific version details. You cannot change the server name or version number.

### Step 3: Update Version

```bash
# Update specific version (requires the full server.json body)
curl -X PUT "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/versions/${VERSION}" \
  -H "Authorization: Bearer ${REGISTRY_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "$(cat server.json)"
```

To change **only** the status of a version, use the status endpoint instead — it does not require
the full server configuration:

```bash
curl -X PATCH "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/versions/${VERSION}/status" \
  -H "Authorization: Bearer ${REGISTRY_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"status": "deprecated", "statusMessage": "Superseded by v2"}'
```

## Edit an Entire Server (All Versions)

### Status Changes Across All Versions

A status change applies to every version of a server in a single request. The response reports
how many versions were updated in `updatedCount`.

```bash
export SERVER_NAME="<server-name>"    # e.g., "com.example/my-server"
ENCODED_SERVER_NAME=$(echo "$SERVER_NAME" | sed 's|/|%2F|g')

curl -X PATCH "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/status" \
  -H "Authorization: Bearer ${REGISTRY_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"status": "deleted", "statusMessage": "Removed per moderation policy"}'
```

### Content Changes Across All Versions

Content edits (e.g. scrubbing sensitive text from descriptions) have no bulk endpoint and must be
applied per version using the edit endpoint, which takes the full server configuration.

#### Step 1: List All Versions

```bash
export SERVER_NAME="<server-name>"    # e.g., "com.example/my-server"
ENCODED_SERVER_NAME=$(echo "$SERVER_NAME" | sed 's|/|%2F|g')

(
  cursor=""
  while true; do
    page=$(curl -fsSG "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/versions" \
      --data-urlencode "limit=100" --data-urlencode "cursor=$cursor") || exit 1
    printf '%s\n' "$page" || exit 1
    cursor=$(jq -r '.metadata.nextCursor // empty' <<< "$page") || exit 1
    [ -n "$cursor" ] || break
  done
) > all_versions.tmp && mv all_versions.tmp all_versions.jsonl
```

#### Step 2: Extract Versions

```bash
# Extract all versions from the server
jq -r '.servers[].server.version' all_versions.jsonl > versions.txt
```

#### Step 3: Apply Changes to Each Version

```bash
while read VERSION; do
  echo "Processing version: $VERSION"

  # Download the version, edit it, then send the full body back
  curl -s "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/versions/${VERSION}" > version.json

  # Apply your changes to version.json here, then:
  curl -X PUT "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/versions/${VERSION}" \
    -H "Authorization: Bearer ${REGISTRY_TOKEN}" \
    -H "Content-Type: application/json" \
    -d "$(cat version.json)"

done < versions.txt

# Clean up temporary files
rm -f versions.txt all_versions.jsonl version.json
```

## Quick Operations

### Get Latest Version of a Server

```bash
export SERVER_NAME="<server-name>"    # e.g., "com.example/my-server"
ENCODED_SERVER_NAME=$(echo "$SERVER_NAME" | sed 's|/|%2F|g')

curl -s "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/versions/latest" > latest_version.json
export VERSION=$(jq -r '.server.version' latest_version.json)
echo "Latest version: $VERSION"
```

### Takedown a Specific Version

```bash
export SERVER_NAME="<server-name>"    # e.g., "com.example/my-server"
export VERSION="<version-string>"     # e.g., "1.0.0"
export REGISTRY_TOKEN="<your-token>"

REGISTRY_TOKEN="$REGISTRY_TOKEN" SERVER_NAME="$SERVER_NAME" VERSION="$VERSION" ./tools/admin/takedown.sh
```

### Takedown All Versions of a Server

`ALL_VERSIONS=true` marks every version as deleted in a single request. The script requires either
`VERSION` or `ALL_VERSIONS` to be set explicitly, so a forgotten `VERSION` cannot take down a whole
server by accident.

```bash
export SERVER_NAME="<server-name>"    # e.g., "com.example/my-server"
export REGISTRY_TOKEN="<your-token>"

REGISTRY_TOKEN="$REGISTRY_TOKEN" SERVER_NAME="$SERVER_NAME" ALL_VERSIONS=true ./tools/admin/takedown.sh
```

### Takedown the Latest Version Only

```bash
export SERVER_NAME="<server-name>"    # e.g., "com.example/my-server"
export REGISTRY_TOKEN="<your-token>"
ENCODED_SERVER_NAME=$(echo "$SERVER_NAME" | sed 's|/|%2F|g')

# Resolve the latest version, then take down that specific version
VERSION=$(curl -s "https://registry.modelcontextprotocol.io/v0/servers/${ENCODED_SERVER_NAME}/versions/latest" | jq -r '.server.version')

REGISTRY_TOKEN="$REGISTRY_TOKEN" SERVER_NAME="$SERVER_NAME" VERSION="$VERSION" ./tools/admin/takedown.sh
```

### Record a Reason with a Takedown

```bash
REGISTRY_TOKEN="$REGISTRY_TOKEN" SERVER_NAME="$SERVER_NAME" ALL_VERSIONS=true \
  STATUS_MESSAGE="Removed per moderation policy" ./tools/admin/takedown.sh
```

## Malware Checks

The registry checks the npm, PyPI, NuGet and Cargo packages that servers point at against the
malware records (`MAL-*`) that [OSV.dev](https://osv.dev) publishes. The separate [ecosystem preview](#ecosystem-coverage-dashboard) checks OCI and MCPB availability and samples integrity.

A package matches when a record names exactly the version the server points at, or names no
versions at all, which is how OSV records a package that is malware in every release. A record
that lists some versions does not match the others, even where it also carries a range covering
them. Names and versions are compared the way OSV and the package's registry do: on PyPI `2.0`,
`v2.0.0` and `2.0.0.0` are one release, as are `1.0alpha1` and `1.0a1`, and a crate is the same
under either case and with `-` or `_`. An npm dist-tag such as `next` is not a version: it is refused on publish, and
an existing entry that names one cannot be checked. Neither can one that names no version. The
sweep lists both as `REGISTRY_MALWARE_SWEEP_UNCHECKED`.

- **On publish and edit**: what happens to a matching package is set by
  `MCP_REGISTRY_MALWARE_CHECK_MODE`. Every match is logged as `REGISTRY_MALWARE_PUBLISH_MATCH`.
  - `report` (the default) lets the request through, logged with `action=allowed`. It is for
    watching the check before relying on it: a wrong match shows up here without having cost a
    publisher anything, and a missed one shows up in the next full sweep.
  - `enforce` refuses the request with a `400` that links to the OSV record, logged with
    `action=refused`.
  - `off` does not ask OSV.

  The check runs alongside the package-ownership lookup. OSV takes about 0.3 seconds to answer,
  which is longer than the lookup, so a publish takes about that much longer.
  If OSV has not answered within 2 seconds the request goes ahead unchecked; a match OSV did
  confirm in that time is still acted on.
- **Every 30 minutes on stacks with `osvSweep` enabled**, `registry-osv-sweep` reads
  all public versions and batches distinct declared package pins for OSV. An exact
  public npm or PyPI malware match can trigger a hold in that run after live
  advisory and listing verification. Other ecosystems retain their existing
  review rules. Incomplete results, throttling and shared cooldowns prevent
  enforcement on uncertain evidence. The job leaves package availability,
  website checks, hosted probes and recovery checks to the comprehensive sweep.
- **Every eight hours in hosted production**, the comprehensive sweep re-checks every public server version because OSV usually
  learns about a malicious release after it was published here. It also asks each package's own
  registry whether the package is still there: a package that has been removed leaves an entry
  that cannot be installed. For each active listing with a pinned PyPI package, it also checks
  whether the release has any distribution files. The registry evaluates signed reports
  according to the [runtime switches](#runtime-moderation-controls). Preview is the default.

### Sweep reports

The half-hour job emits `REGISTRY_OSV_SWEEP_REPORT`. Both jobs log the start
and end of the declared-package lookup under `REGISTRY_SWEEP_OSV`. Compare those
times with advisory availability when investigating a missed match. An advisory
can become searchable after a job has already checked that package.

Use `tools/admin/moderation.py automation-runs` to review signed decisions
from both jobs. Half-hour records carry `osvOnly: true`. The current
`automation-preview`, approval selections and consecutive missing-release
observations still use comprehensive reports. Check the audit history before
acting on a malware alert because the registry may already have applied a hold.

#### Comprehensive reports

Every sweep ends with one line holding everything a maintainer has to look at, in this order:

| Reason | Meaning |
|--------|---------|
| `malware` | The entry points at a package version that OSV lists as malware. |
| `unchecked` | The entry names no release that can be checked: no version, or an npm dist-tag. |
| `missing-package` | The entry's package is gone from npm, PyPI, NuGet or crates.io. An npm package whose every version was unpublished counts as gone. |
| `pinned_release_has_no_files` | An active listing pins a PyPI release with no distribution files. The finding identifies the listing version, the package and the recommended action. |

On the hosted instance the sweep runs as the CronJob `registry-malware-sweep` (see
[Malware sweep](../../deploy/README.md#malware-sweep)). The scheduled starts are 03:40, 11:40 and 19:40 UTC.
Each nonempty report can trigger an email. Malware matches are critical and other
findings are warnings. The warning is also sent when a package
registry left more than a tenth of its packages unanswered, or answered "not found" for more than
a tenth of them (and at least 50), which is not believed: the report then says
`"existence_incomplete":true`, and that run's missing packages were not really looked for there.
Do not discuss an entry in public channels before it is down.

The report itself is a JSON record, readable without the cluster:

```bash
gcloud logging read 'jsonPayload.event="REGISTRY_MALWARE_SWEEP_REPORT"' \
  --project mcp-registry-prod --freshness=1d --limit 1 --format json \
  | jq '.[0].jsonPayload | {to_review, malware, unchecked, missing, pinned_releases_without_files, existence_incomplete, truncated, summary}'
```

Its `entries` hold the findings, malware first, as far as they fit in one log line; `truncated`
says that some did not. The whole list is always in the run's log, one line for each entry:

```bash
JOB=$(kubectl -n default get jobs -l app=registry-malware-sweep \
  --sort-by=.metadata.creationTimestamp -o name | tail -1 | cut -d/ -f2)
# A run that failed was tried again in a second pod, so read every pod of the Job.
kubectl -n default logs -l job-name="$JOB" --tail=-1 \
  | grep -E '^REGISTRY_MALWARE_SWEEP_(HIT|UNCHECKED|MISSING|NO_FILES) '
```

```
REGISTRY_MALWARE_SWEEP_HIT server="com.example/my-server" version="1.0.0" status="active" registry_type="npm" package="my-package" package_version="1.0.0" osv="MAL-2026-1234"
REGISTRY_MALWARE_SWEEP_MISSING server="com.example/other" version="2.0.0" status="deprecated" registry_type="pypi" package="other-package" package_version="2.0.0"
```

### Responding to the report

For an entry that points at malware:

1. Confirm the record at `https://osv.dev/vulnerability/<id>` and that it lists the package version.
2. Confirm that the entry still points at that package version. It may have been edited or taken
   down since the run; a version that is already deleted answers `404`:

   ```bash
   curl -s "https://registry.modelcontextprotocol.io/v0/servers/com.example%2Fmy-server/versions/1.0.0" \
     | jq '.server.packages[] | {registryType, identifier, version}'
   ```

3. Take that version down, with the reason (see [Takedown a Specific Version](#takedown-a-specific-version)):

   ```bash
   REGISTRY_TOKEN="$REGISTRY_TOKEN" SERVER_NAME="com.example/my-server" VERSION="1.0.0" \
     STATUS_MESSAGE="Removed per moderation policy: package listed as malware (OSV MAL-2026-1234)" \
     ./tools/admin/takedown.sh
   ```

   Take down the single version, not the whole server, unless every version matches: the registry
   then promotes the highest remaining version to latest.

For a PyPI finding with an `action`, review the specific listing version. With
`review_listing_version_for_deletion`, the broken pin was its only listed option.
Confirm that the pin is still broken before taking that version down. With
`correct_package`, the listing declares another package or remote endpoint.
Verify the alternative and correct the affected package. The action is a review
recommendation. Missing files alone establish nothing about name ownership.

For other entries whose package is gone, confirm it at the package's registry before acting; the
moderation policy allows removing a server that cannot work. Usually every version of the server
points at the same package, and the whole server is what to take down.

For an unchecked entry, edit it to name the exact version (see
[Edit a Specific Server Version](#edit-a-specific-server-version)). An entry that is also reported
as `missing-package` has no version to name: treat it as an entry whose package is gone.

A persistent issue can appear in successive reports. Use the private run history to distinguish repeated observations from new findings.

A publish-time match alerts separately. Find it in the registry's own log, then follow the steps
for malware above. With `action=refused` nothing was published. With `action=allowed` this check
let the request through, and step 2 shows whether the version was published: another check, such
as package ownership, may still have refused it:

```bash
kubectl -n default logs -l app=mcp-registry --tail=-1 | grep ' WARN REGISTRY_MALWARE_PUBLISH_MATCH '
```

### Running a sweep by hand

For a local read-only check, leave `MCP_REGISTRY_SWEEP_SIGNING_KEY` unset.
Starting the hosted CronJob manually submits a signed observation. A gap shorter
than six hours cannot confirm a missing package and can delay the next decision.
Use `automation-runs` to inspect prior checks without submitting a new report.

```bash
go run ./cmd/registry -malware-sweep
```

It ends with `REGISTRY_MALWARE_SWEEP_SUCCESS` and its counts, or with
`REGISTRY_MALWARE_SWEEP_FAILED` and a non-zero exit status when it could not read the whole
registry or get a complete answer from OSV. A failed sweep still writes its report, with the
matches OSV had confirmed. A package registry that does not answer about a package, or not within
the 12 minutes the package registries are given, does not fail the sweep: the package is counted
as `existence_unknown` and not reported. Set
`MCP_REGISTRY_MALWARE_SWEEP_REGISTRY_URL` to sweep another registry, and
`MCP_REGISTRY_MALWARE_SWEEP_MISSING_PACKAGES=false` to leave the package registries alone.

## Connecting to the Production Database

For debugging or data analysis, you can connect directly to the production PostgreSQL database. Use caution and prefer read-only access.

### Prerequisites

Install the GKE auth plugin if you haven't already:

```bash
gcloud components install gke-gcloud-auth-plugin
```

### Connect

```bash
# Get cluster credentials
gcloud container clusters get-credentials mcp-registry-prod --zone us-central1-b --project mcp-registry-prod

# Get the database password
kubectl get secret registry-pg-app -o jsonpath='{.data.password}' | base64 -d

# Port-forward and connect (enter the password from above)
kubectl port-forward svc/registry-pg-rw 15432:5432 &
sleep 2
psql -h localhost -p 15432 -U app -d app
```

### Read-Only Access

To prevent accidental writes, set your session to read-only after connecting:

```sql
SET default_transaction_read_only = on;
```

Any write attempts will fail with an error until you disconnect.

## Notes

- **Version-specific changes**: Only affect that particular version
- **Server-wide status changes**: `PATCH /v0/servers/{serverName}/status` updates every version in one request
- **Server-wide content changes**: Have no bulk endpoint and must be applied to each version individually
- **Status vs. edit**: Use `PATCH .../status` to change status alone; the `PUT` edit endpoint requires the full server configuration
- **Content scrubbing**: Use the version-specific edit workflow to scrub sensitive content
- **Server name**: Cannot be changed in any version (it's the immutable identifier)
