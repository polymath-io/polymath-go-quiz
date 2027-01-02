package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"quiz.com/internal/api"
	"quiz.com/internal/quiz"
)

var apiTestQuestions = []quiz.Question{
	{Prompt: "first color?", CorrectAnswer: "red", Options: []string{"blue", "white", "red"}},
	{Prompt: "second color?", CorrectAnswer: "blue", Options: []string{"blue", "white", "red"}},
}

// wantState is the expected quiz state over apiTestQuestions. When
// hasQuestion is set, the question must be apiTestQuestions[number-1].
type wantState struct {
	phase       api.QuizPhase
	number      int32
	hasQuestion bool
	last        *api.LastAnswer
}

var (
	initialState = wantState{phase: api.InProgress, number: 1, hasQuestion: true}
	wellDone     = &api.LastAnswer{Correct: true, Message: "well done"}
	bestLuck     = &api.LastAnswer{Correct: false, Message: "Best luck on next"}
)

func Test_APINewQuizState(t *testing.T) {
	tests := []struct {
		name         string
		method       string
		target       string // "{id}" is replaced by a newly created quiz's ID
		wantStatus   int
		wantLocation bool
	}{
		{name: "create", method: http.MethodPost, target: "/api/quizzes", wantStatus: http.StatusCreated, wantLocation: true},
		{name: "get", method: http.MethodGet, target: "/api/quizzes/{id}", wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
			id := ""
			if strings.Contains(tt.target, "{id}") {
				id = createAPIQuiz(t, handler)
			}

			response := apiRequest(handler, tt.method, strings.ReplaceAll(tt.target, "{id}", id), "")
			if response.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", response.Code, tt.wantStatus, response.Body)
			}
			assertJSONContentType(t, response)
			if strings.Contains(strings.ToLower(response.Body.String()), "correctanswer") {
				t.Errorf("body exposes the correct answer: %s", response.Body)
			}

			state := decodeState(t, response)
			assertUUIDv4(t, state.Id)
			if id != "" && state.Id != id {
				t.Errorf("id = %q, want %q", state.Id, id)
			}
			wantLocation := ""
			if tt.wantLocation {
				wantLocation = "/api/quizzes/" + state.Id
			}
			if got := response.Header().Get("Location"); got != wantLocation {
				t.Errorf("Location = %q, want %q", got, wantLocation)
			}
			assertState(t, state, initialState)
		})
	}
}

func Test_APISubmitAnswer(t *testing.T) {
	tests := []struct {
		name       string
		before     []string // answers accepted before the one under test
		body       string
		wantStatus int
		// want is the state in a 200 response, or, for an error, the
		// unchanged state a later GET returns.
		want wantState
	}{
		{
			name:       "correct answer moves on",
			body:       `{"answer":"red","questionNumber":1}`,
			wantStatus: http.StatusOK,
			want:       wantState{phase: api.InProgress, number: 2, hasQuestion: true, last: wellDone},
		},
		{
			name:       "answer is case-insensitive",
			body:       `{"answer":"RED","questionNumber":1}`,
			wantStatus: http.StatusOK,
			want:       wantState{phase: api.InProgress, number: 2, hasQuestion: true, last: wellDone},
		},
		{
			name:       "wrong answer moves on",
			body:       `{"answer":"blue","questionNumber":1}`,
			wantStatus: http.StatusOK,
			want:       wantState{phase: api.InProgress, number: 2, hasQuestion: true, last: bestLuck},
		},
		{
			name:       "last answer ends the quiz",
			before:     []string{"red"},
			body:       `{"answer":"white","questionNumber":2}`,
			wantStatus: http.StatusOK,
			want:       wantState{phase: api.Done, number: 2, last: bestLuck},
		},
		{
			name:       "answer that is not an option",
			body:       `{"answer":"green","questionNumber":1}`,
			wantStatus: http.StatusBadRequest,
			want:       initialState,
		},
		{
			name:       "answer that is not an option keeps the last answer",
			before:     []string{"red"},
			body:       `{"answer":"green","questionNumber":2}`,
			wantStatus: http.StatusBadRequest,
			want:       wantState{phase: api.InProgress, number: 2, hasQuestion: true, last: wellDone},
		},
		{
			name:   "answer after the quiz is done",
			before: []string{"red", "blue"},
			// A resend of the second answer, for example one whose first reply
			// was lost: the quiz is already done, so it is refused with 409.
			body:       `{"answer":"blue","questionNumber":2}`,
			wantStatus: http.StatusConflict,
			want:       wantState{phase: api.Done, number: 2, last: wellDone},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
			id := createAPIQuiz(t, handler)
			bystander := createAPIQuiz(t, handler)
			submitAPIAnswers(t, handler, id, tt.before)

			response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", tt.body)
			if tt.wantStatus == http.StatusOK {
				if response.Code != http.StatusOK {
					t.Fatalf("status = %d, want %d; body %s", response.Code, http.StatusOK, response.Body)
				}
				assertJSONContentType(t, response)
				assertState(t, decodeState(t, response), tt.want)
			} else {
				assertAPIError(t, response, tt.wantStatus)
				assertState(t, getAPIQuiz(t, handler, id), tt.want)
			}

			// Other quizzes are never affected.
			assertState(t, getAPIQuiz(t, handler, bystander), initialState)
		})
	}
}

