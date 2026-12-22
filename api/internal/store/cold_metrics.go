package store

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Structured logs report the process-wide COLD counters periodically and
// each workspace's metadata catalog at startup.

// ColdMetricsSnapshot reports the process-wide bounded-metadata counters:
// COLD slot use and waits, legacy-view lane refusals, COLD facade and
// legacy-view decodes, COLD legacy write-lock holds and writer lock waits.
// Counts and nanosecond totals only grow; coldSlotsHeld and coldSlotWaiting
// are gauges and the *Max values process-wide maxima.
func ColdMetricsSnapshot() map[string]int64 {
	waiting := int64(0)
	queues := int64(0)
	coldSlotQueues.Range(func(_, value any) bool {
		waiting += value.(*coldSlotQueue).waiting.Load()
		queues++
		return true
	})
	facades, facadeTime, viewTime := ColdHydrationForTesting()
	holds, holdTotal, holdMax := ColdWriteLockHoldForTesting()
	fallbacks := int64(0)
	reasons := ColdPublishFallbacksForTesting()
	for _, count := range reasons {
		fallbacks += count
	}
	mainPool, criticalPool := databasePoolStats()
	snapshot := map[string]int64{
		"writeLockRefusals":           writeLockRefusals.Load(),
		"backgroundWriteYields":       backgroundWriteYieldCount.Load(),
		"dbPoolWaits":                 mainPool.WaitCount,
		"dbPoolWaitNanos":             int64(mainPool.WaitDuration),
		"dbPoolInUse":                 int64(mainPool.InUse),
		"criticalPoolWaits":           criticalPool.WaitCount,
		"criticalPoolWaitNanos":       int64(criticalPool.WaitDuration),
		"coldWriteSyncNanos":          coldWriteSyncNanos.Load(),
		"coldWriteRefreshes":          coldWriteRefreshes.Load(),
		"coldWriteRefreshNanos":       coldWriteRefreshNanos.Load(),
		"coldWritePublishNanos":       coldWritePublishNanos.Load(),
		"coldPublishBaseNanos":        coldPublishBaseNanos.Load(),
		"coldPublishIncrementals":     coldPublishIncrementals.Load(),
		"coldPublishIncrementalNanos": coldPublishIncrementalNanos.Load(),
		"coldPublishFulls":            coldPublishFulls.Load(),
		"coldPublishFullNanos":        coldPublishFullNanos.Load(),
		"coldPublishUnchanged":        coldPublishUnchanged.Load(),
		"coldPublishBaseKnown":        coldPublishBaseKnown.Load(),
		"coldPublishFallbacks":        fallbacks,
		"coldFullWriteDecodes":        coldFullWriteDecodes.Load(),
		"coldFullWriteDecodeSkips":    coldFullWriteDecodeSkips.Load(),
		"reloadIncrementals":          residentReloadIncrementals.Load(),
		"reloadIncrementalNanos":      residentReloadIncrementalNanos.Load(),
		"reloadFulls":                 residentReloadFulls.Load(),
		"reloadFullNanos":             residentReloadFullNanos.Load(),
		"coldSlotAcquisitions":        coldSlotAcquisitions.Load(),
		"coldSlotRefusals":            coldSlotRefusals.Load(),
		"coldSlotsHeld":               coldSlotHolders.Load(),
		"coldSlotWaiting":             waiting,
		"coldSlotQueues":              queues,
		"coldSlotWaits":               coldSlotWaits.Load(),
		"coldSlotWaitNanos":           coldSlotWaitNanos.Load(),
		"coldSlotWaitMaxNanos":        coldSlotWaitMax.Load(),
		"coldWorkspaceLockRetries":    coldWorkspaceLockRetries.Load(),
		"legacyViewRefusals":          legacyViewRefusals.Load(),
		"legacyViewWaits":             legacyViewWaits.Load(),
		"legacyViewWaitNanos":         legacyViewWaitNanos.Load(),
		"legacyViewWaitMax":           legacyViewWaitMax.Load(),
		"coldFacadeDecodes":           facades,
		"coldFacadeDecodeNanos":       int64(facadeTime),
		"coldFacadeDecodeMaxNanos":    coldFacadeDecodeMax.Load(),
		"coldViewReads":               coldAccessorReads.Load(),
		"coldViewDecodeNanos":         int64(viewTime),
		"coldViewDecodeMaxNanos":      coldAccessorDecodeMax.Load(),
		"coldViewFailures":            coldAccessorFailures.Load(),
		"coldWriteLockHolds":          holds,
		"coldWriteLockNanos":          int64(holdTotal),
		"coldWriteLockMaxNanos":       int64(holdMax),
		"writerLockWaits":             writerLockWaits.waits.Load(),
		"writerLockWaitNanos":         writerLockWaits.nanos.Load(),
		"writerLockWaitMax":           writerLockWaits.longest.Load(),
		"coldWriterLockWaits":         coldWriterLockWaits.waits.Load(),
		"coldWriterWaitNanos":         coldWriterLockWaits.nanos.Load(),
		"coldWriterWaitMax":           coldWriterLockWaits.longest.Load(),
		"coldDecodeImageHits":         coldDecodeImageHits.Load(),
		"coldDecodeImageBuilds":       coldDecodeImageBuilds.Load(),
		"coldDecodeFieldReuses":       coldDecodeFieldReuses.Load(),
		"coldDecodeFieldDecodes":      coldDecodeFieldDecodes.Load(),
		"coldDecodeElementReuses":     coldDecodeElementReuses.Load(),
		"coldDecodeElementDecodes":    coldDecodeElementDecode.Load(),
		"coldDecodeEvictions":         coldDecodeEvictions.Load(),
		"coldDecodeCopyNanos":         coldDecodeCopyNanos.Load(),
		"coldDecodeCachedBytes":       coldDecodeCachedBytes.Load(),
		"residentImageHits":           residentImageHits.Load(),
		"residentImageBuilds":         residentImageBuilt.Load(),
		"residentImageRefusals":       residentImageRefusals.Load(),
		"residentImageOversizeSkips":  residentImageOversizeSkips.Load(),
		"residentImageWaitFallbacks":  residentImageWaitFallbacks.Load(),
		"residentImageSharedBuilds":   residentImageSharedBuilds.Load(),
		"residentImageDecodeNanos":    residentImageDecodeNanos.Load(),
		"residentImageDecodeMaxNanos": residentImageDecodeMax.Load(),
	}
	for reason, count := range reasons {
		snapshot["coldPublishFallback "+reason] = count
	}
	snapshot["reloadFullsLocked"] = lockedFullReloads.Load()
	snapshot["reloadFullsInstallOnly"] = installOnlyFullReloads.Load()
	for i := range writeLockHoldBuckets {
		if count := writeLockHoldBuckets[i].Load(); count != 0 {
			snapshot[WriteLockHoldBucketKey(i)] = count
		}
	}
	for name, count := range issueReadSnapshotCounters() {
		snapshot[name] = count
	}
	for name, hold := range WriteLockHoldsSnapshot() {
		snapshot[writeLockHoldKey+name+" holds"] = hold[0]
		snapshot[writeLockHoldKey+name+" nanos"] = hold[1]
		snapshot[writeLockHoldKey+name+" Max"] = hold[2]
	}
	for name, view := range LegacyViewAccessorsSnapshot() {
		snapshot[legacyViewKey+name+" holds"] = view[0]
		snapshot[legacyViewKey+name+" nanos"] = view[1]
		snapshot[legacyViewKey+name+" Max"] = view[2]
	}
	snapshot["aggregateImageSearches"] = aggregateImageSearches.Load()
	sequencingCounters(snapshot)
	return snapshot
}

