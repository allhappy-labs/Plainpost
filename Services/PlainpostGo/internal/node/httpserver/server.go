// Package httpserver exposes the deliberately small Sync Node HTTP surfaces.
package httpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/pprof"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
)

const (
	MaxBodyBytes                   = 64 * 1024
	maxActivationHTTPBytes         = 192 * 1024
	defaultReadinessTimeout        = time.Second
	bootstrapPresentationPath      = "/v1/bootstrap/enrollment-presentation"
	bootstrapGenesisPath           = "/v1/bootstrap/genesis"
	bootstrapAuthorizationScheme   = "Plainpost-Bootstrap-v1"
	maxBootstrapAuthorizationBytes = 89
	bootstrapFailuresPerWindow     = 8
	bootstrapConcurrentRequests    = 8
)

// NodeBootstrap serves the Server Setup file: the Node's presentation and
// the owner's genesis. It owns credential verification and installation
// binding; the HTTP layer owns only fixed wire parsing, response
// equivalence, and source/concurrency limits.
type NodeBootstrap interface {
	PresentNode(context.Context, enrollment.BootstrapCredential) ([]byte, error)
	Genesis(context.Context, enrollment.BootstrapCredential, []byte) ([]byte, error)
}

// Dependencies isolates liveness/readiness from transport wiring.
type Dependencies struct {
	Ready func(context.Context) error
	// Live, when set, makes /healthz report 503 while it fails. It is meant
	// for a Node that has stayed unable to start, not for readiness: a nil
	// Live keeps /healthz as plain process liveness.
	Live func(context.Context) error
	// ReadyDetail, on the admin listener only, supplies the JSON body of
	// /readyz for both outcomes. It must carry counts and closed tags only.
	// It is bounded by ReadinessTimeout; the client listener ignores it.
	ReadyDetail func(ctx context.Context, ready bool) any
	// AdmissionReady is the base restore/runtime gate for private requests.
	// It intentionally excludes the client-auth dependency.
	AdmissionReady   func(context.Context) error
	ReadinessTimeout time.Duration
	// ClientAPI is deliberately unavailable until the startup readiness gate is
	// true and Authenticate has verified the full request.
	ClientAPI    http.Handler
	Authenticate func(http.Handler) http.Handler
	// NodeBootstrap serves the bootstrap routes; they are callable before
	// the restore gate can become ready for a Node that is not set up yet.
	NodeBootstrap NodeBootstrap
	// Join serves the unauthenticated join and recovery key routes
	// (accounttrust.IsJoinRoute, IsRecoveryRoute), rate-limited here like the
	// bootstrap routes, each family on its own. Nil leaves them 404.
	Join http.Handler
	// Handshake is the version handshake (clientapi.HandshakeMiddleware; team-foundations design §3.2) for the
	// routes this listener serves before authentication: the bootstrap, join and recovery routes. It stands in
	// front of their limiters and credential checks, so a client the Node does not serve is told to update
	// whatever it presented, and its answer says nothing of a credential or of the Node's setup. The client API
	// applies its own after authentication. Nil serves these routes as they are.
	Handshake func(http.Handler) http.Handler
}