// Test_APISubmitRejectsMissingQuestionNumber pins that a submission without
// the question number — or with the zero that names no question — is refused
// with 400 and leaves the quiz untouched.
func Test_APISubmitRejectsMissingQuestionNumber(t *testing.T) {
	handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
	id := createAPIQuiz(t, handler)

	for _, body := range []string{
		`{"answer":"red"}`,
		`{"answer":"red","questionNumber":0}`,
	} {
		response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", body)
		assertAPIError(t, response, http.StatusBadRequest)
		// The rejected submission changed nothing: the quiz still asks its first
		// question and has never had an answer.
		assertState(t, getAPIQuiz(t, handler, id), initialState)
	}
}

// Test_APIHandlerKeepsItsOwnCopyOfQuestions pins that the handler copies the
// questions once when it is created: mutating the caller's slice afterwards — a
// live view would serve it — changes no quiz the server hands out.
func Test_APIHandlerKeepsItsOwnCopyOfQuestions(t *testing.T) {
	questions := quiz.Clone(apiTestQuestions)
	handler := newTestAPIHandler(t, &MemoryStore{}, questions)

	questions[0].Prompt = "hacked prompt"
	questions[0].CorrectAnswer = "green"
	questions[0].Options[0] = "orange"
	questions[1].CorrectAnswer = "white"

	id := createAPIQuiz(t, handler)
	assertState(t, getAPIQuiz(t, handler, id), initialState)

	// "red" and "blue" were the correct answers when the handler was created,
	// so both are still judged right even though the caller's slice now says otherwise.
	submitAPIAnswers(t, handler, id, []string{"red", "blue"})
	assertState(t, getAPIQuiz(t, handler, id), wantState{phase: api.Done, number: 2, last: wellDone})
}

func Test_APIRestartQuiz(t *testing.T) {
	tests := []struct {
		name   string
		before []string
	}{
		{name: "before any answer"},
		{name: "in progress", before: []string{"red"}},
		{name: "after the quiz is done", before: []string{"red", "blue"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
			id := createAPIQuiz(t, handler)
			submitAPIAnswers(t, handler, id, tt.before)

			response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/restart", "")
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d; body %s", response.Code, http.StatusOK, response.Body)
			}
			assertJSONContentType(t, response)
			assertState(t, decodeState(t, response), initialState)
			assertState(t, getAPIQuiz(t, handler, id), initialState)
		})
	}
}

func Test_APIRejectsUnknownQuiz(t *testing.T) {
	handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
	const unknown = "/api/quizzes/00000000-0000-4000-8000-000000000000"

	tests := []struct {
		method string
		target string
		body   string
	}{
		{method: http.MethodGet, target: unknown},
		{method: http.MethodPost, target: unknown + "/answers", body: `{"answer":"red","questionNumber":1}`},
		{method: http.MethodPost, target: unknown + "/restart"},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.target, func(t *testing.T) {
			assertAPIError(t, apiRequest(handler, tt.method, tt.target, tt.body), http.StatusNotFound)
		})
	}
}