// writeLockHoldKey prefixes a snapshot's write-lock hold counters by writer,
// legacyViewKey its legacy-view decode counters by accessor.
const writeLockHoldKey, legacyViewKey = "writeLockHold ", "legacyView "

// topWriteLockHolds formats the n writers that held the write lock longest
// in total between prev and cur: "name=holds/totalMs/maxMs".
func topWriteLockHolds(prev, cur map[string]int64, n int) string {
	return topTimedCounters(prev, cur, writeLockHoldKey, n)
}

// topTimedCounters formats the n names under prefix with the most time
// between prev and cur: "name=count/totalMs/maxMs".
func topTimedCounters(prev, cur map[string]int64, prefix string, n int) string {
	type hold struct {
		name         string
		holds, nanos int64
	}
	holds := []hold{}
	for key, nanos := range cur {
		name, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		name, ok = strings.CutSuffix(name, " nanos")
		if !ok || nanos == prev[key] {
			continue
		}
		count := prefix + name + " holds"
		holds = append(holds, hold{name, cur[count] - prev[count], nanos - prev[key]})
	}
	slices.SortFunc(holds, func(a, b hold) int { return cmp.Compare(b.nanos, a.nanos) })
	parts := []string{}
	for _, h := range holds[:min(n, len(holds))] {
		parts = append(parts, fmt.Sprintf("%s=%d/%dms/%dms", h.name, h.holds, h.nanos/1e6, cur[prefix+h.name+" Max"]/1e6))
	}
	return strings.Join(parts, " ")
}

// DefaultBoundedMetadataStatsInterval is the period of the COLD summary line.
const DefaultBoundedMetadataStatsInterval = 60 * time.Second

