package acceptance

// The core's Node client against the real Node (P6-t): core/nodeclient/session's lane and
// core/nodeclient/transport's HTTPS client, with nodetest's software-key custody standing in for the
// Secure Enclave, talk to the Node's own client listener stack — httpserver.NewClient, sessionauth's
// middleware over the Postgres client-sequence store, clientapi's handler over the runtime service —
// over TLS with HTTP/2. Only the account authority is a fixture (it checks the device's P-256 key, as
// accounttrust does from the verified chain).

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/transport"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

// nodeClientAuthority authorizes requests signed by the enrolled device's key at the fixture epoch.
type nodeClientAuthority struct {
	principal sessionauth.Principal
	publicKey []byte
}

func (a nodeClientAuthority) Authorize(_ context.Context, candidate sessionauth.Candidate) (sessionauth.Principal, error) {
	signed := candidate.Signed
	if signed.ClientID != a.principal.ClientID || signed.TrustEpoch != a.principal.TrustEpoch || signed.AccountID != a.principal.AccountID ||
		!account.VerifyP256Signature(a.publicKey, candidate.Transcript, signed.Signature) {
		return sessionauth.Principal{}, sessionauth.ErrRejected
	}
	return a.principal, nil
}

// nodeClientListener is the real Node's client handler behind TLS with HTTP/2, recording what it served
// and able to drop one answer after the handler ran (the acceptance drop handler's fault).
type nodeClientListener struct {
	server   *httptest.Server
	host     string
	mu       sync.Mutex
	protos   []int
	headers  []string
	dropNext atomic.Bool
	// dropPath drops the next answer on that path once; chunks counts draft-upload chunk posts.
	dropPath atomic.Value
	chunks   int
}

func (l *nodeClientListener) ServeHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		l.mu.Lock()
		l.protos = append(l.protos, request.ProtoMajor)
		l.headers = append(l.headers, request.Header.Get(sessionauth.SignedRequestHeader))
		if request.URL.Path == "/v1/draft-uploads/chunk" {
			l.chunks++
		}
		l.mu.Unlock()
		dropPath, _ := l.dropPath.Load().(string)
		if l.dropNext.CompareAndSwap(true, false) || (dropPath != "" && request.URL.Path == dropPath && l.dropPath.CompareAndSwap(dropPath, "")) {
			// The Node does the work (the sequence is consumed), then the answer is lost.
			next.ServeHTTP(httptest.NewRecorder(), request)
			panic(http.ErrAbortHandler)
		}
		next.ServeHTTP(writer, request)
	})
}

func (l *nodeClientListener) lastHeader() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.headers[len(l.headers)-1]
}

func (l *nodeClientListener) allHTTP2() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, proto := range l.protos {
		if proto != 2 {
			return false
		}
	}
	return len(l.protos) > 0
}

func (l *nodeClientListener) dialer() nodeclient.Dialer {
	return listenerDialer{address: l.server.Listener.Addr().String()}
}

type listenerDialer struct{ address string }

func (d listenerDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, "tcp", d.address)
}

type nodeClientWorld struct {
	t        *testing.T
	ctx      context.Context
	node     *calendarAcceptanceNode
	listener *nodeClientListener
	custody  *nodetest.Custody
	clock    *nodetest.Clock
	wire     *transport.Client
	lane     *session.Lane
	session  *session.Session
	account  string
}

func newNodeClientWorld(t *testing.T) *nodeClientWorld {
	t.Helper()
	node := newCalendarAcceptanceNode(t, nil, calendarNodeOptions{})
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.NewKey())
	listener := &nodeClientListener{}
	authority := nodeClientAuthority{principal: node.principal, publicKey: custody.PublicKey()}
	// httptest's certificate names example.com; the signed audience is that host and the explicit port.
	listener.host = "example.com:8443"
	verifier, err := sessionauth.NewLocalVerifier(sessionauth.LocalVerifierConfig{AccountID: node.principal.AccountID, NodeID: node.principal.NodeID,
		Audience: listener.host, Authority: authority})
	if err != nil {
		t.Fatal(err)
	}
	ready := func(context.Context) error { return nil }
	api := clientapi.NewHTTPHandler(clientapi.HTTPDependencies{Service: node.service, ClientAPIReady: ready, MutationReady: ready})
	handler := httpserver.NewClient(httpserver.Dependencies{Ready: ready, AdmissionReady: ready, ClientAPI: api,
		Authenticate: sessionauth.Middleware(verifier, node.repo)})
	server := httptest.NewUnstartedServer(listener.ServeHTTP(handler))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	listener.server = server
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())

	account := node.principal.AccountID.String()
	custody.Enroll(account, nodetest.Enrollment{NodeAccountID: account, ClientID: node.principal.ClientID.String(),
		NodeID: node.principal.NodeID.String(), TrustEpoch: node.principal.TrustEpoch.Uint64(), Endpoint: "https://" + listener.host})
	// The signed requests' issue time is the lane's clock; the Node checks it against its own (the wall clock).
	clock := nodetest.NewClock(time.Now().UTC().Truncate(time.Second))
	wire := transport.New(transport.Config{Dialer: listener.dialer(), RootCAs: roots})
	t.Cleanup(wire.CloseIdleConnections)
	lane := session.NewLane(session.Config{NodeID: node.principal.NodeID, Custody: custody, Wire: wire, Clock: clock})
	t.Cleanup(func() { _ = lane.Close() })
	w := &nodeClientWorld{t: t, ctx: context.Background(), node: node, listener: listener, custody: custody, clock: clock, wire: wire, lane: lane, account: account}
	w.reopen()
	return w
}

