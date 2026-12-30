// Command quiz-load drives a running quiz server with many concurrent users.
// Each user starts one quiz, then repeats answering every question and
// restarting until the test duration elapses. Pauses between requests are kept
// small so each cycle stays under ten seconds, which keeps the store's
// capacity in play instead of turning the test into a queue of 503s.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"quiz.com/internal/api"
)

const (
	// maxErrorSamples is how many distinct failure messages the report shows.
	maxErrorSamples = 10

	// pauseMin and pauseMax bound the random wait between requests inside a
	// cycle. With a handful of questions these pauses keep every cycle well
	// under ten seconds without hammering the server request for request.
	pauseMin = 20 * time.Millisecond
	pauseMax = 150 * time.Millisecond

	// requestTimeout bounds one API call so a hung server surfaces as an
	// error instead of stalling a worker forever.
	requestTimeout = 15 * time.Second
)

// loadConfig describes one run of the test.
type loadConfig struct {
	BaseURL  string        // server root, e.g. http://localhost:8083
	Users    int           // number of concurrent users
	Duration time.Duration // how long the test runs
}

// loadReport is the summary printed at the end of a run.
type loadReport struct {
	Requests     int
	StatusCounts map[string]int // "op:status", e.g. "create:201"
	ErrorCount   int
	ErrorSamples []string
	Cycles       int
	LatencyP50   time.Duration
	LatencyP95   time.Duration
	LatencyP99   time.Duration
	MaxLatency   time.Duration
	Failed       bool // true when any error or unexpected status occurred
}

// stats collects results from every worker without locking each request on a
// shared path beyond this one mutex.
type stats struct {
	mu           sync.Mutex
	statusCounts map[string]int
	latencies    []time.Duration
	errors       []string
	errorCount   int
	cycles       int
}

func (s *stats) recordRequest(op string, status int, latency time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.statusCounts == nil {
		s.statusCounts = make(map[string]int)
	}
	s.statusCounts[op+":"+fmt.Sprint(status)]++
	s.latencies = append(s.latencies, latency)
}

// recordError counts a failure and keeps a sample of its message.
func (s *stats) recordError(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.errorCount++
	if len(s.errors) < maxErrorSamples {
		s.errors = append(s.errors, message)
	}
}

func (s *stats) recordCycle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cycles++
}

// report folds the collected stats into a summary. Any error makes the run
// failed so callers can exit non-zero; so does completing no requests at all:
// a run that never reached the server — wrong address, hung process, or
// everything cancelled before a response landed — measured nothing, and a PASS
// there would hide exactly the failure worth seeing.
func (s *stats) report() loadReport {
	s.mu.Lock()
	defer s.mu.Unlock()

	latencies := append([]time.Duration(nil), s.latencies...)
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })

	return loadReport{
		Requests:     len(latencies),
		StatusCounts: s.statusCounts,
		ErrorCount:   s.errorCount,
		ErrorSamples: append([]string(nil), s.errors...),
		Cycles:       s.cycles,
		LatencyP50:   percentile(latencies, 0.50),
		LatencyP95:   percentile(latencies, 0.95),
		LatencyP99:   percentile(latencies, 0.99),
		MaxLatency:   lastOrZero(latencies),
		Failed:       s.errorCount > 0 || len(latencies) == 0,
	}
}

// percentile returns the value at rank p of a sorted slice, rounded up to the
// next whole sample (nearest-rank method).
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}

	rank := int(math.Ceil(p * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}

	return sorted[rank-1]
}

func lastOrZero(sorted []time.Duration) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[len(sorted)-1]
}

// say writes formatted text to w and ignores the error: the report is for
// humans watching a run, and losing a line of it does not change its verdict.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// printReport writes the human-readable summary and returns whether the run
// passed every check.
func printReport(w io.Writer, users int, duration time.Duration, report loadReport) bool {
	say(w, "users: %d, duration: %s\n", users, duration)
	say(w, "requests: %d, cycles completed: %d\n", report.Requests, report.Cycles)

	if len(report.StatusCounts) > 0 {
		say(w, "status counts:\n")
		keys := make([]string, 0, len(report.StatusCounts))
		for key := range report.StatusCounts {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			say(w, "  %-14s %d\n", key, report.StatusCounts[key])
		}
	}

	say(w, "errors: %d\n", report.ErrorCount)
	for _, sample := range report.ErrorSamples {
		say(w, "  sample: %s\n", sample)
	}

	if report.Requests == 0 {
		say(w, "note: no request completed; the run measured nothing\n")
	}

	say(w, "latency p50/p95/p99/max: %s / %s / %s / %s\n",
		report.LatencyP50, report.LatencyP95, report.LatencyP99, report.MaxLatency)

	if report.Failed {
		say(w, "RESULT: FAIL\n")
		return false
	}
	say(w, "RESULT: PASS\n")
	return true
}

