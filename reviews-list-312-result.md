# Issue #312 review list

The signed-in member request in issue #312 ran for 14.06 s. Its server trace attributed 11.70 s to SQL statements and 740 ms to workspace image decode.

`GET /api/reviews` called `workspaceData` to build the full viewer workspace projection and then returned its reviews. Under the COLD authorization fallback, the middleware could also build a paged workspace projection and check links from unrelated collections such as documents. In the seeded trace, the dominant read was the single `SELECT data FROM issue_records WHERE workspace_key=? ORDER BY collection_order,id` and the scan and decode of all 12,000 issue records. The viewer projection then used those issues to decide which reviews and links to return.

The endpoint now reads up to 50 candidates by default, with a limit of 100 and one lookahead. It checks the distinct linked issue IDs on that page using the existing inherited-grant query with the review projection's team policy. It omits reviews whose linked issues are all hidden and strips hidden issue IDs and link types from returned reviews. It keeps viewer-specific favorites and preserves members' and admins' different access to retired team issues. The policy and rows share a SQL snapshot. Live workspace access and the admitted credential are rechecked for delivery.

The response remains a JSON array. `GET /api/reviews?limit=50` starts a list and `GET /api/reviews?cursor=<value>` continues from `X-Next-Cursor`, including after an empty filtered page. The web refresh uses the workspace that started the refresh for every request and applies the resulting collection together.

## Seeded MySQL measurements

MySQL 8.4, with bounded metadata enabled. Each run seeded 6,000 reviews, 12,000 issues, and 6,000 unrelated documents. A signed-in workspace member made five successive `GET /api/reviews?limit=50` requests. A quarter of linked issues belonged to a private team. The baseline used the handler and authorization code from `088e1bbef` through a Go overlay. Both runs used the same fixture and SQL observer. The after measurements cover the first page of an individual request.

| Median across five requests | Before | After |
|---|---:|---:|
| Request wall time | 291.837 ms | 16.980 ms |
| SQL statement count | 22 | 22 |
| SQL statement timing as recorded by the database wrapper | 7.430 ms | 14.327 ms |
| Viewer policy and projection | 13.282 ms | 4.181 ms |
| Review row read and decode | Included in the workspace projection | 1.539 ms |
| Linked issue read and decode | 231.957 ms | 7.377 ms |
| Favorites | Included in the viewer projection | 0.737 ms |
| Reviews returned | 4,500 | 37 |
| Response bytes | 11,982,673 | 98,453 |

The SQL wrapper measures the query call. Iterating rows, receiving issue payloads, and decoding their JSON contributes to the read stage. The full `issue_records` statement ran once per baseline request and took a median of 1.681 ms at the wrapper. Four workspace-content reads together took a median of 1.343 ms. The first baseline request took 890.468 ms. Its issue statement took 249.261 ms at the wrapper, its issue read stage took 551.695 ms, and workspace image decode took 228.500 ms. The baseline fixture reproduced the unbounded read and response. Its SQL timings reflect the local database and fixture.

After paging, one issue visibility statement used the page's 50 distinct link IDs and took a median of 7.316 ms at the wrapper. It returned IDs for redaction and left issue bodies in the database. The first paged request took 277.774 ms, including 250.022 ms in the visibility statement. The review query fetched 50 candidate bodies with one lookahead, and the favorites query used review IDs and slugs on that page. Production telemetry records `reviews.list.policy`, `reviews.list.rows`, `reviews.list.linked_issues`, and `reviews.list.favorites` separately.

## Verification

The page regression counts SQL statements, asserts one candidate plus one lookahead for `limit=1`, and checks that visibility binds every issue referenced on that page. It also covers empty continuations, private links, inherited grants, retired teams, favorite decoration, selected-team keys, and authorization revocation before delivery. The store regression exercises tied collection ordinals.

Heavy commands ran through `~/.flow-local/heavy.sh` with `GOFLAGS=-p=2`. The SQLite static selector was `Guard|Inventory|Reviewed|Invariant|Boundar|Callers|ColdContext|ResidentImageReaders|BorrowedSourceOrigin|WriterCoverage|Sweep`. The server split used `-skip '^TestScale'`, `-run '^TestScale.*(<selector>)' -skip '^TestScaleP21'`, and `-run '^TestScaleP21.*(<selector>)'`.

