package web

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"quiz.com/internal/quiz"
)

func Test_QuizStoreCreateAndGet(t *testing.T) {
	var store QuizStore
	session, err := store.NewSession([]quiz.Question{{
		Prompt:        "Pick a letter",
		CorrectAnswer: "a",
		Options:       []string{"a", "b"},
	}}, "")

	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}

	assertUUIDv4(t, session.ID)
	if remaining := time.Until(session.ExpiresAt); remaining <= 0 || remaining > sessionTTL {
		t.Errorf("session expiry is in %v, want a future time no more than %v away", remaining, sessionTTL)
	}

	tests := []struct {
		name        string
		id          string
		wantSession *Session
		wantFound   bool
	}{
		{
			name:        "created session",
			id:          session.ID,
			wantSession: session,
			wantFound:   true,
		},
		{
			name:      "unknown session",
			id:        "unknown",
			wantFound: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := store.Get(tt.id)
			if ok != tt.wantFound {
				t.Fatalf("Get(%q) found = %t, want %t", tt.id, ok, tt.wantFound)
			}
			if got != tt.wantSession {
				t.Errorf("Get(%q) = %p, want %p", tt.id, got, tt.wantSession)
			}
		})
	}
}

func Test_QuizStoreRejectsInvalidQuestions(t *testing.T) {
	tests := []struct {
		name      string
		questions []quiz.Question
		wantErr   error
	}{
		{name: "no questions", questions: nil, wantErr: quiz.ErrNoQuestions},
		{
			name:      "unplayable question",
			questions: []quiz.Question{{Prompt: "Pick a color", Options: []string{"red"}}},
			wantErr:   quiz.ErrInvalidQuestion,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var store QuizStore
			session, err := store.NewSession(tt.questions, "")
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("NewSession() error = %v, want %v", err, tt.wantErr)
			}
			if session != nil {
				t.Errorf("NewSession() returned a session for invalid questions")
			}
			if len(store.sessions) != 0 {
				t.Errorf("NewSession() stored %d sessions for invalid questions", len(store.sessions))
			}
		})
	}
}

func Test_QuizStoreGetExpiresSessions(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name      string
		expiresAt time.Time
		wantFound bool
	}{
		{
			name:      "active session",
			expiresAt: now.Add(time.Minute),
			wantFound: true,
		},
		{
			name:      "expired session",
			expiresAt: now.Add(-time.Second),
			wantFound: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			session := &Session{ID: "test-session", ExpiresAt: tt.expiresAt}
			store := QuizStore{sessions: map[string]*Session{session.ID: session}}

			got, ok := store.Get(session.ID)
			if ok != tt.wantFound {
				t.Fatalf("Get() found = %t, want %t", ok, tt.wantFound)
			}

			if tt.wantFound && got != session {
				t.Errorf("Get() = %p, want %p", got, session)
			}

			if !tt.wantFound {
				if _, exists := store.sessions[session.ID]; exists {
					t.Error("Get() left the expired session in the store")
				}
			}
		})
	}
}

func Test_QuizStoreCleanupExpired(t *testing.T) {
	now := time.Now()
	type sessionCase struct {
		id          string
		expiresAt   time.Time
		wantPresent bool
	}

	tests := []struct {
		name        string
		sessions    []sessionCase
		wantRemoved int
	}{
		{
			name:        "removes expired session",
			sessions:    []sessionCase{{id: "expired", expiresAt: now.Add(-time.Second)}},
			wantRemoved: 1,
		},
		{
			name: "keeps active session",
			sessions: []sessionCase{{
				id: "active", expiresAt: now.Add(time.Minute), wantPresent: true,
			}},
		},
		{
			name: "removes expired and keeps active sessions",
			sessions: []sessionCase{
				{id: "expired", expiresAt: now.Add(-time.Second)},
				{id: "active", expiresAt: now.Add(time.Minute), wantPresent: true},
			},
			wantRemoved: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := QuizStore{sessions: make(map[string]*Session, len(tt.sessions))}
			sessions := make(map[string]*Session, len(tt.sessions))
			for _, tc := range tt.sessions {
				session := &Session{ID: tc.id, ExpiresAt: tc.expiresAt}
				store.sessions[session.ID] = session
				sessions[session.ID] = session
			}

			if got := store.CleanupExpired(now); got != tt.wantRemoved {
				t.Fatalf("CleanupExpired() removed %d sessions, want %d", got, tt.wantRemoved)
			}

			for _, tc := range tt.sessions {
				got, ok := store.Get(tc.id)
				if ok != tc.wantPresent {
					t.Errorf("Get(%q) found = %t, want %t", tc.id, ok, tc.wantPresent)
				}

				if tc.wantPresent && got != sessions[tc.id] {
					t.Errorf("Get(%q) = %p, want %p", tc.id, got, sessions[tc.id])
				}
			}
		})
	}
}

