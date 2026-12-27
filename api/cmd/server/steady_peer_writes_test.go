package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// steadyLabelsPath waits for the installed copy. The list of all labels reads
// SQL and would run no refresh.
const steadyLabelsPath = "/api/teams/seed-open/labels"

// steadyLabels counts the labels of the other server in the installed copy,
// as a reader finds it that compares nothing with SQL.
func (p *revocationPeers) steadyLabels(t *testing.T) int {
	t.Helper()
	data, ok := p.reader.store.BootstrapFor(p.workspace)
	if !ok {
		t.Error("the workspace left the installed copy")
	}
	count := 0
	for _, label := range data.Labels {
		if strings.HasPrefix(label.Name, "Steady ") {
			count++
		}
	}
	return count
}

// copyHasLabel looks into the installed copy itself. An answer proves less: a
// handler behind the freshness check can still read the labels from SQL.
func (p *revocationPeers) copyHasLabel(name string) bool {
	data, _ := p.reader.store.BootstrapFor(p.workspace)
	return slices.ContainsFunc(data.Labels, func(label domain.IssueLabel) bool { return label.Name == name })
}

func (p *revocationPeers) addSteadyLabel(t *testing.T, name string) {
	if status := p.adminStatus(t, http.MethodPost, steadyLabelsPath, map[string]any{"name": name, "color": "#5e6ad2"}); status != http.StatusCreated {
		t.Errorf("%s: %d", name, status)
	}
}

// Another server commits during every build of a refresh, so no build ever
// matches SQL when it is ready. A request still gets its answer from the
// refresh it started, with everything that was committed before it began.
func TestRequestDuringSteadyPeerWrites(t *testing.T) {
	for _, mode := range []string{"off", "on"} {
		for _, steady := range []int{2, 20} {
			t.Run(fmt.Sprintf("peer sync %s, %d changes", mode, steady), func(t *testing.T) {
				p := newRevocationPeers(t, mode, false)
				p.seed(t)
				read := revocationRequest{method: http.MethodGet, path: steadyLabelsPath}
				if a := p.send(t, p.admin, "", p.readerURL, read); a.status != http.StatusOK {
					t.Fatalf("before: %d: %.300s", a.status, a.body)
				}
				var changes, seen atomic.Int64
				var active atomic.Bool
				// Readers that compare nothing with SQL never lose what the
				// copy already had.
				forward := func() {
					now := int64(p.steadyLabels(t))
					if before := seen.Swap(now); now < before {
						t.Errorf("the installed copy went back from %d changes to %d", before, now)
					}
				}
				hook := func(int) {
					if !active.CompareAndSwap(false, true) {
						return
					}
					defer active.Store(false)
					forward()
					if n := changes.Add(1); n <= int64(steady) {
						p.addSteadyLabel(t, fmt.Sprintf("Steady %d.", n))
					}
				}
				p.beforeInstall.Store(&hook)
				for request := 1; request == 1 || changes.Load() < int64(steady); request++ {
					p.builds.Store(0)
					own := fmt.Sprintf("Steady before request %d.", request)
					p.addSteadyLabel(t, own)
					started := time.Now()
					a := p.send(t, p.admin, "", p.readerURL, read)
					t.Logf("request %d: %d after %d builds in %s, %d changes", request, a.status, p.builds.Load(), time.Since(started).Round(time.Millisecond), changes.Load())
					if a.status != http.StatusOK || p.builds.Load() < 1 || p.builds.Load() > 3 {
						t.Fatalf("request %d: %d after %d builds: %.300s", request, a.status, p.builds.Load(), a.body)
					}
					if !bytes.Contains(a.body, []byte(own)) || !p.copyHasLabel(own) {
						t.Fatalf("request %d accepted a copy without a change committed before it: %.500s", request, a.body)
					}
					forward()
				}
				p.beforeInstall.Store(nil)
				last := fmt.Sprintf("Steady %d.", steady)
				if a := p.send(t, p.admin, "", p.readerURL, read); a.status != http.StatusOK || !bytes.Contains(a.body, []byte(last)) {
					t.Fatalf("after the changes: %d: %.500s", a.status, a.body)
				}
			})
		}
	}
}

// A request joins a refresh whose last build read SQL before the request
// began. The end of that refresh is not enough: the request accepts only a
// copy that covers its own first probe.
func TestRequestNeedsCopyOfItsOwnFirstProbe(t *testing.T) {
	for _, mode := range []string{"off", "on"} {
		t.Run("peer sync "+mode, func(t *testing.T) {
			p := newRevocationPeers(t, mode, false)
			p.seed(t)
			read := revocationRequest{method: http.MethodGet, path: steadyLabelsPath}
			if a := p.send(t, p.admin, "", p.readerURL, read); a.status != http.StatusOK {
				t.Fatalf("before: %d: %.300s", a.status, a.body)
			}
			type outcome struct {
				err  error
				late bool
			}
			joined := make(chan outcome, 1)
			var active, started atomic.Bool
			hook := func(n int) {
				if n > 3 || !active.CompareAndSwap(false, true) {
					return
				}
				defer active.Store(false)
				if n < 3 {
					p.addSteadyLabel(t, fmt.Sprintf("Steady %d.", n))
					return
				}
				p.addSteadyLabel(t, "Steady late.")
				waiting := make(chan struct{})
				signal := sync.OnceFunc(func() { close(waiting) })
				ctx := context.WithValue(t.Context(), peerReadProbe{}, func() bool { started.Store(true); signal(); return false })
				go func() {
					err := p.reader.ensureCurrentWorkspace(ctx, p.workspace)
					signal()
					joined <- outcome{err, p.copyHasLabel("Steady late.")}
				}()
				<-waiting
			}
			p.builds.Store(0)
			p.addSteadyLabel(t, "Steady first.")
			p.beforeInstall.Store(&hook)
			first := p.send(t, p.admin, "", p.readerURL, read)
			if !started.Load() {
				t.Fatalf("the refresh ended after %d builds: %d", p.builds.Load(), first.status)
			}
			if first.status != http.StatusOK || !bytes.Contains(first.body, []byte("Steady first.")) {
				t.Errorf("the request that started the refresh: %d: %.500s", first.status, first.body)
			}
			if got := <-joined; got.err != nil || !got.late {
				t.Errorf("the request that joined it accepted a copy with the late change %t: %v", got.late, got.err)
			}
			t.Logf("%d builds", p.builds.Load())
		})
	}
}
