package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func applicationOutputContext(ctx context.Context) (context.Context, func()) {
	var mu sync.Mutex
	var releases []func()
	closed := false
	ctx = store.WithMetadataOutputOwner(ctx, func(close func()) bool {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return false
		}
		releases = append(releases, close)
		return true
	})
	return ctx, func() {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		closed = true
		owned := releases
		releases = nil
		mu.Unlock()
		for _, close := range owned {
			close()
		}
	}
}

func (s *server) applicationAccessRead(ctx context.Context, userID, projection string) (domain.ApplicationInstallation, func(), error) {
	if !s.store.BoundedMetadataEnabled() {
		app, err := s.store.ApplicationByUser(ctx, userID)
		return app, func() {}, err
	}
	read, err := s.store.BeginApplicationAccessRead(store.WithLiveApplicationPolicy(ctx), userID, projection)
	if err != nil {
		return domain.ApplicationInstallation{}, func() {}, err
	}
	return read.Installation, read.Close, nil
}

// unreadAccess is the refusal for its callers after a failed read, which says
// nothing about access.
type unreadAccess struct{ refusal, cause error }

func (e unreadAccess) Unwrap() error        { return e.cause }
func (e unreadAccess) Error() string        { return e.refusal.Error() }
func (e unreadAccess) Is(target error) bool { return target == e.refusal }

// refusedAccess is the refusal for an error of an access read.
func refusedAccess(refusal, err error) error {
	if accessReadFailed(err) {
		return unreadAccess{refusal, err}
	}
	return refusal
}

// accessReadFailed reports an error that leaves open whether there is access:
// neither a refusal nor a record that does not exist.
func accessReadFailed(err error) bool {
	if errors.As(err, new(unreadAccess)) {
		return true
	}
	return err != nil && !authorizationDenied(err) && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, errNotFound) && !errors.Is(err, errSelectedIssuesMissing)
}

// applicationTaskAccess reports whether the application may still work on the
// task. An error leaves it open.
func (s *server) applicationTaskAccess(ctx context.Context, task domain.AgentTask) (bool, error) {
	current, close, err := s.applicationAccessRead(ctx, task.AppUserID, "user")
	defer close()
	if accessReadFailed(err) {
		return false, err
	}
	return err == nil && current.Active && slices.Contains(current.AccessTeamIDs(), task.TeamID), nil
}

func (s *server) applicationTaskAccessActive(ctx context.Context, task domain.AgentTask) bool {
	active, err := s.applicationTaskAccess(ctx, task)
	// The in-process run cannot resend its activity. Ask once more if the
	// read failed, and stop immediately on a refusal.
	if err != nil && ctx.Err() == nil {
		active, err = s.applicationTaskAccess(ctx, task)
	}
	return err == nil && active
}
