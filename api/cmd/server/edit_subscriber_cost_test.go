package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"maps"
	"runtime/pprof"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/telemetry"
	"github.com/google/pprof/profile"
)

// Keep the request and telemetry boundaries of the status inbox measurement.
// A first edit creates groups, so it needs a new issue each round.
// Successive edits can update the same open groups.
func TestEditSubscriberCost(t *testing.T) {
	if run := flag.Lookup("test.run").Value.String(); run != "^"+t.Name()+"$" && run != t.Name() {
		t.Skip("select by exact test name")
	}
	type editCase struct {
		n       int
		open    bool
		issues  [3]discussionSize
		samples [3]discussionSample
	}
	var cases []editCase
	var sizes []discussionSize
	for _, n := range []int{5, 50, 800} {
		first, repeat := editCase{n: n}, editCase{n: n, open: true}
		existing := discussionSize{recipients: n, status: true}
		sizes = append(sizes, existing)
		for i := range first.issues {
			first.issues[i] = discussionSize{recipients: n, status: true, fresh: true, suffix: fmt.Sprintf("_fresh%d", i)}
			repeat.issues[i] = existing
			sizes = append(sizes, first.issues[i])
		}
		cases = append(cases, first, repeat)
	}
	f, db := discussionFixture(t, sizes, true)
	rec, err := telemetry.New(telemetry.Options{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rec.Start()
	defer rec.Close(context.Background())

	var buf bytes.Buffer
	byLabel := map[string]*discussionSample{}
	func() {
		if err := pprof.StartCPUProfile(&buf); err != nil {
			t.Fatal(err)
		}
		defer pprof.StopCPUProfile()
		for i := range cases {
			c := &cases[i]
			for round, size := range c.issues {
				edit := 0
				if c.open {
					edit = round
				}
				key := fmt.Sprintf("n=%d/open=%t/round=%d", c.n, c.open, round+1)
				byLabel[key] = &c.samples[round]
				pprof.Do(t.Context(), pprof.Labels("edit", key), func(context.Context) {
					c.samples[round] = editSubscriberRequest(t, f, rec, db.driver, size, edit)
				})
			}
		}
	}()
	p, err := profile.Parse(&buf)
	if err != nil {
		t.Fatal(err)
	}
	// Labels propagate to workers. Only the synchronous handler is part
	// of the PATCH. SQL and the two timed sinks already have wall timers.
	if len(p.SampleType) != 2 || p.SampleType[1].Unit != "nanoseconds" {
		t.Fatal("missing CPU times")
	}
	for _, sample := range p.Sample {
		labels := sample.Label["edit"]
		if len(labels) != 1 {
			continue
		}
		var stack strings.Builder
		for _, loc := range sample.Location {
			for _, line := range loc.Line {
				if line.Function != nil {
					stack.WriteString(line.Function.Name)
					stack.WriteByte('\n')
				}
			}
		}
		part := editSubscriberCPU(stack.String())
		if part == "" {
			continue
		}
		s := byLabel[labels[0]]
		if s == nil {
			t.Fatalf("invalid edit label %q", labels)
		}
		d := time.Duration(sample.Value[1])
		s.times[part] += d
		s.times["sampledCPU"] += d
		s.times["unassigned"] -= d
	}

	t.Log(db.driver, "journal capture", f.repository.RecordJournalCapture(), "SQL uses request telemetry. Row fetches and unmetered capture calls remain in server time.")
	t.Log("Three edits per row. Independent medians in ms. SQL entries are calls/ms, transaction controls separate. Pool wait overlaps SQL. No issue row lock on SQLite.")
	t.Log("Server = wall - SQL - transaction controls - queue. Live and webhook time the real sinks with no clients or endpoints. Email disabled.")
	t.Log("Unassigned = server - live - webhook - sampledCPU. Sampling can give a negative difference or zero for short stages.")
	var largest string
	for _, c := range cases {
		title := fmt.Sprintf("%s n=%d open=%t", db.driver, c.n, c.open)
		part := logEditSubscriberCost(t, title, c.n, c.samples)
		if c.n == 800 && c.open {
			largest = part
		}
	}
	t.Log("Largest server part for 800 subscribers with open notices:", largest)
}

func editSubscriberRequest(t *testing.T, f scalePlatformFixture, rec *telemetry.Recorder, driver string, size discussionSize, edit int) discussionSample {
	t.Helper()
	var live, hooks, notices atomic.Int64
	f.repository.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
		start := time.Now()
		f.service.publishRealtime(key, e)
		live.Add(int64(time.Since(start)))
		if e.Type == "notification.created" {
			notices.Add(1)
		}
	})
	defer f.repository.SetRealtimeSink(f.service.publishRealtime)
	f.repository.SetWebhookSink(func(key string, e domain.DomainEvent) {
		start := time.Now()
		f.service.dispatchDomainEvent(key, e)
		hooks.Add(int64(time.Since(start)))
	})
	defer f.repository.SetWebhookSink(f.service.dispatchDomainEvent)
	pool := func() time.Duration {
		var total time.Duration
		for _, p := range f.repository.TelemetryStats(true).DB {
			total += time.Duration(p.WaitNanos)
		}
		return total
	}
	before := pool()
	s := discussionRequest(t, f, rec, driver, size, "status", edit)
	if notices.Load() != int64(size.recipients) {
		t.Fatalf("n=%d fresh=%t notice signals=%d", size.recipients, size.fresh, notices.Load())
	}
	s.times["pool"] = pool() - before
	s.times["wall"] = s.wall
	s.times["held"] = s.held
	s.times["sql"] = s.wall - s.times["serverResidual"] - s.times["queue"] - s.times["begin"] - s.times["commit"]
	s.times["live"] = time.Duration(live.Load())
	s.times["webhook"] = time.Duration(hooks.Load())
	s.times["unassigned"] = s.times["serverResidual"] - s.times["live"] - s.times["webhook"]
	return s
}