func Test_APIErrorsHideInternalDetails(t *testing.T) {
	tests := []struct {
		name        string
		questions   []quiz.Question
		corrupt     bool // break the quiz's state after creating it
		method      string
		target      string // "{id}" is replaced by the quiz ID
		body        string
		wantStatus  int
		wantMessage string
		wantLogged  string // the detail that is logged but not sent
	}{
		{
			name:        "store error on create",
			questions:   []quiz.Question{},
			method:      http.MethodPost,
			target:      "/api/quizzes",
			wantStatus:  http.StatusInternalServerError,
			wantMessage: "internal server error",
			wantLogged:  "at least one question",
		},
		{
			name:        "broken quiz state",
			questions:   apiTestQuestions,
			corrupt:     true,
			method:      http.MethodGet,
			target:      "/api/quizzes/{id}",
			wantStatus:  http.StatusInternalServerError,
			wantMessage: "internal server error",
			wantLogged:  "out of range",
		},
		{
			name:        "malformed JSON body",
			questions:   apiTestQuestions,
			method:      http.MethodPost,
			target:      "/api/quizzes/{id}/answers",
			body:        `{"answer":`,
			wantStatus:  http.StatusBadRequest,
			wantMessage: "invalid request body",
			wantLogged:  "unexpected end of JSON input",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logged := captureLog(t)

			store := &MemoryStore{}
			handler := newTestAPIHandler(t, store, tt.questions)

			id := ""
			if strings.Contains(tt.target, "{id}") {
				id = createAPIQuiz(t, handler)
			}
			if tt.corrupt {
				session, ok := getSession(t, store, id)
				if !ok {
					t.Fatalf("quiz %s not in store", id)
				}
				session.Quiz.Status.CurrentQuestion = 99
			}

			response := apiRequest(handler, tt.method, strings.ReplaceAll(tt.target, "{id}", id), tt.body)
			if got := assertAPIError(t, response, tt.wantStatus); got != tt.wantMessage {
				t.Errorf("message = %q, want %q", got, tt.wantMessage)
			}
			if strings.Contains(response.Body.String(), tt.wantLogged) {
				t.Errorf("body %q reveals %q", response.Body, tt.wantLogged)
			}
			if !strings.Contains(logged.String(), tt.wantLogged) {
				t.Errorf("log %q does not contain %q", logged.String(), tt.wantLogged)
			}
			if id != "" && strings.Contains(logged.String(), id) {
				t.Errorf("log %q contains the quiz ID", logged.String())
			}
		})
	}
}

func apiRequest(handler http.Handler, method, target, body string) *httptest.ResponseRecorder {
	return apiRequestFrom(handler, method, target, body, "")
}

// apiRequestFrom is apiRequest with an explicit RemoteAddr: empty leaves the
// httptest default, and a value replaces it so tests can vary the source of
// a request. The per-client-address behaviour keys on this.
func apiRequestFrom(handler http.Handler, method, target, body, remoteAddr string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if remoteAddr != "" {
		request.RemoteAddr = remoteAddr
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func createAPIQuiz(t *testing.T, handler http.Handler) string {
	t.Helper()
	return createAPIQuizFrom(t, handler, "")
}

func createAPIQuizFrom(t *testing.T, handler http.Handler, remoteAddr string) string {
	t.Helper()
	response := apiRequestFrom(handler, http.MethodPost, "/api/quizzes", "", remoteAddr)
	if response.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want %d; body %s", response.Code, http.StatusCreated, response.Body)
	}
	return decodeState(t, response).Id
}

// submitAPIAnswers submits each answer in turn — the i-th for question i+1 —
// and fails unless all are accepted.
func submitAPIAnswers(t *testing.T, handler http.Handler, id string, answers []string) {
	t.Helper()
	for i, answer := range answers {
		body, err := json.Marshal(api.SubmitAnswerRequest{QuestionNumber: int32(i + 1), Answer: answer})
		if err != nil {
			t.Fatalf("encode answer %q: %v", answer, err)
		}
		response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", string(body))
		if response.Code != http.StatusOK {
			t.Fatalf("answer %q status = %d, want %d; body %s", answer, response.Code, http.StatusOK, response.Body)
		}
	}
}

// Test_APISubmitSameAnswerTwice pins that resending an accepted answer is
// refused with 409 and changes nothing: the quiz stays on the question after
// the one that was already answered, so a repeated send — because its first
// reply never reached the browser — cannot skip a question.
func Test_APISubmitSameAnswerTwice(t *testing.T) {
	handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
	id := createAPIQuiz(t, handler)

	first := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", `{"answer":"red","questionNumber":1}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first submission status = %d, want %d; body %s", first.Code, http.StatusOK, first.Body)
	}

	second := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", `{"answer":"red","questionNumber":1}`)
	assertAPIError(t, second, http.StatusConflict)

	// The quiz did not move: it is still on question 2 with the first answer's
	// result as its last one.
	assertState(t, getAPIQuiz(t, handler, id), wantState{phase: api.InProgress, number: 2, hasQuestion: true, last: wellDone})
}

