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

// DefaultMaxQuizzesPerAddress is how many quizzes one client address may hold
// open at the same time, so that filling the store at the creation rate limit
// still cannot lock out every other visitor: past this count the address is
// refused until one of its quizzes expires or is answered through. Set it on
// QuizStore.MaxPerAddress; raise it for deployments where many visitors share
// one address (a home router behind NAT, for example).
const DefaultMaxQuizzesPerAddress = 10

// ErrTooManySessions is returned by NewSession when the store is full.
var ErrTooManySessions = errors.New("too many open quizzes")

// ErrTooManyQuizzesPerAddress is returned by NewSession when the address of the
// caller already holds the maximum number of open quizzes, even though the
// store itself has room. A negative MaxPerAddress disables the limit.
var ErrTooManyQuizzesPerAddress = errors.New("too many open quizzes from this address")

// Session associates a quiz with a unique session ID. The unexported address
// remembers which client address opened it, so finishing, closing or expiring
// the quiz can give that address its allowance back.
type Session struct {
	ID        string
	Quiz      *quiz.Quiz
	ExpiresAt time.Time
	address   string

	// counted records whether this session still occupies one of its address's
	// open slots. It is true from creation until the quiz is finished, closed or
	// expired (MarkFinished / releaseLocked), and true again after Restart brings
	// a finished quiz back to life (MarkRestarted). A finished quiz keeps its
	// session in the store — so it stays retrievable until the TTL expires — but
	// stops counting against the per-address allowance.
	counted bool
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

	// MaxPerAddress caps how many quizzes one client address may hold open at
	// once. Zero or a negative value means DefaultMaxQuizzesPerAddress; a
	// negative value disables the limit for every address, which is what the
	// server flag maps "disabled" onto. Like the fields above, set it before
	// first use: it is read without locking.
	MaxPerAddress int

	mu            sync.RWMutex
	sessions      map[string]*Session // ID -> session
	openByAddress map[string]int      // client address -> quizzes that address holds open
}

// NewSession creates a session for a new quiz over questions, which must pass
// quiz.ValidateQuestions. The address identifies the caller for the per-address
// allowance; an empty address means unattributed and is never counted or
// capped. It returns ErrTooManyQuizzesPerAddress when that address already
// holds MaxPerAddress open quizzes, and ErrTooManySessions when the store is
// full even after expired sessions are removed.
func (s *QuizStore) NewSession(questions []quiz.Question, address string) (*Session, error) {
	if err := quiz.ValidateQuestions(questions); err != nil {
		return nil, err
	}

	sessionID, err := newSessionID()
	if err != nil {
		return nil, err
	}

	session := &Session{
		ID:        sessionID,
		Quiz:      quiz.New(questions),
		ExpiresAt: time.Now().Add(s.ttl()),
		address:   address,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[string]*Session)
	}

	// The per-address allowance is checked first: it is the more specific
	// rejection, and it keeps one visitor from consuming every store slot.
	if address != "" && s.maxPerAddress() > 0 {
		if open := s.openByAddress[address]; open >= s.maxPerAddress() {
			slog.Warn("Per-address quiz allowance full; rejected new quiz",
				"open", open, "max", s.maxPerAddress())

			return nil, ErrTooManyQuizzesPerAddress
		}
	}

	if len(s.sessions) >= s.maxSessions() {
		s.removeExpiredLocked(time.Now())
		if len(s.sessions) >= s.maxSessions() {
			slog.Warn("Quiz store full; rejected new quiz",
				"sessions", len(s.sessions), "max", s.maxSessions())

			return nil, ErrTooManySessions
		}
	}

	s.sessions[sessionID] = session
	if address != "" {
		if s.openByAddress == nil {
			s.openByAddress = make(map[string]int)
		}
		s.openByAddress[address]++
		session.counted = true
	}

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
		s.releaseLocked(session)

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
			s.releaseLocked(session)
			removed++
		}
	}

	return removed
}

// MarkFinished gives one of an address's open slots back for a quiz that has
// just been answered through. The session itself stays in the store until its
// TTL expires — a finished quiz is still retrievable — but it no longer counts
// against the per-address allowance, so the visitor can start another quiz.
// Unknown IDs and unattributed quizzes are ignored, and finishing twice is a
// no-op rather than a second release.
func (s *QuizStore) MarkFinished(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[id]
	if !ok {
		return
	}

	s.releaseLocked(session)
}

// MarkRestarted starts counting a quiz again after Restart has brought it back
// from the finished phase: the address holds an open quiz once more. If the
// allowance is already spent, the count goes over rather than being refused —
// the restart route has no error response for this, and the excess disappears
// as soon as those quizzes are finished or expire. Unknown IDs, unattributed
// quizzes and quizzes that are still counted are all no-ops.
func (s *QuizStore) MarkRestarted(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[id]
	if !ok || session.address == "" || session.counted {
		return
	}

	session.counted = true
	if s.openByAddress == nil {
		s.openByAddress = make(map[string]int)
	}
	s.openByAddress[session.address]++
}

// releaseLocked gives one of an address's open quizzes back to its allowance.
// Must be called with s.mu held for every removal path, so the counters can
// never drift away from the sessions actually stored. A quiz that already gave
// its slot back (MarkFinished) is skipped, so it can never be released twice.
func (s *QuizStore) releaseLocked(session *Session) {
	if session.address == "" || !session.counted {
		return
	}
	session.counted = false

	open := s.openByAddress[session.address] - 1
	if open > 0 {
		s.openByAddress[session.address] = open
	} else {
		delete(s.openByAddress, session.address)
	}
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
