package web

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"quiz.com/internal/api"
)

// Test_APIConcurrentRequestsOnOneQuiz sends answers, reads and restarts for one quiz from many goroutines at once.
// Run with -race, it fails on a data race; without it, it still checks that every response is one the request may get
// and that answers and restarts report a state that fits what they did.
func Test_APIConcurrentRequestsOnOneQuiz(t *testing.T) {
	const (
		workers  = 8
		requests = 50
	)

	handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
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
	method, path string
	answer       string // the answer sent, if the request submits one
	restart      bool
	allowed      []int
}

var raceRequests = []raceRequest{
	{
		method:  http.MethodPost,
		path:    "/answers",
		answer:  "red",
		allowed: []int{http.StatusOK, http.StatusConflict},
	},
	{
		method:  http.MethodPost,
		path:    "/answers",
		answer:  "blue",
		allowed: []int{http.StatusOK, http.StatusConflict},
	},
	{
		method:  http.MethodGet,
		allowed: []int{http.StatusOK},
	},
	{
		method:  http.MethodPost,
		path:    "/restart",
		restart: true,
		allowed: []int{http.StatusOK},
	},
}

// sendMixedRequests sends count requests, cycling through raceRequests from a different starting point for each worker.
// An answer request names the question the worker believes it is answering; the
// number it follows back from every accepted or read response, so a submission
// the quiz has moved past — restarted by another worker, or answered first by a
// concurrent duplicate — comes back 409 instead of being silently accepted.
func sendMixedRequests(t *testing.T, handler http.Handler, id string, worker, count int) {
	known := int32(1) // the question number this worker believes the quiz is on

	for i := range count {
		r := raceRequests[(worker+i)%len(raceRequests)]

		body := ""
		if r.answer != "" {
			encoded, err := json.Marshal(api.SubmitAnswerRequest{QuestionNumber: known, Answer: r.answer})
			if err != nil {
				t.Errorf("encode answer request for worker %d: %v", worker, err)

				continue
			}
			body = string(encoded)
		}

		response := apiRequest(handler, r.method, "/api/quizzes/"+id+r.path, body)
		state := checkRaceResponse(t, r, response.Code, response.Body.Bytes())
		if state != nil {
			known = state.QuestionNumber
		}
	}
}

// checkRaceResponse checks the status is allowed and, for a 200, that the reported state is one the quiz can be in
// and fits the request that got it. It returns the decoded state of a 200 so callers can follow the question number,
// or nil otherwise. It uses t.Errorf, not t.Fatalf, because it runs outside the test's goroutine.
func checkRaceResponse(t *testing.T, r raceRequest, status int, body []byte) *api.QuizState {
	label := r.method + " " + r.path
	if !slices.Contains(r.allowed, status) {
		t.Errorf("%s: status = %d, want one of %v; body %s", label, status, r.allowed, body)

		return nil
	}

	if status != http.StatusOK {
		return nil
	}

	var state api.QuizState
	if err := json.Unmarshal(body, &state); err != nil {
		t.Errorf("%s: decode %q: %v", label, body, err)

		return nil
	}

	if !checkStateInvariants(t, label, state) {
		return nil
	}

	switch {
	case r.restart:
		checkRestarted(t, label, state)

	case r.answer != "":
		checkAnswered(t, label, state, r.answer)
	}

	return &state
}

