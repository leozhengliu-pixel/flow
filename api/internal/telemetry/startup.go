package telemetry

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

type StartupPhase uint8

const (
	StartupListener StartupPhase = iota
	StartupDatabase
	StartupJournalRepair
	StartupMetadataCatalog
	StartupMetadataAdmission
	StartupServerSetup
)

var startupPhases = [...]string{"listener", "database", "journal_repair", "metadata_catalog", "metadata_admission", "server_setup"}

type startupTiming struct {
	active   time.Time
	duration time.Duration
	seen     bool
}

// Startup records bounded phase labels independently of the store's metrics source.
type Startup struct {
	mu     sync.Mutex
	began  time.Time
	ready  time.Duration
	phases [len(startupPhases)]startupTiming
}

func NewStartup(began time.Time) *Startup { return &Startup{began: began} }

func (r *Recorder) SetStartup(startup *Startup) { r.startup.Store(startup) }

type startupKey struct{}

func (s *Startup) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, startupKey{}, s)
}

func RunStartupPhase(ctx context.Context, phase StartupPhase, run func() error) (err error) {
	s, _ := ctx.Value(startupKey{}).(*Startup)
	if s == nil {
		return run()
	}
	began := time.Now()
	s.mu.Lock()
	s.phases[phase].active = began
	s.phases[phase].seen = true
	s.mu.Unlock()
	slog.InfoContext(ctx, "startup phase started", "phase", startupPhases[phase], "elapsed_ms", began.Sub(s.began).Milliseconds())
	defer func() {
		elapsed := time.Since(began)
		s.mu.Lock()
		s.phases[phase].duration += elapsed
		s.phases[phase].active = time.Time{}
		s.mu.Unlock()
		slog.InfoContext(ctx, "startup phase finished", "phase", startupPhases[phase], "duration_ms", elapsed.Milliseconds(),
			"elapsed_ms", time.Since(s.began).Milliseconds(), "ok", err == nil)
	}()
	return run()
}

func (s *Startup) Ready() {
	elapsed := time.Since(s.began)
	s.mu.Lock()
	s.ready = elapsed
	s.mu.Unlock()
	slog.Info("startup ready", "elapsed_ms", elapsed.Milliseconds())
}

func (s *Startup) export(b *metricBatch, now time.Time) {
	s.mu.Lock()
	ready, phases := s.ready, s.phases
	s.mu.Unlock()
	var readyValue int64
	if ready != 0 {
		readyValue = 1
		b.number(metricSpec{"flow.startup.ready.duration", "ms", gauge}, labels{}, ready.Milliseconds())
	}
	b.number(metricSpec{"flow.startup.ready", "1", gauge}, labels{}, readyValue)
	for i, timing := range phases {
		l := labels{kind: startupPhases[i]}
		var active int64
		if !timing.active.IsZero() {
			active = 1
			timing.duration += max(0, now.Sub(timing.active))
		}
		b.number(metricSpec{"flow.startup.phase.active", "1", gauge}, l, active)
		if timing.seen {
			b.number(metricSpec{"flow.startup.phase.duration", "ms", gauge}, l, timing.duration.Milliseconds())
		}
	}
}