func Test_QuizStoreCreatesIndependentSessions(t *testing.T) {
	tests := []struct {
		name              string
		answer            string
		wantFirstFeedback string
	}{
		{
			name:              "correct answer",
			answer:            "a",
			wantFirstFeedback: "well done",
		},
		{
			name:              "incorrect answer",
			answer:            "b",
			wantFirstFeedback: "Best luck on next",
		},
	}

	questions := []quiz.Question{{
		Prompt:        "Pick a letter",
		CorrectAnswer: "a",
		Options:       []string{"a", "b"},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var store QuizStore
			first, err := store.NewSession(questions, "")
			if err != nil {
				t.Fatalf("NewSession() for first session error = %v", err)
			}

			second, err := store.NewSession(questions, "")
			if err != nil {
				t.Fatalf("NewSession() for second session error = %v", err)
			}

			if first.ID == second.ID {
				t.Fatal("NewSession() returned the same ID for two sessions")
			}

			first.Quiz.SubmitAnswer(tt.answer)
			firstSpec, firstStatus := first.Quiz.Snapshot()
			secondSpec, secondStatus := second.Quiz.Snapshot()

			if firstSpec.SubmissionId != 1 || firstStatus.Feedback != tt.wantFirstFeedback {
				t.Errorf("first session after submission = (%d, %q), want (1, %q)",
					firstSpec.SubmissionId, firstStatus.Feedback, tt.wantFirstFeedback)
			}

			if secondSpec.SubmissionId != 0 || secondSpec.UserAnswer != "" ||
				secondStatus.Phase != quiz.QuizPhasePending {
				t.Errorf("second session changed unexpectedly: submission=%d answer=%q phase=%q",
					secondSpec.SubmissionId, secondSpec.UserAnswer, secondStatus.Phase)
			}
		})
	}
}

func assertUUIDv4(t *testing.T, id string) {
	t.Helper()

	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		t.Fatalf("session ID %q is not in UUID format", id)
	}

	decoded, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	if err != nil {
		t.Fatalf("session ID %q contains non-hex characters: %v", id, err)
	}

	if len(decoded) != 16 {
		t.Fatalf("session ID %q decodes to %d bytes, want 16", id, len(decoded))
	}

	if got := decoded[6] >> 4; got != 4 {
		t.Errorf("session ID version = %d, want 4", got)
	}

	if got := decoded[8] >> 6; got != 2 {
		t.Errorf("session ID variant bits = %b, want 10", got)
	}
}