// NewClient serves probes and the bootstrap routes throughout startup, and mounts the
// authenticated client API once both transport dependencies are supplied. It
// intentionally registers no debug endpoints.
func NewClient(dependencies Dependencies) http.Handler {
	probes := newProbeHandler(dependencies, false)
	admit := dependencies.Handshake
	if admit == nil {
		admit = func(next http.Handler) http.Handler { return next }
	}
	bootstrap := admit(newBootstrapPresentationHandler(dependencies.NodeBootstrap))
	genesis := admit(newBootstrapGenesisHandler(dependencies.NodeBootstrap))
	join := admit(newJoinHandler(dependencies.Join))
	recovery := admit(newRecoveryHandler(dependencies))
	preAuthentication := func(writer http.ResponseWriter, request *http.Request) bool {
		switch {
		case request.URL.Path == bootstrapGenesisPath:
			genesis.ServeHTTP(writer, request)
		case request.URL.Path == "/v1/join/requests" || strings.HasPrefix(request.URL.Path, "/v1/join/requests/"):
			join.ServeHTTP(writer, request)
		case request.URL.Path == "/v1/recovery/chain" || request.URL.Path == "/v1/recovery/use":
			recovery.ServeHTTP(writer, request)
		default:
			return false
		}
		return true
	}
	if dependencies.ClientAPI == nil || dependencies.Authenticate == nil {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path == bootstrapPresentationPath {
				bootstrap.ServeHTTP(writer, request)
				return
			}
			if preAuthentication(writer, request) {
				return
			}
			probes.ServeHTTP(writer, request)
		})
	}
	timeout := dependencies.ReadinessTimeout
	if timeout <= 0 {
		timeout = defaultReadinessTimeout
	}
	api := dependencies.Authenticate(dependencies.ClientAPI)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == bootstrapPresentationPath {
			bootstrap.ServeHTTP(writer, request)
			return
		}
		if preAuthentication(writer, request) {
			return
		}
		if request.URL.Path == "/healthz" || request.URL.Path == "/readyz" {
			probes.ServeHTTP(writer, request)
			return
		}
		// Task 4's restore/deletion gate owns the first point at which a
		// request can reach authentication or an application body.
		admission := dependencies.AdmissionReady
		if admission == nil {
			admission = dependencies.Ready
		}
		if !ready(request.Context(), admission, timeout) {
			writeProblem(writer, http.StatusServiceUnavailable)
			return
		}
		api.ServeHTTP(writer, request)
	})
}

func newBootstrapPresentationHandler(node NodeBootstrap) http.Handler {
	limiter := newBootstrapFailureLimiter()
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != bootstrapPresentationPath {
			writeProblem(writer, http.StatusNotFound)
			return
		}
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeProblem(writer, http.StatusMethodNotAllowed)
			return
		}
		source := limiterSource(request)
		if !limiter.acquire(source) {
			writeProblem(writer, http.StatusNotFound)
			return
		}
		defer limiter.release()
		if request.ContentLength != 0 || node == nil {
			limiter.fail(source)
			writeProblem(writer, http.StatusNotFound)
			return
		}
		credential, ok := parseBootstrapAuthorization(request.Header.Values("Authorization"))
		if !ok {
			limiter.fail(source)
			writeProblem(writer, http.StatusNotFound)
			return
		}
		defer wipeBootstrapCredential(&credential)
		wire, err := node.PresentNode(request.Context(), credential)
		if err != nil {
			if errors.Is(err, enrollment.ErrBootstrapUnavailable) {
				// A Node still starting checked no credential: same answer, no charge.
				if !errors.Is(err, enrollment.ErrBootstrapNotStarted) {
					limiter.fail(source)
				}
				writeProblem(writer, http.StatusNotFound)
			} else {
				writeProblem(writer, http.StatusServiceUnavailable)
			}
			return
		}
		defer wipeBytes(wire)
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write(wire)
	})
}