func (w *nodeClientWorld) reopen() {
	w.t.Helper()
	opened, err := w.lane.OpenSession(w.ctx, "local-account", w.account)
	if err != nil {
		w.t.Fatal(err)
	}
	w.session = opened
}

func (w *nodeClientWorld) status() nodeclient.Response {
	w.t.Helper()
	response, err := w.session.Send(w.ctx, nodeclient.Request{Method: http.MethodGet, Path: "/v1/status"})
	if err != nil {
		w.t.Fatalf("GET /v1/status: %v", err)
	}
	if response.Status != http.StatusOK {
		w.t.Fatalf("GET /v1/status: %d %s", response.Status, response.Body)
	}
	var result struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(response.Body, &result); err != nil || result.Kind != "node-sync.status-result.v1" {
		w.t.Fatalf("status result %s", response.Body)
	}
	return response
}

func (w *nodeClientWorld) next() uint64 {
	observation, _ := w.custody.Observe(w.account)
	return observation.NextSequence
}

func TestNodeClientLaneAgainstALiveNode(t *testing.T) {
	w := newNodeClientWorld(t)

	t.Run("signed requests on HTTP/2", func(t *testing.T) {
		w.status()
		w.status()
		if w.next() != 3 {
			t.Fatalf("next sequence %d", w.next())
		}
		if !w.listener.allHTTP2() {
			t.Fatal("a request didn't use HTTP/2")
		}
	})

	t.Run("the captured digest is the signed header the Node verified", func(t *testing.T) {
		response, err := w.session.Proxy(w.ctx, nodeclient.Request{Method: http.MethodGet, Path: "/v1/status", Caller: nodeclient.CallerApp, CaptureDigest: true})
		if err != nil || response.Status != http.StatusOK {
			t.Fatalf("%v %d", err, response.Status)
		}
		if sha256.Sum256([]byte(w.listener.lastHeader())) != response.SignedRequestDigest {
			t.Fatal("the digest isn't the SHA-256 of the header the Node got")
		}
	})

	t.Run("app traffic outside the allow-list never leaves the device", func(t *testing.T) {
		before := w.next()
		if _, err := w.session.Proxy(w.ctx, nodeclient.Request{Method: http.MethodPost, Path: "/v1/mutations", Body: []byte("{}"), Caller: nodeclient.CallerApp}); !errors.Is(err, nodeclient.ErrPathNotAllowed) {
			t.Fatalf("proxy: %v", err)
		}
		if w.next() != before {
			t.Fatal("a refused request reserved a sequence")
		}
	})

	t.Run("a lost answer is reconciled before the next request", func(t *testing.T) {
		before := w.next()
		w.listener.dropNext.Store(true)
		_, err := w.session.Send(w.ctx, nodeclient.Request{Method: http.MethodGet, Path: "/v1/status"})
		if !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
			t.Fatalf("dropped: %v", err)
		}
		observation, _ := w.custody.Observe(w.account)
		if observation.Pending == nil || observation.Pending.Sequence != before {
			t.Fatalf("custody after the lost answer %+v", observation)
		}
		// The replay of the exact request is answered node-sequence-consumed by the real Node: a read,
		// so it is settled, and the next request goes on the sequence after it.
		w.status()
		if after, _ := w.custody.Observe(w.account); after.Pending != nil || after.NextSequence != before+2 {
			t.Fatalf("custody after the reconcile %+v", after)
		}
	})

	t.Run("a device behind the Node fast-forwards and goes once more", func(t *testing.T) {
		ahead := w.next()
		// The record forgot the sequences the Node already accepted (as a restored Keychain would).
		enrollment := nodetest.Enrollment{NodeAccountID: w.account, ClientID: w.node.principal.ClientID.String(), NodeID: w.node.principal.NodeID.String(),
			TrustEpoch: w.node.principal.TrustEpoch.Uint64(), Endpoint: "https://" + w.listener.host, NextSequence: 1}
		w.custody.Enroll(w.account, enrollment)
		w.status()
		if w.next() != ahead+1 {
			t.Fatalf("next sequence %d, want %d", w.next(), ahead+1)
		}
	})

	t.Run("a request the Node can't verify is rolled back", func(t *testing.T) {
		before := w.next()
		// Another device key under the same record: the Node rejects the signature.
		stranger := nodetest.NewCustody(w.custody.Keychain(), nodetest.NewKey())
		lane := session.NewLane(session.Config{NodeID: w.node.principal.NodeID, Custody: stranger, Wire: w.wire, Clock: w.clock})
		defer lane.Close()
		opened, err := lane.OpenSession(w.ctx, "local-account", w.account)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := opened.Send(w.ctx, nodeclient.Request{Method: http.MethodGet, Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrAuthenticationRejected) {
			t.Fatalf("send: %v", err)
		}
		if w.next() != before {
			t.Fatalf("the rejected request kept its sequence: next %d", w.next())
		}
		w.status()
	})

	t.Run("a draft over the inline cap uploads in pieces and resumes (P6-r3)", func(t *testing.T) {
		content := make([]byte, 1_300_000)
		for index := range content {
			content[index] = byte(index % 251)
		}
		chunkPosts := func() int {
			w.listener.mu.Lock()
			defer w.listener.mu.Unlock()
			return w.listener.chunks
		}
		// The first piece's answer is lost: the read-POST is asked once more (the Node says the sequence was consumed,
		// the session settles it as a read, and the piece goes again with no change).
		w.listener.dropPath.Store(wire.DraftUploadChunkPath)
		digest, err := wire.UploadDraftContent(w.ctx, w.session, content)
		if err != nil || digest != sha256.Sum256(content) {
			t.Fatalf("upload: %x %v", digest, err)
		}
		// 3 pieces, plus the lost one's replay (the Node answers it consumed) and the read asked again.
		if got := chunkPosts(); got != 5 {
			t.Fatalf("%d chunk posts, want 3 pieces, a replay and one retry", got)
		}
		// Content-addressed: the same bytes again send nothing; the Node holds them whole.
		if _, err := wire.UploadDraftContent(w.ctx, w.session, content); err != nil || chunkPosts() != 5 {
			t.Fatalf("again: %v, %d posts", err, chunkPosts())
		}
		body, _ := wire.EncodeDraftUploadReadRequest(digest, len(content))
		response, err := w.session.Send(w.ctx, nodeclient.Request{Method: http.MethodPost, Path: wire.DraftUploadReadPath, Body: body})
		status, decodeErr := wire.DecodeDraftUploadStatus(response.Body)
		if err != nil || decodeErr != nil || !status.Complete() || status.TotalBytes != len(content) {
			t.Fatalf("read: %v %v %+v", err, decodeErr, status)
		}
		// Other bytes under a digest: the completing piece is a 409 the encoder retries once, then refuses.
		forged := sha256.Sum256([]byte("not these bytes"))
		other := content[:600_000]
		for offset := 0; offset < len(other); offset += wire.DraftUploadChunkBytes {
			piece, err := wire.EncodeDraftUploadChunk(wire.DraftUploadChunk{Digest: forged, TotalBytes: len(other), Offset: offset,
				Chunk: other[offset:min(offset+wire.DraftUploadChunkBytes, len(other))]})
			if err != nil {
				t.Fatal(err)
			}
			response, err := w.session.Send(w.ctx, nodeclient.Request{Method: http.MethodPost, Path: wire.DraftUploadChunkPath, Body: piece})
			if err != nil {
				t.Fatal(err)
			}
			if offset == 0 && response.Status != http.StatusOK {
				t.Fatalf("first piece %d %s", response.Status, response.Body)
			}
			if offset > 0 {
				failure := wire.NewResponseError(nodeclient.Response{Status: response.Status, Body: response.Body})
				if failure.Kind != wire.KindProblem || failure.Category != wire.ProblemConflict || failure.Reason != "draft_upload_digest_mismatch" {
					t.Fatalf("completing a forged upload: %d %s", response.Status, response.Body)
				}
			}
		}
	})

	t.Run("an unknown route is an application answer", func(t *testing.T) {
		before := w.next()
		response, err := w.session.Send(w.ctx, nodeclient.Request{Method: http.MethodGet, Path: "/v1/mail/attachments/none/none"})
		if err != nil {
			t.Fatalf("send: %v", err)
		}
		if response.Status < 400 || w.next() != before+1 || strings.Contains(string(response.Body), "urn:plainpost:node-") {
			t.Fatalf("%d %s next %d", response.Status, response.Body, w.next())
		}
	})

}
