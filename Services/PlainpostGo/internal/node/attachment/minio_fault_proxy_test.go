//go:build darwin || linux

package attachment

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// minioLiveFault is deliberately test-only. The proxy records only a fixed
// phase/count and never captures request headers, bodies, object keys, upload
// IDs, endpoint values, or credentials.
type minioLiveFault uint8

const (
	minioFaultCompleteConflict minioLiveFault = iota + 1
	minioFaultCompleteLostResponse
	minioFaultUploadChecksumFailure
	minioFaultUploadBlock
	minioFaultVersioningSuspended
	minioFaultGetTamper
	minioFaultObservePublication
	minioFaultMisleadingETag
	minioFaultSecrecyFailure
)

type liveMinIOFaultProxy struct {
	mu               sync.Mutex
	fault            minioLiveFault
	hits             uint64
	puts             uint64
	creates          uint64
	parts            uint64
	completes        uint64
	checksums        uint64
	checksumMismatch uint64
	checksumValidate func(minioPublicationOperation, uint64, string) bool
	secrecyRequests  uint64
	signedRequests   uint64
	objectRequests   uint64
	server           *httptest.Server
}

type minioPublicationOperation uint8

const (
	minioPublicationSinglePut minioPublicationOperation = iota + 1
	minioPublicationPart
	minioPublicationComplete
)

var minioSecrecyMarkerValues = [...]string{
	"plainpost-file-access-key-marker",
	"plainpost-file-secret-key-marker",
	"plainpost-request-id-marker",
	"plainpost-bucket-marker",
	"plainpost-version-marker",
	"plainpost-endpoint-userinfo-marker",
	"plainpost-signed-header-marker",
	"plainpost-object-key-marker",
}

func minioSecrecyMarkers() []string { return minioSecrecyMarkerValues[:] }

func newLiveMinIOFaultProxy(t *testing.T, fault minioLiveFault) *liveMinIOFaultProxy {
	t.Helper()
	target, err := url.Parse(os.Getenv("TEST_MINIO_ENDPOINT"))
	if err != nil || target == nil || target.Scheme == "" || target.Host == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_MINIO") == "1" {
			t.Fatal("live MinIO endpoint is required for fault proxy")
		}
		t.Skip("live MinIO endpoint is not configured")
	}
	proxy := &liveMinIOFaultProxy{fault: fault}
	reverse := httputil.NewSingleHostReverseProxy(target)
	reverse.ErrorLog = nil
	reverse.ModifyResponse = func(response *http.Response) error {
		proxy.observePublicationResponse(response)
		if proxy.take(response.Request) && fault == minioFaultCompleteLostResponse {
			_ = response.Body.Close()
			response.StatusCode = http.StatusServiceUnavailable
			response.Status = "503 Service Unavailable"
			response.Header = make(http.Header)
			response.Body = io.NopCloser(strings.NewReader("unavailable"))
			response.ContentLength = int64(len("unavailable"))
		}
		if fault == minioFaultMisleadingETag && proxy.takePut(response.Request) {
			response.Header.Set("ETag", "plainpost-misleading-etag-not-a-digest")
		}
		if proxy.fault == minioFaultGetTamper && proxy.takeGet(response.Request) {
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr != nil || len(body) == 0 {
				return nil
			}
			body[0] ^= 0xff
			response.Body = io.NopCloser(bytes.NewReader(body))
			response.ContentLength = int64(len(body))
		}
		return nil
	}
	proxy.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		proxy.observePublication(request)
		if fault == minioFaultVersioningSuspended && proxy.takeVersioning(request) {
			writer.Header().Set("Content-Type", "application/xml")
			writer.Header().Set("X-Amz-Request-Id", minioSecrecyMarkerValues[2])
			writer.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(writer, "<VersioningConfiguration><Status>Suspended</Status></VersioningConfiguration>")
			return
		}
		if fault == minioFaultSecrecyFailure {
			proxy.observeSecrecyRequest(request)
			writer.Header().Set("Content-Type", "application/xml")
			writer.Header().Set("X-Amz-Request-Id", minioSecrecyMarkerValues[2])
			writer.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(writer, "<Error><Code>InternalError</Code><AccessKey>"+minioSecrecyMarkerValues[0]+"</AccessKey><Secret>"+minioSecrecyMarkerValues[1]+"</Secret><Bucket>"+minioSecrecyMarkerValues[3]+"</Bucket><Version>"+minioSecrecyMarkerValues[4]+"</Version><Endpoint>https://"+minioSecrecyMarkerValues[5]+"@example.invalid</Endpoint><Authorization>"+minioSecrecyMarkerValues[6]+"</Authorization><Key>"+minioSecrecyMarkerValues[7]+"</Key></Error>")
			return
		}
		if fault == minioFaultCompleteConflict && proxy.take(request) {
			writer.Header().Set("Content-Type", "application/xml")
			writer.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(writer, "<Error><Code>ConditionalRequestConflict</Code></Error>")
			return
		}
		if (fault == minioFaultUploadChecksumFailure || fault == minioFaultUploadBlock) && proxy.takeUpload(request) {
			if fault == minioFaultUploadChecksumFailure {
				writer.Header().Set("Content-Type", "application/xml")
				writer.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(writer, "<Error><Code>BadDigest</Code></Error>")
				return
			}
			<-request.Context().Done()
			return
		}
		reverse.ServeHTTP(writer, request)
	}))
	t.Cleanup(proxy.server.Close)
	return proxy
}