// BoundedMetadataStatsInterval reads FLOW_BOUNDED_METADATA_STATS_INTERVAL: a
// Go duration ("30s", "2m") or whole seconds ("45"); 0 disables the summary.
// Unset or invalid values give the default (an invalid one is logged).
func BoundedMetadataStatsInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv("FLOW_BOUNDED_METADATA_STATS_INTERVAL"))
	if raw == "" {
		return DefaultBoundedMetadataStatsInterval
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
		return d
	}
	slog.Warn("bounded metadata: invalid FLOW_BOUNDED_METADATA_STATS_INTERVAL, using the default", "value", raw, "default", DefaultBoundedMetadataStatsInterval)
	return DefaultBoundedMetadataStatsInterval
}

// coldMetricsDelta compares two snapshots and returns the log attributes of
// what changed since prev, or nil when nothing did. Waits and refusals are
// deltas; slotWaitMax and the decode maxima are process-wide maxima so far.
func coldMetricsDelta(prev, cur map[string]int64, interval time.Duration) []any {
	d := func(key string) int64 { return cur[key] - prev[key] }
	avg := func(nanos, count int64) time.Duration {
		if count <= 0 {
			return 0
		}
		return time.Duration(nanos / count)
	}
	changed := d("coldSlotWaits") != 0 || d("coldSlotRefusals") != 0 || d("legacyViewRefusals") != 0 ||
		d("coldFacadeDecodes") != 0 || d("coldViewReads") != 0 || d("coldViewFailures") != 0 ||
		d("writerLockWaits") != 0 || d("coldWriterLockWaits") != 0 || d("coldWriteLockHolds") != 0 ||
		d("reloadIncrementals") != 0 || d("reloadFulls") != 0 ||
		d("residentImageBuilds") != 0 || d("residentImageOversizeSkips") != 0 || d("residentImageWaitFallbacks") != 0 ||
		d("writeLockRefusals") != 0 || d("backgroundWriteYields") != 0 || d("dbPoolWaits") != 0 || d("criticalPoolWaits") != 0
	if !changed {
		return nil
	}
	return []any{
		"interval", interval,
		"slotWaits", d("coldSlotWaits"),
		"slotWaitAvg", avg(d("coldSlotWaitNanos"), d("coldSlotWaits")),
		"slotWaitMax", time.Duration(cur["coldSlotWaitMaxNanos"]),
		"slotRefusals", d("coldSlotRefusals"),
		"slotsHeld", cur["coldSlotsHeld"],
		"slotWaiting", cur["coldSlotWaiting"],
		"viewRefusals", d("legacyViewRefusals"),
		"facadeDecodes", d("coldFacadeDecodes"),
		"facadeDecodeAvg", avg(d("coldFacadeDecodeNanos"), d("coldFacadeDecodes")),
		"facadeDecodeMax", time.Duration(cur["coldFacadeDecodeMaxNanos"]),
		"viewDecodes", d("coldViewReads"),
		"viewDecodeAvg", avg(d("coldViewDecodeNanos"), d("coldViewReads")),
		"viewDecodeMax", time.Duration(cur["coldViewDecodeMaxNanos"]),
		"viewFailures", d("coldViewFailures"),
		"lockWaits", d("writerLockWaits"),
		"lockWaitAvg", avg(d("writerLockWaitNanos"), d("writerLockWaits")),
		"lockWaitMax", time.Duration(cur["writerLockWaitMax"]),
		"coldLockWaits", d("coldWriterLockWaits"),
		"coldLockWaitAvg", avg(d("coldWriterWaitNanos"), d("coldWriterLockWaits")),
		"coldLockWaitMax", time.Duration(cur["coldWriterWaitMax"]),
		// Interactive writes refused at their admission deadline in the write
		// lock queue, and background writes that gave the lock back to them.
		"lockRefusals", d("writeLockRefusals"),
		"backgroundYields", d("backgroundWriteYields"),
		// Waits for a database connection: the main pool, and the session
		// and account pool (critical_reads.go).
		"dbPoolWaits", d("dbPoolWaits"),
		"dbPoolWaitAvg", avg(d("dbPoolWaitNanos"), d("dbPoolWaits")),
		"dbPoolInUse", cur["dbPoolInUse"],
		"criticalPoolWaits", d("criticalPoolWaits"),
		"criticalPoolWaitAvg", avg(d("criticalPoolWaitNanos"), d("criticalPoolWaits")),
		"coldWriteLockHolds", d("coldWriteLockHolds"),
		"coldPublishIncremental", d("coldPublishIncrementals"),
		"coldPublishIncrementalAvg", avg(d("coldPublishIncrementalNanos"), d("coldPublishIncrementals")),
		"coldPublishFull", d("coldPublishFulls"),
		"coldPublishFullAvg", avg(d("coldPublishFullNanos"), d("coldPublishFulls")),
		"coldPublishFallbacks", d("coldPublishFallbacks"),
		"reloadIncremental", d("reloadIncrementals"),
		"reloadIncrementalAvg", avg(d("reloadIncrementalNanos"), d("reloadIncrementals")),
		"reloadFull", d("reloadFulls"),
		"reloadFullAvg", avg(d("reloadFullNanos"), d("reloadFulls")),
		"decodeImageHits", d("coldDecodeImageHits"),
		"decodeImageBuilds", d("coldDecodeImageBuilds"),
		// The paged bootstrap's shared image (resident_generation.go):
		// residentImageHits are its cache hits (decodeImageHits counts only
		// COLD facade copies), oversize skips are reads that did not build
		// an image known not to fit, wait fallbacks are reads that stopped
		// waiting for a build and read their source.
		"decodeImageOversizeSkips", d("residentImageOversizeSkips"),
		"residentImageHits", d("residentImageHits"),
		"residentImageBuilds", d("residentImageBuilds"),
		"residentImageRefusals", d("residentImageRefusals"),
		"residentImageSharedBuilds", d("residentImageSharedBuilds"),
		"residentImageWaitFallbacks", d("residentImageWaitFallbacks"),
		"residentImageDecodeAvg", avg(d("residentImageDecodeNanos"), d("residentImageBuilds")),
		"residentImageDecodeMax", time.Duration(cur["residentImageDecodeMaxNanos"]),
		"decodeRecordsReused", d("coldDecodeElementReuses"),
		"decodeRecordsDecoded", d("coldDecodeElementDecodes"),
		"decodeCopyAvg", avg(d("coldDecodeCopyNanos"), d("coldDecodeImageHits")+d("coldDecodeImageBuilds")),
		"decodeCachedBytes", cur["coldDecodeCachedBytes"],
		"lockHolds", topWriteLockHolds(prev, cur, 6),
		// The accessors behind viewDecodes: "accessor=views/totalMs/maxMs".
		"viewAccessors", topTimedCounters(prev, cur, legacyViewKey, 6),
	}
}

