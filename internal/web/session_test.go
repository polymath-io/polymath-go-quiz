package web

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"quiz.com/internal/quiz"
)

// getSession keeps the old (session, ok) shape; any error but "not found"
// fails the test at once.
func getSession(t *testing.T, s QuizStore, id string) (*Session, bool) {
	t.Helper()

	session, err := s.Get(context.Background(), id)
	if err != nil && !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Get(%q): unexpected error: %v", id, err)
	}

	return session, err == nil
}

func Test_QuizStoreCreateAndGet(t *testing.T) {
	var store MemoryStore
	session, err := store.NewSession(context.Background(), []quiz.Question{{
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
			got, ok := getSession(t, &store, tt.id)
			if ok != tt.wantFound {
				t.Fatalf("Get(%q) found = %t, want %t", tt.id, ok, tt.wantFound)
			}
			if got != tt.wantSession {
				t.Errorf("Get(%q) = %p, want %p", tt.id, got, tt.wantSession)
			}
		})
	}
}

// A canceled context must stop the store instead of doing the work anyway:
// no quiz is created and Get reports the cancellation rather than a session.
func Test_QuizStoreHonorsCanceledContext(t *testing.T) {
	store := &MemoryStore{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := store.NewSession(ctx, []quiz.Question{{Prompt: "Pick", CorrectAnswer: "red", Options: []string{"red"}}}, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("NewSession with canceled context = %v, want context.Canceled", err)
	}
	if store.Count() != 0 {
		t.Errorf("canceled NewSession stored %d quizzes, want 0", store.Count())
	}

	if _, err := store.Get(ctx, "missing"); !errors.Is(err, context.Canceled) {
		t.Errorf("Get with canceled context = %v, want context.Canceled", err)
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
			var store MemoryStore
			session, err := store.NewSession(context.Background(), tt.questions, "")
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
			store := MemoryStore{sessions: map[string]*Session{session.ID: session}}

			got, ok := getSession(t, &store, session.ID)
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
			store := MemoryStore{sessions: make(map[string]*Session, len(tt.sessions))}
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
				got, ok := getSession(t, &store, tc.id)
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
			var store MemoryStore
			first, err := store.NewSession(context.Background(), questions, "")
			if err != nil {
				t.Fatalf("NewSession() for first session error = %v", err)
			}

			second, err := store.NewSession(context.Background(), questions, "")
			if err != nil {
				t.Fatalf("NewSession() for second session error = %v", err)
			}

			if first.ID == second.ID {
				t.Fatal("NewSession() returned the same ID for two sessions")
			}

			first.Quiz.SubmitAnswer(1, tt.answer)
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
		wantLimit  int // effective cap, as metrics must report it
	}{
		{name: "room left", max: 3, existing: active(2), wantStored: 3, wantLimit: 3},
		{name: "full", max: 3, existing: active(3), wantErr: ErrTooManySessions, wantStored: 3, wantLimit: 3},
		{name: "full of expired sessions frees room", max: 3, existing: expired(3), wantStored: 1, wantLimit: 3},
		{name: "full with one expired session", max: 3, existing: append(active(2), time.Time{}), wantStored: 3, wantLimit: 3},
		{name: "default limit applies when unset", existing: active(DefaultMaxSessions), wantErr: ErrTooManySessions, wantStored: DefaultMaxSessions, wantLimit: DefaultMaxSessions},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &MemoryStore{MaxSessions: tt.max, sessions: map[string]*Session{}}
			for i, expiresAt := range tt.existing {
				id := fmt.Sprintf("existing-%d", i)
				store.sessions[id] = &Session{ID: id, ExpiresAt: expiresAt}
			}

			session, err := store.NewSession(context.Background(), questions, "")
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("NewSession() error = %v, want %v", err, tt.wantErr)
			}

			if (session == nil) != (tt.wantErr != nil) {
				t.Errorf("NewSession() session = %v, want nil only on error", session)
			}

			if len(store.sessions) != tt.wantStored {
				t.Errorf("store holds %d sessions, want %d", len(store.sessions), tt.wantStored)
			}

			if got := store.EffectiveMaxSessions(); got != tt.wantLimit {
				t.Errorf("EffectiveMaxSessions() = %d, want %d", got, tt.wantLimit)
			}
		})
	}
}