func Test_QuizStoreCapsSessions(t *testing.T) {
	questions := []quiz.Question{{Prompt: "Pick", CorrectAnswer: "red", Options: []string{"red"}}}
	expired := func(n int) []time.Time { return make([]time.Time, n) } // zero time: long expired
	active := func(n int) []time.Time {
		times := make([]time.Time, n)
		for i := range times {
			times[i] = time.Now().Add(time.Hour)
		}
		return times
	}

	tests := []struct {
		name       string
		max        int         // 0 means the default
		existing   []time.Time // expiry of each session already in the store
		wantErr    error
		wantStored int
	}{
		{name: "room left", max: 3, existing: active(2), wantStored: 3},
		{name: "full", max: 3, existing: active(3), wantErr: ErrTooManySessions, wantStored: 3},
		{name: "full of expired sessions frees room", max: 3, existing: expired(3), wantStored: 1},
		{name: "full with one expired session", max: 3, existing: append(active(2), time.Time{}), wantStored: 3},
		{name: "default limit applies when unset", existing: active(DefaultMaxSessions), wantErr: ErrTooManySessions, wantStored: DefaultMaxSessions},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &QuizStore{MaxSessions: tt.max, sessions: map[string]*Session{}}
			for i, expiresAt := range tt.existing {
				id := fmt.Sprintf("existing-%d", i)
				store.sessions[id] = &Session{ID: id, ExpiresAt: expiresAt}
			}

			session, err := store.NewSession(questions, "")
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("NewSession() error = %v, want %v", err, tt.wantErr)
			}

			if (session == nil) != (tt.wantErr != nil) {
				t.Errorf("NewSession() session = %v, want nil only on error", session)
			}

			if len(store.sessions) != tt.wantStored {
				t.Errorf("store holds %d sessions, want %d", len(store.sessions), tt.wantStored)
			}
		})
	}
}

func Test_QuizStoreResetsExpiryOnUse(t *testing.T) {
	questions := []quiz.Question{{Prompt: "Pick", CorrectAnswer: "red", Options: []string{"red"}}}

	store := &QuizStore{TTL: 100 * time.Millisecond, sessions: map[string]*Session{}}
	session, err := store.NewSession(questions, "")
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}

	originalExpiry := session.ExpiresAt

	time.Sleep(5 * time.Millisecond)

	// A use inside the window must re-anchor the expiry to now+TTL, which is
	// strictly later than the expiry assigned at creation: an active quiz is
	// never dropped for lack of recent use.
	got, ok := store.Get(session.ID)
	if !ok {
		t.Fatal("Get() inside the window lost the session")
	}

	if !got.ExpiresAt.After(originalExpiry) {
		t.Errorf("expiry %v was not pushed past original expiry %v by a use", got.ExpiresAt, originalExpiry)
	}

	if remaining := time.Until(got.ExpiresAt); remaining > store.TTL+50*time.Millisecond {
		t.Errorf("refreshed expiry is in %v, want within %v of now", remaining, store.TTL)
	}
}

func Test_QuizStoreCapsOpenQuizzesPerAddress(t *testing.T) {
	questions := []quiz.Question{{Prompt: "Pick", CorrectAnswer: "red", Options: []string{"red"}}}

	store := &QuizStore{MaxPerAddress: 2, sessions: map[string]*Session{}}

	first, err := store.NewSession(questions, "192.0.2.1")
	if err != nil {
		t.Fatalf("first session from one address: %v", err)
	}
	second, err := store.NewSession(questions, "192.0.2.1")
	if err != nil {
		t.Fatalf("second session from the same address: %v", err)
	}

	// The third quiz from the same address is rejected even though the store
	// as a whole has plenty of room left.
	third, err := store.NewSession(questions, "192.0.2.1")
	if !errors.Is(err, ErrTooManyQuizzesPerAddress) {
		t.Fatalf("third session from the same address: error = %v, want ErrTooManyQuizzesPerAddress", err)
	}
	if third != nil {
		t.Error("NewSession() returned a session alongside the per-address error")
	}

	// A different address is unaffected by one address holding its share.
	other, err := store.NewSession(questions, "198.51.100.42")
	if err != nil {
		t.Fatalf("session from a different address: %v", err)
	}
	if _, ok := store.Get(other.ID); !ok {
		t.Error("Get() lost the session of a different address")
	}

	// Expiring the first two quizzes of an address frees its allowance for new
	// sessions from that same address.
	store.sessions[first.ID].ExpiresAt = time.Time{}
	store.sessions[second.ID].ExpiresAt = time.Time{}
	if removed := store.CleanupExpired(time.Now()); removed != 2 {
		t.Fatalf("CleanupExpired() removed %d, want 2", removed)
	}

	replacement, err := store.NewSession(questions, "192.0.2.1")
	if err != nil {
		t.Fatalf("session from an address whose quizzes all expired: %v", err)
	}
	if replacement.ID == first.ID || replacement.ID == second.ID {
		t.Error("NewSession() reused an expired session's ID")
	}

	// An unattributed creation (empty address) is never counted against or
	// blocked by any address allowance.
	store = &QuizStore{MaxPerAddress: 1, sessions: map[string]*Session{}}
	for i := range 5 {
		if _, err := store.NewSession(questions, ""); err != nil {
			t.Fatalf("unattributed session %d: %v", i, err)
		}
	}

	// A negative cap disables the per-address limit entirely.
	store = &QuizStore{MaxPerAddress: -1}
	for i := range 50 {
		if _, err := store.NewSession(questions, "192.0.2.1"); err != nil {
			t.Fatalf("unlimited per-address session %d: %v", i, err)
		}
	}
}