// apiClient is the thin HTTP layer every worker uses. It validates responses
// against the state each transition should produce and records everything in
// the shared stats.
type apiClient struct {
	baseURL string
	client  *http.Client
	stats   *stats
}

// newAPIClient builds the one client every worker shares. Its idle pool is at
// least as large as the user count: each worker holds a connection while it
// works and gives it back between requests, so a long run reuses a handful of
// sockets instead of handshaking anew on nearly every request. The default
// transport's per-host idle limit is far below what a large run needs, and
// connections that exceed it are closed rather than kept for reuse.
func newAPIClient(baseURL string, users int, shared *stats) *apiClient {
	transport := &http.Transport{
		MaxIdleConns:        users,
		MaxIdleConnsPerHost: users,
		ForceAttemptHTTP2:   true,
	}

	return &apiClient{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		client:  &http.Client{Timeout: requestTimeout, Transport: transport},
		stats:   shared,
	}
}

// call performs one request, decodes the quiz state it returns, and checks the
// response against what the caller expected. It returns the decoded state or
// an error describing why the call failed; either way the outcome is recorded.
func (c *apiClient) call(ctx context.Context, op, method, path string, body any, check func(api.QuizState) error) (api.QuizState, error) {
	url := c.baseURL + path

	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return api.QuizState{}, err
		}
		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return api.QuizState{}, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	start := time.Now()

	response, err := c.client.Do(request)
	latency := time.Since(start)

	if err != nil {
		// A request cut short by the test ending is not a server failure.
		if ctx.Err() != nil {
			return api.QuizState{}, ctx.Err()
		}

		c.stats.recordError(op + " request failed: " + err.Error())
		return api.QuizState{}, fmt.Errorf("%s request: %w", op, err)
	}
	defer func() { _ = response.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		// The context also bounds reading the body: a deadline that hits after
		// the headers arrive surfaces here. A request cut short by the test
		// ending is not a server failure.
		if ctx.Err() != nil {
			return api.QuizState{}, ctx.Err()
		}

		c.stats.recordError(op + " failed reading body")
		return api.QuizState{}, fmt.Errorf("%s read body: %w", op, err)
	}

	var state api.QuizState
	if len(data) > 0 {
		if err := json.Unmarshal(data, &state); err != nil {
			c.stats.recordError(fmt.Sprintf("%s returned invalid JSON (%d)", op, response.StatusCode))
			return api.QuizState{}, fmt.Errorf("%s decode: %w", op, err)
		}
	}

	c.stats.recordRequest(op, response.StatusCode, latency)

	if err := check(state); err != nil {
		c.stats.recordError(fmt.Sprintf("%s returned %d but state was wrong: %v", op, response.StatusCode, err))
		return api.QuizState{}, fmt.Errorf("%s state: %w", op, err)
	}

	return state, nil
}

// create starts a fresh quiz and checks that it begins at question one.
func (c *apiClient) create(ctx context.Context) (api.QuizState, error) {
	return c.call(ctx, "create", http.MethodPost, "/api/quizzes", nil, func(state api.QuizState) error {
		if state.Id == "" {
			return errors.New("empty quiz id")
		}
		if state.Phase != api.InProgress {
			return fmt.Errorf("phase %q, want InProgress", state.Phase)
		}
		if state.QuestionNumber != 1 {
			return fmt.Errorf("question number %d, want 1", state.QuestionNumber)
		}
		if state.Question == nil || len(state.Question.Options) == 0 {
			return errors.New("first question missing")
		}
		return nil
	})
}

