package accounttrust

import (
	"context"
	"testing"
)

// BenchmarkPostgresStoreLoad is the trust-head read every authenticated
// request makes, on TEST_POSTGRES_URL.
func BenchmarkPostgresStoreLoad(b *testing.B) {
	database := newLiveDatabase(b)
	_, store := benchWorld(b, func(w *localWorld) LocalStore { return w.livePostgresStore(b, database.secretStore(b, liveKeySet(1))) })
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := store.Load(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPostgresAuthorize is BenchmarkAuthorize on the Postgres store.
func BenchmarkPostgresAuthorize(b *testing.B) {
	database := newLiveDatabase(b)
	w, store := benchWorld(b, func(w *localWorld) LocalStore { return w.livePostgresStore(b, database.secretStore(b, liveKeySet(1))) })
	authorizer := w.authorizer(store)
	ctx := context.Background()
	candidate := w.candidate(w.b, 1)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := authorizer.Authorize(ctx, candidate); err != nil {
			b.Fatal(err)
		}
	}
}