| Check | Exit code |
|---|---:|
| SQLite static selector in `./cmd/server`, three invocations | `0`, `0`, `0` (the `TestScaleP21` split had no matches) |
| SQLite static selector in `./internal/store` and `./internal/telemetry` | `0`, `0` (the telemetry selector had no matches) |
| Focused telemetry tests in `./internal/telemetry` | `0` |
| `go vet ./...` | `0` |
| MySQL `go test -overlay=<before-or-after>.json ./cmd/server -run '^TestReviewList312Measurement$' -count=1 -v` | `0` before, `0` after |
| `go test -p 1 ./cmd/server ./internal/store ./internal/telemetry -run '^TestScale(ReviewList|Hot.*Review)' -count=1 -v` | `0` on MySQL, `0` on PostgreSQL, including embedded SQLite cases |
| MySQL `go test -p 1 <package> -run '<CI dialect shard selector>' -count=1 -v` for server shard 11/12 and store shard 4/4 | `0`, `0` |
| PostgreSQL `go test -p 1 <package> -run '<CI dialect shard selector>' -count=1 -v` for server shard 11/12 and store shard 4/4, first runs | `1`, `1` |
| PostgreSQL `go test -p 1 ./internal/store -run '^TestScaleDocumentCheckpointTransactions$' -count=1 -v` on a fresh container | `0` |
| PostgreSQL `go test -p 1 <package> -run '<failed CI shard cases>' -count=1 -v`, server and store retries | `1`, `1`, memory limit reproduced |
| PostgreSQL `go test -p 1 <package> -run '<CI cases interrupted by recovery>' -count=1 -v`, server and store follow-ups | Server `0`, store `1` then `0` after recovery completed |
| PostgreSQL `go test -p 1 ./cmd/server -run '<TestScale group>' -count=1 -v -timeout=27m`, groups 1–2, 3–4, 5, 6–7, and 8 | `1`, `1`, `1`, `1`, `0` |
| PostgreSQL `go test -p 1 ./cmd/server -run '<PostgreSQL recovery cases from TestScale groups 1–2 and 3–4>' -count=1 -v` | `0`, `0` |
| PostgreSQL `go test -p 1 ./internal/store -run '<remaining TestScale cases>' -count=1 -v -timeout=27m` | `0` |
| MySQL `go test -p 1 ./cmd/server -run '<TestScale group>' -count=1 -v -timeout=27m`, groups 1–8 | `0`, `0`, `0`, `0`, `1`, `0`, `1`, `1` |
| `go test -overlay=<base>.json -p 1 ./cmd/server -run '^TestScale(DocumentCheckpointConvertsInlineBody\|QueuedKeyRechecksCurrentScope)$' -count=1 -v` | `1` on MySQL and PostgreSQL, both failures reproduced on `088e1bbef` |
| MySQL `go test -p 1 ./cmd/server -run '<27 failed group 8 TestScale cases>' -count=1 -v -timeout=27m` | `0` after restarting MySQL with smaller buffers |
| MySQL `go test -p 1 ./internal/store -run '<remaining TestScale cases>' -count=1 -v -timeout=27m` | `1`, two tests needed scratch database privileges |
| MySQL `go test -p 1 ./internal/store -run '^TestScaleDocument(CheckpointRollout\|UnpackResumesAndPreservesHistory)$' -count=1 -v` | `0` with privileges for `flow_prepare_*` in the disposable container |
| `go test -p 1 ./internal/telemetry -run TestScale -count=1 -v` | `0` on MySQL and PostgreSQL, no matching tests |
| `node scripts/generate-openapi.mjs` and `node scripts/generate.mjs` in `sdk/typescript`, plus each `--check` | `0` throughout, generated files clean |
| Web `npm ci`, `npm run typecheck`, and `npm run lint` | `0`, `0`, `0` |
| Web `npx vitest run --maxWorkers=2 src/lib/api.test.ts src/lib/route-preload.test.ts src/components/reviews/reviews-page.test.tsx src/components/settings/review-import-settings.test.tsx` | `0`, 67 passed |
| Playwright Chromium `node node_modules/@playwright/test/cli.js test -c review-list-312.probe.config.ts --workers=1` | `0`, 2 passed |

The initial PostgreSQL shard runs hit the 1,500 MB container limit during `TestCycleScheduleFullScopeFallback` in the server shard and `TestScopedReadWindows` in the store shard. Those tests lost their connections and subsequent tests encountered a database in recovery. The store run also reported a missing `test-workspace` fixture in `TestScaleDocumentCheckpointTransactions` before the PostgreSQL restart. Both review-list tests passed in the focused PostgreSQL invocation.

`TestScaleDocumentCheckpointConvertsInlineBody` failed on both databases with a document PATCH `503` and `database_busy`. `TestScaleQueuedKeyRechecksCurrentScope` received a credential revocation error on both databases. Both failures reproduced with the source from `088e1bbef`. The local `origin/main` includes `b1f040cc4`, which updates queued MCP credential handling and that test. During MySQL group 8 the kernel killed MySQL at the 1,500 MB container limit while `TestScaleTeamDocumentRestrictions` was running. All 27 failed cases from that group passed after the restart.

PostgreSQL's cycle and scoped-read fixtures hit the same limit with smaller buffers. `TestScaleHotOAuthLogoAccessDifferential` also hit the limit in server groups 1–2. The tests interrupted by the restarts passed when rerun against the recovered database.

## Browser verification

On desktop, open `/<workspace>/reviews` as a workspace admin and click **Sync now**. In each language, Chromium used that action and received two one-row pages from the scratch API with the same `X-Workspace-Key`. The probe set the page limit to one and supplied a fake import result. It checked hover, keyboard focus, the disabled busy state, and both rows after the refresh. The Chinese probe resized the refreshed list to 390 × 844.

- English light desktop at 1440 × 900 shows both review titles and the sync confirmation. [Screenshot](/tmp/codex-reviews-list-312/shots/reviews-en-US.png)
- Chinese dark at 390 × 844 shows both rows, a clipped long title, and the translated sync confirmation. [Screenshot](/tmp/codex-reviews-list-312/shots/reviews-zh-CN.png)

Both disposable database containers were removed. Production-image verification is pending with the lead.
