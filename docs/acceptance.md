# Real-browser acceptance

Run this harness to exercise production images under concurrent API traffic
with a generated workspace upgraded from a legacy release. It uses a single
API replica, a 30-second reverse proxy deadline, and bundled Playwright Chromium.

## Run locally

Use Docker with Linux containers, Bash, Git with the legacy revision available,
Go, Node 24, npm, `grep`, `curl`, and `openssl`. Local runs acquire a machine-wide
slot through `~/.flow-local/heavy.sh` and reserve one acceptance database slot.
GitHub Actions runs in an isolated runner. Install Chromium OS dependencies on Linux with
`web/node_modules/.bin/playwright install --with-deps chromium` after `npm ci` in
`web/`.

```sh
export PATH="$HOME/.nvm/versions/node/v24.7.0/bin:$PATH"
scripts/acceptance/run.sh
```

The full run tests both Docker build arms on MySQL 8.4, then both on PostgreSQL
17. It builds the local `origin/main` commit with the production Dockerfile. The
default arm supplies the Dockerfile defaults. The second supplies
`VITE_PAGED_ISSUES=true`. Both enable bounded metadata and inherit the other
server optimization defaults. The API uses a read-only root filesystem and a
disposable writable data volume. `TMPDIR=/app/data` gives the metadata spool
disk-backed space, as the Helm deployment does with its temporary volume.
The collector configuration turns on stage telemetry. `--revision HEAD`
selects another checked-out commit. `--reuse-images`
uses local images tagged for that revision and build arm.

`--diagnostic-api` accepts the absolute path to a compatible Linux API binary.
The runner mounts it over the selected image's API executable and records its SHA-256.
The diagnostic results use their own directory and image identity metadata.
`--diagnostic-spool-bytes` writes `server.database.metadataSpoolBytes` into
the API's YAML configuration. The default is 4 GiB. The API container limit
is 1,800 MiB and `--memory` sets the database container limit (default `2g`).

`--journey startup` measures liveness and readiness through the gateway on
the selected fixture, checks the first authenticated issue bootstrap, then stops
and restarts the API cleanly. Add
`--startup-interrupt` to kill the initial API after journal repair commits
a checkpoint and measure the resumed start. Each attempt records the
probe statuses, startup phases, and exported metrics in `readiness.json`.

```sh
scripts/acceptance/run.sh --profile ci --db mysql --paged default --revision HEAD
```

The scheduled and manually dispatched workflow runs this smaller profile. The
full profile seeds 20 teams, 300 users, 2,000 projects with 300 history points
per series, 40,000 issues, 3,000 documents, and 200 views and initiatives. The
seed also includes issue content, notifications, cycles, and pinned resources.
The generator uses the `068f7577a` release's store in a temporary source tree.
The current server runs its normal migrations and bounded metadata preparation
when it opens the resulting database. The second build arm reuses the upgraded
database, including generated activity from the first arm. The `ci` profile
uses 3 teams, 18 users, 24 projects, 360 issues, and 36 documents.

### Opt-in groups journeys

```sh
scripts/acceptance/run.sh --profile groups --db mysql --paged true --revision HEAD
```

The `groups` profile runs once on a fresh database with the small fixture,
one English desktop context per journey and no background load. It defaults
to the database and build arm above. The nine journeys share a six-minute
browser budget. Inspect `browser.json` and the failing journey's screenshot
and trace in `groups/`. The request log marks the single simulated batch
conflict as injected. The import fixture supplies a running job and progress
responses so the settings page polls on its own schedule.

| Journey | Product change that would fail the check |
| --- | --- |
| Bulk across pages | Split the retry into individual writes, clear the 30 checks on conflict, or leave the Backlog and Done counts stale. |
| Shift over a hidden group | Include hidden Todo issues or skip the visible rows between the endpoints. |
| Rapid milestone order | Let the first move overwrite the second after reload. |
| Project comment tabs | Clear the newer comment or update draft when the pending comment posts. |
| Diary replacement | Drop the new text during deletion or save the replacement twice. |
| Running import | Reload the workspace on each progress poll. |
| Pulse live reply | Insert the arriving update above the reader or clear the reply editor. |
| Recently deleted | Remove the row while leaving the issue unavailable at its original link. |
| Member edits selection | Lose a checked row on a live title edit or overwrite the title on a priority change. |

### Other profiles

Use `--profile authorization` to measure the authenticated requests for
document save, comments open, and estimate edit in Chromium at 300 users,
20 teams, and 2,000 projects. This profile keeps the issue and document
counts from `ci` and sends five requests per route without concurrent load.
`server-evidence.json` reports the server authorization duration and browser
elapsed time for each checked response.

The `budget` profile uses the CI fixture and gateway with an API-only image
built from the selected revision with the local Go toolchain.
It sends one warmup followed by 24 simultaneous authenticated paged bootstraps
and reports first-byte and completion percentiles, queue timings,
retryable busy responses, and first-byte deadline failures in
`bootstrap-load.json`. The trace summary is in `server-evidence.json`.
Use `--read-slots 1` to reproduce a single-slot gate or omit it to measure the
replica's memory-scaled default. A completed run can include 503 responses
with a numeric `Retry-After`. Connection errors and other failed responses
fail the run.