// answer submits one answer for the question `number` names and checks the
// quiz advanced by exactly one step, or finished when the last question was
// answered. Sending the number of the question being answered is what lets the
// server refuse a submission that raced ahead or repeated, with 409.
func (c *apiClient) answer(ctx context.Context, id string, number int32, answer string) (api.QuizState, error) {
	return c.call(ctx, "answer", http.MethodPost, "/api/quizzes/"+id+"/answers",
		api.SubmitAnswerRequest{QuestionNumber: number, Answer: answer},
		func(state api.QuizState) error {
			if state.Id != id {
				return errors.New("quiz id changed")
			}
			if state.Phase == api.Done {
				if state.QuestionNumber != state.TotalQuestions {
					return fmt.Errorf("done at question %d of %d", state.QuestionNumber, state.TotalQuestions)
				}
				if state.Question != nil {
					return errors.New("question still present after Done")
				}
				return nil
			}
			if state.Phase != api.InProgress {
				return fmt.Errorf("phase %q", state.Phase)
			}
			if state.QuestionNumber != number+1 {
				return fmt.Errorf("question number %d, want %d", state.QuestionNumber, number+1)
			}
			if state.Question == nil || len(state.Question.Options) == 0 {
				return errors.New("next question missing")
			}
			return nil
		})
}

// restart starts the quiz over and checks that every field is back to its
// initial shape.
func (c *apiClient) restart(ctx context.Context, id string) (api.QuizState, error) {
	return c.call(ctx, "restart", http.MethodPost, "/api/quizzes/"+id+"/restart", nil, func(state api.QuizState) error {
		if state.Id != id {
			return errors.New("quiz id changed")
		}
		if state.Phase != api.InProgress {
			return fmt.Errorf("phase %q, want InProgress", state.Phase)
		}
		if state.QuestionNumber != 1 {
			return fmt.Errorf("question number %d, want 1", state.QuestionNumber)
		}
		if state.LastAnswer != nil {
			return errors.New("last answer still present after restart")
		}
		if state.Question == nil || len(state.Question.Options) == 0 {
			return errors.New("first question missing")
		}
		return nil
	})
}

// runUser behaves like one visitor: start a quiz, then keep answering every
// question and restarting it until the context is done. A user that hits an
// error stops early; the run as a whole still finishes and reports the failure.
func (c *apiClient) runUser(ctx context.Context) {
	state, err := c.create(ctx)
	if err != nil {
		return
	}

	for ctx.Err() == nil {
		current := state.QuestionNumber
		for state.Phase == api.InProgress && ctx.Err() == nil {
			// Pick an option at random so every request looks like real play.
			options := state.Question.Options
			answer := options[rand.IntN(len(options))]

			if err := pause(ctx); err != nil {
				return
			}

			state, err = c.answer(ctx, state.Id, current, answer)
			if err != nil {
				return
			}
			current = state.QuestionNumber
		}
		if ctx.Err() != nil {
			return
		}

		c.stats.recordCycle()

		state, err = c.restart(ctx, state.Id)
		if err != nil {
			return
		}
	}
}

// pause waits a random short stretch so cycles do not look like a tight loop.
func pause(ctx context.Context) error {
	delay := pauseMin + time.Duration(rand.Int64N(int64(pauseMax-pauseMin)))

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// runLoad starts one worker per user and waits for the duration to pass. It
// returns the collected report; a non-nil error means the harness itself broke,
// not that the server misbehaved (server problems land in the report).
func runLoad(ctx context.Context, cfg loadConfig) (loadReport, error) {
	if cfg.Users <= 0 {
		return loadReport{}, errors.New("users must be positive")
	}
	if cfg.Duration <= 0 {
		return loadReport{}, errors.New("duration must be positive")
	}

	shared := &stats{}
	client := newAPIClient(cfg.BaseURL, cfg.Users, shared)

	var wg sync.WaitGroup
	for range cfg.Users {
		wg.Go(func() { client.runUser(ctx) })
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		wg.Wait()
	}()

	select {
	case <-done:
	case <-ctx.Done():
		// Duration elapsed or was cancelled; workers notice via ctx and exit.
		<-done
	}

	return shared.report(), nil
}

func main() {
	baseURL := flag.String("url", "http://localhost:8083", "base URL of the quiz server")
	users := flag.Int("users", 1000, "number of concurrent users")
	duration := flag.Duration("duration", 2*time.Minute, "how long the test runs")
	flag.Parse()

	cfg := loadConfig{BaseURL: *baseURL, Users: *users, Duration: *duration}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Duration)
	defer cancel()

	report, err := runLoad(ctx, cfg)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "quiz-load:", err)
		os.Exit(1)
	}

	if !printReport(os.Stdout, cfg.Users, cfg.Duration, report) {
		os.Exit(1)
	}
}
