package web

import (
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"testing"
)

// Names are baked into the binary at build time, so bad ones never reach a running server — catch
// them in a test, not validation. One rule makes lexical order safe: prefixes must be exactly 1..N.
func Test_MigrationsVersionsAreConsecutive(t *testing.T) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			names = append(names, entry.Name())
		}
	}
	cases := [][]string{
		names,                        // the embedded files must satisfy the rule
		{"0001_a.sql", "0001_b.sql"}, // a duplicate prefix
		{"10_y.sql", "2_x.sql"},      // unpadded: lexical order is not numeric order
	}
	for i, candidate := range cases {
		if got := consecutiveVersions(candidate); (got != nil) != (i > 0) {
			t.Errorf("case %d: want error = %v, got %v", i, i > 0, got)
		}
	}
}

func consecutiveVersions(names []string) error {
	for i, name := range names {
		prefix, _, _ := strings.Cut(name, "_")
		version, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil || int(version) != i+1 {
			return fmt.Errorf("%q: parsed %d at position %d", name, version, i+1)
		}
	}
	return nil
}