// checkStateInvariants checks what holds for every state the API reports, however the requests interleave. It
// returns false if the state is too broken for further checks.
func checkStateInvariants(t *testing.T, label string, state api.QuizState) bool {
	total := int32(len(apiTestQuestions))
	switch {
	case state.TotalQuestions != total:
		t.Errorf("%s: totalQuestions = %d, want %d", label, state.TotalQuestions, total)

	case state.QuestionNumber < 1 || state.QuestionNumber > total:
		t.Errorf("%s: questionNumber = %d, want 1..%d", label, state.QuestionNumber, total)

	case state.Phase == api.InProgress && state.Question == nil:
		t.Errorf("%s: in progress without a question", label)

	case state.Phase == api.Done && state.Question != nil:
		t.Errorf("%s: done but still has question %+v", label, state.Question)

	// A quiz that has not been answered since it started or restarted has no last answer, and any other state has one.
	case (state.LastAnswer == nil) != (state.Phase == api.InProgress && state.QuestionNumber == 1):
		t.Errorf("%s: phase %q, question %d, lastAnswer %+v do not fit together",
			label, state.Phase, state.QuestionNumber, state.LastAnswer)

	// The question shown is the one the number names.
	case state.Phase == api.InProgress && state.Question.Prompt != apiTestQuestions[state.QuestionNumber-1].Prompt:
		t.Errorf("%s: question %d shows %q, want %q",
			label, state.QuestionNumber, state.Question.Prompt, apiTestQuestions[state.QuestionNumber-1].Prompt)

	default:
		return true
	}

	return false
}

// checkRestarted checks a restart response is the quiz at its start, whatever the other goroutines did.
func checkRestarted(t *testing.T, label string, state api.QuizState) {
	if state.Phase != api.InProgress || state.QuestionNumber != 1 || state.LastAnswer != nil {
		t.Errorf("%s: restart returned phase %q, question %d, lastAnswer %+v, want the start of the quiz",
			label, state.Phase, state.QuestionNumber, state.LastAnswer)
	}
}

// checkAnswered checks an accepted answer response was judged against the question it was applied to: the one before
// the question now shown, or the last one if the quiz is done.
func checkAnswered(t *testing.T, label string, state api.QuizState, answer string) {
	answered := len(apiTestQuestions) - 1
	if state.Phase == api.InProgress {
		answered = int(state.QuestionNumber) - 2
	}

	if answered < 0 {
		t.Errorf("%s: answer accepted but the quiz is at question %d", label, state.QuestionNumber)

		return
	}

	want := bestLuck
	if strings.EqualFold(answer, apiTestQuestions[answered].CorrectAnswer) {
		want = wellDone
	}

	if *state.LastAnswer != *want {
		t.Errorf("%s: answered question %d with %q, lastAnswer = %+v, want %+v",
			label, answered+1, answer, *state.LastAnswer, *want)
	}
}

// Test_APIConcurrentCreateSameAddressIsCapped races creations from one address
// against the per-address allowance. Run with -race: it fails on a data race in
// the store or the allowance bookkeeping, and even without it every creation
// that passes the check inserts a quiz while none is ever removed (all stored
// quizzes stay unfinished), so exactly MaxPerAddress of them may succeed.
func Test_APIConcurrentCreateSameAddressIsCapped(t *testing.T) {
	const allowance = 3
	const workers = 12

	store := &MemoryStore{MaxPerAddress: allowance}
	handler := newTestAPIHandler(t, store, apiTestQuestions)
	// The per-address key is the address alone for IPv4 clients (see
	// clientAddressGroup), so both the request and the assertion use it without
	// a port.
	const addr = "198.51.100.7"

	var wg sync.WaitGroup
	created := make([]int, workers)
	for worker := range workers {
		wg.Go(func() {
			response := apiRequestFrom(handler, http.MethodPost, "/api/quizzes", "", addr)
			switch response.Code {
			case http.StatusCreated:
				created[worker] = 1
			case http.StatusTooManyRequests:
				// refused, as expected past the allowance
			default:
				t.Errorf("create status = %d, want 201 or 429; body %s", response.Code, response.Body)
			}
		})
	}
	wg.Wait()

	succeeded := 0
	for _, ok := range created {
		succeeded += ok
	}
	if succeeded != allowance {
		t.Errorf("concurrent creates from one address: %d got 201, want exactly %d", succeeded, allowance)
	}

	held := storedQuizzesFor(store, addr)
	if held != allowance {
		t.Errorf("store holds %d quizzes from the address, want %d", held, allowance)
	}
}
