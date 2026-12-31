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
	defaultListenAddr = ":8083"

	// defaultMaxConnections stays above the largest planned load test (2000
	// users, one connection each) with headroom. Hosts with a low ulimit -n
	// should lower this flag or raise their limit instead.
	defaultMaxConnections = 4096
)

func main() {
	createRate := flag.Float64("create-rate-limit", 5, "allowed quiz creations per second per client address; zero or less disables limiting")
	trustedProxies := flag.String("trusted-proxy", "", "comma-separated IPs or CIDRs of reverse proxies whose X-Forwarded-For header is honored; empty trusts none. Connections from a trusted proxy stand in for many clients and are exempt from the per-address connection limit.")
	questionsPath := flag.String("questions", "", "path to a YAML questions file; empty uses the questions embedded in the binary")
	maxSessions := flag.Int("max-sessions", web.DefaultMaxSessions, "how many open quizzes the store holds at once; zero or less uses the default")
	maxQuizzesPerAddress := flag.Int("max-quizzes-per-address", web.DefaultMaxQuizzesPerAddress, "how many quizzes one client address may keep in the store at once, finished or not; a creation past the cap drops the address's expired quizzes first and then its oldest finished one to make room. Raise it where many visitors share an address. Zero or less removes the cap.")
	maxQuizzesPerIPv6_48 := flag.Int("max-quizzes-per-ipv6-48", web.DefaultMaxQuizzesPerIPv6_48, "how many quizzes one IPv6 /48 subnet may keep in the store at once, finished or not; a single allocation spans thousands of /64s, so rotating addresses inside it must not fill the store. Creating past the cap drops that subnet's expired quizzes first, then the visitor's own oldest finished one, and otherwise refuses with 429, never touching another subnet's live quiz. Raise it where many visitors share one allocation. Zero or less removes the cap.")
	maxConnections := flag.Int("max-connections", defaultMaxConnections, "cap on simultaneously open connections; excess clients wait for a free slot instead of exhausting file descriptors. Zero or less removes the cap.")
	maxConnectionsPerAddress := flag.Int("max-connections-per-address", web.DefaultMaxConnectionsPerAddress, "cap on connections one client address may hold open at once; raise it where many visitors share one source address (NAT, offices). Zero or less removes the per-address cap.")
	listenAddr := flag.String("addr", defaultListenAddr, "address to listen on, a host:port pair such as :8083 or 127.0.0.1:9090")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	limiter, err := web.NewCreateRateLimiter(*createRate, strings.Split(*trustedProxies, ","))
	if err != nil {
		slog.Error("could not create rate limiter", "err", err)
		os.Exit(1)
	}

	if err := run(ctx, *listenAddr, limiter, *questionsPath, *maxSessions, *maxQuizzesPerAddress, *maxQuizzesPerIPv6_48, *trustedProxies, *maxConnections, *maxConnectionsPerAddress); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

// run serves the quiz on addr until ctx is cancelled, limiting quiz creation
// per client address with limiter. Questions come from questionsPath when it
// is set, and from the binary otherwise. The store holds at most maxSessions
// sessions in total and at most maxQuizzesPerAddress quizzes — finished or not —
// per client address, dropping an address's expired quizzes and then its oldest
// finished one to make room when it asks for more; a non-positive value removes
// either cap. The listener holds
// at most maxConnections connections in total and at most
// maxConnectionsPerAddress from any one address, with connections arriving
// from trustedProxies exempt from the per-address half.
func run(ctx context.Context, addr string, limiter *web.CreateRateLimiter, questionsPath string, maxSessions int, maxQuizzesPerAddress int, maxQuizzesPerIPv6_48 int, trustedProxies string, maxConnections int, maxConnectionsPerAddress int) error {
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
	if maxQuizzesPerIPv6_48 <= 0 {
		// A negative value is the store's "unlimited" setting; flag semantics
		// say zero or less removes the cap.
		store.MaxPerIPv6_48 = -1
	} else {
		store.MaxPerIPv6_48 = maxQuizzesPerIPv6_48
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

	// Accept blocks while a cap is reached, so excess clients wait in the kernel
	// backlog instead of consuming file descriptors. The per-address half keys
	// connections by source address rather than socket, so one visitor cannot
	// hold a large share of the pool with many ports either; connections from
	// trustedProxies stand in for many clients and are bounded by the global cap
	// alone. Zero or less removes each cap.
	listener, err := web.LimitConnectionsPerAddress(ln, maxConnections, maxConnectionsPerAddress,
		strings.Split(trustedProxies, ","))
	if err != nil {
		// Don't leave the descriptor open just because wrapping it failed; a
		// failure to close is not interesting next to the real error.
		_ = ln.Close()
		return fmt.Errorf("limit connections: %w", err)
	}
	slog.Info("capped open connections", "global", maxConnections, "per-address", maxConnectionsPerAddress)

	go store.RunCleanup(ctx)

	return web.Serve(ctx, listener, handler)
}

// sourceName describes where the questions came from, for the startup log.
func sourceName(questionsPath string) string {
	if questionsPath == "" {
		return "embedded"
	}

	return questionsPath
}