// Test_APIConcurrentDuplicateAnswers races the same submission from many
// goroutines at once. Run with -race: the quiz mutex must let exactly one of
// them through — the rest see a question number that is no longer current and
// are refused with 409 without changing anything.
func Test_APIConcurrentDuplicateAnswers(t *testing.T) {
	const workers = 16

	handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
	id := createAPIQuiz(t, handler)

	statuses := make([]int, workers)
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			response := apiRequest(handler, http.MethodPost, "/api/quizzes/"+id+"/answers", `{"answer":"red","questionNumber":1}`)
			statuses[worker] = response.Code
		})
	}
	wg.Wait()

	accepted := 0
	for _, status := range statuses {
		switch status {
		case http.StatusOK:
			accepted++
		case http.StatusConflict:
		default:
			t.Errorf("duplicate submission status = %d, want 200 or 409", status)
		}
	}
	if accepted != 1 {
		t.Errorf("concurrent duplicate submissions: %d got 200, want exactly 1", accepted)
	}

	// Exactly one answer landed: the quiz is on question 2 with that result.
	assertState(t, getAPIQuiz(t, handler, id), wantState{phase: api.InProgress, number: 2, hasQuestion: true, last: wellDone})
}

func getAPIQuiz(t *testing.T, handler http.Handler, id string) api.QuizState {
	t.Helper()
	response := apiRequest(handler, http.MethodGet, "/api/quizzes/"+id, "")
	if response.Code != http.StatusOK {
		t.Fatalf("get status = %d, want %d; body %s", response.Code, http.StatusOK, response.Body)
	}
	return decodeState(t, response)
}

func decodeState(t *testing.T, response *httptest.ResponseRecorder) api.QuizState {
	t.Helper()
	var state api.QuizState
	if err := json.Unmarshal(response.Body.Bytes(), &state); err != nil {
		t.Fatalf("decode quiz state %q: %v", response.Body, err)
	}
	return state
}

func assertState(t *testing.T, got api.QuizState, want wantState) {
	t.Helper()
	if got.Phase != want.phase || got.QuestionNumber != want.number ||
		got.TotalQuestions != int32(len(apiTestQuestions)) {
		t.Errorf("state = phase %q, question %d of %d; want %q, %d of %d",
			got.Phase, got.QuestionNumber, got.TotalQuestions, want.phase, want.number, len(apiTestQuestions))
	}

	switch {
	case !want.hasQuestion && got.Question != nil:
		t.Errorf("question = %+v, want absent", got.Question)
	case want.hasQuestion && got.Question == nil:
		t.Errorf("question absent, want question %d", want.number)
	case want.hasQuestion:
		wantQuestion := apiTestQuestions[want.number-1]
		if got.Question.Prompt != wantQuestion.Prompt ||
			strings.Join(got.Question.Options, ",") != strings.Join(wantQuestion.Options, ",") {
			t.Errorf("question = %+v, want prompt %q, options %q",
				got.Question, wantQuestion.Prompt, wantQuestion.Options)
		}
	}

	switch {
	case want.last == nil && got.LastAnswer != nil:
		t.Errorf("lastAnswer = %+v, want absent", got.LastAnswer)
	case want.last != nil && (got.LastAnswer == nil || *got.LastAnswer != *want.last):
		t.Errorf("lastAnswer = %+v, want %+v", got.LastAnswer, *want.last)
	}
}

func assertJSONContentType(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
}

// assertAPIError checks for a JSON error body with a non-empty message and
// returns that message.
func assertAPIError(t *testing.T, response *httptest.ResponseRecorder, wantStatus int) string {
	t.Helper()
	if response.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body %s", response.Code, wantStatus, response.Body)
	}
	assertJSONContentType(t, response)
	var body api.ErrorBody
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", response.Body, err)
	}
	if body.Message == "" {
		t.Errorf("error body %q has no message", response.Body)
	}
	return body.Message
}

