package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"quiz.com/internal/quiz"
)

// fakeStore is a test-only QuizStore that behaves like a store whose Get always
// hands out copies: it stores sessions privately and keeps only what Save writes
// back. A handler that forgets to save still answers 200 — its change dies with
// the response, exactly as it would against a database in another process.
type fakeStore struct {
	mu       sync.Mutex
	sessions map[string]*Session
	saves    int
	getErr   error // returned from every Get
	saveErr  error // returned from every Save
}

// detached copies s so the caller's mutations can never reach the stored session.
func detached(s *Session) *Session {
	spec, status := s.Quiz.Snapshot()

	return &Session{
		ID:        s.ID,
		Quiz:      &quiz.Quiz{Spec: spec, Status: status},
		ExpiresAt: s.ExpiresAt,
		address:   s.address,
		createdAt: s.createdAt,
	}
}

func (f *fakeStore) NewSession(_ context.Context, questions []quiz.Question, _ string) (*Session, error) {
	if err := quiz.ValidateQuestions(questions); err != nil {
		return nil, err
	}

	id, err := newSessionID()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	session := &Session{
		ID:        id,
		Quiz:      quiz.New(quiz.Clone(questions)),
		ExpiresAt: now.Add(sessionTTL),
		createdAt: now,
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessions == nil {
		f.sessions = make(map[string]*Session)
	}
	f.sessions[id] = session

	return session, nil
}

func (f *fakeStore) Get(_ context.Context, id string) (*Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.getErr != nil {
		return nil, f.getErr
	}

	session, ok := f.sessions[id]
	if !ok || !time.Now().Before(session.ExpiresAt) {
		return nil, ErrSessionNotFound
	}

	return detached(session), nil
}

func (f *fakeStore) Save(_ context.Context, session *Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.saves++
	if f.saveErr != nil {
		return f.saveErr
	}

	f.sessions[session.ID] = session

	return nil
}

// stored returns the copy currently kept for id.
func (f *fakeStore) stored(t *testing.T, id string) *Session {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	session, ok := f.sessions[id]
	if !ok {
		t.Fatalf("quiz %s not in the fake store", id)
	}

	return session
}

// Test_FakeStoreHandlerSavesEveryMutation answers and restarts a quiz through a
// store that only accepts copies: every mutating handler path must Save, while a
// plain read must not.
func Test_FakeStoreHandlerSavesEveryMutation(t *testing.T) {
	store := &fakeStore{}
	handler := newTestAPIHandler(t, store, apiTestQuestions)

	id := createAPIQuiz(t, handler)
	response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", `{"questionNumber":1,"answer":"red"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("submit status = %d, want %d; body %s", response.Code, http.StatusOK, response.Body)
	}
	if got := decodeState(t, response).QuestionNumber; got != 2 {
		t.Errorf("answered quiz reports question %d, want 2", got)
	}

	if saved := store.saves; saved != 1 {
		t.Errorf("store saw %d saves, want exactly the one accepted answer made", saved)
	}
	if current := store.stored(t, id).Quiz.Status.CurrentQuestion; current != 1 {
		t.Errorf("stored quiz sits on question %d, want the answered one (index 1)", current)
	}

	// A read must not add a save: reads only refresh expiry.
	getAPIQuiz(t, handler, id)
	if saved := store.saves; saved != 1 {
		t.Errorf("reads added saves: %d, want still 1", saved)
	}

	// Restarting resets the quiz; without Save the reset would die with the response.
	restart := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/restart", "")
	if restart.Code != http.StatusOK {
		t.Fatalf("restart status = %d, want %d; body %s", restart.Code, http.StatusOK, restart.Body)
	}
	if saved := store.saves; saved != 2 {
		t.Errorf("store saw %d saves after restart, want the reset stored too", saved)
	}
	if current := store.stored(t, id).Quiz.Status.CurrentQuestion; current != 0 {
		t.Errorf("stored quiz sits on question %d after restart, want the reset (index 0)", current)
	}
}

