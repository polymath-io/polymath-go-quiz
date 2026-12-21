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

const listenAddr = ":8083"

func main() {
	createRate := flag.Float64("create-rate-limit", 5, "allowed quiz creations per second per client address; zero or less disables limiting")
	trustedProxies := flag.String("trusted-proxy", "", "comma-separated IPs or CIDRs of reverse proxies whose X-Forwarded-For header is honored; empty trusts none")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	limiter, err := web.NewCreateRateLimiter(*createRate, strings.Split(*trustedProxies, ","))
	if err != nil {
		slog.Error("could not create rate limiter", "err", err)
		os.Exit(1)
	}

	if err := run(ctx, listenAddr, limiter); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

// run serves the quiz on addr until ctx is cancelled, limiting quiz creation
// per client address with limiter.
func run(ctx context.Context, addr string, limiter *web.CreateRateLimiter) error {
	q1 := quiz.NewQuestion("first color?", "red", []string{"blue", "white", "red"})
	q2 := quiz.NewQuestion("second color?", "blue", []string{"blue", "white", "red"})

	questions := []quiz.Question{q1, q2}
	if err := quiz.ValidateQuestions(questions); err != nil {
		return fmt.Errorf("invalid quiz questions: %w", err)
	}

	var store web.QuizStore

	handler, err := web.NewHandler(&store, questions, web.WithCreateRateLimit(limiter))
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	go store.RunCleanup(ctx)

	return web.Serve(ctx, ln, handler)
}
