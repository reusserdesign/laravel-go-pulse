package pulse

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.laravel.com/auth"
	"go.laravel.com/cache"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/httpclient"
	"go.laravel.com/session"
	"go.laravel.com/web"
)

// RecordRequests is the global middleware of the SlowRequests and
// UserRequests recorders. Register puts it first, so it times the whole
// request. Remove it with m.Remove(pulse.RecordRequests{}).
type RecordRequests struct {
	pulse func() *Pulse
}

type requestKey struct{}

// requestState is what a request tells Pulse while it runs.
type requestState struct {
	userID string
}

// Handle times the request, then records it once the handler answers.
func (m RecordRequests) Handle(r *web.Request, next web.Next) *web.Response {
	p := m.pulse()
	if p == nil || !p.shouldRecord(r) {
		return next(r)
	}
	start := time.Now()
	startedAt := date.Now(r)
	state := &requestState{}
	res := next(r.WithContext(context.WithValue(r.Context(), requestKey{}, state)))

	userID := cmp.Or(state.userID, auth.ID(r))
	if userID == "" && r.HasSession() {
		if id := r.Session().Get(session.UserIDKey); id != nil {
			userID = fmt.Sprint(id)
		}
	}
	p.recordRequest(r, startedAt, time.Since(start), userID)

	return res
}

// RememberUser tells Pulse who made the request ctx belongs to, for users
// that the session doesn't log in, such as API tokens. Pulse finds the
// session's user on its own. Its middleware runs before the route's, so it
// can't see a user that a route's middleware authenticates:
//
//	pulse.RememberUser(r, auth.ID(r))
func RememberUser(ctx context.Context, id string) {
	if state, ok := ctx.Value(requestKey{}).(*requestState); ok && id != "" {
		state.userID = id
	}
}

// RememberUserMiddleware calls [RememberUser] with auth.ID for each request,
// for route groups that authenticate by token. Add it after the middleware
// that authenticates.
type RememberUserMiddleware struct {
	// ID returns the request's user ID.
	ID func(r *web.Request) string
}

// Handle remembers the request's user, then calls next.
func (m RememberUserMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	if m.ID != nil {
		RememberUser(r, m.ID(r))
	}

	return next(r)
}

// QueryListener is the SlowQueries recorder. Hand it to
// laravel.Options.QueryListener:
//
//	QueryListener: pulse.QueryListener,
func (p *Package[U]) QueryListener(ctx context.Context, q db.ExecutedQuery) {
	if current := p.current.Load(); current != nil {
		current.recordQuery(ctx, q.SQL, q.Duration)
	}
}

// HTTP is the SlowOutgoingRequests recorder for the application's HTTP
// client. Hand it to laravel.Options.HTTP:
//
//	HTTP: pulse.HTTP,
//
// It sends requests through [Package.Transport] over a transport of its own,
// so a client's ConnectTimeout no longer applies; to keep a transport of
// yours, use Transport in your own HTTP function.
func (p *Package[U]) HTTP(client *httpclient.Client) *httpclient.Client {
	return client.Transport(p.Transport(nil))
}

// Transport returns next, or a transport like http.DefaultTransport, timing
// each request for the SlowOutgoingRequests recorder.
func (p *Package[U]) Transport(next http.RoundTripper) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport.(*http.Transport).Clone()
	}

	return &recordingTransport{next: next, pulse: p.current.Load}
}

type recordingTransport struct {
	next  http.RoundTripper
	pulse func() *Pulse
}

func (t *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	res, err := t.next.RoundTrip(req)
	if p := t.pulse(); p != nil {
		p.recordOutgoing(req.Context(), req.Method, req.URL, time.Since(start))
	}

	return res, err
}

// CacheStore wraps store for the CacheInteractions recorder, which records
// each read as a hit or a miss. Hand the result to laravel.Options.Cache or
// CacheStores:
//
//	Cache: pulse.CacheStore(redis.NewCacheStore(client, client)),
func (p *Package[U]) CacheStore(store cache.Store) cache.Store {
	recording := recordingStore{Store: store, pulse: p.current.Load, prefix: p.cacheKeyPrefix}
	_, many := store.(cache.ManyStore)
	_, pruning := store.(cache.PruningStore)
	switch {
	case many && pruning:
		return manyPruningStore{manyStore{recording}}
	case many:
		return manyStore{recording}
	case pruning:
		return pruningStore{recording}
	}

	return recording
}

type recordingStore struct {
	cache.Store
	pulse  func() *Pulse
	prefix func() string
}

func (s recordingStore) record(ctx context.Context, key string, hit bool) {
	if p := s.pulse(); p != nil {
		p.recordCache(ctx, strings.TrimPrefix(key, s.prefix()), hit)
	}
}

// Get reads key, recording a hit or a miss.
func (s recordingStore) Get(ctx context.Context, key string) ([]byte, error) {
	value, err := s.Store.Get(ctx, key)
	if err == nil {
		s.record(ctx, key, value != nil)
	}

	return value, err
}

type manyStore struct{ recordingStore }

// GetMany reads keys, recording a hit or a miss for each.
func (s manyStore) GetMany(ctx context.Context, keys []string) ([][]byte, error) {
	values, err := s.Store.(cache.ManyStore).GetMany(ctx, keys)
	if err == nil {
		for i, key := range keys {
			s.record(ctx, key, i < len(values) && values[i] != nil)
		}
	}

	return values, err
}

// PutMany writes values.
func (s manyStore) PutMany(ctx context.Context, values map[string][]byte, ttl time.Duration) error {
	return s.Store.(cache.ManyStore).PutMany(ctx, values, ttl)
}

type pruningStore struct{ recordingStore }

// Prune deletes expired entries.
func (s pruningStore) Prune(ctx context.Context) error {
	return s.Store.(cache.PruningStore).Prune(ctx)
}

type manyPruningStore struct{ manyStore }

// Prune deletes expired entries.
func (s manyPruningStore) Prune(ctx context.Context) error {
	return s.Store.(cache.PruningStore).Prune(ctx)
}
