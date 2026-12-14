package tenant

import (
	"context"
	"net/http"
)

// Middleware resolves the request Host to a tenant and stores its ID and
// lifecycle in the request context. An unknown or non-canonical Host yields an empty 404; a
// directory failure yields an empty 503. It does not log.
func Middleware(dir Directory, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin, err := CanonicalOrigin(r.Host)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rec, ok, err := dir.ByHost(r.Context(), origin)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !ok || rec.ID.IsZero() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ctx := context.WithValue(WithID(r.Context(), rec.ID), lifecycleKey{}, rec.Lifecycle)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type lifecycleKey struct{}

// LifecycleFrom returns the lifecycle Middleware resolved with the request's
// tenant. It reports false when Middleware did not resolve one.
func LifecycleFrom(ctx context.Context) (Lifecycle, bool) {
	lifecycle, ok := ctx.Value(lifecycleKey{}).(Lifecycle)
	return lifecycle, ok
}