// newBootstrapGenesisHandler serves POST /v1/bootstrap/genesis: the holder
// of a genesis capability sends the owner's genesis and its admission of
// this Node. It is limited like the presentation route.
func newBootstrapGenesisHandler(node NodeBootstrap) http.Handler {
	limiter := newBootstrapFailureLimiter()
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeProblem(writer, http.StatusMethodNotAllowed)
			return
		}
		// The body is read before a slot is taken: a slow sender holds none.
		readBodyBeforeSlot(writer, request, maxActivationHTTPBytes)
		source := limiterSource(request)
		if !limiter.acquire(source) {
			writeProblem(writer, http.StatusNotFound)
			return
		}
		defer limiter.release()
		credential, ok := parseBootstrapAuthorization(request.Header.Values("Authorization"))
		if node == nil || !ok {
			limiter.fail(source)
			writeProblem(writer, http.StatusNotFound)
			return
		}
		defer wipeBootstrapCredential(&credential)
		if values := request.Header.Values("Content-Type"); len(values) != 1 || values[0] != "application/json" {
			writeProblem(writer, http.StatusUnsupportedMediaType)
			return
		}
		if request.ContentLength > maxActivationHTTPBytes {
			writeProblem(writer, http.StatusRequestEntityTooLarge)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(request.Body, maxActivationHTTPBytes+1))
		if err != nil || len(raw) == 0 || len(raw) > maxActivationHTTPBytes {
			writeProblem(writer, http.StatusBadRequest)
			return
		}
		result, err := node.Genesis(request.Context(), credential, raw)
		if err != nil {
			switch {
			case errors.Is(err, enrollment.ErrBootstrapUnavailable):
				// A Node still starting checked no credential: same answer, no charge.
				if !errors.Is(err, enrollment.ErrBootstrapNotStarted) {
					limiter.fail(source)
				}
				writeProblem(writer, http.StatusNotFound)
			case errors.Is(err, enrollment.ErrRejected) || errors.Is(err, enrollment.ErrConflict):
				// Refused or a second genesis: nothing was activated.
				writeProblem(writer, http.StatusConflict)
			default:
				// The genesis may have committed; the client retries the same
				// bytes, which converge.
				writeProblem(writer, http.StatusServiceUnavailable)
			}
			return
		}
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write(result)
	})
}

// newJoinHandler bounds the unauthenticated join routes to a few requests at
// a time. It deliberately keeps no per-source failure count: behind Docker's
// port publishing every client may arrive from one address, and the Node
// trusts no forwarding header, so a source count would let one caller lock
// every joining device out. The Node instead caps failures per offer
// (accounttrust), and an offer is unguessable without its code. For the same
// reason it keeps no per-source slot share: one caller would hold everyone's.
// A request's body is read, under a short deadline, before it takes a slot,
// so a slot is held only for the handler's own work, never by a slow sender.
func newJoinHandler(join http.Handler) http.Handler {
	active := make(chan struct{}, bootstrapConcurrentRequests)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if join == nil {
			writeProblem(writer, http.StatusNotFound)
			return
		}
		// Each route's own bound: only /v1/recovery/use takes 1 MiB, so an
		// unauthenticated caller can't make every route buffer that much.
		readBodyBeforeSlot(writer, request, accounttrust.UnauthenticatedBodyLimit(request.URL.Path))
		select {
		case active <- struct{}{}:
		default:
			writeProblem(writer, http.StatusServiceUnavailable)
			return
		}
		defer func() { <-active }()
		join.ServeHTTP(writer, request)
	})
}

// newRecoveryHandler bounds the recovery key routes as the join routes, behind
// the restore and admission gate: a Node not admitting requests may hold an old
// chain, whose used or replaced key would work again.
func newRecoveryHandler(dependencies Dependencies) http.Handler {
	bounded := newJoinHandler(dependencies.Join)
	admission := dependencies.AdmissionReady
	if admission == nil {
		admission = dependencies.Ready
	}
	timeout := dependencies.ReadinessTimeout
	if timeout <= 0 {
		timeout = defaultReadinessTimeout
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !ready(request.Context(), admission, timeout) {
			writeProblem(writer, http.StatusServiceUnavailable)
			return
		}
		bounded.ServeHTTP(writer, request)
	})
}

func parseBootstrapAuthorization(values []string) (enrollment.BootstrapCredential, bool) {
	if len(values) != 1 || len(values[0]) != maxBootstrapAuthorizationBytes || !strings.HasPrefix(values[0], bootstrapAuthorizationScheme+" ") {
		return enrollment.BootstrapCredential{}, false
	}
	encoded := strings.TrimPrefix(values[0], bootstrapAuthorizationScheme+" ")
	parts := strings.Split(encoded, ".")
	if len(parts) != 2 || len(parts[0]) != 22 || len(parts[1]) != 43 {
		return enrollment.BootstrapCredential{}, false
	}
	id, idErr := decodeCanonicalBase64URL(parts[0], 16)
	capability, capabilityErr := decodeCanonicalBase64URL(parts[1], 32)
	defer wipeBytes(id)
	defer wipeBytes(capability)
	if idErr != nil || capabilityErr != nil || allZeroBytes(id) || allZeroBytes(capability) {
		return enrollment.BootstrapCredential{}, false
	}
	var credential enrollment.BootstrapCredential
	copy(credential.CapabilityID[:], id)
	copy(credential.Capability[:], capability)
	return credential, true
}