func newTestAPIHandler(t *testing.T, store *MemoryStore, questions []quiz.Question, opts ...APIOption) http.Handler {
	t.Helper()
	handler, err := NewAPIHandler(store, questions, opts...)
	if err != nil {
		t.Fatalf("NewAPIHandler: %v", err)
	}
	return handler
}

func Test_APICreateQuizWhenStoreIsFull(t *testing.T) {
	handler := newTestAPIHandler(t, &MemoryStore{MaxSessions: 1}, apiTestQuestions)
	first := createAPIQuiz(t, handler)

	response := apiRequest(handler, http.MethodPost, "/api/quizzes", "")
	assertAPIError(t, response, http.StatusServiceUnavailable)
	if response.Header().Get("Location") != "" {
		t.Errorf("Location = %q, want none", response.Header().Get("Location"))
	}

	// The quiz that was already open keeps working.
	assertState(t, getAPIQuiz(t, handler, first), initialState)
}

// Test_ToQuizStateRejectsOutOfRangeQuestion checks that a quiz with no questions, or a current question outside the
// spec, is reported as an error instead of a state, so the API can answer 500 and never indexes past the questions.
func Test_ToQuizStateRejectsOutOfRangeQuestion(t *testing.T) {
	tests := []struct {
		name      string
		questions []quiz.Question
		current   int
	}{
		{name: "no questions", questions: nil, current: 0},
		{name: "negative index", questions: apiTestQuestions, current: -1},
		{name: "index past the last question", questions: apiTestQuestions, current: len(apiTestQuestions)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := quiz.QuizSpec{Questions: tt.questions}
			status := quiz.QuizStatus{CurrentQuestion: tt.current}

			if _, err := toQuizState("id", spec, status); err == nil {
				t.Errorf("toQuizState with %d questions at index %d: error = nil, want an error", len(tt.questions), tt.current)
			}
		})
	}
}

// Test_APICreateQuizCapsOpenQuizzesPerAddress checks that one client address
// cannot hold more open quizzes than MaxPerAddress allows, even when the store
// as a whole has room: past the cap the create is rejected with 429 and a
// fixed message, while another address is unaffected.
func Test_APICreateQuizCapsOpenQuizzesPerAddress(t *testing.T) {
	const perAddress = 3

	store := &MemoryStore{MaxSessions: 50, MaxPerAddress: perAddress}
	handler := newTestAPIHandler(t, store, apiTestQuestions)

	for range perAddress {
		id := createAPIQuizFrom(t, handler, "192.0.2.1:54321")
		assertState(t, getAPIQuiz(t, handler, id), initialState)
	}

	// Past the cap from that address, even with store room left: 429, fixed
	// message, and no quiz ID leaking into it.
	response := apiRequestFrom(handler, http.MethodPost, "/api/quizzes", "", "192.0.2.1:54321")
	assertAPIError(t, response, http.StatusTooManyRequests)

	// A different address still gets a fresh quiz.
	id := createAPIQuizFrom(t, handler, "198.51.100.7:54321")
	if id == "" {
		t.Fatal("create from a different address returned no ID")
	}
}

