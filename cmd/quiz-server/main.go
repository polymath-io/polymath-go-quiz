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
	questionsPath := flag.String("questions", "", "path to a YAML questions file; empty uses the questions embedded in the binary")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	limiter, err := web.NewCreateRateLimiter(*createRate, strings.Split(*trustedProxies, ","))
	if err != nil {
		slog.Error("could not create rate limiter", "err", err)
		os.Exit(1)
	}

	if err := run(ctx, listenAddr, limiter, *questionsPath); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

// run serves the quiz on addr until ctx is cancelled, limiting quiz creation
// per client address with limiter. Questions come from questionsPath when it
// is set, and from the binary otherwise.
func run(ctx context.Context, addr string, limiter *web.CreateRateLimiter, questionsPath string) error {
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

// sourceName describes where the questions came from, for the startup log.
func sourceName(questionsPath string) string {
	if questionsPath == "" {
		return "embedded"
	}

	return questionsPath
}
