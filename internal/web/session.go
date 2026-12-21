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

// ErrTooManySessions is returned by NewSession when the store is full.
var ErrTooManySessions = errors.New("too many open quizzes")

// Session associates a quiz with a unique session ID.
type Session struct {
	ID        string
	Quiz      *quiz.Quiz
	ExpiresAt time.Time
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

	mu       sync.RWMutex
	sessions map[string]*Session // ID -> session
}

// NewSession creates a session for a new quiz over questions, which must pass quiz.ValidateQuestions.
// It returns ErrTooManySessions when the store is full even after expired sessions are removed.
func (s *QuizStore) NewSession(questions []quiz.Question) (*Session, error) {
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
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[string]*Session)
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

func newSessionID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("create session ID: %w", err)
	}

	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), nil
}