// Assign a stack once, by caller before codec. For example, decoding a
// locked row checks its preimage, and belongs with the other lock checks.
func editSubscriberCPU(stack string) string {
	has := func(s string) bool { return strings.Contains(stack, s) }
	switch {
	case !has(".ServeHTTP") || !has(".discussionRequest"), has(".publishRealtime"), has(".dispatchDomainEvent"),
		has("database/sql.(*Tx).ExecContext"), has("database/sql.(*Tx).QueryContext"), has("database/sql.(*DB).QueryContext"),
		has("database/sql.(*DB).ExecContext"), has("database/sql.(*DB).BeginTx"), has("database/sql.(*Tx).Commit"),
		has("database/sql.(*Stmt).ExecContext"), has(".rewriteSQL"), has(".textArgs"):
		return ""
	case has(".discussionRequest.func"):
		return "observer"
	case has("database/sql.(*Rows)."):
		return "fetch"
	case has(".queueNotificationEmails"), has(".notificationDigestDue"), has(".notificationUrgent"):
		return "email"
	case has(".issueReaders"), has("(*issueReadersLookup)"):
		return "visibility"
	case has(".issueUpdateEventFields"), has(".encodeMetadataRealtimePayload"), has(".insertDomainEvent"),
		has(".publishNotificationSignals"), has(".appendIssueUpdateActivity"), has(".sequenceCommittedEvents"):
		return "events"
	case has(".enqueueNotificationDeliveries"):
		return "deliveryLookup"
	case has(".appendIssueNotifications"):
		return "noticeMerge"
	case has(".occurrenceFingerprint"):
		return "fingerprint"
	case has(".loadIssueInbox"), has(".scopedDeliveryRows"):
		return "loadInbox"
	case has(".lockUnchangedContent"), has(".changedRecords"):
		return "checkInbox"
	case has(".buildContentRecordRow"), has(".encodedContentRecordIdentity"), has(".noteNotificationRow"):
		return "rowDecode"
	case has(".encodeOwnedMetadataValue"), has(".metadataOffloadAssemblyWork"), has(".metadataAggregatePayloadJSONWork"),
		has("encoding/json.Marshal"), has("encoding/json.(*Encoder).Encode"):
		return "encoding"
	case has(".cloneSnapshotValue"):
		return "copy"
	case has(".writeChanged"):
		return "otherInboxWrite"
	case has(".flushRecordJournal"):
		return "journalWork"
	case has("(*sqlTx).commitChecked"):
		return "commitWork"
	case has("(*issueHotInputs)"), has("(*issueRowInputs)"), has(".loadIssueProjectInputsFrom"):
		return "inputs"
	}
	return "otherCPU"
}

func editMedian[T ~int | ~int64](a, b, c T) T {
	values := []T{a, b, c}
	slices.Sort(values)
	return values[1]
}

func logEditSubscriberCost(t *testing.T, title string, n int, group [3]discussionSample) string {
	if n == 800 && group[0].times["sampledCPU"]+group[1].times["sampledCPU"]+group[2].times["sampledCPU"] == 0 {
		t.Fatalf("%s missing handler CPU samples", title)
	}
	ms := func(name string) float64 {
		d := editMedian(group[0].times[name], group[1].times[name], group[2].times[name])
		return float64(d) / float64(time.Millisecond)
	}
	t.Log(fmt.Sprintf("%s wall=%.3f held=%.3f statements=%d sql=%.3f queue=%.3f pool=%.3f server=%.3f sampledCPU=%.3f",
		title, ms("wall"), ms("held"), editMedian(group[0].sql, group[1].sql, group[2].sql), ms("sql"), ms("queue"), ms("pool"), ms("serverResidual"), ms("sampledCPU")))
	keys := map[string]int{}
	for _, s := range group {
		maps.Copy(keys, s.statements)
	}
	var fields []string
	for _, name := range slices.Sorted(maps.Keys(keys)) {
		calls := editMedian(group[0].statements[name], group[1].statements[name], group[2].statements[name])
		fields = append(fields, fmt.Sprintf("%s=%d/%.3f", name, calls, ms(name)))
	}
	t.Log(title, "SQL", strings.Join(fields, " "))
	fields = nil
	largest := "live"
	for _, name := range strings.Fields("live webhook email visibility events encoding deliveryLookup noticeMerge fingerprint loadInbox checkInbox rowDecode copy otherInboxWrite inputs journalWork commitWork fetch observer otherCPU") {
		fields = append(fields, fmt.Sprintf("%s=%.3f", name, ms(name)))
		if ms(name) > ms(largest) {
			largest = name
		}
	}
	t.Log(title, "server", strings.Join(fields, " "))
	for _, s := range group {
		if s.wall == editMedian(group[0].wall, group[1].wall, group[2].wall) {
			t.Log(title, "median-wall request", s.sql, "statements", s.times)
			break
		}
	}
	t.Log(fmt.Sprintf("%s visibility_cpu_us/person=%.3f unassigned=%.3f largest=%s %.3f",
		title, 1000*ms("visibility")/float64(n), ms("unassigned"), largest, ms(largest)))
	return fmt.Sprintf("%s %.3f ms", largest, ms(largest))
}