// Test_APIFinishedQuizzesHoldSlotsAndOldestFinishedIsDropped pins the
// end-to-end rule for the per-address allowance: every quiz an address holds in
// the store counts against its allowance, finished or not, and a creation past
// the cap makes room by dropping the address's oldest finished quiz. A visitor
// who has finished everything can always start another one — but a restarted
// (unfinished) quiz is never dropped, so when nothing is droppable the create
// is refused with 429 instead.
func Test_APIFinishedQuizzesHoldSlotsAndOldestFinishedIsDropped(t *testing.T) {
	store := &MemoryStore{MaxPerAddress: 2}
	handler := newTestAPIHandler(t, store, apiTestQuestions)
	const addr = "198.51.100.7:54321"

	first := createAPIQuizFrom(t, handler, addr)
	second := createAPIQuizFrom(t, handler, addr)

	// Both slots are held by unfinished quizzes: the third creation from this
	// address is refused with a fixed message that does not hint at restarting.
	refused := apiRequestFrom(handler, http.MethodPost, "/api/quizzes", "", addr)
	message := assertAPIError(t, refused, http.StatusTooManyRequests)
	if strings.Contains(message, "restart") {
		t.Errorf("429 message suggests restarting frees a slot, which it does not: %q", message)
	}

	// Answer the first quiz through. It stays in the store and keeps counting
	// against the allowance, so it is still one of the quizzes being held.
	submitAPIAnswers(t, handler, first, []string{"red", "blue"})

	// Creating a third quiz has to make room, and the way it does that is by
	// dropping the oldest finished quiz — which is `first`.
	third := createAPIQuizFrom(t, handler, addr)
	if third == first || third == second {
		t.Fatal("create after finishing returned an existing quiz's ID")
	}

	// The dropped quiz is gone from the store: it gave up its slot.
	gone := apiRequest(handler, http.MethodGet, "/api/quizzes/"+first, "")
	assertAPIError(t, gone, http.StatusNotFound)
	if state := getAPIQuiz(t, handler, third); state.Phase != api.InProgress {
		t.Fatalf("new quiz phase = %q, want InProgress", state.Phase)
	}

	// Both held quizzes are now unfinished. A visitor who finishes one and then
	// restarts it has nothing droppable left for the next creation...
	submitAPIAnswers(t, handler, second, []string{"red", "blue"})
	restarted := apiRequest(handler, http.MethodPost, "/api/quizzes/"+second+"/restart", "")
	if restarted.Code != http.StatusOK {
		t.Fatalf("restart status = %d, want %d; body %s", restarted.Code, http.StatusOK, restarted.Body)
	}
	assertState(t, decodeState(t, restarted), initialState)

	refusedAgain := apiRequestFrom(handler, http.MethodPost, "/api/quizzes", "", addr)
	assertAPIError(t, refusedAgain, http.StatusTooManyRequests)

	// ...but finishing a quiz again makes one droppable, so the visitor can
	// always start another — this time `third` is the oldest finished one.
	submitAPIAnswers(t, handler, third, []string{"red", "blue"})
	fourth := createAPIQuizFrom(t, handler, addr)
	if fourth == first || fourth == second || fourth == third {
		t.Fatal("create after finishing returned an existing quiz's ID")
	}
	goneAgain := apiRequest(handler, http.MethodGet, "/api/quizzes/"+third, "")
	assertAPIError(t, goneAgain, http.StatusNotFound)

	// The store's total cap still holds even though finished quizzes are around:
	// a finished session occupies a store slot until it is dropped or expires.
	totalStore := &MemoryStore{MaxPerAddress: -1, MaxSessions: 2}
	totalHandler := newTestAPIHandler(t, totalStore, apiTestQuestions)
	a := createAPIQuiz(t, totalHandler)
	b := createAPIQuiz(t, totalHandler)
	if b == "" {
		t.Fatal("second create returned no ID; the store should have held two quizzes")
	}
	submitAPIAnswers(t, totalHandler, a, []string{"red", "blue"})
	full := apiRequestFrom(totalHandler, http.MethodPost, "/api/quizzes", "", "")
	assertAPIError(t, full, http.StatusServiceUnavailable)
}

// Test_APIIPv6FortyEightCapAppliesBehindTrustedProxy pins that the /48 cap keys on
// clientAddressGroup's prefix form: fifty visitors rotating inside one /48 behind a
// trusted proxy fill its allowance; plain IPv4 traffic never touches it.
func Test_APIIPv6FortyEightCapAppliesBehindTrustedProxy(t *testing.T) {
	logged := captureLog(t)
	handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions,
		WithTrustedProxies([]string{"198.51.100.1"}))

	createBehind := func(xff string) int {
		request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
		request.Header.Set("X-Forwarded-For", xff)
		request.RemoteAddr = "198.51.100.1:1234"
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}

	for i := range 50 {
		if code := createBehind(fmt.Sprintf("2001:db8:0:%d::1", i)); code != http.StatusCreated {
			t.Fatalf("visitor %d in the subnet: status = %d, want %d", i, code, http.StatusCreated)
		}
	}

	if code := createBehind("2001:db8:0:50::1"); code != http.StatusTooManyRequests {
		t.Fatalf("51st visitor in the subnet: status = %d, want %d", code, http.StatusTooManyRequests)
	}

	createAPIQuizFrom(t, handler, "203.0.113.7:1234")

	if strings.Contains(logged.String(), "2001:db8") {
		t.Error("logs must not hold a client's address or network")
	}
}
