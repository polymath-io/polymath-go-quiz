package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"quiz.com/internal/api"
	"quiz.com/internal/quiz"
)

// apiBaseURL is the prefix the JSON API is served under, matching the spec's
// server URL.
const apiBaseURL = "/api"

// APIServer implements the generated strict-server interface on top of the
// session store.
type APIServer struct {
	store     QuizStore
	questions []quiz.Question
}

var _ api.StrictServerInterface = (*APIServer)(nil)

// APIOption customizes the JSON API handler. Options are applied in order;
// an option given twice wins.
type APIOption func(*apiHandlerOptions)

type apiHandlerOptions struct {
	createRateLimit     *CreateRateLimiter
	trustedProxyEntries []string
}

// WithCreateRateLimit limits how quickly one client address may create
// quizzes. A nil limiter, or one with a rate of zero or less, leaves creation
// unlimited.
func WithCreateRateLimit(limiter *CreateRateLimiter) APIOption {
	return func(opts *apiHandlerOptions) { opts.createRateLimit = limiter }
}

// WithTrustedProxies tells the handler which reverse proxies' X-Forwarded-For
// header may be believed, in the same form as the server's -trusted-proxy
// flag: comma-separated IPs or CIDRs, blanks ignored. It is what lets the
// per-address quiz allowance follow real visitors behind a proxy instead of
// collapsing on the proxy's own address. NewAPIHandler returns an error for an
// entry that is neither a CIDR nor a bare address.
func WithTrustedProxies(trustedProxyEntries []string) APIOption {
	return func(opts *apiHandlerOptions) { opts.trustedProxyEntries = trustedProxyEntries }
}

// NewAPIHandler returns the JSON API, with routes under /api. Each request is
// checked against the OpenAPI spec before it reaches a handler. The error is
// only non-nil if the embedded spec cannot be loaded.
func NewAPIHandler(store QuizStore, questions []quiz.Question, opts ...APIOption) (http.Handler, error) {
	handlerOptions := apiHandlerOptions{}
	for _, opt := range opts {
		opt(&handlerOptions)
	}

	validate, err := newAPIValidator()
	if err != nil {
		return nil, err
	}

	// One deep copy of the questions is made here, once per handler, and every
	// quiz this server creates reads it instead of copying it again. The caller
	// may mutate its own slice afterwards without affecting any quiz.
	questions = quiz.Clone(questions)

	server := &APIServer{store: store, questions: questions}
	strict := api.NewStrictHandlerWithOptions(server, nil, api.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  apiRequestError,
		ResponseErrorHandlerFunc: apiInternalError,
	})

	routes := api.HandlerWithOptions(strict, api.StdHTTPServerOptions{
		BaseURL:          apiBaseURL,
		ErrorHandlerFunc: apiRequestError,
	})

	trusted, err := parseTrustedProxyEntries(handlerOptions.trustedProxyEntries)
	if err != nil {
		return nil, fmt.Errorf("parse trusted proxies: %w", err)
	}

	handler := validate(routes)
	if handlerOptions.createRateLimit != nil {
		// The limiter runs first so that a flood cannot reach the validator.
		handler = handlerOptions.createRateLimit.Middleware(handler)
	}

	// Always on, so the store can hold each client address to its allowance of
	// open quizzes no matter how the rate limiter is configured. It resolves
	// the caller's address once per request and parks it in the context.
	handler = withClientAddress(handler, trusted)

	// Outermost, so every response carries these headers, including 429s and
	// 503s written before any handler runs. Quiz state must never be cached
	// by intermediaries, and JSON must not be sniffed as another type.
	handler = withSecurityHeaders(handler)

	return handler, nil
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// The generated defaults write err.Error() as plain text, which can reveal
// internal details. These handlers send JSON with fixed messages and only log
// the error. They log r.Pattern rather than the path, so the quiz ID, which
// works as a bearer key, stays out of the log.

// apiRequestError handles a request the generated code could not bind, such
// as a malformed path parameter or JSON body.
func apiRequestError(w http.ResponseWriter, r *http.Request, err error) {
	// The error may carry connection details with both ends' addresses, so log
	// it redacted the same way every other client-address-bearing message is.
	slog.Info("api: bad request", "route", r.Pattern, "err", redactAddresses(err.Error()))
	writeAPIError(w, http.StatusBadRequest, "invalid request")
}

// apiInternalError handles an error returned by an APIServer method or while
// writing its response.
func apiInternalError(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("api: internal error", "route", r.Pattern, "err", redactAddresses(err.Error()))
	writeAPIError(w, http.StatusInternalServerError, "internal server error")
}

