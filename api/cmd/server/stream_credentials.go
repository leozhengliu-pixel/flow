package main

import (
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
// Nothing is written to a stream on an answer about its credential that is
// older than streamCredentialAge. One read answers for every stream open on
// this server, and the streams that need it share it, so its cost follows the
// time in which something is sent and not the number of streams or events.
// A change made on this server, or announced by another one, is read at once;
// the sweep ends the idle streams of a change that nobody announced.

const (
	streamCredentialAge         = time.Second
	streamCredentialSweep       = 15 * time.Second
	streamCredentialReadTimeout = 3 * time.Second
)

var errStreamCredentialEnded = errors.New("the stream's session or key is no longer valid")

type streamCredentialKey struct{}

type streamCredential struct {
	request     *http.Request
	admitted    authenticatedCredential
	workspace   string
	workspaceID string
	session     store.StreamSession
	end         context.CancelFunc

	// Guarded by streamCredentials.mu.
	ended     bool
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
	number  uint64
	began   time.Time
	streams []*streamCredential
	epochs  []string // the epoch of each stream's last answer
	done    chan struct{}
	err     error
}

type streamCredentialAnswer struct {
	valid     bool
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
	credential := &streamCredential{request: r, admitted: admitted, workspace: workspace.URLKey, workspaceID: workspace.ID, end: end, checkedAt: admitted.checkedAt}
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
			credential.ended = true
		}
		if credential.ended {
			streams.mu.Unlock()
			return errStreamCredentialEnded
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
			return ctx.Err()
		case <-read.done:
		}
		if read.err != nil {
			return read.err
		}
	}
}

// streamWritable is streamCredentialError for a stream whose response has
// started. Without an answer the client is asked to reconnect.
func (s *server) streamWritable(w http.ResponseWriter, r *http.Request) bool {
	err := s.streamCredentialError(r.Context())
	if err != nil && !errors.Is(err, errStreamCredentialEnded) {
		writeRealtimeRetry(w, err)
	}
	return err == nil
}