func Test_QuizStoreResetsExpiryOnUse(t *testing.T) {
	questions := []quiz.Question{{Prompt: "Pick", CorrectAnswer: "red", Options: []string{"red"}}}

	store := &MemoryStore{TTL: 100 * time.Millisecond, sessions: map[string]*Session{}}
	session, err := store.NewSession(context.Background(), questions, "")
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}

	originalExpiry := session.ExpiresAt

	time.Sleep(5 * time.Millisecond)

	// A use inside the window must re-anchor the expiry to now+TTL, which is
	// strictly later than the expiry assigned at creation: an active quiz is
	// never dropped for lack of recent use.
	got, ok := getSession(t, store, session.ID)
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

	store := &MemoryStore{MaxPerAddress: 2, sessions: map[string]*Session{}}

	first, err := store.NewSession(context.Background(), questions, "192.0.2.1")
	if err != nil {
		t.Fatalf("first session from one address: %v", err)
	}
	second, err := store.NewSession(context.Background(), questions, "192.0.2.1")
	if err != nil {
		t.Fatalf("second session from the same address: %v", err)
	}

	// The third quiz from the same address is rejected even though the store
	// as a whole has plenty of room left.
	third, err := store.NewSession(context.Background(), questions, "192.0.2.1")
	if !errors.Is(err, ErrTooManyQuizzesPerAddress) {
		t.Fatalf("third session from the same address: error = %v, want ErrTooManyQuizzesPerAddress", err)
	}
	if third != nil {
		t.Error("NewSession() returned a session alongside the per-address error")
	}

	// A different address is unaffected by one address holding its share.
	other, err := store.NewSession(context.Background(), questions, "198.51.100.42")
	if err != nil {
		t.Fatalf("session from a different address: %v", err)
	}
	if _, ok := getSession(t, store, other.ID); !ok {
		t.Error("Get() lost the session of a different address")
	}

	// Expiring the first two quizzes of an address frees its allowance for new
	// sessions from that same address.
	store.sessions[first.ID].ExpiresAt = time.Time{}
	store.sessions[second.ID].ExpiresAt = time.Time{}
	if removed := store.CleanupExpired(time.Now()); removed != 2 {
		t.Fatalf("CleanupExpired() removed %d, want 2", removed)
	}

	replacement, err := store.NewSession(context.Background(), questions, "192.0.2.1")
	if err != nil {
		t.Fatalf("session from an address whose quizzes all expired: %v", err)
	}
	if replacement.ID == first.ID || replacement.ID == second.ID {
		t.Error("NewSession() reused an expired session's ID")
	}

	// An unattributed creation (empty address) is never counted against or
	// blocked by any address allowance.
	store = &MemoryStore{MaxPerAddress: 1, sessions: map[string]*Session{}}
	for i := range 5 {
		if _, err := store.NewSession(context.Background(), questions, ""); err != nil {
			t.Fatalf("unattributed session %d: %v", i, err)
		}
	}

	// A negative cap disables the per-address limit entirely.
	store = &MemoryStore{MaxPerAddress: -1}
	for i := range 50 {
		if _, err := store.NewSession(context.Background(), questions, "192.0.2.1"); err != nil {
			t.Fatalf("unlimited per-address session %d: %v", i, err)
		}
	}
}

// storedQuizzesFor counts how many quizzes an address currently holds in the
// store, finished or not. It is the view every per-address decision keys on.
func storedQuizzesFor(store *MemoryStore, address string) int {
	count := 0
	for _, session := range store.sessions {
		if session.address == address {
			count++
		}
	}
	return count
}

