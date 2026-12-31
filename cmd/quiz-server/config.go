package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"quiz.com/internal/web"
)

const (
	defaultListenAddr = ":8083"

	// defaultMaxConnections stays above the largest planned load test (2000
	// users, one connection each) with headroom. Hosts with a low ulimit -n
	// should lower this flag or raise their limit instead.
	defaultMaxConnections = 4096
)

// config holds every server setting, one field per flag. parseConfig fills it
// from the command line; the values then drive run unchanged.
type config struct {
	addr                     string
	createRateLimit          float64
	trustedProxies           string
	questions                string
	maxSessions              int
	maxQuizzesPerAddress     int
	maxQuizzesPerIPv6_48     int
	maxConnections           int
	maxConnectionsPerAddress int
	shutdownDelay            time.Duration
	logFormat                string
	metricsAddr              string
}

// parseConfig parses args into a config. The flag set uses ContinueOnError so
// the caller decides what to do with a parse error, and writes usage and error
// messages to output instead of os.Stderr. An unexpected positional argument
// is an error; -h returns flag.ErrHelp so the caller can exit cleanly. Command
// line arguments are parsed first, then environment variables fill in the
// settings no flag covered.
func parseConfig(args []string, getenv func(string) string, output io.Writer) (config, error) {
	var cfg config

	fs := flag.NewFlagSet("quiz-server", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Float64Var(&cfg.createRateLimit, "create-rate-limit", 5, "allowed quiz creations per second per client address; zero or less disables limiting")
	fs.StringVar(&cfg.trustedProxies, "trusted-proxy", "", "comma-separated IPs or CIDRs of reverse proxies whose X-Forwarded-For header is honored; empty trusts none. Connections from a trusted proxy stand in for many clients and are exempt from the per-address connection limit.")
	fs.StringVar(&cfg.questions, "questions", "", "path to a YAML questions file; empty uses the questions embedded in the binary")
	fs.IntVar(&cfg.maxSessions, "max-sessions", web.DefaultMaxSessions, "how many open quizzes the store holds at once; zero or less uses the default")
	fs.IntVar(&cfg.maxQuizzesPerAddress, "max-quizzes-per-address", web.DefaultMaxQuizzesPerAddress, "how many quizzes one client address may keep in the store at once, finished or not; a creation past the cap drops the address's expired quizzes first and then its oldest finished one to make room. Raise it where many visitors share an address. Zero or less removes the cap.")
	fs.IntVar(&cfg.maxQuizzesPerIPv6_48, "max-quizzes-per-ipv6-48", web.DefaultMaxQuizzesPerIPv6_48, "how many quizzes one IPv6 /48 subnet may keep in the store at once, finished or not; a single allocation spans thousands of /64s, so rotating addresses inside it must not fill the store. Creating past the cap drops that subnet's expired quizzes first, then the visitor's own oldest finished one, and otherwise refuses with 429, never touching another subnet's live quiz. Raise it where many visitors share one allocation. Zero or less removes the cap.")
	fs.IntVar(&cfg.maxConnections, "max-connections", defaultMaxConnections, "cap on simultaneously open connections; excess clients wait for a free slot instead of exhausting file descriptors. Zero or less removes the cap.")
	fs.IntVar(&cfg.maxConnectionsPerAddress, "max-connections-per-address", web.DefaultMaxConnectionsPerAddress, "cap on connections one client address may hold open at once; raise it where many visitors share one source address (NAT, offices). Zero or less removes the per-address cap.")
	fs.DurationVar(&cfg.shutdownDelay, "shutdown-delay", 0, "how long to keep serving after the first SIGTERM or SIGINT while /readyz reports shutting down; zero shuts down immediately")
	fs.StringVar(&cfg.addr, "addr", defaultListenAddr, "address to listen on, a host:port pair such as :8083 or 127.0.0.1:9090")
	fs.StringVar(&cfg.logFormat, "log-format", "text", "log output format: \"text\" keeps the default logger's plain lines, \"json\" writes JSON lines on stderr")
	fs.StringVar(&cfg.metricsAddr, "metrics-addr", "", "address for the Prometheus metrics endpoint, a host:port pair such as 127.0.0.1:9091; empty serves no metrics at all. The endpoint has no access control: bind it to an address only your monitoring tools can reach — :9091 would expose it on every interface")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if rest := fs.Args(); len(rest) > 0 {
		return cfg, fmt.Errorf("unexpected arguments: %s", strings.Join(rest, " "))
	}

	// Every flag also has a QUIZ_ environment variable (name in capitals, -
	// replaced by _); an empty variable counts as not set. A variable is applied
	// only to a flag the command line did not set, so an explicit flag always
	// wins — even when the variable's value would fail to parse. Ask the parser
	// which flags it saw rather than rescanning args, because a value that
	// happens to look like a flag never sets one. Unknown QUIZ_ variables are
	// ignored on purpose (the browser tests use QUIZ_E2E_PORT).
	onCommandLine := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { onCommandLine[f.Name] = true })

	var envErr error
	fs.VisitAll(func(f *flag.Flag) {
		name := envName(f.Name)
		value := getenv(name)
		if value == "" || envErr != nil || onCommandLine[f.Name] {
			return
		}
		if err := fs.Set(f.Name, value); err != nil {
			envErr = fmt.Errorf("environment variable %s: %w", name, err)
		}
	})
	if envErr != nil {
		return cfg, envErr
	}

	if cfg.logFormat != "text" && cfg.logFormat != "json" {
		return cfg, fmt.Errorf(`-log-format must be "text" or "json", got %q`, cfg.logFormat)
	}

	return cfg, nil
}

// envName returns the environment variable backing a flag, e.g. -max-sessions
// belongs to QUIZ_MAX_SESSIONS.
func envName(flagName string) string {
	return "QUIZ_" + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}
