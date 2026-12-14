package clientapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Draft uploads carry a draft's RFC 5322 bytes when they exceed the signed inline cap.
// A client sends the content in draftUploadChunkBytes chunks (any order, resumable), then
// signs a save_draft naming it by rfc5322Digest and rfc5322Bytes. Uploads are
// account-scoped and keyed by (digest, totalBytes); the Node keeps one 24 hours.
// DraftUploadsCapability is listed by a Node that serves draft uploads, referenced
// save_draft operations, and held-draft chunk reads. A client sends a draft over the inline
// cap only to a Node that lists it; an older Node answers the upload routes 404 and a
// referenced save_draft 400 (invalid_request).
const DraftUploadsCapability = "draft_uploads.v1"

const (
	draftUploadReadRequestKind = "node-sync.draft-upload-read-request.v1"
	draftUploadChunkKind       = "node-sync.draft-upload-chunk.v1"
	draftUploadKind            = "node-sync.draft-upload.v1"
)

// DraftUploadReadRequest asks how much of an upload the Node holds.
type DraftUploadReadRequest struct {
	Digest     [sha256.Size]byte
	TotalBytes uint32
}

// DraftUploadChunk is the content's bytes [Offset, Offset+len(Chunk)): Offset is a
// multiple of draftUploadChunkBytes and Chunk is exactly draftUploadChunkBytes long
// unless it ends the content.
type DraftUploadChunk struct {
	Digest     [sha256.Size]byte
	TotalBytes uint32
	Offset     uint32
	Chunk      []byte
}

// DraftUploadStatus is an upload's contiguous received prefix. ReceivedBytes equals
// TotalBytes only once every byte is present and hashes to Digest: the upload is
// complete, and a save_draft may name it.
type DraftUploadStatus struct {
	Digest        [sha256.Size]byte
	TotalBytes    uint32
	ReceivedBytes uint32
}

type draftUploadReadRequestWire struct {
	Digest     string `json:"digest"`
	Kind       string `json:"kind"`
	TotalBytes uint32 `json:"totalBytes"`
}

type draftUploadChunkWire struct {
	Chunk      string `json:"chunk"`
	ChunkBytes uint32 `json:"chunkBytes"`
	Digest     string `json:"digest"`
	Kind       string `json:"kind"`
	Offset     uint32 `json:"offset"`
	TotalBytes uint32 `json:"totalBytes"`
}

type draftUploadWire struct {
	Digest        string `json:"digest"`
	Kind          string `json:"kind"`
	ReceivedBytes uint32 `json:"receivedBytes"`
	TotalBytes    uint32 `json:"totalBytes"`
}

func decodeDraftUploadDigest(value string) ([sha256.Size]byte, bool) {
	var digest [sha256.Size]byte
	decoded, err := decodeBase64URL(value)
	if err != nil || len(decoded) != sha256.Size {
		return digest, false
	}
	copy(digest[:], decoded)
	return digest, true
}

func validDraftUploadTotal(total uint32) bool { return total >= 1 && total <= maxDraftBytes }

// draftUploadChunkLength is the exact length of the chunk at offset: offset is aligned and
// inside the content, and only the content's last chunk is short.
func draftUploadChunkLength(total, offset uint32) (uint32, bool) {
	if !validDraftUploadTotal(total) || offset%draftUploadChunkBytes != 0 || offset >= total {
		return 0, false
	}
	return min(draftUploadChunkBytes, total-offset), true
}

func DecodeDraftUploadReadRequestV1(raw []byte) (DraftUploadReadRequest, error) {
	var w draftUploadReadRequestWire
	if err := decodePlatformFamily(raw, draftUploadReadRequestKind, &w); err != nil || !validDraftUploadTotal(w.TotalBytes) {
		return DraftUploadReadRequest{}, invalid("draft upload read request")
	}
	digest, ok := decodeDraftUploadDigest(w.Digest)
	if !ok {
		return DraftUploadReadRequest{}, invalid("draft upload digest")
	}
	return DraftUploadReadRequest{Digest: digest, TotalBytes: w.TotalBytes}, nil
}

func EncodeDraftUploadReadRequestV1(v DraftUploadReadRequest) ([]byte, error) {
	if !validDraftUploadTotal(v.TotalBytes) {
		return nil, invalid("draft upload read request")
	}
	return encodePlatformFamily(draftUploadReadRequestKind, draftUploadReadRequestWire{Digest: base64.RawURLEncoding.EncodeToString(v.Digest[:]), Kind: draftUploadReadRequestKind, TotalBytes: v.TotalBytes})
}

