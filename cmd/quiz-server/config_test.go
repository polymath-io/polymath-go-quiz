package main

import (
	"bytes"
	"errors"
	"flag"
	"strings"
	"testing"

	"quiz.com/internal/web"
)

// envFrom returns a getenv func reading env, like os.Getenv does.
func envFrom(env map[string]string) func(string) string {
	return func(name string) string { return env[name] }
}

func Test_ParseConfigDefaults(t *testing.T) {
	var out bytes.Buffer

	want := config{
		addr:                     defaultListenAddr,
		createRateLimit:          5,
		maxSessions:              web.DefaultMaxSessions,
		maxQuizzesPerAddress:     web.DefaultMaxQuizzesPerAddress,
		maxQuizzesPerIPv6_48:     web.DefaultMaxQuizzesPerIPv6_48,
		maxConnections:           defaultMaxConnections,
		maxConnectionsPerAddress: web.DefaultMaxConnectionsPerAddress,
		logFormat:                "text",
	}

	cfg, err := parseConfig(nil, envFrom(nil), &out)
	if err != nil {
		t.Fatalf("parseConfig(nil) returned error %v", err)
	}
	if cfg != want {
		t.Errorf("parseConfig(nil) = %+v, want %+v", cfg, want)
	}
}

func Test_ParseConfigEnvVarPrecedence(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  map[string]string
		want int
	}{
		{name: "default when neither is set", want: web.DefaultMaxSessions},
		{name: "variable fills the default", env: map[string]string{"QUIZ_MAX_SESSIONS": "42"}, want: 42},
		{name: "flag wins over the variable", args: []string{"-max-sessions", "7"}, env: map[string]string{"QUIZ_MAX_SESSIONS": "42"}, want: 7},
		{name: "flag wins even when the variable is invalid", args: []string{"-max-sessions", "7"}, env: map[string]string{"QUIZ_MAX_SESSIONS": "abc"}, want: 7},
		{name: "flag value that looks like a flag", args: []string{"-questions", "-max-sessions"}, env: map[string]string{"QUIZ_MAX_SESSIONS": "42"}, want: 42},
		{name: "empty variable counts as not set", env: map[string]string{"QUIZ_MAX_SESSIONS": ""}, want: web.DefaultMaxSessions},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			cfg, err := parseConfig(tt.args, envFrom(tt.env), &out)
			if err != nil {
				t.Fatalf("parseConfig(%v) returned error %v", tt.args, err)
			}
			if cfg.maxSessions != tt.want {
				t.Errorf("maxSessions = %d, want %d", cfg.maxSessions, tt.want)
			}
		})
	}
}

// Test_ParseConfigMetricsAddr checks the address comes from QUIZ_METRICS_ADDR
// or -metrics-addr, with a flag beating the environment.
func Test_ParseConfigMetricsAddr(t *testing.T) {
	var out bytes.Buffer

	cfg, err := parseConfig(nil, envFrom(map[string]string{"QUIZ_METRICS_ADDR": "127.0.0.1:9091"}), &out)
	if err != nil {
		t.Fatalf("parseConfig(env) returned error %v", err)
	}
	if cfg.metricsAddr != "127.0.0.1:9091" {
		t.Errorf("metrics address from env = %q, want 127.0.0.1:9091", cfg.metricsAddr)
	}

	cfg, err = parseConfig([]string{"-metrics-addr", "10.0.0.8:5555"}, envFrom(map[string]string{"QUIZ_METRICS_ADDR": "127.0.0.1:9091"}), &out)
	if err != nil {
		t.Fatalf("parseConfig(flag) returned error %v", err)
	}
	if cfg.metricsAddr != "10.0.0.8:5555" {
		t.Errorf("metrics address from flag = %q, want 10.0.0.8:5555", cfg.metricsAddr)
	}
}

func Test_ParseConfigErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  map[string]string
		want string // substring the error must contain; empty means any error
	}{
		{name: "bad value on the command line", args: []string{"-max-sessions", "abc"}, want: "max-sessions"},
		{name: "bad value from a variable names the variable", env: map[string]string{"QUIZ_MAX_SESSIONS": "abc"}, want: "QUIZ_MAX_SESSIONS"},
		{name: "unknown flag", args: []string{"-nope"}},
		{name: "unexpected positional argument", args: []string{"extra"}, want: "unexpected arguments"},
		{name: "bad log format", args: []string{"-log-format", "spool"}, want: "-log-format"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			_, err := parseConfig(tt.args, envFrom(tt.env), &out)
			if err == nil {
				t.Fatalf("parseConfig(%v) = nil error", tt.args)
			}
			if tt.want != "" && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("parseConfig(%v) error = %q, want it to contain %q", tt.args, err, tt.want)
			}
		})
	}

	// -h is not an error: it returns flag.ErrHelp so the caller can exit 0.
	var out bytes.Buffer
	if _, err := parseConfig([]string{"-h"}, envFrom(nil), &out); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("parseConfig([-h]) = %v, want flag.ErrHelp", err)
	}
}
