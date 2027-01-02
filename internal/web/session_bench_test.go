package web

import (
	"context"
	"fmt"
	"testing"
)

// Benchmark_StoreNewSessionWith10000Stored measures one creation once the store
// already holds 10000 sessions — what a busy server spends most of its time doing.
// Every iteration uses an address never seen before, so the allowance check walks
// its full path; the session cap is set out of reach.
func Benchmark_StoreNewSessionWith10000Stored(b *testing.B) {
	store := &MemoryStore{MaxSessions: 2_000_000}

	create := func(i int) {
		if _, err := store.NewSession(context.Background(), apiTestQuestions, fmt.Sprintf("%d.%d.%d.%d:5000", i>>24&255, i>>16&255, i>>8&255, i&255)); err != nil {
			b.Fatalf("create session %d: %v", i, err)
		}
	}

	for i := range 10_000 {
		create(i)
	}

	b.ResetTimer()
	for i := range b.N {
		create(10_000 + i)
	}
}
