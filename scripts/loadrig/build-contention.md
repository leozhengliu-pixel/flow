# Finding workspace build contention

The report shows how long calls inside one server replica waited for the same
workspace build slot. It covers the measured window only, not compilation,
startup, warm-up or shutdown.

## From the report to one slow wait

Build the server and driver with `loadrig.sh build`, start the replicas and run
`scripts/loadrig/loadrig.sh drive <label>` with a new label for each run. After
the last resource sample the driver reads `/build-slots` from each replica's
local metrics port. Reports and replica logs are in `reports/` under
`LOADRIG_HOME`.

1. Open **Workspace build slots** in `<label>.md`. Check the sampling state for
   each replica and PID, then find the replica with the most waiting. The table
   lists the five largest groups of holder role, phase and waiter role. For the
   longest single overlap sort `buildContention.replicas[i].ranking` in
   `<label>.json` by `worstNs`.
2. Note `slot`, `ownerId` and `waitId` of the row. They identify the worst
   overlap of the group, which starts `offsetNs` into the window. Holder
   `comment`, phase `full.projects`, waiter `document` means that a document
   catch-up waited while a comment build read projects. In phase
   `delta.install-wait` the holder was itself waiting for the install lock.
3. Find the waiter's `wait`, `waiting` or `canceled` span in `trace.spans` by
   `slot` and `id`. Clip it to `buildContention.start` and `end`, then look at
   every `hold` and `active` span of the same slot that overlaps it. One wait can
   cover several holders and phases. Raw times are nanoseconds, the Markdown
   report uses milliseconds.
4. Match background reloads in `<label>.replica-<i>.log.gz` by `freshness reload`
   and a non-zero `build_id`. An ID is valid within one process only.

## Whether two runs can be compared

- `complete` means that sampling covered the window. A missing
  `buildContention`, `missing sample`, `PID mismatch` or `missing window` gives no
  attribution. For `partial`, check the covered range, `trace.lost` and
  `trace.overflow`. Do not read a missing sample as zero waiting.
- `slotNs` adds up slot use and `waitNs` adds up concurrent waits, so both can
  exceed the window. `unattributedNs` is waiting that matched no holder phase.
  `busy` counts immediate refusals and `clipped` counts spans cut by the window.
- Compare `settings` first. Then compare waits by role and phase together with
  successes, timeouts, 5xx, p95 and p99 of the operation. Fewer requests or more
  refusals also shorten the queue.
