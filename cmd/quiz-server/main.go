package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"quiz.com/internal/quiz"
	"quiz.com/internal/web"
)

const listenAddr = ":8083"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, listenAddr); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

// run serves the quiz on addr until ctx is cancelled.
func run(ctx context.Context, addr string) error {
	q1 := quiz.NewQuestion("first color?", "red", []string{"blue", "white", "red"})
	q2 := quiz.NewQuestion("second color?", "blue", []string{"blue", "white", "red"})

	questions := []quiz.Question{q1, q2}
	if err := quiz.ValidateQuestions(questions); err != nil {
		return fmt.Errorf("invalid quiz questions: %w", err)
	}

	var store web.QuizStore

	handler, err := web.NewHandler(&store, questions)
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