func DecodeDraftUploadChunkV1(raw []byte) (DraftUploadChunk, error) {
	var w draftUploadChunkWire
	if err := decodePlatformFamily(raw, draftUploadChunkKind, &w); err != nil {
		return DraftUploadChunk{}, invalid("draft upload chunk")
	}
	length, ok := draftUploadChunkLength(w.TotalBytes, w.Offset)
	if !ok || w.ChunkBytes != length {
		return DraftUploadChunk{}, invalid("draft upload chunk range")
	}
	digest, ok := decodeDraftUploadDigest(w.Digest)
	if !ok {
		return DraftUploadChunk{}, invalid("draft upload digest")
	}
	chunk, err := decodeBase64URL(w.Chunk)
	if err != nil || uint64(len(chunk)) != uint64(w.ChunkBytes) {
		return DraftUploadChunk{}, invalid("draft upload chunk bytes")
	}
	return DraftUploadChunk{Digest: digest, TotalBytes: w.TotalBytes, Offset: w.Offset, Chunk: chunk}, nil
}

func EncodeDraftUploadChunkV1(v DraftUploadChunk) ([]byte, error) {
	length, ok := draftUploadChunkLength(v.TotalBytes, v.Offset)
	if !ok || uint64(len(v.Chunk)) != uint64(length) {
		return nil, invalid("draft upload chunk")
	}
	return encodePlatformFamily(draftUploadChunkKind, draftUploadChunkWire{
		Chunk: base64.RawURLEncoding.EncodeToString(v.Chunk), ChunkBytes: length, Digest: base64.RawURLEncoding.EncodeToString(v.Digest[:]),
		Kind: draftUploadChunkKind, Offset: v.Offset, TotalBytes: v.TotalBytes,
	})
}

// validDraftUploadStatus admits only a prefix the Node can report: whole chunks, or the
// whole content.
func validDraftUploadStatus(v DraftUploadStatus) bool {
	return validDraftUploadTotal(v.TotalBytes) && v.ReceivedBytes <= v.TotalBytes && (v.ReceivedBytes == v.TotalBytes || v.ReceivedBytes%draftUploadChunkBytes == 0)
}

func DecodeDraftUploadStatusV1(raw []byte) (DraftUploadStatus, error) {
	var w draftUploadWire
	if err := decodePlatformFamily(raw, draftUploadKind, &w); err != nil {
		return DraftUploadStatus{}, invalid("draft upload")
	}
	digest, ok := decodeDraftUploadDigest(w.Digest)
	value := DraftUploadStatus{Digest: digest, TotalBytes: w.TotalBytes, ReceivedBytes: w.ReceivedBytes}
	if !ok || !validDraftUploadStatus(value) {
		return DraftUploadStatus{}, invalid("draft upload")
	}
	return value, nil
}

func EncodeDraftUploadStatusV1(v DraftUploadStatus) ([]byte, error) {
	if !validDraftUploadStatus(v) {
		return nil, invalid("draft upload")
	}
	return encodePlatformFamily(draftUploadKind, draftUploadWire{Digest: base64.RawURLEncoding.EncodeToString(v.Digest[:]), Kind: draftUploadKind, ReceivedBytes: v.ReceivedBytes, TotalBytes: v.TotalBytes})
}

// DraftUploadService is the optional draft-upload capability. Separate from HTTPService
// so the closed test doubles stay closed; a Node without it answers 503 unavailable.
type DraftUploadService interface {
	ReadDraftUpload(context.Context, sessionauth.Principal, DraftUploadReadRequest) (DraftUploadStatus, error)
	PutDraftUploadChunk(context.Context, sessionauth.Principal, DraftUploadChunk) (DraftUploadStatus, error)
}

type draftUploadStore interface {
	DraftUploadReceived(ctx context.Context, account identity.AccountID, key postgres.DraftUploadKey, now time.Time) (int64, error)
	PutDraftUploadChunk(ctx context.Context, account identity.AccountID, key postgres.DraftUploadKey, offset int64, chunk []byte, now time.Time) (int64, error)
}

func (service *Service) draftUploadAdmission(ctx context.Context, principal sessionauth.Principal) error {
	if err := validatePrincipal(principal); err != nil {
		return err
	}
	if service == nil || service.currentAuthority == nil || service.draftUploads == nil {
		return serviceProblem(ProblemUnavailable)
	}
	return service.requireCurrentPolicyAuthority(ctx, principal)
}

