package web

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"quiz.com/internal/quiz"
)

// sessionTTL is how long a quiz may stay unused before it expires. The window
// is short so abandoned quizzes free their store slot quickly; every use of a
// quiz resets the timer.
const sessionTTL = 15 * time.Minute

// cleanupInterval is how often RunCleanup removes expired sessions.
const cleanupInterval = time.Minute

// DefaultMaxSessions is how many sessions a MemoryStore holds at once unless MaxSessions says otherwise.
const DefaultMaxSessions = 10000

// DefaultMaxQuizzesPerAddress is how many quizzes one client address may keep in
// the store at once, finished or not, so that filling the store at the creation
// rate limit still cannot lock out every other visitor. When an address at this
// count asks for another quiz, its expired quizzes are dropped first and then
// its oldest finished one is removed to make room; the address is refused only
// when every quiz it holds is still unfinished. Set it on MemoryStore.MaxPerAddress;
// raise it for deployments where many visitors share one address (a home router
// behind NAT, for example).
const DefaultMaxQuizzesPerAddress = 10

// ErrSessionNotFound is returned by Get when no session with that ID exists,
// or when it has expired — handlers map it to a 404, never to a server error.
var ErrSessionNotFound = errors.New("session not found")

// ErrStaleWrite reports that Save lost a race: another writer changed the session
// first, so this write must not land. The store decides it inside one atomic step;
// handlers map it to the API's 409 "reload" where they can describe it.
var ErrStaleWrite = errors.New("stale write")

// ErrTooManySessions is returned by NewSession when the store is full.
var ErrTooManySessions = errors.New("too many open quizzes")

// ErrTooManyQuizzesPerAddress is returned by NewSession when the address of the
// caller already holds the maximum number of quizzes in the store and none of
// them can be dropped to make room — every quiz it holds is still unfinished.
// A negative MaxPerAddress disables the limit.
var ErrTooManyQuizzesPerAddress = errors.New("too many open quizzes from this address")

// DefaultMaxQuizzesPerIPv6_48 is how many quizzes one IPv6 /48 subnet may hold at
// once; a single allocation spans thousands of /64s. Set before first use.
const DefaultMaxQuizzesPerIPv6_48 = 50

// ErrTooManyQuizzesPerIPv6_48 is returned when the caller's subnet is at its
// allowance and neither its expired quizzes nor the visitor's own oldest finished
// one could free a slot. A negative MaxPerIPv6_48 disables the limit.
var ErrTooManyQuizzesPerIPv6_48 = errors.New("too many open quizzes from this IPv6 subnet")

// Session associates a quiz with a unique session ID. The unexported address
// remembers which client address opened it, so every quiz that address holds can
// be found when its allowance is checked; createdAt records when the session
// was made, so a finished one dropped to make room is the oldest of them.
type Session struct {
	ID        string
	Quiz      *quiz.Quiz
	ExpiresAt time.Time
	address   string
	createdAt time.Time
}

// QuizStore holds quiz state by session ID. Handlers use only these three
// methods; everything else a concrete store offers — counters, limits, cleanup
// loops — belongs to its caller that starts it. The contract:
//
//   - Every method takes a context and must stop waiting on it. net/http cancels
//     the request context when the client disconnects or the handler returns;
//     Server.Shutdown lets in-flight requests finish instead, so a database-
//     backed implementation may serve one more query per request while draining.
//   - Errors are returned, never panicked with: an infrastructure failure (a
//     slow or unreachable store) surfaces as the API's 500 "internal server
//     error", ErrSessionNotFound is the only "gone" answer so a failing database
//     cannot be mistaken for missing quizzes, and ErrStaleWrite means someone
//     else saved first — handlers that can describe it map it to "reload".
//   - Locking and consistency are implementation details. MemoryStore guards its
//     registry with one mutex while each Quiz locks its own fields; a shared
//     store will use transactions or a version column inside Save instead.
//
// A Get result may be mutated by the caller (handlers answer questions through
// it) but the store never sees those mutations unless Save is called. Every
// mutating handler path ends in Save, and the fake-store tests prove they do.
type QuizStore interface {
	NewSession(ctx context.Context, questions []quiz.Question, address string) (*Session, error)

	// Get returns the session for id, or ErrSessionNotFound when it is missing or
	// has expired. Reading counts as activity: implementations may refresh expiry.
	Get(ctx context.Context, id string) (*Session, error)

	// Save persists the mutations a handler made to a session obtained from Get,
	// so other readers of the store see them. MemoryStore's sessions are already
	// live in its map and returns nil; a database-backed store compares versions
	// inside one step and answers ErrStaleWrite when another writer got there first.
	Save(ctx context.Context, session *Session) error
}