// Test_QuizStoreCountsEveryStoredQuizTowardAddressAllowance pins the rule that
// every quiz an address has in the store counts against its allowance,
// finished or not. An address that creates a quiz and answers it through, over
// and over, must never hold more than MaxPerAddress store slots — creations
// past the cap drop the address's expired quizzes first and then its oldest
// finished one to make room — while a different address can still create one.
// This closes the hole where finished quizzes stopped counting against the
// allowance while keeping their store slot until the TTL, letting one visitor
// cycle create-and-finish into filling every store slot.
func Test_QuizStoreCountsEveryStoredQuizTowardAddressAllowance(t *testing.T) {
	const allowance = 20
	const rounds = 50

	store := &MemoryStore{MaxPerAddress: allowance}
	questions := []quiz.Question{{Prompt: "Pick", CorrectAnswer: "red", Options: []string{"red", "blue"}}}
	const addr = "192.0.2.1"
	const otherAddr = "198.51.100.42"

	other, err := store.NewSession(context.Background(), questions, otherAddr)
	if err != nil {
		t.Fatalf("NewSession() from another address before the loop: %v", err)
	}
	if _, ok := getSession(t, store, other.ID); !ok {
		t.Fatal("Get() lost the other address's session")
	}

	var created []*Session
	for i := range rounds {
		session, err := store.NewSession(context.Background(), questions, addr)
		if err != nil {
			t.Fatalf("NewSession() #%d from one address: %v", i+1, err)
		}
		created = append(created, session)

		// However many finished quizzes this address leaves in the store, it never
		// holds more than its allowance of store slots.
		if held := storedQuizzesFor(store, addr); held > allowance {
			t.Fatalf("after %d rounds from one address the store holds %d of its slots, want at most %d",
				i+1, held, allowance)
		}

		if i == 2*allowance-1 {
			// Midway through the cycle, another address is never locked out.
			if _, err := store.NewSession(context.Background(), questions, otherAddr); err != nil {
				t.Fatalf("NewSession() from a different address during the loop: %v", err)
			}
		}

		outcome := session.Quiz.SubmitAnswer(1, "red")
		if outcome.Result != quiz.SubmitAccepted || outcome.Status.Phase != quiz.QuizPhaseDone {
			t.Fatalf("finishing round %d: result = %v, phase = %q; want accepted and Done",
				i+1, outcome.Result, outcome.Status.Phase)
		}
	}

	// The oldest finished quizzes were dropped as room was needed; the newest
	// allowance's worth is what remains.
	for _, session := range created[:rounds-allowance] {
		if _, ok := getSession(t, store, session.ID); ok {
			t.Errorf("Get(%q) found a quiz that should have been dropped to make room", session.ID)
		}
	}
	for i := rounds - allowance; i < rounds; i++ {
		if _, ok := getSession(t, store, created[i].ID); !ok {
			t.Errorf("Get(%q) lost a recent quiz the address still holds", created[i].ID)
		}
	}

	// Another address can still create one after all that cycling.
	if _, err := store.NewSession(context.Background(), questions, otherAddr); err != nil {
		t.Fatalf("NewSession() from a different address after the loop: %v", err)
	}
}

// Test_QuizStoreFinishedVisitorAlwaysCanStartNewQuizzes pins that a visitor who
// has finished every quiz they hold can always start another one without
// waiting for any TTL — and that doing so keeps store usage within the
// allowance instead of cycling finished quizzes into it.
func Test_QuizStoreFinishedVisitorAlwaysCanStartNewQuizzes(t *testing.T) {
	const allowance = 3

	store := &MemoryStore{MaxPerAddress: allowance}
	questions := []quiz.Question{{Prompt: "Pick", CorrectAnswer: "red", Options: []string{"red", "blue"}}}
	const addr = "192.0.2.1"

	for round := range 6 {
		session, err := store.NewSession(context.Background(), questions, addr)
		if err != nil {
			t.Fatalf("NewSession() in round %d for a visitor who finished everything: %v", round+1, err)
		}

		outcome := session.Quiz.SubmitAnswer(1, "red")
		if outcome.Result != quiz.SubmitAccepted || outcome.Status.Phase != quiz.QuizPhaseDone {
			t.Fatalf("finishing round %d: result = %v, phase = %q; want accepted and Done", round+1, outcome.Result, outcome.Status.Phase)
		}

		if held := storedQuizzesFor(store, addr); held > allowance {
			t.Fatalf("after round %d the store holds %d quizzes from one address, want at most %d", round+1, held, allowance)
		}
	}
}

