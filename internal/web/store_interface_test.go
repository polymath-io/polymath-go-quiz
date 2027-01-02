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
// hands out copies: it stores sessions privately, returns detached state on
// read, and keeps only what Save writes back. A handler that forgets to save
// after mutating still answers 200 — its change dies with the response, exactly
// as it would against a database in another process. The interface itself makes
// such a bug visible: without Save there is no way to write at all, so these
// tests cannot even be written against the previous shape of the store.
type fakeStore struct {
	mu       sync.Mutex
	sessions map[string]*Session
	saves    int
	getErr   error // returned from every Get
	saveErr  error // returned from every Save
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

	// Detached copy: the caller's mutations touch this object only, never the
	// stored one. Questions are shared because they are immutable by contract.
	spec, status := session.Quiz.Snapshot()

	return &Session{
		ID:        session.ID,
		Quiz:      &quiz.Quiz{Spec: spec, Status: status},
		ExpiresAt: session.ExpiresAt,
		address:   session.address,
		createdAt: session.createdAt,
	}, nil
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

// Test_FakeStoreHandlerSavesEveryMutation answers a quiz through a store that
// only accepts copies and requires Save to see anything. The accepted answer
// must reach storage even though the handler mutated a detached object, and a
// read-only path (plain Get) must not count as a save.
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
}

// Test_FakeStoreErrorMapping checks that handlers turn the store's two kinds of
// bad news into the codes visitors should see: a missing or expired quiz is a
// 404 "quiz not found" — never an infrastructure answer — while anything else,
// including a failed save, is the generated 500.
func Test_FakeStoreErrorMapping(t *testing.T) {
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

	t.Run("failed save answers 500", func(t *testing.T) {
		store := &fakeStore{saveErr: errors.New("database went away mid-write")}
		handler := newTestAPIHandler(t, store, apiTestQuestions)
		id := createAPIQuiz(t, handler)

		response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", `{"questionNumber":1,"answer":"red"}`)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body %s", response.Code, response.Body)
		}
	})
}
