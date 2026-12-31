package main

import (
	"bytes"
	"testing"

	"quiz.com/internal/web"
)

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
	}

	cfg, err := parseConfig(nil, &out)
	if err != nil {
		t.Fatalf("parseConfig(nil) returned error %v", err)
	}
	if cfg != want {
		t.Errorf("parseConfig(nil) = %+v, want %+v", cfg, want)
	}
}