// Test_QuizStoreEvictsOldestFinishedToMakeRoom pins which quiz is dropped when
// a creation past the allowance has to make room: the oldest finished one, not
// the newest, and never an unfinished quiz.
func Test_QuizStoreEvictsOldestFinishedToMakeRoom(t *testing.T) {
	const allowance = 2

	store := &MemoryStore{MaxPerAddress: allowance}
	questions := []quiz.Question{{Prompt: "Pick", CorrectAnswer: "red", Options: []string{"red", "blue"}}}
	const addr = "192.0.2.1"

	first, err := store.NewSession(context.Background(), questions, addr)
	if err != nil {
		t.Fatalf("NewSession() first: %v", err)
	}
	second, err := store.NewSession(context.Background(), questions, addr)
	if err != nil {
		t.Fatalf("NewSession() second: %v", err)
	}

	// Make the ages explicit so "oldest" is unambiguous even if both sessions
	// were created within one clock tick.
	base := time.Now()
	store.sessions[first.ID].createdAt = base
	store.sessions[second.ID].createdAt = base.Add(time.Hour)

	first.Quiz.SubmitAnswer(1, "red")
	second.Quiz.SubmitAnswer(1, "red")

	// The next quiz drops the older finished one to make room.
	third, err := store.NewSession(context.Background(), questions, addr)
	if err != nil {
		t.Fatalf("NewSession() third: %v", err)
	}
	if third.ID == first.ID || third.ID == second.ID {
		t.Fatal("NewSession() returned the ID of an existing quiz")
	}

	if _, ok := getSession(t, store, first.ID); ok {
		t.Error("the oldest finished quiz was not dropped to make room for a new one")
	}
	if _, ok := getSession(t, store, second.ID); !ok {
		t.Error("the newer finished quiz was dropped instead of the oldest one")
	}
	if got, ok := getSession(t, store, third.ID); !ok || got.ID != third.ID {
		t.Errorf("Get(%q) after creation: found = %t, want the new quiz", third.ID, ok)
	}
}

// Test_QuizStoreNeverEvictsUnfinishedQuizzesToMakeRoom pins that only finished
// quizzes are dropped when an address at its allowance asks for room. A quiz
// that was finished and then restarted is unfinished again: it must survive,
// and with nothing else droppable the new quiz is refused instead.
func Test_QuizStoreNeverEvictsUnfinishedQuizzesToMakeRoom(t *testing.T) {
	store := &MemoryStore{MaxPerAddress: 1}
	questions := []quiz.Question{{Prompt: "Pick", CorrectAnswer: "red", Options: []string{"red", "blue"}}}
	const addr = "192.0.2.1"

	first, err := store.NewSession(context.Background(), questions, addr)
	if err != nil {
		t.Fatalf("NewSession() first: %v", err)
	}
	if outcome := first.Quiz.SubmitAnswer(1, "red"); outcome.Status.Phase != quiz.QuizPhaseDone {
		t.Fatalf("finishing the quiz: phase = %q, want Done", outcome.Status.Phase)
	}

	// A restart brings it back to unfinished, so it is no longer droppable.
	first.Quiz.Restart()

	// The only quiz this address holds is unfinished: creating one more must be
	// refused with ErrTooManyQuizzesPerAddress.
	if _, err := store.NewSession(context.Background(), questions, addr); !errors.Is(err, ErrTooManyQuizzesPerAddress) {
		t.Fatalf("NewSession() with only an unfinished quiz stored: error = %v, want ErrTooManyQuizzesPerAddress", err)
	}

	// ...and the restarted quiz survived the refused creation.
	got, ok := getSession(t, store, first.ID)
	if !ok {
		t.Fatal("Get() lost the restarted quiz after a refused creation")
	}
	if _, status := got.Quiz.Snapshot(); status.Phase != quiz.QuizPhasePending {
		t.Errorf("restarted quiz phase = %q, want Pending", status.Phase)
	}
}

