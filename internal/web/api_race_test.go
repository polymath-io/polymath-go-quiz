package web

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"testing"

	"quiz.com/internal/api"
)

// Test_APIConcurrentRequestsOnOneQuiz sends answers, reads and restarts for one quiz from many goroutines at once.
// Run with -race, it fails on a data race; without it, it still checks that every response is one the request may get.
func Test_APIConcurrentRequestsOnOneQuiz(t *testing.T) {
	const (
		workers  = 8
		requests = 50
	)

	handler := newTestAPIHandler(t, &QuizStore{}, apiTestQuestions)
	id := createAPIQuiz(t, handler)

	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() { sendMixedRequests(t, handler, id, worker, requests) })
	}

	wg.Wait()

	// The quiz still works after the load.
	response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/restart", "")
	if response.Code != http.StatusOK {
		t.Fatalf("restart after the load: status = %d, want %d", response.Code, http.StatusOK)
	}

	assertState(t, decodeState(t, response), initialState)
}

// raceRequest is one request the race test sends, with the statuses it may get 
// while other goroutines change the same quiz.
type raceRequest struct {
	method, path, body string
	allowed            []int
}

var raceRequests = []raceRequest{
	{
		method:  http.MethodPost,
		path:    "/answers",
		body:    `{"answer":"red"}`,
		allowed: []int{http.StatusOK, http.StatusConflict},
	},
	{
		method:  http.MethodPost,
		path:    "/answers",
		body:    `{"answer":"blue"}`,
		allowed: []int{http.StatusOK, http.StatusConflict},
	},
	{
		method:  http.MethodGet,
		allowed: []int{http.StatusOK},
	},
	{
		method:  http.MethodPost,
		path:    "/restart",
		allowed: []int{http.StatusOK},
	},
}

// sendMixedRequests sends count requests, cycling through raceRequests from a different starting point for each worker.
func sendMixedRequests(t *testing.T, handler http.Handler, id string, worker, count int) {
	for i := range count {
		r := raceRequests[(worker+i)%len(raceRequests)]
		response := apiRequest(handler, r.method, "/api/quizzes/"+id+r.path, r.body)
		checkRaceResponse(t, r, response.Code, response.Body.Bytes())
	}
}

// checkRaceResponse checks the status is allowed and, for a 200, that the reported state is one the quiz can be in.
func checkRaceResponse(t *testing.T, r raceRequest, status int, body []byte) {
	if !slices.Contains(r.allowed, status) {
		t.Errorf("%s %s: status = %d, want one of %v; body %s", r.method, r.path, status, r.allowed, body)

		return
	}

	if status != http.StatusOK {
		return
	}

	var state api.QuizState
	if err := json.Unmarshal(body, &state); err != nil {
		t.Errorf("%s %s: decode %q: %v", r.method, r.path, body, err)

		return
	}

	total := int32(len(apiTestQuestions))
	switch {
	case state.TotalQuestions != total:
		t.Errorf("%s %s: totalQuestions = %d, want %d", r.method, r.path, state.TotalQuestions, total)

	case state.QuestionNumber < 1 || state.QuestionNumber > total:
		t.Errorf("%s %s: questionNumber = %d, want 1..%d", r.method, r.path, state.QuestionNumber, total)

	case state.Phase == api.InProgress && state.Question == nil:
		t.Errorf("%s %s: in progress without a question", r.method, r.path)

	case state.Phase == api.Done && state.Question != nil:
		t.Errorf("%s %s: done but still has question %+v", r.method, r.path, state.Question)
	}
}