```sh
scripts/acceptance/run.sh --profile budget --db mysql --paged default --revision HEAD --read-slots 1
```

## Browser and load

The full run starts 24 read clients, three write clients, and ten authenticated
realtime streams. Readers cycle through team, user, workflow-state, and label
directories, issue bootstrap, and paged issue records. Writers create and edit
issues and documents. The realtime clients use the same SSE endpoint as Chromium.
The CI profile uses six readers, one writer, and two streams.

Use `--journey document-save` to measure saves on an upgraded, project-linked
document. This runs only the desktop editor journey and keeps the selected
profile's dataset and background traffic. It records edit-to-ack latency,
payload bytes, click-to-navigation time, and API container CPU and memory
with one editor. WebSocket runs also report frame-to-ack latency. Set
`ACCEPTANCE_BODY_FUZZ_MS=600000` to run ten minutes of concurrent edits and
staggered reloads. The fuzz checks both tabs and the stored body for missing
or duplicate edits and samples API CPU and memory with both editors active.
The server evidence includes successful save latency percentiles, HTTP response
counts, fallback reasons in mutation logs, and point-write metrics when available.
For WebSocket edits, `documentSaves.socketAck` reports server-side histogram
upper bounds from receipt of a body delta through delivery of its durable echo.

Use `--journey directory-budget --db mysql --paged default` to measure the
team, user, workflow-state and issue-label directories through the same gateway
and upgraded fixture. Each route receives 100 authenticated `first=25`
requests from ten readers. The target is 2 s p95 and at most 1% failures.
`directories.json` records client timings and memory samples.
`directory-evidence.json` records gateway status counts, stage timings, rows
examined by the application, refusal causes and time to the first health 200.
This journey can pair `--diagnostic-api` with `--diagnostic-image` to reuse a
local runtime image. The runner records the image ID and mounted binary digest.

One Chromium runner exercises a 1440×900 English desktop and a 390×844
Simplified Chinese phone. A second phone pass covers cold sign-in and warm
document creation under Fast 3G emulation (150 ms latency, 1.5 Mbps down,
750 kbps up). The cold run signs in with a fresh browser context. To make the
warm cache stale, the runner primes it through normal navigation, closes the
pages, and changes a generated team over the API. It records the old row in
browser storage, the app's resume mark, and the timing of the authoritative
response. The result identifies stale rows in the navigation cache and in
IndexedDB separately. The indexed issue store requires a server that
advertises the issue capability. The production defaults for sync manifests and
indexed reads are in [server configuration](configuration.md). Browser and load
client API requests go to the disposable server through the gateway.

Journeys cover team and project documents, navigation during autosave, pinned
resources, issue creation and editing, team moves, layouts and filters, search,
My issues, Inbox, project progress and updates, saved views, directories, and
workspace switching. Checks use visible UI, HTTP responses, and persisted state
after reload or in a second tab.

## Evidence and cleanup

The runner prints the evidence directory on startup. Set `ACCEPTANCE_OUTPUT` to
a fresh directory to collect it elsewhere. Each database/build arm produces
`browser.json` and `server-evidence.json`. `commands.tsv` records operation exit
codes. Failure screenshots and traces are grouped by viewport and journey.
Traces contain generated session traffic. Keep them with the run's evidence.

The action budgets are 300 ms to visible feedback, 2 s p95 for single-entity
writes, and 3 s warm or 6 s cold to a usable page. For browser-frame
measurements, `feedbackMs` starts at the opening input event and
`observerFeedbackMs` keeps Playwright's visibility timing for diagnostics.
A completed Board selection whose only failure is a recorded feedback time
of 300 ms or more is measured once more after restoring List. `browser.json`
keeps the first sample and the `feedbackRetry` record. The retry passes only
with feedback under 300 ms and a successful completion.

Finite requests and stream handshakes have a 10 s budget. The results record
5xx, unexpected 4xx, browser console errors, and duplicate creates. The
anonymous session probe may return 401 during sign-in, as may the anonymous
account bootstrap. Established realtime streams are measured at first byte.
When Chromium drops a document
without a terminal request event, the runner records navigation or closure of
the tab or browser context as an upper bound on the request's lifetime.

Telemetry records every exported request span with its nearest prior RSS sample
and flags bootstrap requests that built a full workspace image: a request with a
`workspace.image.decode` stage, or one that built an image whose
`flow.bootstrap.image.scope` is neither `bootstrap` nor `bootstrap_stripped`
(the bootstrap projection without project and document bodies, which the paged
bootstrap builds). Bootstrap image builds are counted separately. The image byte
field estimates image size. Decode bytes stay unknown outside this
instrumentation, and RSS is sampled across the whole process. Matches between
gateway requests and OTLP traces use route, method, and timing because the two
signals use different identifiers.

The database container has a 2 GiB cap. The API has an 1800 MiB cap. Memory
samples sum their Docker usage with gateway, load client, and browser RSS.
The run aborts at a sampled total above 5120 MiB, macOS free memory below 25%,
or macOS load average at or above 20.
The runner stops its processes by PID and removes its own API, database,
anonymous volumes, network, and private logs. Images stay available for later
runs. Keep the evidence needed for triage and delete the remaining run files.
