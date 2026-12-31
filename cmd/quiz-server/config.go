package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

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
}

// parseConfig parses args into a config. The flag set uses ContinueOnError so
// the caller decides what to do with a parse error, and writes usage and error
// messages to output instead of os.Stderr. An unexpected positional argument
// is an error; -h returns flag.ErrHelp so the caller can exit cleanly.
func parseConfig(args []string, output io.Writer) (config, error) {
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
	fs.StringVar(&cfg.addr, "addr", defaultListenAddr, "address to listen on, a host:port pair such as :8083 or 127.0.0.1:9090")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if rest := fs.Args(); len(rest) > 0 {
		return cfg, fmt.Errorf("unexpected arguments: %s", strings.Join(rest, " "))
	}

	return cfg, nil
}
