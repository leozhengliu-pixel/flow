# One status change with open notices

**At least 422.887 ms of the 462.224 ms residual fell inside the issue lock.** In the median-wall request the measured lock interval was 726.861 ms. Only 39.337 ms of the request lay outside it, including admission and the response. Live publication and webhook dispatch come after commit, so together they cannot explain more than that outside interval. Email was disabled.

## Measured baseline

Quiet flow-dev MySQL, 20,000 issues, 2,500 projects and 800 people including the editor. Source E in `perf-next-rank-files/rank.md`, from `dev-stg-new.log` at `0290e3cab`, sample 3 of the seven numbered 0–6. The sample contains 138 statements and 12 inbox upserts. The independent statement median was 140.

| Part of the 799-recipient request | ms |
|---|---:|
| Notice and delivery locks | 38.597 |
| Inbox writes | 144.077 |
| Issue lock query and other content SQL | 29.130 |
| Journal and metadata SQL | 33.945 |
| Other SQL | 57.265 |
| Begin and commit | 0.959 |
| Metered queues | 0.000 |
| Server residual | 462.224 |
| **Wall** | **766.198** |

The lock interval runs from the statement after the issue lock through the commit reply. Signal publication follows it in `api/internal/store/database.go:505–514,619–624`. The issue webhook and live update follow in `api/internal/store/issue_record_mutation.go:1016–1026`. SQL timers end on query return, so fetching and scanning rows can contribute to the residual. Times may differ by 0.001 ms from rounding.

## Likely cause and smallest experiment

My first suspect is repeated JSON decoding of the same 2,397 rows while the issue is locked. These counts follow from the code at `981218e67`. The CPU split still needs measurement.

* The writer loads and decodes 799 notices and 1,598 deliveries, fingerprints each notice and decodes all 2,397 rows again for the lock comparison (`api/internal/store/issue_row_write.go:1147–1172,1244–1269`, `notification_delivery_records.go:313–337`, `issue_occurrence.go:94–138`).
* Grouping the SQL leaves a per-row write at `issue_row_write.go:1112–1119`. Each row is encoded, then decoded for identity and again for indexed columns. Each notice gets one more decode for status and two for comparing occurrences. That is **7,191 decode calls** on the write side alone (`content_records.go:196–237,319–329,398–451`, `database.go:653–669`).
* A separate candidate is repeated searching. With a unique open group and two deliveries each, the callback visits 638,401 notice positions and 1,277,601 delivery positions (`api/cmd/server/notifications_workflow.go:2593–2605,2674–2683,2702–2707`). Visibility checks run at lines 2570 and 2625–2644 and `api/internal/store/issue_readers.go:147–180`.

If the profile confirms write-side decoding, test only the locked status pages first. Use the typed notice or delivery already in hand to supply the row columns and occurrence fields alongside its existing encoded bytes. Retain the current path when normalization could change a field. Keep the locked preimage check, budget charges, read-race handling, versions, journal and signal order identical. Compare the two paths with the same input and check every row and signal. If searches dominate instead, test a request-local index of delivery positions by ID and eligible notice positions by recipient, preserving first delivery, last eligible group and duplicate handling.

## Decision

**NUMBER — at most 400 ms p50 wall at 799 subscribers with open notices** on quiet flow-dev MySQL. With the same 303.974 ms of SQL and transaction time, that leaves 96.026 ms for everything else. Saving 366.198 ms requires explaining most of the residual. No single candidate has demonstrated that saving.

Run `^TestEditSubscriberCost$` on SQLite, MySQL and PostgreSQL. It uses 800 actual subscribers plus the editor at the largest size. Compare the open and fresh arms by stage, since fresh writes also change SQL. Read the complete median-wall sample for additive times. Independent stage medians need not sum. The live timer includes publication with no connected clients. The webhook timer includes routing with no configured endpoints. CPU samples exclude these timers and background workers. Short stages may receive no samples.

For acceptance, repeat `^TestIssueStatusInboxCost$` at the original 799 size on both revisions. Check five recipients for unchanged statement count and latency within 5%. Hold product work until the lead agrees on the cause, a controlled comparison accounts for the savings and no unexplained part exceeds 10% of the gap.