// Test_QuizStoreFinishedAndRestartedAccounting covers the accounting edges of
// the per-address allowance that the API tests cannot reach directly: marking a
// finished quiz finished twice must not release its slot twice, restarting a
// quiz that is still counted must be a no-op, and every removal path (expiry,
// cleanup) must respect whether the session still holds a slot.
func Test_QuizStoreFinishedAndRestartedAccounting(t *testing.T) {
	store := &QuizStore{MaxPerAddress: 1}
	questions := []quiz.Question{{Prompt: "Pick a letter", CorrectAnswer: "a", Options: []string{"a", "b"}}}
	const addr = "198.51.100.7"

	first, err := store.NewSession(questions, addr)
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}
	if _, err := store.NewSession(questions, addr); !errors.Is(err, ErrTooManyQuizzesPerAddress) {
		t.Fatalf("second NewSession() error = %v, want ErrTooManyQuizzesPerAddress", err)
	}

	// Marking the finished quiz finished again must be a no-op, not a second
	// release that would give the allowance back for someone else's quiz.
	store.MarkFinished(first.ID)
	store.MarkFinished(first.ID)
	if open := store.openByAddress[addr]; open != 0 {
		t.Errorf("open slots after finishing twice = %d, want 0", open)
	}

	// The allowance is free again...
	second, err := store.NewSession(questions, addr)
	if err != nil {
		t.Fatalf("NewSession() after finishing error = %v", err)
	}
	if open := store.openByAddress[addr]; open != 1 {
		t.Errorf("open slots after one more quiz = %d, want 1", open)
	}

	// ...and an unknown ID changes nothing.
	store.MarkFinished("does-not-exist")
	store.MarkRestarted("does-not-exist")
	if open := store.openByAddress[addr]; open != 1 {
		t.Errorf("open slots after unknown IDs = %d, want 1", open)
	}

	// Restarting the finished quiz takes its slot back; the count may go over
	// the allowance because restart has no error response, and it blocks new
	// quizzes from that address until those finish or expire.
	store.MarkRestarted(first.ID)
	if open := store.openByAddress[addr]; open != 2 {
		t.Errorf("open slots after restart = %d, want 2", open)
	}
	if _, err := store.NewSession(questions, addr); !errors.Is(err, ErrTooManyQuizzesPerAddress) {
		t.Fatalf("NewSession() while over the allowance error = %v, want ErrTooManyQuizzesPerAddress", err)
	}

	// Restarting a quiz that is still counted is a no-op.
	store.MarkRestarted(second.ID)
	if open := store.openByAddress[addr]; open != 2 {
		t.Errorf("open slots after restarting a counted quiz = %d, want 2", open)
	}

	// Expiry and cleanup release only sessions that still hold a slot: both
	// were counted again by now, so both give their slots back exactly once.
	if removed := store.CleanupExpired(time.Now().Add(2 * sessionTTL)); removed != 2 {
		t.Errorf("CleanupExpired() removed %d sessions, want 2", removed)
	}
	if len(store.openByAddress) != 0 {
		t.Errorf("open slots after cleanup = %+v, want none", store.openByAddress)
	}
}