func (s *server) beginStreamCredentialReadLocked() *streamCredentialRead {
	streams := &s.realtime.credentials
	if streams.read != nil {
		return streams.read
	}
	streams.reads++
	read := &streamCredentialRead{number: streams.reads, began: time.Now(), done: make(chan struct{})}
	for credential := range streams.open {
		if !credential.ended {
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
	answers, err := s.checkStreamCredentials(ctx, read)
	ended := []*streamCredential{}
	streams.mu.Lock()
	read.err = err
	if err == nil {
		for i, credential := range read.streams {
			switch answer := answers[i]; {
			case !answer.valid:
				credential.ended = true
				ended = append(ended, credential)
			case read.number > credential.staleThrough:
				credential.checkedAt, credential.epoch, credential.expiresAt = read.began, answer.epoch, answer.expiresAt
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
// reads that follow moves them again and is found by the next read.
func (s *server) checkStreamCredentials(ctx context.Context, read *streamCredentialRead) ([]streamCredentialAnswer, error) {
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
		return nil, err
	}
	now := time.Now()
	unchecked := []int{}
	sessions := []store.StreamSession{}
	for i, credential := range read.streams {
		epoch := epochs[credential.workspaceID]
		if epoch != "" && epoch == read.epochs[i] && !keyFollowsAnotherWorkspace(credential.admitted.apiKey) {
			// The lifetime cannot have changed under the same epoch either.
			answers[i] = streamCredentialAnswer{valid: credential.expiresAt.IsZero() || now.Before(credential.expiresAt), epoch: epoch, expiresAt: credential.expiresAt}
			continue
		}
		answers[i].epoch = epoch
		unchecked = append(unchecked, i)
		if credential.admitted.apiKey == nil {
			sessions = append(sessions, credential.session)
		}
	}
	var active map[store.StreamSession]store.ActiveStreamSession
	if len(sessions) > 0 {
		if active, err = s.store.ActiveStreamSessions(ctx, sessions); err != nil {
			return nil, err
		}
	}
	rules := streamSignInRules{server: s, policies: map[string]domain.Bootstrap{}, refused: map[streamSignIn]bool{}}
	type keyIdentity struct{ workspace, hash, userID string }
	keys := map[keyIdentity]*store.APIKeyAuthentication{}
	for _, i := range unchecked {
		credential := read.streams[i]
		key := credential.admitted.apiKey
		if key == nil {
			session, found := active[credential.session]
			if !found {
				continue
			}
			if answers[i].valid, answers[i].expiresAt, err = rules.allow(ctx, credential, session); err != nil {
				return nil, err
			}
			if !s.store.BoundedMetadataEnabled() {
				// The identity providers then come from this server's copy of
				// the workspace, which can be older than the epoch.
				answers[i].epoch = ""
			}
			continue
		}
		identity := keyIdentity{credential.workspace, key.SecretHash, credential.admitted.userID}
		current, checked := keys[identity]
		if !checked {
			if current, err = s.readStreamKey(ctx, credential); err != nil {
				return nil, err
			}
			keys[identity] = current
		}
		if current != nil && admittedKeyPolicyHolds(credential.request, key, current.Key) {
			answers[i].valid = true
			if current.Key.ExpiresAt != nil {
				answers[i].expiresAt = *current.Key.ExpiresAt
			}
		}
	}
	return answers, nil
}

// streamSignInRules applies the sign-in rules of the collaboration sockets to
// the sessions of one read. Sessions that signed in alike share the answer.
type streamSignInRules struct {
	server   *server
	policies map[string]domain.Bootstrap
	refused  map[streamSignIn]bool
}

type streamSignIn struct {
	workspace, role, provider, issuer string
	secondFactor                      bool
}

func (rules *streamSignInRules) allow(ctx context.Context, credential *streamCredential, session store.ActiveStreamSession) (bool, time.Time, error) {
	policy, read := rules.policies[credential.workspaceID]
	if !read {
		var err error
		if policy, err = rules.server.store.SignInPolicy(ctx, credential.workspace); err != nil {
			return false, time.Time{}, err
		}
		rules.policies[credential.workspaceID] = policy
	}
	expires := session.CreatedAt.Add(workspaceSessionDuration(policy.WorkspaceSettings))
	if session.ExpiresAt.Before(expires) {
		expires = session.ExpiresAt
	}
	auth := session.Authentication
	signIn := streamSignIn{credential.workspaceID, session.Role, auth.Provider, auth.Issuer, auth.MFAVerifiedAt != nil}
	refused, checked := rules.refused[signIn]
	if !checked {
		failure := rules.server.workspaceAuthenticationFailure(ctx, credential.workspace, policy, session.Role, policyPrincipal{auth: auth, found: true}, false)
		if failure != nil && failure.cause != nil {
			return false, time.Time{}, failure.cause
		}
		refused = failure != nil
		rules.refused[signIn] = refused
	}
	return !refused && time.Now().Before(expires), expires, nil
}

// readStreamKey returns nil for a key that may no longer be used. An error
// says that this could not be read.
func (s *server) readStreamKey(ctx context.Context, credential *streamCredential) (*store.APIKeyAuthentication, error) {
	ctx, release := beginIndependentMetadataOutputReads(ctx)
	defer release()
	current, err := s.recheckAdmittedAPIKey(ctx, credential.workspace, credential.admitted)
	if err == nil {
		return &current, nil
	}
	if databaseReadUnavailable(err) || errors.Is(err, context.Canceled) {
		return nil, err
	}
	if !errors.Is(err, store.ErrAuthForbidden) && !errors.Is(err, store.ErrAuthInvalid) && !errors.Is(err, store.ErrAuthExpired) && !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("stream key check failed", "cause", requestErrorCode(err))
	}
	return nil, nil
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
		if !credential.ended && match(credential) {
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
// a membership. Sessions and accounts arrive through accountAccessChanged.
func (s *server) queueStreamCredentialCheck(workspace string, event domain.RealtimeEvent) {
	for _, prefix := range []string{"api_key.", "oauth", "application.", "workspace_member.", "account."} {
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
		s.beginStreamCredentialReadLocked()
		streams.mu.Unlock()
	}
}
