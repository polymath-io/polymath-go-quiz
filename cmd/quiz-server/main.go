package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"quiz.com/internal/quiz"
	"quiz.com/internal/web"
)

const (
	listenAddr = ":8083"

	// defaultMaxConnections stays above the largest planned load test (2000
	// users, one connection each) with headroom. Hosts with a low ulimit -n
	// should lower this flag or raise their limit instead.
	defaultMaxConnections = 4096
)

func main() {
	createRate := flag.Float64("create-rate-limit", 5, "allowed quiz creations per second per client address; zero or less disables limiting")
	trustedProxies := flag.String("trusted-proxy", "", "comma-separated IPs or CIDRs of reverse proxies whose X-Forwarded-For header is honored; empty trusts none")
	questionsPath := flag.String("questions", "", "path to a YAML questions file; empty uses the questions embedded in the binary")
	maxSessions := flag.Int("max-sessions", web.DefaultMaxSessions, "how many open quizzes the store holds at once; zero or less uses the default")
	maxQuizzesPerAddress := flag.Int("max-quizzes-per-address", web.DefaultMaxQuizzesPerAddress, "how many open quizzes one client address may hold at once; raise it where many visitors share an address. Zero or less removes the cap.")
	maxConnections := flag.Int("max-connections", defaultMaxConnections, "cap on simultaneously open connections; excess clients wait for a free slot instead of exhausting file descriptors. Zero or less removes the cap.")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	limiter, err := web.NewCreateRateLimiter(*createRate, strings.Split(*trustedProxies, ","))
	if err != nil {
		slog.Error("could not create rate limiter", "err", err)
		os.Exit(1)
	}

	if err := run(ctx, listenAddr, limiter, *questionsPath, *maxSessions, *maxQuizzesPerAddress, *trustedProxies, *maxConnections); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

// run serves the quiz on addr until ctx is cancelled, limiting quiz creation
// per client address with limiter. Questions come from questionsPath when it
// is set, and from the binary otherwise. The store holds at most maxSessions
// open quizzes in total and at most maxQuizzesPerAddress open quizzes per
// client address; a non-positive value removes either cap.
func run(ctx context.Context, addr string, limiter *web.CreateRateLimiter, questionsPath string, maxSessions int, maxQuizzesPerAddress int, trustedProxies string, maxConnections int) error {
	var questions []quiz.Question

	var err error
	if questionsPath == "" {
		questions, err = quiz.DefaultQuestions()
	} else {
		questions, err = quiz.LoadQuestionsFile(questionsPath)
	}
	if err != nil {
		return err
	}

	slog.Info("loaded quiz questions", "count", len(questions), "source", sourceName(questionsPath))

	var store web.QuizStore
	store.MaxSessions = maxSessions
	if maxQuizzesPerAddress <= 0 {
		// A negative value is the store's "unlimited" setting; flag semantics
		// say zero or less removes the cap.
		store.MaxPerAddress = -1
	} else {
		store.MaxPerAddress = maxQuizzesPerAddress
	}

	handler, err := web.NewHandler(&store, questions,
		web.WithCreateRateLimit(limiter),
		web.WithTrustedProxies(strings.Split(trustedProxies, ",")))
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if maxConnections > 0 {
		ln = web.LimitConnections(ln, maxConnections)
		slog.Info("capped open connections", "max", maxConnections)
	}

	go store.RunCleanup(ctx)

	return web.Serve(ctx, ln, handler)
}

// sourceName describes where the questions came from, for the startup log.
func sourceName(questionsPath string) string {
	if questionsPath == "" {
		return "embedded"
	}

	return questionsPath
}
