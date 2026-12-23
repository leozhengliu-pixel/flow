package main

import (
	"container/list"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"flow/api/internal/store"
)

const (
	applicationGrantEntries = 1024
	// An application's remembered people and parent teams.
	applicationGrantPeople = 16
	// An entry unused for this long goes. That covers an application or a
	// workspace that is gone: neither has deliveries any more.
	applicationGrantIdle = 10 * time.Minute
)

// applicationGrantMemory remembers, per workspace and application, which
// personal authorizations belong to it, so that an attempt can read them by
// key. It decides nothing: every attempt reads the rows live, and nothing is
// refused before a full read.
type applicationGrantMemory struct {
	mu      sync.Mutex
	entries map[[2]string]*list.Element
	order   list.List
}

type applicationGrantEntry struct {
	key     [2]string
	grants  []store.ApplicationGrant
	parents []string
	used    time.Time
}

func (m *applicationGrantMemory) get(key [2]string) applicationGrantEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	element, ok := m.entries[key]
	if !ok {
		return applicationGrantEntry{}
	}
	entry := element.Value.(applicationGrantEntry)
	entry.used = time.Now()
	element.Value = entry
	m.order.MoveToFront(element)
	return entry
}

func (m *applicationGrantMemory) drop(element *list.Element) {
	m.order.Remove(element)
	delete(m.entries, element.Value.(applicationGrantEntry).key)
}

func (m *applicationGrantMemory) forget(key [2]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if element, ok := m.entries[key]; ok {
		m.drop(element)
	}
}

// expire runs on every scheduler tick of every server.
func (m *applicationGrantMemory) expire(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for oldest := m.order.Back(); oldest != nil && now.Sub(oldest.Value.(applicationGrantEntry).used) > applicationGrantIdle; oldest = m.order.Back() {
		m.drop(oldest)
	}
}

func (m *applicationGrantMemory) put(entry applicationGrantEntry) {
	entry.grants = slices.Clone(entry.grants[:min(len(entry.grants), applicationGrantPeople)])
	entry.parents = slices.Clone(entry.parents[:min(len(entry.parents), applicationGrantPeople)])
	entry.used = time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = map[[2]string]*list.Element{}
	}
	if element, ok := m.entries[entry.key]; ok {
		element.Value = entry
		m.order.MoveToFront(element)
		return
	}
	m.entries[entry.key] = m.order.PushFront(entry)
	if m.order.Len() > applicationGrantEntries {
		m.drop(m.order.Back())
	}
}

// applicationGrantScans shares a full read between the deliveries of one
// scheduler run, for at most a second. A run lists its deliveries before its
// first full read, so each of them was queued before what it is refused by. A
// delivery queued later belongs to another run or to its own first attempt,
// and these read again.
type applicationGrantScans map[[2]string]applicationGrantScan

type applicationGrantScan struct {
	grants []store.ApplicationGrant
	at     time.Time
	// refused holds the teams this read found too few readers for. Access that
	// it did find is never taken from here.
	refused map[string]bool
}

type applicationGrantScansKey struct{}

func (s *server) scanApplicationGrants(ctx context.Context, key [2]string) (applicationGrantScan, error) {
	scans, _ := ctx.Value(applicationGrantScansKey{}).(applicationGrantScans)
	if scan, ok := scans[key]; ok && time.Since(scan.at) < time.Second {
		return scan, nil
	}
	scan := applicationGrantScan{at: time.Now(), refused: map[string]bool{}}
	var err error
	if scan.grants, err = s.store.ApplicationGrants(ctx, key[0], key[1]); err == nil && scans != nil {
		scans[key] = scan
	}
	return scan, err
}

// joinNew returns first followed by what rest adds to it.
func joinNew[T comparable](first, rest []T) []T {
	joined := slices.Clone(first)
	for _, item := range rest {
		if !slices.Contains(joined, item) {
			joined = append(joined, item)
		}
	}
	return joined
}

// personalApplicationTeams names those of the teams that somebody who
// authorized the application for themselves may read now. It looks further
// than the remembered people only when they do not account for enough teams.
func (s *server) personalApplicationTeams(ctx context.Context, workspace, clientID string, teams []string, enough int) ([]string, error) {
	key := [2]string{workspace, clientID}
	remembered := s.applicationGrants.get(key)
	if len(remembered.grants) > 0 {
		access, err := s.store.ReadApplicationGrantAccess(ctx, workspace, remembered.grants, teams, remembered.parents)
		if err != nil {
			return nil, err
		}
		if len(access.Teams) >= enough {
			if parents := joinNew(access.Parents, remembered.parents); len(parents) > len(remembered.parents) {
				s.applicationGrants.put(applicationGrantEntry{key: key, grants: remembered.grants, parents: parents})
			}
			return access.Teams, nil
		}
	}
	scan, err := s.scanApplicationGrants(ctx, key)
	if err != nil {
		return nil, err
	}
	if len(scan.grants) == 0 {
		s.applicationGrants.forget(key)
	}
	asked := fmt.Sprintf("%d %q", enough, teams)
	if scan.refused[asked] {
		return nil, nil
	}
	next := applicationGrantEntry{key: key, parents: remembered.parents}
	var readable []string
	for part := range slices.Chunk(scan.grants, 500) {
		access, err := s.store.ReadApplicationGrantAccess(ctx, workspace, part, teams, next.parents)
		if err != nil {
			return nil, err
		}
		readable = joinNew(readable, access.Teams)
		next.grants = append(next.grants, access.Grants...)
		next.parents = joinNew(access.Parents, next.parents)
		if len(readable) >= enough {
			// Those who read these teams come first, then the ones known before.
			next.grants = joinNew(next.grants, remembered.grants)
			s.applicationGrants.put(next)
			return readable, nil
		}
	}
	scan.refused[asked] = true
	return readable, nil
}
