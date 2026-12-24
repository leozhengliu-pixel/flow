package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

// An open event stream stays tied to the session or key it was opened with.
//
// No data event is written on an answer about its credential that is
// older than streamCredentialAge, counted from the start of the read. Only a
// read that takes longer than that is good for the frames that waited for it,
// so with a slow database an answer is at most streamCredentialReadTimeout old.
// One read answers for every stream open on this server, and the streams that
// need it share it, so its cost follows the time in which something is sent
// and not the number of streams or events. A change made on this server, or
// announced by another one, is read at once; the sweep ends the idle streams
// of a change that nobody announced.
//
// Keepalives carry no data. They use the sweep's answer even when a change
// has requested a newer read for events. A failed sweep asks for a reconnect.

const (
	streamCredentialAge         = time.Second
	streamCredentialSweep       = 15 * time.Second
	streamCredentialReadTimeout = 3 * time.Second
)

var (
	errStreamCredentialEnded = errors.New("the stream's session or key is no longer valid")
	errStreamAccessRefused   = errors.New("the stream's session or key has no access to the workspace")
)

type streamCredentialKey struct{}

type streamCredential struct {
	request     *http.Request
	admitted    authenticatedCredential
	workspace   string
	workspaceID string
	session     store.StreamSession
	end         context.CancelFunc
	heartbeat   chan time.Time // zero requests a reconnect

	// Guarded by streamCredentials.mu.
	ended     error
	checkedAt time.Time // when the read of the last answer began
	epoch     string    // the access epoch that answer was read under
	expiresAt time.Time
	// staleThrough: a read numbered up to it may have missed a change.
	staleThrough uint64
}

type streamCredentials struct {
	mu       sync.Mutex
	open     map[*streamCredential]struct{}
	read     *streamCredentialRead
	reads    uint64
	again    bool
	sweeping bool
	// Tests shorten the sweep and watch the statements of the shared read.
	sweepEvery  time.Duration
	readContext func(context.Context) context.Context
}

type streamCredentialRead struct {
	sweep   bool // guarded by streamCredentials.mu
	number  uint64
	began   time.Time
	streams []*streamCredential
	epochs  []string // the epoch of each stream's last answer
	done    chan struct{}
	// Written before done is closed.
	failed map[*streamCredential]error
}

type streamCredentialAnswer struct {
	refused   error
	failed    error // there is no answer
	epoch     string
	expiresAt time.Time
}

// trackStreamCredential ties the stream of r to its credential until release.
// end closes the stream.
func (s *server) trackStreamCredential(r *http.Request, workspace domain.Workspace, end context.CancelFunc) (*http.Request, func()) {
	admitted, ok := r.Context().Value(authenticatedCredentialKey{}).(authenticatedCredential)
	if !ok || s.authDisabled {
		return r, func() {}
	}
	credential := &streamCredential{request: r, admitted: admitted, workspace: workspace.URLKey, workspaceID: workspace.ID, end: end, heartbeat: make(chan time.Time, 1), checkedAt: admitted.checkedAt}
	if admitted.apiKey == nil {
		credential.session = store.StreamSession{WorkspaceID: workspace.ID, SessionHash: store.SessionHash(admitted.sessionToken), UserID: admitted.userID}
	}
	streams := &s.realtime.credentials
	streams.mu.Lock()
	defer streams.mu.Unlock()
	if streams.open == nil {
		streams.open = map[*streamCredential]struct{}{}
	}
	streams.open[credential] = struct{}{}
	if !streams.sweeping {
		streams.sweeping = s.goWorker(s.sweepStreamCredentials)
	}
	return r.WithContext(context.WithValue(r.Context(), streamCredentialKey{}, credential)), func() {
		streams.mu.Lock()
		defer streams.mu.Unlock()
		delete(streams.open, credential)
	}
}