// secrecyObservations retains only safe operation counts. It does not retain
// signed headers, object paths, config values, request bodies, or errors.
func (p *liveMinIOFaultProxy) secrecyObservations() (requests, signed, objects uint64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.secrecyRequests, p.signedRequests, p.objectRequests
}

func (p *liveMinIOFaultProxy) observeSecrecyRequest(request *http.Request) {
	if p == nil || request == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.secrecyRequests++
	if request.Header.Get("Authorization") != "" {
		p.signedRequests++
	}
	if request.URL != nil && request.URL.Path != "" && !request.URL.Query().Has("versioning") {
		p.objectRequests++
	}
}

// publicationObservations retains only count-level wire evidence. It never
// retains request values, object names, versions, credentials, or headers.
func (p *liveMinIOFaultProxy) publicationObservations() (puts, creates, parts, completes, checksums uint64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.puts, p.creates, p.parts, p.completes, p.checksums
}

// minioPublicationChecksums intentionally keeps only public integrity values:
// no authorization/header map, endpoint, object key, upload ID, or response
// body can enter this test seam.
type minioPublicationChecksums struct {
	puts, creates, completes, parts, mismatches uint64
}

func (p *liveMinIOFaultProxy) publicationChecksumObservations() minioPublicationChecksums {
	if p == nil {
		return minioPublicationChecksums{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return minioPublicationChecksums{puts: p.puts, creates: p.creates, completes: p.completes, parts: p.parts, mismatches: p.checksumMismatch}
}

// expectPublicationChecksums configures a synchronous validator. The proxy
// does not retain any observed header values after the request returns.
func (p *liveMinIOFaultProxy) expectPublicationChecksums(single string, parts []string, complete string) {
	p.mu.Lock()
	p.checksumValidate = func(operation minioPublicationOperation, index uint64, got string) bool {
		switch operation {
		case minioPublicationSinglePut:
			return got == single
		case minioPublicationPart:
			return index < uint64(len(parts)) && got == parts[index]
		case minioPublicationComplete:
			return got == complete
		default:
			return false
		}
	}
	p.mu.Unlock()
}

func (p *liveMinIOFaultProxy) validatePublicationChecksum(operation minioPublicationOperation, index uint64, checksum string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checksums++
	if p.checksumValidate == nil || !p.checksumValidate(operation, index, checksum) {
		p.checksumMismatch++
	}
}

func (p *liveMinIOFaultProxy) observePublication(request *http.Request) {
	if p == nil || p.fault != minioFaultObservePublication || request == nil {
		return
	}
	checksum := request.Header.Get("X-Amz-Checksum-Sha256")
	switch {
	case request.Method == http.MethodPut && request.URL.Query().Get("uploadId") == "":
		p.validatePublicationChecksum(minioPublicationSinglePut, 0, checksum)
		p.mu.Lock()
		p.puts++
		p.mu.Unlock()
	case request.Method == http.MethodPost && request.URL.Query().Has("uploads"):
		p.mu.Lock()
		p.creates++
		p.mu.Unlock()
	case request.Method == http.MethodPut && request.URL.Query().Get("uploadId") != "":
		p.mu.Lock()
		index := p.parts
		p.parts++
		p.mu.Unlock()
		p.validatePublicationChecksum(minioPublicationPart, index, checksum)
	case request.Method == http.MethodPost && request.URL.Query().Get("uploadId") != "":
		p.mu.Lock()
		p.completes++
		p.mu.Unlock()
	}
}

func (p *liveMinIOFaultProxy) observePublicationResponse(response *http.Response) {
	if p == nil || p.fault != minioFaultObservePublication || response == nil || response.Request == nil {
		return
	}
	request := response.Request
	if request.Method != http.MethodPost || request.URL.Query().Get("uploadId") == "" {
		return
	}
	p.validatePublicationChecksum(minioPublicationComplete, 0, response.Header.Get("X-Amz-Checksum-Sha256"))
}

func TestMinIOPublicationChecksumEvidenceDoesNotRetainHeaders(t *testing.T) {
	proxy := &liveMinIOFaultProxy{fault: minioFaultObservePublication}
	proxy.expectPublicationChecksums("expected", []string{"part"}, "complete")

	request := httptest.NewRequest(http.MethodPut, "http://proxy.invalid/object", nil)
	request.Header.Set("X-Amz-Checksum-Sha256", "unexpected")
	proxy.observePublication(request)

	observed := proxy.publicationChecksumObservations()
	if observed.puts != 1 || observed.mismatches != 1 || observed.parts != 0 {
		t.Fatalf("checksum validator observations = %+v, want one single-put mismatch", observed)
	}
}

func (p *liveMinIOFaultProxy) Endpoint() string {
	if p == nil || p.server == nil {
		return ""
	}
	return p.server.URL
}

func (p *liveMinIOFaultProxy) Hits() uint64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hits
}

func (p *liveMinIOFaultProxy) WaitHit(t *testing.T) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		if p.Hits() != 0 {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("live MinIO fault request was not observed")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (p *liveMinIOFaultProxy) take(request *http.Request) bool {
	if p == nil || request == nil || request.Method != http.MethodPost || request.URL.Query().Get("uploadId") == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hits != 0 {
		return false
	}
	p.hits++
	return true
}

func (p *liveMinIOFaultProxy) takeUpload(request *http.Request) bool {
	if p == nil || request == nil || request.Method != http.MethodPut || request.URL.Query().Get("uploadId") == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hits != 0 {
		return false
	}
	p.hits++
	return true
}

func (p *liveMinIOFaultProxy) takePut(request *http.Request) bool {
	if p == nil || request == nil || request.Method != http.MethodPut || request.URL.Query().Get("uploadId") != "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hits != 0 {
		return false
	}
	p.hits++
	return true
}

func (p *liveMinIOFaultProxy) takeVersioning(request *http.Request) bool {
	if p == nil || request == nil || request.Method != http.MethodGet || !request.URL.Query().Has("versioning") {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hits != 0 {
		return false
	}
	p.hits++
	return true
}

func (p *liveMinIOFaultProxy) takeGet(request *http.Request) bool {
	if p == nil || request == nil || request.Method != http.MethodGet || request.URL.Query().Get("versionId") == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hits != 0 {
		return false
	}
	p.hits++
	return true
}