var _ QuizStore = (*MemoryStore)(nil)

// MemoryStore manages sessions by ID and protects the registry with a mutex.
type MemoryStore struct {
	// MaxSessions caps how many sessions the store holds. Zero or a negative
	// value means DefaultMaxSessions. Set it before the store is first used
	// and do not change it afterwards: it is read without locking.
	MaxSessions int

	// TTL overrides how long a quiz may stay unused before it expires;
	// zero or a negative value means sessionTTL. Like MaxSessions, set it
	// before first use: it is read without locking.
	TTL time.Duration

	// MaxPerAddress caps how many quizzes one client address may keep in the
	// store at once, finished or not. Zero or a negative value means
	// DefaultMaxQuizzesPerAddress; a negative value disables the limit for
	// every address, which is what the server flag maps "disabled" onto. Like
	// the fields above, set it before first use: it is read without locking.
	MaxPerAddress int

	// MaxPerIPv6_48 caps how many quizzes one IPv6 /48 subnet may hold in the
	// store at once, finished or not; negative means unlimited, zero the default.
	MaxPerIPv6_48 int

	mu sync.RWMutex
	// sessions maps a session ID to its session; every change goes through
	// addSessionLocked or removeSessionLocked so byGroup can never disagree.
	sessions map[string]*Session

	// byGroup maps each index key to the IDs of the sessions listed under it,
	// finished or not — groupsFor returns the keys an address lands under. Only
	// keys holding at least one session have an entry: removeSessionLocked drops
	// empty ones, so no stale keys pile up. Allowance checks count and find
	// sessions through this index instead of walking every one.
	byGroup map[string][]string
}

// groupsFor returns the index keys an address's quizzes are listed under: its own
// address plus, for IPv6 clients (keyed by their masked /64 prefix), the /48 spanning
// thousands of such addresses. An empty address is never indexed.
func groupsFor(address string) []string {
	if address == "" {
		return nil
	}

	if subnet := ipv6_48Of(address); subnet != "" {
		return []string{address, subnet}
	}

	return []string{address}
}

// addSessionLocked stores a session and lists it under every group its address
// belongs to; an empty address is never listed. Must be called with s.mu held.
func (s *MemoryStore) addSessionLocked(session *Session) {
	if s.sessions == nil {
		s.sessions = make(map[string]*Session)
	}
	s.sessions[session.ID] = session

	for _, group := range groupsFor(session.address) {
		if s.byGroup == nil {
			s.byGroup = make(map[string][]string)
		}
		s.byGroup[group] = append(s.byGroup[group], session.ID)
	}
}

// removeSessionLocked deletes the session with id and unlists it from every
// group, dropping groups left empty; an unknown ID changes nothing. Sessions
// placed straight into the map — as tests do — were never listed. Must be called
// with s.mu held.
func (s *MemoryStore) removeSessionLocked(id string) {
	session, ok := s.sessions[id]
	if !ok {
		return
	}
	delete(s.sessions, id)

	for _, group := range groupsFor(session.address) {
		ids := s.byGroup[group]
		for i, got := range ids {
			if got == id {
				ids = append(ids[:i], ids[i+1:]...)
				break
			}
		}
		if len(ids) == 0 {
			delete(s.byGroup, group)
		} else {
			s.byGroup[group] = ids
		}
	}
}