// streamCredentialError reports why nothing may be written to the stream of
// ctx now. Call it after the frame is built and before it is written.
func (s *server) streamCredentialError(ctx context.Context) error {
	credential, ok := ctx.Value(streamCredentialKey{}).(*streamCredential)
	if !ok {
		return nil
	}
	streams, asked := &s.realtime.credentials, time.Now()
	for {
		streams.mu.Lock()
		now := time.Now()
		if !credential.expiresAt.IsZero() && !now.Before(credential.expiresAt) {
			credential.ended = errStreamCredentialEnded
		}
		if err := credential.ended; err != nil {
			streams.mu.Unlock()
			return err
		}
		// A slow read that began after the question answers it at any age.
		if now.Sub(credential.checkedAt) <= streamCredentialAge || credential.checkedAt.After(asked) {
			streams.mu.Unlock()
			return nil
		}
		read := s.beginStreamCredentialReadLocked()
		streams.mu.Unlock()
		if read == nil {
			return errServerShutdown
		}
		select {
		case <-ctx.Done():
			// The read closes the streams it refuses before it is done.
			streams.mu.Lock()
			err := credential.ended
			streams.mu.Unlock()
			return cmp.Or(err, ctx.Err())
		case <-read.done:
		}
		if err := read.failed[credential]; err != nil {
			return err
		}
	}
}

// streamCredentialEnded reports, from a read that begins after the call,
// whether the session or key of an opening has ended.
func (s *server) streamCredentialEnded(ctx context.Context) bool {
	return errors.Is(s.freshStreamCredentialError(ctx), errStreamCredentialEnded)
}

func (s *server) freshStreamCredentialError(ctx context.Context) error {
	credential, ok := ctx.Value(streamCredentialKey{}).(*streamCredential)
	if !ok {
		return nil
	}
	streams := &s.realtime.credentials
	streams.mu.Lock()
	credential.staleThrough, credential.checkedAt = streams.reads, time.Time{}
	streams.mu.Unlock()
	return s.streamCredentialError(ctx)
}

// streamWritable is streamCredentialError for a stream whose response has
// started. Without an answer the client is asked to reconnect.
func (s *server) streamWritable(w http.ResponseWriter, r *http.Request) bool {
	if r.Context().Err() != nil {
		return false
	}
	err := s.streamCredentialError(r.Context())
	if err != nil && !streamRefused(err) {
		requestRealtimeRetry(w)
	}
	return err == nil
}

// streamRefused tells a decision about the credential from a missing answer.
func streamRefused(err error) bool {
	return errors.Is(err, errStreamCredentialEnded) || errors.Is(err, errStreamAccessRefused)
}

// writeStreamCredentialError answers an opening like any other request of the
// credential: 401 asks for a new sign-in, 403 is the workspace's decision.
func writeStreamCredentialError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errStreamCredentialEnded):
		writeError(w, http.StatusUnauthorized, "Your session has expired")
	case errors.Is(err, errStreamAccessRefused):
		writeError(w, http.StatusForbidden, "You don't have access to this workspace")
	case !writeStoreReadUnavailable(w, err):
		setRetryAfter(w, busyDeadlineRetryAfter)
		writeError(w, http.StatusServiceUnavailable, "Realtime is temporarily unavailable")
	}
}

func (s *server) beginStreamCredentialReadLocked() *streamCredentialRead {
	streams := &s.realtime.credentials
	if streams.read != nil {
		return streams.read
	}
	streams.reads++
	read := &streamCredentialRead{number: streams.reads, began: time.Now(), done: make(chan struct{})}
	for credential := range streams.open {
		if credential.ended == nil {
			read.streams = append(read.streams, credential)
			read.epochs = append(read.epochs, credential.epoch)
		}
	}
	if !s.goWorker(func(ctx context.Context) { s.readStreamCredentials(ctx, read) }) {
		return nil
	}
	streams.read = read
	return read
}