func writeAPIError(w http.ResponseWriter, status int, message string) {
	body, err := json.Marshal(api.ErrorBody{Message: message})
	if err != nil {
		http.Error(w, http.StatusText(status), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		// A failed write usually means the client went away mid-response; keep the
		// reason but drop the addresses of either end from the log.
		slog.Warn("api: could not write error response", "err", redactAddresses(err.Error()))
	}
}

func apiQuizURL(id string) string {
	return apiBaseURL + "/quizzes/" + id
}

func (s *APIServer) CreateQuiz(ctx context.Context, request api.CreateQuizRequestObject) (api.CreateQuizResponseObject, error) {
	session, err := s.store.NewSession(ctx, s.questions, clientAddressFromContext(ctx))
	if errors.Is(err, ErrTooManyQuizzesPerAddress) || errors.Is(err, ErrTooManyQuizzesPerIPv6_48) {
		return api.CreateQuiz429JSONResponse{Message: "too many open quizzes; finish them or let them expire"}, nil
	}
	if errors.Is(err, ErrTooManySessions) {
		return api.CreateQuiz503JSONResponse{Message: "too many open quizzes, try again later"}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("create quiz: %w", err)
	}

	spec, status := session.Quiz.Snapshot()
	state, err := toQuizState(session.ID, spec, status)
	if err != nil {
		return nil, err
	}

	return api.CreateQuiz201JSONResponse{
		Body:    state,
		Headers: api.CreateQuiz201ResponseHeaders{Location: apiQuizURL(session.ID)},
	}, nil
}

func (s *APIServer) GetQuiz(ctx context.Context, request api.GetQuizRequestObject) (api.GetQuizResponseObject, error) {
	// Missing and expired answer the same 404 they always did; any other error
	// (an unreachable store, say) falls through to the generated error path's 500.
	session, err := s.store.Get(ctx, string(request.QuizId))
	if errors.Is(err, ErrSessionNotFound) {
		return api.GetQuiz404JSONResponse(notFoundBody), nil
	}
	if err != nil {
		return nil, fmt.Errorf("get quiz: %w", err)
	}

	spec, status := session.Quiz.Snapshot()
	state, err := toQuizState(session.ID, spec, status)
	if err != nil {
		return nil, err
	}

	return api.GetQuiz200JSONResponse(state), nil
}

func (s *APIServer) SubmitAnswer(ctx context.Context, request api.SubmitAnswerRequestObject) (api.SubmitAnswerResponseObject, error) {
	// Missing and expired answer the same 404 they always did; any other error
	// falls through to the generated error path's 500.
	session, err := s.store.Get(ctx, string(request.QuizId))
	if errors.Is(err, ErrSessionNotFound) {
		return api.SubmitAnswer404JSONResponse(notFoundBody), nil
	}
	if err != nil {
		return nil, fmt.Errorf("get quiz: %w", err)
	}
	if request.Body == nil {
		return api.SubmitAnswer400JSONResponse{Message: "request body is required"}, nil
	}

	outcome := session.Quiz.SubmitAnswer(int(request.Body.QuestionNumber), request.Body.Answer)
	switch outcome.Result {
	case quiz.SubmitAccepted:
		// The answer changed the stored quiz; hand the new state back to the store
		// before answering, or readers that do not share this process would keep
		// seeing the question the visitor just answered. Finishing needs no further
		// bookkeeping: the finished quiz stays in the store and keeps counting
		// against its address's allowance until a later creation drops it.
		if err := s.store.Save(ctx, session); err != nil {
			return nil, fmt.Errorf("save quiz: %w", err)
		}

		state, err := toQuizState(session.ID, outcome.Spec, outcome.Status)
		if err != nil {
			return nil, err
		}
		return api.SubmitAnswer200JSONResponse(state), nil
	case quiz.SubmitInvalidOption:
		return api.SubmitAnswer400JSONResponse{Message: "answer must be one of the current question's options"}, nil
	case quiz.SubmitDone:
		return api.SubmitAnswer409JSONResponse{Message: "quiz is already done; restart it to play again"}, nil
	case quiz.SubmitStaleQuestion:
		// The answer named a question the quiz has moved past (or not yet
		// reached), so it was refused without changing anything.
		return api.SubmitAnswer409JSONResponse{Message: "that answer is not for the current question; reload the quiz"}, nil
	case quiz.SubmitNoQuestion:
		return nil, fmt.Errorf("submit answer: no current question at index %d", outcome.Status.CurrentQuestion)
	default:
		return nil, fmt.Errorf("submit answer: unexpected result %d", outcome.Result)
	}
}

func (s *APIServer) RestartQuiz(ctx context.Context, request api.RestartQuizRequestObject) (api.RestartQuizResponseObject, error) {
	// Missing and expired answer the same 404 they always did; any other error
	// falls through to the generated error path's 500.
	session, err := s.store.Get(ctx, string(request.QuizId))
	if errors.Is(err, ErrSessionNotFound) {
		return api.RestartQuiz404JSONResponse(notFoundBody), nil
	}
	if err != nil {
		return nil, fmt.Errorf("get quiz: %w", err)
	}

	// Restarting resets no allowance: the quiz stays stored, counts against its
	// address's allowance like any other, and an unfinished quiz — a restarted one
	// included — is never dropped to make room for a new one. The reset did change
	// the stored quiz, so the store gets it back before the answer goes out.
	spec, status := session.Quiz.Restart()
	if err := s.store.Save(ctx, session); err != nil {
		return nil, fmt.Errorf("save quiz: %w", err)
	}

	state, err := toQuizState(session.ID, spec, status)
	if err != nil {
		return nil, err
	}

	return api.RestartQuiz200JSONResponse(state), nil
}

var notFoundBody = api.ErrorBody{Message: "quiz not found"}

// toQuizState converts a quiz snapshot to its API form. The correct answer is
// never copied out.
func toQuizState(id string, spec quiz.QuizSpec, status quiz.QuizStatus) (api.QuizState, error) {
	total := len(spec.Questions)
	if status.CurrentQuestion < 0 || status.CurrentQuestion >= total {
		return api.QuizState{}, fmt.Errorf("quiz state: question index %d out of range [0, %d)", status.CurrentQuestion, total)
	}

	state := api.QuizState{
		Id:             id,
		Phase:          api.InProgress,
		QuestionNumber: int32(status.CurrentQuestion + 1),
		TotalQuestions: int32(total),
	}

	if status.Phase == quiz.QuizPhaseDone {
		state.Phase = api.Done
	} else {
		question := spec.Questions[status.CurrentQuestion]
		state.Question = &api.Question{
			Prompt:  question.Prompt,
			Options: append([]string(nil), question.Options...),
		}
	}

	if status.LastAnswer != nil {
		state.LastAnswer = &api.LastAnswer{
			Correct: status.LastAnswer.Correct,
			Message: status.LastAnswer.Message,
		}
	}

	return state, nil
}