// Test_QuizStoreConcurrentQuizzesShareOneQuestionCopy pins that every quiz
// built from one slice reads that same copy — there is no per-quiz duplication —
// and that many quizzes answering, finishing and restarting concurrently never
// write anything into it. Run with -race to catch accidental writes.
func Test_QuizStoreConcurrentQuizzesShareOneQuestionCopy(t *testing.T) {
	shared := []quiz.Question{
		{Prompt: "first color?", CorrectAnswer: "red", Options: []string{"blue", "white", "red"}},
		{Prompt: "second color?", CorrectAnswer: "blue", Options: []string{"blue", "white", "red"}},
	}
	expected := quiz.Clone(shared)

	const workers = 64
	var store MemoryStore

	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()

			session, err := store.NewSession(context.Background(), shared, fmt.Sprintf("198.51.100.%d:5000", w))
			if err != nil {
				errCh <- fmt.Errorf("worker %d: create session: %w", w, err)
				return
			}

			// Every quiz reads the caller's slice itself, not a copy of it.
			if len(session.Quiz.Spec.Questions) > 0 &&
				&session.Quiz.Spec.Questions[0] != &shared[0] {
				errCh <- fmt.Errorf("worker %d: quiz does not share the caller's questions", w)
				return
			}

			for range 4 {
				for q := range len(shared) {
					session.Quiz.SubmitAnswer(q+1, shared[q].CorrectAnswer)
				}
				session.Quiz.Restart()
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	if !reflect.DeepEqual(shared, expected) {
		t.Errorf("the shared questions changed under concurrent use: got %+v, want %+v", shared, expected)
	}
}

// assertIndexMatchesStore checks that the index lists exactly the stored, attributed
// sessions' IDs under every group they belong to — no extras, no empty entries.
func assertIndexMatchesStore(t *testing.T, store *MemoryStore) {
	t.Helper()

	store.mu.RLock()
	defer store.mu.RUnlock()

	want := map[string][]string{}
	for _, session := range store.sessions {
		for _, group := range groupsFor(session.address) {
			want[group] = append(want[group], session.ID)
		}
	}

	if len(store.byGroup) != len(want) {
		t.Fatalf("index holds %d entries, want %d", len(store.byGroup), len(want))
	}

	for group, ids := range want {
		got, ok := store.byGroup[group]
		slices.Sort(ids)
		if !ok {
			t.Errorf("group %q is missing from the index", group)
			continue
		}
		sorted := slices.Clone(got)
		slices.Sort(sorted)
		if !slices.Equal(sorted, ids) {
			t.Errorf("group %q lists %v, want %v", group, sorted, ids)
		}
	}
}

// Test_QuizStoreGroupIndexMatchesStore pins that the index stays in step with the
// sessions map through every way sessions leave or join the store: creation (also
// unattributed ones), expiry through Get, bulk cleanup, and eviction to make room.
func Test_QuizStoreGroupIndexMatchesStore(t *testing.T) {
	questions := []quiz.Question{{Prompt: "Pick a letter", CorrectAnswer: "a", Options: []string{"a", "b"}}}

	store := &MemoryStore{}
	const alice = "198.51.100.1:5000"
	// Bob's address uses clientAddressGroup's prefix form, covering his /64 and /48 groups.
	const bob = "2001:db8:0:1::/64"

	for range 2 {
		if _, err := store.NewSession(context.Background(), questions, alice); err != nil {
			t.Fatalf("create for Alice: %v", err)
		}
	}
	bobQuiz, err := store.NewSession(context.Background(), questions, bob)
	if err != nil {
		t.Fatalf("create for Bob: %v", err)
	}
	if _, err := store.NewSession(context.Background(), questions, ""); err != nil {
		t.Fatalf("unattributed create: %v", err)
	}
	assertIndexMatchesStore(t, store)

	// Expiry through Get and bulk cleanup take the sessions — and their index
	// entries — out; a fresh creation afterwards starts clean.
	bobQuiz.ExpiresAt = time.Now().Add(-time.Second)
	if found, _ := getSession(t, store, bobQuiz.ID); found != nil {
		t.Fatal("Get() returned an expired session")
	}
	store.CleanupExpired(time.Now().Add(time.Hour))
	assertIndexMatchesStore(t, store)
	if len(store.sessions) != 0 || len(store.byGroup) != 0 {
		t.Fatalf("cleanup left %d sessions and %d index entries behind", len(store.sessions), len(store.byGroup))
	}

	fresh, err := store.NewSession(context.Background(), questions, alice)
	if err != nil {
		t.Fatalf("create after cleanup: %v", err)
	}
	assertIndexMatchesStore(t, store)
	if got, ok := getSession(t, store, fresh.ID); !ok || got.ID != fresh.ID {
		t.Error("the quiz created after cleanup is not reachable")
	}

	// Eviction: dropping the oldest finished quiz to make room unlists it too.
	evicting := &MemoryStore{MaxPerAddress: 1}
	first, err := evicting.NewSession(context.Background(), questions, alice)
	if err != nil {
		t.Fatalf("eviction setup create: %v", err)
	}
	first.Quiz.SubmitAnswer(1, "a")
	if _, err := evicting.NewSession(context.Background(), questions, alice); err != nil {
		t.Fatalf("create that drops the finished quiz: %v", err)
	}
	assertIndexMatchesStore(t, evicting)
}

// Test_QuizStoreLimitsQuizzesPerIPv6Subnet pins that one /48 — an allocation wide
// enough for thousands of /64s — holds no more than its own allowance, and that
// filling it never disturbs a live quiz in another subnet.
func Test_QuizStoreLimitsQuizzesPerIPv6Subnet(t *testing.T) {
	store := &MemoryStore{MaxPerIPv6_48: 2}

	alice, err := store.NewSession(context.Background(), apiTestQuestions, "2001:db8:0:1::/64")
	if err != nil {
		t.Fatalf("first visitor in the subnet: %v", err)
	}
	bob, err := store.NewSession(context.Background(), apiTestQuestions, "2001:db8:0:2::/64")
	if err != nil {
		t.Fatalf("second visitor in the subnet: %v", err)
	}

	// A third address inside the same /48 is refused while none has expired...
	if _, err := store.NewSession(context.Background(), apiTestQuestions, "2001:db8:0:3::/64"); !errors.Is(err, ErrTooManyQuizzesPerIPv6_48) {
		t.Fatalf("third visitor in the full subnet: err = %v, want ErrTooManyQuizzesPerIPv6_48", err)
	}

	// ...until one expires: the next creation drops that expired quiz instead...
	bob.ExpiresAt = time.Now().Add(-time.Second)
	if _, err := store.NewSession(context.Background(), apiTestQuestions, "2001:db8:0:3::/64"); err != nil {
		t.Fatalf("create after the subnet had an expired quiz: %v", err)
	}
	if found, _ := getSession(t, store, alice.ID); found == nil {
		t.Error("the subnet's live quizzes were dropped to make room")
	}

	// ...and a visitor in another /48 is never blocked by a full one.
	if _, err := store.NewSession(context.Background(), apiTestQuestions, "2001:db8:1::/64"); err != nil {
		t.Fatalf("visitor in another subnet: %v", err)
	}
}

// Test_QuizStoreFinishedVisitorCanJoinAFullSubnet pins that a visitor in a full /48
// makes room with their own oldest finished quiz, at their address cap or below it,
// and never with a neighbour's.
func Test_QuizStoreFinishedVisitorCanJoinAFullSubnet(t *testing.T) {
	for _, perAddress := range []int{1, 10} {
		store := &MemoryStore{MaxPerAddress: perAddress, MaxPerIPv6_48: 2}
		sessions := map[string]*Session{}
		for _, address := range []string{"2001:db8:0:8::/64", "2001:db8:0:9::/64"} {
			session, err := store.NewSession(context.Background(), apiTestQuestions, address)
			if err != nil {
				t.Fatalf("create for %s: %v", address, err)
			}
			session.Quiz.SubmitAnswer(1, "red")
			session.Quiz.SubmitAnswer(2, "blue")
			sessions[address] = session
		}

		if _, err := store.NewSession(context.Background(), apiTestQuestions, "2001:db8:0:9::/64"); err != nil {
			t.Errorf("address cap %d: finished visitor in a full subnet: %v", perAddress, err)
		}
		if _, ok := getSession(t, store, sessions["2001:db8:0:9::/64"].ID); ok {
			t.Errorf("address cap %d: the visitor's finished quiz was kept", perAddress)
		}
		if _, ok := getSession(t, store, sessions["2001:db8:0:8::/64"].ID); !ok {
			t.Errorf("address cap %d: the neighbour's quiz was dropped", perAddress)
		}
	}
}
