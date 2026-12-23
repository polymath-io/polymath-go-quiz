package web

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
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

// DefaultMaxSessions is how many sessions a QuizStore holds at once unless MaxSessions says otherwise.
const DefaultMaxSessions = 1000

// DefaultMaxQuizzesPerAddress is how many quizzes one client address may keep in
// the store at once, finished or not, so that filling the store at the creation
// rate limit still cannot lock out every other visitor. When an address at this
// count asks for another quiz, its expired quizzes are dropped first and then
// its oldest finished one is removed to make room; the address is refused only
// when every quiz it holds is still unfinished. Set it on QuizStore.MaxPerAddress;
// raise it for deployments where many visitors share one address (a home router
// behind NAT, for example).
const DefaultMaxQuizzesPerAddress = 10

// ErrTooManySessions is returned by NewSession when the store is full.
var ErrTooManySessions = errors.New("too many open quizzes")

// ErrTooManyQuizzesPerAddress is returned by NewSession when the address of the
// caller already holds the maximum number of quizzes in the store and none of
// them can be dropped to make room — every quiz it holds is still unfinished.
// A negative MaxPerAddress disables the limit.
var ErrTooManyQuizzesPerAddress = errors.New("too many open quizzes from this address")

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

// QuizStore manages sessions by ID and protects the registry with a mutex.
type QuizStore struct {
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

	mu       sync.RWMutex
	sessions map[string]*Session // ID -> session
}

// NewSession creates a session for a new quiz over questions, which must pass
// quiz.ValidateQuestions. The address identifies the caller for the per-address
// allowance; an empty address means unattributed and is never counted or capped.
// Every stored quiz of that address counts against the allowance, finished or
// not: when the address already holds MaxPerAddress quizzes, its expired ones
// are dropped first and then its oldest finished one is removed to make room,
// so a visitor who has finished everything can always start another quiz. It
// returns ErrTooManyQuizzesPerAddress when nothing can be freed that way —
// every stored quiz of the address is unfinished — and ErrTooManySessions when
// the store is full even after expired sessions are removed.
func (s *QuizStore) NewSession(questions []quiz.Question, address string) (*Session, error) {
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
	if s.sessions == nil {
		s.sessions = make(map[string]*Session)
	}

	// The per-address allowance is handled first: it is the more specific
	// rejection, and it keeps one visitor from consuming every store slot by
	// cycling create-and-finish.
	if address != "" && s.maxPerAddress() > 0 {
		if err := s.makeRoomForAddressLocked(address, now); err != nil {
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
	s.sessions[session.ID] = session

	return session, nil
}

func (s *QuizStore) Get(id string) (*Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	session, ok := s.sessions[id]
	if !ok {
		return nil, false
	}

	if !now.Before(session.ExpiresAt) {
		delete(s.sessions, id)

		return nil, false
	}

	// Any use of the quiz counts as activity: push the expiry out so an active
	// session is not dropped mid-quiz.
	session.ExpiresAt = now.Add(s.ttl())

	return session, ok
}

// CleanupExpired removes sessions whose expiry time has passed and returns the
// number of sessions removed.
func (s *QuizStore) CleanupExpired(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.removeExpiredLocked(now)
}

// RunCleanup removes expired sessions every cleanupInterval until ctx is
// cancelled.
func (s *QuizStore) RunCleanup(ctx context.Context) {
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

func (s *QuizStore) maxSessions() int {
	if s.MaxSessions > 0 {
		return s.MaxSessions
	}

	return DefaultMaxSessions
}

func (s *QuizStore) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}

	return sessionTTL
}

// removeExpiredLocked must be called with s.mu held.
func (s *QuizStore) removeExpiredLocked(now time.Time) int {
	removed := 0
	for id, session := range s.sessions {
		if !now.Before(session.ExpiresAt) {
			delete(s.sessions, id)
			removed++
		}
	}

	return removed
}

// makeRoomForAddressLocked brings an address's stored quizzes down to its
// allowance or reports ErrTooManyQuizzesPerAddress when none can be freed. It
// does nothing when the address already holds fewer than MaxPerAddress quizzes.
// When it is at the limit, its expired quizzes are dropped first; if the
// allowance is still full, the oldest finished quiz is removed to make room. An
// unfinished quiz — including one that was finished and then restarted — is
// never dropped this way, so an address whose every stored quiz is unfinished is
// refused. Must be called with s.mu held.
func (s *QuizStore) makeRoomForAddressLocked(address string, now time.Time) error {
	if s.storedQuizzesLocked(address) < s.maxPerAddress() {
		return nil
	}

	s.removeExpiredForAddressLocked(address, now)
	if s.storedQuizzesLocked(address) < s.maxPerAddress() {
		return nil
	}

	if oldest := s.oldestFinishedForAddressLocked(address); oldest != nil {
		delete(s.sessions, oldest.ID)
		slog.Debug("Dropped an address's oldest finished quiz to make room for a new one")
		return nil
	}

	slog.Warn("Per-address quiz allowance full; rejected new quiz",
		"stored", s.storedQuizzesLocked(address), "max", s.maxPerAddress())

	return ErrTooManyQuizzesPerAddress
}

// storedQuizzesLocked counts how many quizzes an address holds in the store,
// finished or not. Must be called with s.mu held.
func (s *QuizStore) storedQuizzesLocked(address string) int {
	count := 0
	for _, session := range s.sessions {
		if session.address == address {
			count++
		}
	}

	return count
}

// removeExpiredForAddressLocked removes the expired sessions of one address and
// returns how many were dropped. Must be called with s.mu held.
func (s *QuizStore) removeExpiredForAddressLocked(address string, now time.Time) int {
	removed := 0
	for id, session := range s.sessions {
		if session.address == address && !now.Before(session.ExpiresAt) {
			delete(s.sessions, id)
			removed++
		}
	}

	return removed
}

// oldestFinishedForAddressLocked returns the finished quiz an address created
// first — the one to drop when a new quiz has to make room — or nil when none of
// its stored quizzes is finished. Sessions created within the same clock tick
// are broken by ID so the choice stays deterministic. Must be called with s.mu
// held.
func (s *QuizStore) oldestFinishedForAddressLocked(address string) *Session {
	var oldest *Session

	for _, session := range s.sessions {
		if session.address != address || !session.Quiz.Done() {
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

func (s *QuizStore) maxPerAddress() int {
	switch {
	case s.MaxPerAddress < 0:
		return 0 // unlimited: the check in NewSession is skipped entirely
	case s.MaxPerAddress > 0:
		return s.MaxPerAddress
	default:
		return DefaultMaxQuizzesPerAddress
	}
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