func (service *Service) draftUploadNow() time.Time {
	if service != nil && service.now != nil {
		return service.now().UTC()
	}
	return time.Now().UTC()
}

func (service *Service) ReadDraftUpload(ctx context.Context, principal sessionauth.Principal, request DraftUploadReadRequest) (DraftUploadStatus, error) {
	if err := service.draftUploadAdmission(ctx, principal); err != nil {
		return DraftUploadStatus{}, err
	}
	if !validDraftUploadTotal(request.TotalBytes) {
		return DraftUploadStatus{}, serviceProblem(ProblemInvalidRequest)
	}
	received, err := service.draftUploads.DraftUploadReceived(ctx, principal.AccountID, postgres.DraftUploadKey{Digest: request.Digest, TotalBytes: int64(request.TotalBytes)}, service.draftUploadNow())
	return draftUploadResult(request.Digest, request.TotalBytes, received, err)
}

func (service *Service) PutDraftUploadChunk(ctx context.Context, principal sessionauth.Principal, chunk DraftUploadChunk) (DraftUploadStatus, error) {
	if err := service.draftUploadAdmission(ctx, principal); err != nil {
		return DraftUploadStatus{}, err
	}
	if length, ok := draftUploadChunkLength(chunk.TotalBytes, chunk.Offset); !ok || uint64(len(chunk.Chunk)) != uint64(length) {
		return DraftUploadStatus{}, serviceProblem(ProblemInvalidRequest)
	}
	received, err := service.draftUploads.PutDraftUploadChunk(ctx, principal.AccountID, postgres.DraftUploadKey{Digest: chunk.Digest, TotalBytes: int64(chunk.TotalBytes)}, int64(chunk.Offset), chunk.Chunk, service.draftUploadNow())
	return draftUploadResult(chunk.Digest, chunk.TotalBytes, received, err)
}

// draftUploadResult maps the repository's outcome: a full pending bound, a digest
// mismatch (the upload is gone) and a different chunk at a stored offset are conflicts,
// each with its reason; any other conflict (an upload's corrupt state) carries none. Any
// other failure is unavailable and the client may retry the same request.
func draftUploadResult(digest [sha256.Size]byte, total uint32, received int64, err error) (DraftUploadStatus, error) {
	switch {
	case errors.Is(err, postgres.ErrDraftUploadQuota):
		return DraftUploadStatus{}, serviceProblemBecause(ProblemConflict, ReasonDraftUploadQuota)
	case errors.Is(err, postgres.ErrDraftUploadDigestMismatch):
		return DraftUploadStatus{}, serviceProblemBecause(ProblemConflict, ReasonDraftUploadDigestMismatch)
	case errors.Is(err, postgres.ErrDraftUploadChunkConflict):
		return DraftUploadStatus{}, serviceProblemBecause(ProblemConflict, ReasonDraftUploadChunkConflict)
	case errors.Is(err, mail.ErrConflict):
		return DraftUploadStatus{}, serviceProblem(ProblemConflict)
	}
	if err != nil || received < 0 || received > int64(total) {
		return DraftUploadStatus{}, serviceProblem(ProblemUnavailable)
	}
	return DraftUploadStatus{Digest: digest, TotalBytes: total, ReceivedBytes: uint32(received)}, nil
}

var _ DraftUploadService = (*Service)(nil)

// serveDraftUploadHTTP serves POST /v1/draft-uploads/read and /v1/draft-uploads/chunk.
// Admission is ClientAPIReady, not MutationReady: an upload writes only its own rows and
// never the operation journal or the provider, so it may proceed while durable recovery
// holds mutations back. The save_draft that uses it is admitted as a mutation.
func serveDraftUploadHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal, chunk bool) {
	if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	uploads, ok := dependencies.Service.(DraftUploadService)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	raw, ok := readHTTPJSON(writer, request)
	if !ok {
		return
	}
	if chunk {
		value, err := DecodeDraftUploadChunkV1(raw)
		if err != nil {
			writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
			return
		}
		result, err := uploads.PutDraftUploadChunk(request.Context(), principal, value)
		writeHTTPJSONResult(writer, result, err, EncodeDraftUploadStatusV1)
		return
	}
	value, err := DecodeDraftUploadReadRequestV1(raw)
	if err != nil {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	result, err := uploads.ReadDraftUpload(request.Context(), principal, value)
	writeHTTPJSONResult(writer, result, err, EncodeDraftUploadStatusV1)
}
