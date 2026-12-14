package telemetry

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	common "go.opentelemetry.io/proto/otlp/common/v1"
)

// BootstrapImage is one request's use of the resident decoded workspace
// image (the paged issue bootstrap's fast path): whether the cache had it,
// whether the request built it, shared another request's build or skipped
// it, how long it waited and the build decoded, the image's size against the
// cache budget, why it was not used, and which path finally served the
// request. It is attached to the request (WithBootstrapImage) whether or not
// telemetry is enabled, so the request's own 503 can name it too
// (ServerTiming). Values are enumerations, sizes, durations and collection
// names; never workspace names or content.
type BootstrapImage struct {
	mu     sync.Mutex
	sample BootstrapImageSample
}

// BootstrapImageSample is a BootstrapImage's values.
type BootstrapImageSample struct {
	// Lookup: hit, miss, known_oversize or disabled.
	Lookup string
	// Build: built (this request started the build), shared (it waited for
	// another request's build) or skipped.
	Build string
	// BuildScope: workspace or bootstrap. BuildCause: cold (no cached image) or stale (required frames differ).
	BuildScope, BuildCause string
	// Refusal: why the image did not serve the request: oversize, disabled,
	// cancelled or deadline. Empty when it served it.
	Refusal string
	// Served: resident or bounded (the bounded projection).
	Served                  string
	ImageBytes, BudgetBytes int64
	Wait, Decode            time.Duration
	Projection              time.Duration
	// Collections: the collections that dominate the decode, by decoded
	// bytes: "projectUpdates=1048576B/1200ms,issues=...".
	Collections string
}

type bootstrapImageKey struct{}

// WithBootstrapImage attaches a BootstrapImage to ctx and to the request's
// telemetry record when there is one.
func WithBootstrapImage(ctx context.Context) (context.Context, *BootstrapImage) {
	trace := &BootstrapImage{}
	if r := fromContext(ctx); r != nil {
		r.mu.Lock()
		r.bootstrapImage = trace
		r.mu.Unlock()
	}
	return context.WithValue(ctx, bootstrapImageKey{}, trace), trace
}

// BootstrapImageFrom is ctx's BootstrapImage (nil when none; its methods
// accept nil).
func BootstrapImageFrom(ctx context.Context) *BootstrapImage {
	if ctx == nil {
		return nil
	}
	trace, _ := ctx.Value(bootstrapImageKey{}).(*BootstrapImage)
	return trace
}

// Set updates the values.
func (t *BootstrapImage) Set(update func(*BootstrapImageSample)) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	update(&t.sample)
}

// Sample returns a copy of the values.
func (t *BootstrapImage) Sample() BootstrapImageSample {
	if t == nil {
		return BootstrapImageSample{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sample
}

var (
	bootstrapImageLookups  = []string{"hit", "miss", "known_oversize", "disabled"}
	bootstrapImageBuilds   = []string{"built", "shared", "skipped"}
	bootstrapImageRefusals = []string{"oversize", "disabled", "cancelled", "deadline"}
	bootstrapImageServed   = []string{"resident", "bounded"}
	bootstrapCollections   = regexp.MustCompile(`^[A-Za-z]+=[0-9]+B/[0-9]+ms(,[A-Za-z]+=[0-9]+B/[0-9]+ms)*$`)
)

func pick(value string, allowed []string) string {
	if slices.Contains(allowed, value) {
		return value
	}
	return ""
}

// Empty reports that no bootstrap image step was recorded.
func (s BootstrapImageSample) Empty() bool { return s == BootstrapImageSample{} }

func (s BootstrapImageSample) attrs() []*common.KeyValue {
	if s.Empty() {
		return nil
	}
	var out []*common.KeyValue
	for _, item := range [...][2]string{
		{"flow.bootstrap.image.lookup", pick(s.Lookup, bootstrapImageLookups)},
		{"flow.bootstrap.image.build", pick(s.Build, bootstrapImageBuilds)},
		{"flow.bootstrap.image.scope", pick(s.BuildScope, []string{"workspace", "bootstrap", "bootstrap_stripped"})},
		{"flow.bootstrap.image.cause", pick(s.BuildCause, []string{"cold", "stale"})},
		{"flow.bootstrap.image.refusal", pick(s.Refusal, bootstrapImageRefusals)},
		{"flow.bootstrap.served", pick(s.Served, bootstrapImageServed)},
	} {
		if item[1] != "" {
			out = append(out, strAttr(item[0], item[1]))
		}
	}
	out = append(out,
		intAttr("flow.bootstrap.image.bytes", s.ImageBytes),
		intAttr("flow.bootstrap.image.budget_bytes", s.BudgetBytes),
		intAttr("flow.bootstrap.image.wait_us", s.Wait.Microseconds()),
		intAttr("flow.bootstrap.image.decode_us", s.Decode.Microseconds()),
		intAttr("flow.bootstrap.projection_us", s.Projection.Microseconds()),
	)
	if s.Collections != "" && clean(s.Collections) && bootstrapCollections.MatchString(s.Collections) {
		out = append(out, strAttr("flow.bootstrap.image.collections", s.Collections))
	}
	return out
}

// ServerTiming is a Server-Timing entry naming the values, for a response
// that ends the request early (the bootstrap's first-byte deadline).
func (s BootstrapImageSample) ServerTiming() string {
	if s.Empty() {
		return ""
	}
	parts := []string{}
	for _, item := range [4][2]string{
		{"lookup", pick(s.Lookup, bootstrapImageLookups)},
		{"build", pick(s.Build, bootstrapImageBuilds)},
		{"refusal", pick(s.Refusal, bootstrapImageRefusals)},
		{"served", pick(s.Served, bootstrapImageServed)},
	} {
		if item[1] != "" {
			parts = append(parts, item[0]+"="+item[1])
		}
	}
	parts = append(parts, fmt.Sprintf("bytes=%d budget=%d wait_ms=%d decode_ms=%d projection_ms=%d",
		s.ImageBytes, s.BudgetBytes, s.Wait.Milliseconds(), s.Decode.Milliseconds(), s.Projection.Milliseconds()))
	if s.Collections != "" && bootstrapCollections.MatchString(s.Collections) {
		parts = append(parts, "collections="+s.Collections)
	}
	return fmt.Sprintf("bootstrap-image;desc=%q;dur=%.2f", strings.Join(parts, " "), float64((s.Wait+s.Projection).Microseconds())/1000)
}

// RecordKind is Record with the instance's kind (a constant label, such as
// the role or path of the step).
func RecordKind(ctx context.Context, stage Stage, kind string, start time.Time, elapsed time.Duration) {
	if r := fromContext(ctx); r != nil && stage < stageCount {
		r.addStage(stage, start, elapsed, kind, "")
	}
}