// Test_FakeStoreErrorMapping checks that handlers turn the store's bad news into
// honest codes: missing or expired is a 404 "quiz not found", an unreachable store
// or a broken save is the 500, and a lost save race (ErrStaleWrite) becomes the
// 409 "reload" that tells the visitor to fetch fresh state.
func Test_FakeStoreErrorMapping(t *testing.T) {
	t.Run("stale write answers 409 reload", func(t *testing.T) {
		handler := newTestAPIHandler(t, &fakeStore{saveErr: ErrStaleWrite}, apiTestQuestions)
		id := createAPIQuiz(t, handler)

		response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", `{"questionNumber":1,"answer":"red"}`)
		if response.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409; body %s", response.Code, response.Body)
		}
		if !strings.Contains(response.Body.String(), "reload the quiz") {
			t.Errorf("body = %q, want the reload message", response.Body)
		}
	})

	t.Run("missing quiz answers 404", func(t *testing.T) {
		handler := newTestAPIHandler(t, &fakeStore{}, apiTestQuestions)

		response := apiRequest(handler, http.MethodGet, "/api/quizzes/00000000-0000-4000-8000-000000000000", "")
		if response.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body %s", response.Code, response.Body)
		}
		assertJSONContentType(t, response)
	})

	t.Run("unreachable store answers 500", func(t *testing.T) {
		store := &fakeStore{getErr: errors.New("database unreachable")}
		handler := newTestAPIHandler(t, store, apiTestQuestions)
		// Creation succeeds even when reads fail — only Get is broken here.
		id := createAPIQuiz(t, handler)

		response := apiRequest(handler, http.MethodGet, "/api/quizzes/"+id, "")
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body %s", response.Code, response.Body)
		}
		if !strings.Contains(response.Body.String(), "internal server error") {
			t.Errorf("body = %q, want the fixed internal-error message", response.Body)
		}
	})

	t.Run("broken save answers 500", func(t *testing.T) {
		store := &fakeStore{saveErr: errors.New("database went away mid-write")}
		handler := newTestAPIHandler(t, store, apiTestQuestions)
		id := createAPIQuiz(t, handler)

		response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", `{"questionNumber":1,"answer":"red"}`)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body %s", response.Code, response.Body)
		}
	})
}

// Test_FakeStoreTwoReadersAnswerOneQuiz plays the two-process race inside one store:
// both readers load the same quiz, then both answer question 1. The first answer lands;
// the second is refused by the question-number check before it can reach Save — a
// database-backed store would refuse its save as ErrStaleWrite instead, and both roads
// end at the same 409 "reload". Storage must have advanced exactly once.
func Test_FakeStoreTwoReadersAnswerOneQuiz(t *testing.T) {
	store := &fakeStore{}
	handler := newTestAPIHandler(t, store, apiTestQuestions)

	id := createAPIQuiz(t, handler)
	getAPIQuiz(t, handler, id) // one reader's page is open...
	getAPIQuiz(t, handler, id) // ...and so is the second's

	accepted := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", `{"questionNumber":1,"answer":"red"}`)
	if accepted.Code != http.StatusOK {
		t.Fatalf("first answer status = %d, want 200; body %s", accepted.Code, accepted.Body)
	}

	refused := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", `{"questionNumber":1,"answer":"blue"}`)
	if refused.Code != http.StatusConflict {
		t.Fatalf("second answer status = %d, want 409; body %s", refused.Code, refused.Body)
	}
	if !strings.Contains(refused.Body.String(), "reload the quiz") {
		t.Errorf("body = %q, want the reload message", refused.Body)
	}

	if current := store.stored(t, id).Quiz.Status.CurrentQuestion; current != 1 {
		t.Errorf("stored quiz sits on question %d, want the answered one (index 1)", current)
	}
	if saved := store.saves; saved != 1 {
		t.Errorf("refused answer reached the store: %d saves", saved)
	}
}