func decodeCanonicalBase64URL(value string, size int) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) != size || base64.RawURLEncoding.EncodeToString(decoded) != value {
		wipeBytes(decoded)
		return nil, errors.New("invalid bootstrap authorization")
	}
	return decoded, nil
}

func wipeBootstrapCredential(credential *enrollment.BootstrapCredential) {
	if credential == nil {
		return
	}
	for index := range credential.CapabilityID {
		credential.CapabilityID[index] = 0
	}
	for index := range credential.Capability {
		credential.Capability[index] = 0
	}
}

func allZeroBytes(value []byte) bool {
	var aggregate byte
	for _, item := range value {
		aggregate |= item
	}
	return aggregate == 0
}

func wipeBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

// NewAdmin remains a separate loopback listener. Native administration is
// added later; this scaffold exposes only probes and no browser dashboard.
// Its /readyz alone returns the ReadyDetail body.
func NewAdmin(dependencies Dependencies) http.Handler { return newProbeHandler(dependencies, true) }

// MetricsOptions configures the metrics listener.
type MetricsOptions struct {
	// Extra returns more lines (Prometheus text format), read per request;
	// nil adds none.
	Extra func() []byte
	// Pprof serves net/http/pprof under /debug/pprof/. The metrics listener
	// is loopback or private network only, never a client route.
	Pprof bool
}

// NewMetrics is a separate listener so metrics cannot accidentally become a
// client or administrator route. GET /metrics is the process line, the Go
// runtime's metrics, then options.Extra's lines.
func NewMetrics(options MetricsOptions) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeProblem(w, http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write([]byte("plainpost_sync_node_process_up 1\n"))
		_, _ = w.Write(RuntimeMetrics())
		if options.Extra != nil {
			_, _ = w.Write(options.Extra())
		}
	})
	if options.Pprof {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	return limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern == "" {
			writeProblem(w, http.StatusNotFound)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}

func newProbeHandler(dependencies Dependencies, detail bool) http.Handler {
	timeout := dependencies.ReadinessTimeout
	if timeout <= 0 {
		timeout = defaultReadinessTimeout
	}
	readyDetail := dependencies.ReadyDetail
	if !detail {
		readyDetail = nil
	}
	return limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
			writeProblem(w, http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeProblem(w, http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/healthz" {
			if dependencies.Live != nil && !ready(r.Context(), dependencies.Live, timeout) {
				writeProblem(w, http.StatusServiceUnavailable)
				return
			}
			writeHealth(w)
			return
		}
		isReady := ready(r.Context(), dependencies.Ready, timeout)
		if readyDetail != nil {
			writeReadyDetail(w, r.Context(), readyDetail, isReady, timeout)
			return
		}
		if !isReady {
			writeProblem(w, http.StatusServiceUnavailable)
			return
		}
		writeHealth(w)
	}))
}

// writeReadyDetail writes the admin readiness body for either outcome. The
// detail gets its own readiness-timeout budget; a detail that cannot be
// encoded falls back to the plain probe response.
func writeReadyDetail(w http.ResponseWriter, parent context.Context, detail func(context.Context, bool) any, isReady bool, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	body, err := json.Marshal(detail(ctx, isReady))
	cancel()
	status := http.StatusOK
	if !isReady {
		status = http.StatusServiceUnavailable
	}
	if err != nil {
		if isReady {
			writeHealth(w)
		} else {
			writeProblem(w, status)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > MaxBodyBytes {
			writeProblem(w, http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			writeProblem(w, http.StatusRequestEntityTooLarge)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func ready(parent context.Context, check func(context.Context) error, timeout time.Duration) bool {
	if check == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return check(ctx) == nil
}

func writeHealth(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
}

func writeProblem(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
	}{Type: "about:blank", Status: status})
}