// NewSession creates a session for a new quiz over questions, which must pass
// quiz.ValidateQuestions. The address identifies the caller for the per-address
// allowance; an empty address means unattributed and is never counted or capped.
// Every stored quiz of that address counts against the allowance, finished or
// not: when the address already holds MaxPerAddress quizzes, its expired ones
// are dropped first and then its oldest finished one is removed to make room,
// so a visitor who has finished everything can always start another quiz. It
// returns ErrTooManyQuizzesPerAddress when nothing can be freed that way —
// every stored quiz of the address is unfinished — ErrTooManyQuizzesPerIPv6_48
// when the caller's /48 subnet is full, and ErrTooManySessions when the store is
// full even after expired sessions are removed.
func (s *MemoryStore) NewSession(ctx context.Context, questions []quiz.Question, address string) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := quiz.ValidateQuestions(questions); err != nil {
		return nil, err
	}

	sessionID, err := newSessionID()
	if err != nil {
		return nil, err
	}

	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	// The per-address allowance is handled first: it is the more specific
	// rejection, and it keeps one visitor from consuming every store slot by
	// cycling create-and-finish.
	if address != "" && limitOrDefault(s.MaxPerAddress, DefaultMaxQuizzesPerAddress) > 0 {
		if err := s.makeRoomForAddressLocked(address, now); err != nil {
			return nil, err
		}
	}
	// A /48 spans thousands of /64s, so address rotation inside one must not fill the
	// store while each /64 has room. It runs after the per-address cap; only that
	// subnet's expired quizzes or the visitor's own finished ones are ever dropped.
	if address != "" && limitOrDefault(s.MaxPerIPv6_48, DefaultMaxQuizzesPerIPv6_48) > 0 {
		if err := s.makeRoomForIPv6_48Locked(address, now); err != nil {
			return nil, err
		}
	}

	if len(s.sessions) >= s.maxSessions() {
		s.removeExpiredLocked(now)
		if len(s.sessions) >= s.maxSessions() {
			slog.Warn("Quiz store full; rejected new quiz",
				"sessions", len(s.sessions), "max", s.maxSessions())

			return nil, ErrTooManySessions
		}
	}

	session := &Session{
		ID:        sessionID,
		Quiz:      quiz.New(questions),
		ExpiresAt: now.Add(s.ttl()),
		address:   address,
		createdAt: now,
	}
	s.addSessionLocked(session)

	return session, nil
}

func (s *MemoryStore) Get(ctx context.Context, id string) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	session, ok := s.sessions[id]
	if !ok {
		return nil, ErrSessionNotFound
	}

	if !now.Before(session.ExpiresAt) {
		s.removeSessionLocked(id)

		return nil, ErrSessionNotFound
	}

	// Any use of the quiz counts as activity: push the expiry out so an active
	// session is not dropped mid-quiz.
	session.ExpiresAt = now.Add(s.ttl())

	return session, nil
}

// Save has nothing to do for this implementation: Get handed out the stored
// pointer, so mutations are already visible to every reader. It exists because
// QuizStore requires it — a shared store cannot work on live pointers.
func (s *MemoryStore) Save(_ context.Context, _ *Session) error {
	return nil
}

// Count returns how many quizzes the store currently holds.
func (s *MemoryStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions)
}

// CleanupExpired removes sessions whose expiry time has passed and returns the
// number of sessions removed.
func (s *MemoryStore) CleanupExpired(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.removeExpiredLocked(now)
}

// RunCleanup removes expired sessions every cleanupInterval until ctx is
// cancelled.
func (s *MemoryStore) RunCleanup(ctx context.Context) {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.CleanupExpired(now)
		}
	}
}

// EffectiveMaxSessions returns the session cap the store really enforces:
// MaxSessions when positive, DefaultMaxSessions otherwise — what a scrape of
// the quiz-limit gauge should show.
func (s *MemoryStore) EffectiveMaxSessions() int {
	return s.maxSessions()
}

func (s *MemoryStore) maxSessions() int {
	if s.MaxSessions > 0 {
		return s.MaxSessions
	}

	return DefaultMaxSessions
}

func (s *MemoryStore) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}

	return sessionTTL
}