func (s *server) readStreamCredentials(ctx context.Context, read *streamCredentialRead) {
	streams := &s.realtime.credentials
	if streams.readContext != nil {
		ctx = streams.readContext(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, streamCredentialReadTimeout)
	defer cancel()
	answers := s.checkStreamCredentials(ctx, read)
	ended := []*streamCredential{}
	streams.mu.Lock()
	read.failed = map[*streamCredential]error{}
	for i, credential := range read.streams {
		tick := read.began
		switch answer := answers[i]; {
		case answer.failed != nil:
			read.failed[credential] = answer.failed
			if read.sweep {
				credential.checkedAt = time.Time{}
				// A retry takes precedence over a pending keepalive.
				tick = time.Time{}
				select {
				case <-credential.heartbeat:
				default:
				}
			}
		case answer.refused != nil:
			credential.ended = answer.refused
			ended = append(ended, credential)
		case read.number > credential.staleThrough:
			credential.checkedAt, credential.epoch, credential.expiresAt = read.began, answer.epoch, answer.expiresAt
		}
		if read.sweep && credential.ended == nil {
			select {
			case credential.heartbeat <- tick:
			default:
			}
		}
	}
	streams.read = nil
	if streams.again {
		streams.again = false
		s.beginStreamCredentialReadLocked()
	}
	streams.mu.Unlock()
	for _, credential := range ended {
		credential.end()
	}
	close(read.done)
}

// checkStreamCredentials reads the epochs first: a change made during the
// reads that follow moves them again and is found by the next read. A read
// that fails leaves the streams it was for without an answer, and only those.
func (s *server) checkStreamCredentials(ctx context.Context, read *streamCredentialRead) []streamCredentialAnswer {
	answers := make([]streamCredentialAnswer, len(read.streams))
	workspaces, listed := []string{}, map[string]bool{}
	for _, credential := range read.streams {
		if !listed[credential.workspaceID] {
			listed[credential.workspaceID] = true
			workspaces = append(workspaces, credential.workspaceID)
		}
	}
	epochs, err := s.store.AccessEpochs(ctx, workspaces)
	if err != nil {
		for i := range answers {
			answers[i].failed = err
		}
		return answers
	}
	now := time.Now()
	sessions := map[string][]int{}
	keys, applicationKeys := []int{}, []int{}
	for i, credential := range read.streams {
		current, key := epochs[credential.workspaceID], credential.admitted.apiKey
		epoch := current.Epoch
		answers[i].epoch = epoch
		switch {
		case epoch != "" && current.WorkspaceKey != credential.workspace:
			answers[i].refused = errStreamAccessRefused
		case epoch != "" && epoch == read.epochs[i] && !keyFollowsAnotherWorkspace(key):
			// The lifetime cannot have changed under the same epoch either.
			answers[i].expiresAt = credential.expiresAt
			if !credential.expiresAt.IsZero() && !now.Before(credential.expiresAt) {
				answers[i].refused = errStreamCredentialEnded
			}
		case key == nil:
			sessions[credential.workspaceID] = append(sessions[credential.workspaceID], i)
		case key.OAuthClientID == "":
			keys = append(keys, i)
		default:
			applicationKeys = append(applicationKeys, i)
		}
	}
	for _, listed := range sessions {
		s.checkStreamSessions(ctx, read, listed, answers)
	}
	// The keys of applications come last: only their reads wait for room in
	// the work budget, and they share the time of this read with the others.
	s.checkStreamKeys(ctx, read, append(keys, applicationKeys...), answers)
	return answers
}

// checkStreamSessions applies the sign-in rules of the collaboration sockets to
// the sessions of one workspace. Sessions that signed in alike share the
// answer. The rules are read together with the epoch, not taken from this
// server's copy of the workspace, which can be older.
func (s *server) checkStreamSessions(ctx context.Context, read *streamCredentialRead, listed []int, answers []streamCredentialAnswer) {
	sessions := []store.StreamSession{}
	for _, i := range listed {
		sessions = append(sessions, read.streams[i].session)
	}
	active, err := s.store.ActiveStreamSessions(ctx, sessions)
	var policy domain.Bootstrap
	for _, session := range active {
		if session.WorkspaceKey != "" {
			policy, err = s.store.SignInPolicy(ctx, session.WorkspaceKey)
			break
		}
	}
	if err != nil {
		for _, i := range listed {
			answers[i].failed = err
		}
		return
	}
	type signIn struct {
		role, provider, issuer string
		secondFactor           bool
	}
	allowed := map[signIn]bool{}
	for _, i := range listed {
		session, found := active[read.streams[i].session]
		if !found {
			answers[i].refused = errStreamCredentialEnded
			continue
		}
		if session.Role == "" || session.WorkspaceKey != read.streams[i].workspace {
			answers[i].refused = errStreamAccessRefused
			continue
		}
		expires := session.CreatedAt.Add(workspaceSessionDuration(policy.WorkspaceSettings))
		if session.ExpiresAt.Before(expires) {
			expires = session.ExpiresAt
		}
		answers[i].expiresAt = expires
		auth := session.Authentication
		alike := signIn{session.Role, auth.Provider, auth.Issuer, auth.MFAVerifiedAt != nil}
		if _, checked := allowed[alike]; !checked {
			allowed[alike] = signInPolicyFailure(policy, auth, allowedAuthenticationMethod(policy, session.Role, auth), false) == nil
		}
		switch {
		case !time.Now().Before(expires):
			answers[i].refused = errStreamCredentialEnded
		case !allowed[alike]:
			answers[i].refused = errStreamAccessRefused
		}
	}
}

func (s *server) checkStreamKeys(ctx context.Context, read *streamCredentialRead, listed []int, answers []streamCredentialAnswer) {
	type identity struct{ workspace, hash, userID string }
	type lookup struct {
		current *store.APIKeyAuthentication
		err     error
	}
	checked := map[identity]lookup{}
	for _, i := range listed {
		credential := read.streams[i]
		key := credential.admitted.apiKey
		id := identity{credential.workspace, key.SecretHash, credential.admitted.userID}
		found, ok := checked[id]
		if !ok {
			found.current, found.err = s.readStreamKey(ctx, credential)
			checked[id] = found
		}
		switch {
		case found.err != nil:
			answers[i].failed = found.err
		case found.current == nil:
			answers[i].refused = errStreamCredentialEnded
		case found.current.Workspace.ID != credential.workspaceID || found.current.Workspace.URLKey != credential.workspace:
			answers[i].refused = errStreamAccessRefused
		case !admittedKeyPolicyHolds(credential.request, key, found.current.Key):
			answers[i].refused = errStreamAccessRefused
		case found.current.Key.ExpiresAt != nil:
			answers[i].expiresAt = *found.current.Key.ExpiresAt
		}
	}
}

// readStreamKey returns nil for a key that may no longer be used. Any error
// but the store's own refusal says that this could not be read.
func (s *server) readStreamKey(ctx context.Context, credential *streamCredential) (*store.APIKeyAuthentication, error) {
	ctx, release := beginIndependentMetadataOutputReads(ctx)
	defer release()
	current, err := s.recheckAdmittedAPIKey(ctx, credential.workspace, credential.admitted)
	switch {
	case err == nil:
		return &current, nil
	case errors.Is(err, store.ErrAuthForbidden), errors.Is(err, store.ErrAuthInvalid), errors.Is(err, store.ErrAuthExpired), errors.Is(err, sql.ErrNoRows):
		return nil, nil
	}
	slog.Warn("stream key check failed", "cause", requestErrorCode(err))
	return nil, err
}

// The application behind these keys can live in another workspace, whose
// changes do not move the epoch of the workspace the stream is in.
func keyFollowsAnotherWorkspace(key *domain.APIKey) bool {
	return key != nil && (key.GrantType == "client_credentials" || key.GrantType == "developer_token" || strings.HasPrefix(key.OAuthClientID, "flow_client_"))
}

// recheckStreamCredentials reads the matching streams' credentials again now.
func (s *server) recheckStreamCredentials(match func(*streamCredential) bool) {
	if s.realtime == nil {
		return
	}
	streams := &s.realtime.credentials
	streams.mu.Lock()
	defer streams.mu.Unlock()
	matched := false
	for credential := range streams.open {
		if credential.ended == nil && match(credential) {
			credential.staleThrough, credential.checkedAt = streams.reads, time.Time{}
			matched = true
		}
	}
	if !matched {
		return
	}
	if streams.read != nil {
		streams.again = true
		return
	}
	s.beginStreamCredentialReadLocked()
}

// queueStreamCredentialCheck follows an applied change that can end a key or
// a membership, or that can change the workspace's sign-in rules. Sessions and
// accounts arrive through accountAccessChanged.
func (s *server) queueStreamCredentialCheck(workspace string, event domain.RealtimeEvent) {
	for _, prefix := range []string{"api_key.", "oauth", "application.", "workspace_member.", "account.",
		"identity_provider.", "workspace_preferences.updated", "workspace.settings_updated", "workspace.updated", "workspace.deleted"} {
		if strings.HasPrefix(event.Type, prefix) {
			s.recheckStreamCredentials(func(credential *streamCredential) bool { return credential.workspace == workspace })
			return
		}
	}
}

func (s *server) sweepStreamCredentials(ctx context.Context) {
	streams := &s.realtime.credentials
	every := streams.sweepEvery
	if every == 0 {
		every = streamCredentialSweep
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		streams.mu.Lock()
		if len(streams.open) == 0 {
			streams.sweeping = false
			streams.mu.Unlock()
			return
		}
		if read := s.beginStreamCredentialReadLocked(); read != nil {
			read.sweep = true
		}
		streams.mu.Unlock()
	}
}