// RunColdMetricsLog logs one "bounded metadata: cold path" line per interval
// with the counter deltas since the previous line, only when something
// changed. It blocks until ctx ends and starts nothing (returns at once) when
// interval is not positive.
func RunColdMetricsLog(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	prev := ColdMetricsSnapshot()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cur := ColdMetricsSnapshot()
			if attrs := coldMetricsDelta(prev, cur, interval); attrs != nil {
				slog.Info("bounded metadata: cold path", attrs...)
			}
			prev = cur
		}
	}
}

// MetadataCatalogCompleteness is one workspace's catalog state: collections
// counts the collections with canonical records or a catalog row, incomplete
// those whose catalog backfill has not finished.
type MetadataCatalogCompleteness struct {
	Workspace   string
	Collections int
	Incomplete  int
}

// MetadataCatalogCompleteness counts, per workspace, the metadata collections
// and those whose catalog is not complete (phase 2). Read-only SQL counts; no
// record body is read.
func (s *SQLiteStore) MetadataCatalogCompleteness(ctx context.Context) ([]MetadataCatalogCompleteness, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT f.workspace_key, COUNT(*),
		COALESCE(SUM(CASE WHEN p.field IS NULL OR p.phase<>2 THEN 1 ELSE 0 END),0)
		FROM (SELECT workspace_key,field FROM workspace_metadata_records
			UNION SELECT workspace_key,field FROM metadata_catalog_collections) f
		LEFT JOIN metadata_catalog_collections p ON p.workspace_key=f.workspace_key AND p.field=f.field
		GROUP BY f.workspace_key ORDER BY f.workspace_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []MetadataCatalogCompleteness
	for rows.Next() {
		var c MetadataCatalogCompleteness
		if err := rows.Scan(&c.Workspace, &c.Collections, &c.Incomplete); err != nil {
			return nil, err
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

// LogMetadataCatalogCompleteness logs aggregate counts for bounded startup.
func (s *SQLiteStore) LogMetadataCatalogCompleteness(ctx context.Context) {
	if !s.BoundedMetadataEnabled() {
		return
	}
	catalogs, err := s.MetadataCatalogCompleteness(ctx)
	if err != nil && err != sql.ErrNoRows {
		slog.Warn("bounded metadata: catalog completeness unavailable")
		return
	}
	collections, incomplete := 0, 0
	for _, c := range catalogs {
		collections += c.Collections
		incomplete += c.Incomplete
	}
	level := slog.LevelInfo
	if incomplete > 0 {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "bounded metadata: catalog", "complete", incomplete == 0,
		"workspaces", len(catalogs), "collections", collections, "incompleteCollections", incomplete)
}