// removeExpiredLocked must be called with s.mu held.
func (s *MemoryStore) removeExpiredLocked(now time.Time) int {
	removed := 0
	for id, session := range s.sessions {
		if !now.Before(session.ExpiresAt) {
			s.removeSessionLocked(id)
			removed++
		}
	}

	return removed
}

// makeRoomForAddressLocked brings an address's stored quizzes under its cap or
// returns ErrTooManyQuizzesPerAddress when none can be freed: expired ones first,
// then the oldest finished one. An unfinished quiz — restarted included — is never
// dropped this way, so an address whose every quiz is unfinished is refused. Must
// be called with s.mu held.
func (s *MemoryStore) makeRoomForAddressLocked(address string, now time.Time) error {
	limit := limitOrDefault(s.MaxPerAddress, DefaultMaxQuizzesPerAddress)
	if len(s.byGroup[address]) < limit {
		return nil
	}

	s.removeExpiredInGroupLocked(address, now)
	if len(s.byGroup[address]) < limit {
		return nil
	}

	if oldest := s.oldestFinishedForAddressLocked(address); oldest != nil {
		s.removeSessionLocked(oldest.ID)
		slog.Debug("Dropped an address's oldest finished quiz to make room for a new one")
		return nil
	}

	slog.Warn("Per-address quiz allowance full; rejected new quiz",
		"stored", len(s.byGroup[address]), "max", limit)

	return ErrTooManyQuizzesPerAddress
}

// makeRoomForIPv6_48Locked brings an IPv6 client's /48 subnet under its allowance or
// returns ErrTooManyQuizzesPerIPv6_48: that subnet's expired quizzes go first, then the
// visitor's own oldest finished quiz — never a live quiz of any other address. Must be
// called with s.mu held.
func (s *MemoryStore) makeRoomForIPv6_48Locked(address string, now time.Time) error {
	subnet := ipv6_48Of(address)
	limit := limitOrDefault(s.MaxPerIPv6_48, DefaultMaxQuizzesPerIPv6_48)
	if len(s.byGroup[subnet]) < limit {
		return nil
	}

	s.removeExpiredInGroupLocked(subnet, now)
	if len(s.byGroup[subnet]) < limit {
		return nil
	}

	if oldest := s.oldestFinishedForAddressLocked(address); oldest != nil {
		s.removeSessionLocked(oldest.ID)
		return nil
	}

	slog.Warn("IPv6 /48 quiz allowance full; rejected new quiz",
		"stored", len(s.byGroup[subnet]), "max", limit)

	return ErrTooManyQuizzesPerIPv6_48
}

// removeExpiredInGroupLocked removes the expired sessions listed under group.
// Must be called with s.mu held.
func (s *MemoryStore) removeExpiredInGroupLocked(group string, now time.Time) {
	ids := slices.Clone(s.byGroup[group])

	for _, id := range ids {
		if session, ok := s.sessions[id]; ok && !now.Before(session.ExpiresAt) {
			s.removeSessionLocked(id)
		}
	}
}

// oldestFinishedForAddressLocked returns the finished quiz an address created
// first — the one to drop when a new quiz has to make room — or nil when none of
// its stored quizzes is finished. Sessions created within the same clock tick
// are broken by ID so the choice stays deterministic. Must be called with s.mu
// held.
func (s *MemoryStore) oldestFinishedForAddressLocked(address string) *Session {
	var oldest *Session

	for _, id := range s.byGroup[address] {
		session, ok := s.sessions[id]
		if !ok || !session.Quiz.Done() {
			continue
		}
		if oldest == nil ||
			session.createdAt.Before(oldest.createdAt) ||
			(session.createdAt.Equal(oldest.createdAt) && session.ID < oldest.ID) {
			oldest = session
		}
	}

	return oldest
}

// limitOrDefault maps a configured cap onto its effective value: below zero means
// unlimited — callers skip the check entirely — zero means the default, and above
// zero the setting itself.
func limitOrDefault(value, def int) int {
	if value < 0 {
		return 0
	}
	if value == 0 {
		return def
	}

	return value
}

func newSessionID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("create session ID: %w", err)
	}

	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), nil
}
