package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"quiz.com/internal/quiz"
	"quiz.com/internal/web"
)

func main() {
	cfg, err := parseConfig(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		slog.Error("could not parse server settings", "err", err)
		os.Exit(2)
	}

	applyLogFormat(cfg.logFormat, os.Stderr)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Unregister the signal handlers as soon as the first signal cancels ctx;
	// a second Ctrl-C then falls through to the default disposition and ends
	// the process at once instead of being swallowed while shutdown waits.
	context.AfterFunc(ctx, stop)

	limiter, err := web.NewCreateRateLimiter(cfg.createRateLimit, strings.Split(cfg.trustedProxies, ","))
	if err != nil {
		slog.Error("could not create rate limiter", "err", err)
		os.Exit(1)
	}

	if err := run(ctx, cfg, limiter); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

// run serves the quiz until ctx is cancelled, limiting quiz creation per client
// address with limiter. Questions come from cfg.questions when it is set, and
// from the binary otherwise. The store holds at most cfg.maxSessions sessions
// in total and at most cfg.maxQuizzesPerAddress quizzes — finished or not — per
// client address, dropping an address's expired quizzes and then its oldest
// finished one to make room when it asks for more; a non-positive value removes
// either cap. The listener holds at most cfg.maxConnections connections in total
// and at most cfg.maxConnectionsPerAddress from any one address, with connections
// arriving from trusted proxies exempt from the per-address half.
func run(ctx context.Context, cfg config, limiter *web.CreateRateLimiter) error {
	var questions []quiz.Question

	var err error
	if cfg.questions == "" {
		questions, err = quiz.DefaultQuestions()
	} else {
		questions, err = quiz.LoadQuestionsFile(cfg.questions)
	}
	if err != nil {
		return err
	}

	slog.Info("loaded quiz questions", "count", len(questions), "source", sourceName(cfg.questions))

	var store web.MemoryStore
	store.MaxSessions = cfg.maxSessions
	if cfg.maxQuizzesPerAddress <= 0 {
		// A negative value is the store's "unlimited" setting; flag semantics
		// say zero or less removes the cap.
		store.MaxPerAddress = -1
	} else {
		store.MaxPerAddress = cfg.maxQuizzesPerAddress
	}
	if cfg.maxQuizzesPerIPv6_48 <= 0 {
		// A negative value is the store's "unlimited" setting; flag semantics
		// say zero or less removes the cap.
		store.MaxPerIPv6_48 = -1
	} else {
		store.MaxPerIPv6_48 = cfg.maxQuizzesPerIPv6_48
	}

	handler, err := web.NewHandler(&store, questions,
		web.WithCreateRateLimit(limiter),
		web.WithTrustedProxies(strings.Split(cfg.trustedProxies, ",")))
	if err != nil {
		return err
	}

	// Health endpoints bypass the API handler and its rate limiter.
	handler = web.WithHealth(ctx, handler)

	// A fresh registry so duplicate collector names fail at startup; the Go and
	// process collectors answer "how is the process doing" for free.
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	metrics, err := web.NewMetrics(reg)
	if err != nil {
		return err
	}
	// Outermost, so even health probes and refused requests are counted.
	handler = metrics.Middleware(handler)

	// How full the store is (read fresh at every scrape) and its configured limits.
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: "quiz", Name: "quizzes_stored", Help: "Quizzes currently stored."}, func() float64 { return float64(store.Count()) }))
	limits := prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: "quiz", Name: "limit", Help: "Configured storage limits; -1 means unlimited."}, []string{"scope"})
	limits.WithLabelValues("sessions").Set(float64(store.EffectiveMaxSessions()))
	limits.WithLabelValues("per_address").Set(float64(store.MaxPerAddress))
	limits.WithLabelValues("per_ipv6_48").Set(float64(store.MaxPerIPv6_48))
	reg.MustRegister(limits)

	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	// Accept blocks while a cap is reached, so excess clients wait in the kernel
	// backlog instead of consuming file descriptors. The per-address half keys
	// connections by source address rather than socket, so one visitor cannot
	// hold a large share of the pool with many ports either; connections from
	// trusted proxies stand in for many clients and are bounded by the global cap
	// alone. Zero or less removes each cap.
	listener, err := web.LimitConnectionsPerAddress(ln, cfg.maxConnections, cfg.maxConnectionsPerAddress,
		strings.Split(cfg.trustedProxies, ","))
	if err != nil {
		// Don't leave the descriptor open just because wrapping it failed; a
		// failure to close is not interesting next to the real error.
		_ = ln.Close()
		return fmt.Errorf("limit connections: %w", err)
	}
	slog.Info("capped open connections", "global", cfg.maxConnections, "per-address", cfg.maxConnectionsPerAddress)

	go store.RunCleanup(ctx)

	// Opt-in and on its own listener, served by the same web.Serve so timeouts,
	// redacted errors and graceful shutdown match the quiz server. Kept up
	// through the main server's shutdown delay — monitoring sees the drain —
	// and finished only once it exits; a failure while running is logged at once.
	var stopMetrics context.CancelFunc
	var metricsDone chan struct{}
	if cfg.metricsAddr != "" {
		metricsLn, err := net.Listen("tcp", cfg.metricsAddr)
		if err != nil {
			_ = ln.Close() // don't leave the quiz listener open for a metrics failure
			return fmt.Errorf("metrics listen: %w", err)
		}

		var metricsCtx context.Context
		metricsCtx, stopMetrics = context.WithCancel(context.Background())
		metricsDone = make(chan struct{})
		go func() {
			defer close(metricsDone)
			if merr := web.Serve(metricsCtx, metricsLn, metrics.Handler(), 0); merr != nil {
				slog.Error("metrics server stopped", "err", merr)
			}
		}()
	}

	err = web.Serve(ctx, listener, handler, cfg.shutdownDelay)

	if stopMetrics != nil {
		stopMetrics()
		<-metricsDone // let in-flight scrapes finish before the process exits
	}

	return err
}

// sourceName describes where the questions came from, for the startup log.
func sourceName(questionsPath string) string {
	if questionsPath == "" {
		return "embedded"
	}

	return questionsPath
}

// applyLogFormat switches the default logger to JSON lines written to out
// when format is "json", before any normal log line. Any other format leaves
// the current default logger — and its output — untouched.
func applyLogFormat(format string, out io.Writer) {
	if format == "json" {
		slog.SetDefault(slog.New(slog.NewJSONHandler(out, nil)))
	}
}
