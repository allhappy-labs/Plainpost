package wire

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
)

// Draft uploads (Swift's NodeSyncDraftUpload.swift; the Node's clientapi/draft_upload_wire.go): a save whose
// bytes pass the inline cap puts them on the Node first, content-addressed by SHA-256 and length, in
// DraftUploadChunkBytes pieces, then signs a save_draft naming them (rfc5322Digest, rfc5322Bytes).

// The draft-upload routes. Both are read-POSTs (session.isRead): asking again changes nothing.
const (
	DraftUploadReadPath  = "/v1/draft-uploads/read"
	DraftUploadChunkPath = "/v1/draft-uploads/chunk"
)

// DraftUploadChunkBytes is the one piece size (NodeSyncLimits.draftUploadChunkBytes): piece i covers bytes
// [i*512 KiB, min((i+1)*512 KiB, total)).
const DraftUploadChunkBytes = nodesyncv1.PlatformDraftChunkBytesMaximum

const (
	draftUploadReadRequestKind = "node-sync.draft-upload-read-request.v1"
	draftUploadChunkKind       = "node-sync.draft-upload-chunk.v1"
	draftUploadStatusKind      = "node-sync.draft-upload.v1"
)

// DraftUploadStatus is an upload's state on the Node: ReceivedBytes is its contiguous received prefix, and
// equals TotalBytes only once every piece is there and the Node checked the SHA-256.
type DraftUploadStatus struct {
	Digest        [sha256.Size]byte
	ReceivedBytes int
	TotalBytes    int
}

// Complete is whether the Node holds the whole content, checked.
func (s DraftUploadStatus) Complete() bool { return s.ReceivedBytes == s.TotalBytes }

// DraftUploadChunk is the content's bytes [Offset, Offset+len(Chunk)).
type DraftUploadChunk struct {
	Digest     [sha256.Size]byte
	TotalBytes int
	Offset     int
	Chunk      []byte
}

// The wire shapes (declaration order is the canonical, sorted order).
type draftUploadReadRequestWire struct {
	Digest     string `json:"digest"`
	Kind       string `json:"kind"`
	TotalBytes int    `json:"totalBytes"`
}

type draftUploadChunkWire struct {
	Chunk      string `json:"chunk"`
	ChunkBytes int    `json:"chunkBytes"`
	Digest     string `json:"digest"`
	Kind       string `json:"kind"`
	Offset     int    `json:"offset"`
	TotalBytes int    `json:"totalBytes"`
}

type draftUploadStatusWire struct {
	Digest        string `json:"digest"`
	Kind          string `json:"kind"`
	ReceivedBytes int    `json:"receivedBytes"`
	TotalBytes    int    `json:"totalBytes"`
}

func validUploadTotal(total int) bool { return total >= 1 && total <= maxUploadedDraftBytes }

// validUploadChunk: offset is a piece boundary inside the content, and only the content's last piece is short.
func validUploadChunk(total, offset, length int) bool {
	return validUploadTotal(total) && offset >= 0 && offset%DraftUploadChunkBytes == 0 && offset < total &&
		length == min(DraftUploadChunkBytes, total-offset)
}

// validUploadStatus: the received prefix ends on a piece boundary, or at the end.
func validUploadStatus(received, total int) bool {
	return validUploadTotal(total) && received >= 0 && received <= total &&
		(received == total || received%DraftUploadChunkBytes == 0)
}

// decodePlatform is NodeSyncPlatformCodec.decodeFamily: closed members, canonical bytes, the family's kind.
func decodePlatform(raw []byte, kind string, v any, wireKind func() string) error {
	if len(raw) > maxCanonicalFamilyBytes || decodeStrict(raw, v) != nil || wireKind() != kind {
		return ErrInvalid
	}
	again, err := canonicalJSON(v)
	if err != nil || !bytes.Equal(again, raw) {
		return ErrInvalid
	}
	return nil
}

func decodeDigest(value string) ([sha256.Size]byte, bool) {
	var digest [sha256.Size]byte
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(raw) != sha256.Size {
		return digest, false
	}
	copy(digest[:], raw)
	return digest, true
}

// EncodeDraftUploadReadRequest is POST /v1/draft-uploads/read's body.
func EncodeDraftUploadReadRequest(digest [sha256.Size]byte, total int) ([]byte, error) {
	if !validUploadTotal(total) {
		return nil, ErrInvalid
	}
	return canonicalJSON(draftUploadReadRequestWire{Digest: b64(digest[:]), Kind: draftUploadReadRequestKind, TotalBytes: total})
}

// DecodeDraftUploadReadRequest reads POST /v1/draft-uploads/read's body (the fake Node's side).
func DecodeDraftUploadReadRequest(raw []byte) ([sha256.Size]byte, int, error) {
	var w draftUploadReadRequestWire
	if err := decodePlatform(raw, draftUploadReadRequestKind, &w, func() string { return w.Kind }); err != nil || !validUploadTotal(w.TotalBytes) {
		return [sha256.Size]byte{}, 0, ErrInvalid
	}
	digest, ok := decodeDigest(w.Digest)
	if !ok {
		return [sha256.Size]byte{}, 0, ErrInvalid
	}
	return digest, w.TotalBytes, nil
}

// EncodeDraftUploadChunk is POST /v1/draft-uploads/chunk's body.
func EncodeDraftUploadChunk(v DraftUploadChunk) ([]byte, error) {
	if !validUploadChunk(v.TotalBytes, v.Offset, len(v.Chunk)) {
		return nil, ErrInvalid
	}
	return canonicalJSON(draftUploadChunkWire{Chunk: b64(v.Chunk), ChunkBytes: len(v.Chunk), Digest: b64(v.Digest[:]),
		Kind: draftUploadChunkKind, Offset: v.Offset, TotalBytes: v.TotalBytes})
}

// DecodeDraftUploadChunk reads POST /v1/draft-uploads/chunk's body.
func DecodeDraftUploadChunk(raw []byte) (DraftUploadChunk, error) {
	var w draftUploadChunkWire
	if err := decodePlatform(raw, draftUploadChunkKind, &w, func() string { return w.Kind }); err != nil ||
		!validUploadChunk(w.TotalBytes, w.Offset, w.ChunkBytes) {
		return DraftUploadChunk{}, ErrInvalid
	}
	digest, ok := decodeDigest(w.Digest)
	chunk, err := base64.RawURLEncoding.Strict().DecodeString(w.Chunk)
	if !ok || err != nil || len(chunk) != w.ChunkBytes {
		return DraftUploadChunk{}, ErrInvalid
	}
	return DraftUploadChunk{Digest: digest, TotalBytes: w.TotalBytes, Offset: w.Offset, Chunk: chunk}, nil
}

// EncodeDraftUploadStatus is the Node's answer to both routes.
func EncodeDraftUploadStatus(v DraftUploadStatus) ([]byte, error) {
	if !validUploadStatus(v.ReceivedBytes, v.TotalBytes) {
		return nil, ErrInvalid
	}
	return canonicalJSON(draftUploadStatusWire{Digest: b64(v.Digest[:]), Kind: draftUploadStatusKind,
		ReceivedBytes: v.ReceivedBytes, TotalBytes: v.TotalBytes})
}

// DecodeDraftUploadStatus reads the Node's answer to both routes.
func DecodeDraftUploadStatus(raw []byte) (DraftUploadStatus, error) {
	var w draftUploadStatusWire
	if err := decodePlatform(raw, draftUploadStatusKind, &w, func() string { return w.Kind }); err != nil ||
		!validUploadStatus(w.ReceivedBytes, w.TotalBytes) {
		return DraftUploadStatus{}, ErrInvalid
	}
	digest, ok := decodeDigest(w.Digest)
	if !ok {
		return DraftUploadStatus{}, ErrInvalid
	}
	return DraftUploadStatus{Digest: digest, ReceivedBytes: w.ReceivedBytes, TotalBytes: w.TotalBytes}, nil
}

// Sender is what an upload needs of a session.
type Sender interface {
	Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error)
}

// UploadDraftContent puts content (a draft's exact RFC 5322 bytes) on the Node as a draft upload and returns its
// SHA-256, which a referenced save names (NodeSyncClient.uploadDraftContent). Content-addressed and resumable: it
// asks the Node how much it already has (all of it after an earlier try, part after a dropped one) and sends only
// the rest, piece by piece; sending a piece again changes nothing. Nothing is kept on the device: resuming is
// asking again. Node answers are *ResponseError: an older Node without uploads answers 404 (KindNotFound); one
// that found other bytes under the digest answers a conflict and dropped the upload.
func UploadDraftContent(ctx context.Context, session Sender, content []byte) ([sha256.Size]byte, error) {
	if !validUploadTotal(len(content)) {
		return [sha256.Size]byte{}, ErrInvalid
	}
	digest := sha256.Sum256(content)
	total := len(content)
	body, err := EncodeDraftUploadReadRequest(digest, total)
	if err != nil {
		return digest, err
	}
	status, err := postUpload(ctx, session, DraftUploadReadPath, body, digest, total)
	if err != nil {
		return digest, err
	}
	// The received prefix always ends on a piece boundary or at the end.
	offset := status.ReceivedBytes - status.ReceivedBytes%DraftUploadChunkBytes
	for !status.Complete() {
		if err := ctx.Err(); err != nil {
			return digest, err
		}
		if offset >= total {
			// Every piece went up and the Node still lacks some: not an answer this client can use.
			return digest, &ResponseError{Kind: KindInvalidResponse}
		}
		end := min(offset+DraftUploadChunkBytes, total)
		body, err := EncodeDraftUploadChunk(DraftUploadChunk{Digest: digest, TotalBytes: total, Offset: offset, Chunk: content[offset:end]})
		if err != nil {
			return digest, err
		}
		if status, err = postUpload(ctx, session, DraftUploadChunkPath, body, digest, total); err != nil {
			return digest, err
		}
		// Normally the next piece; a Node holding more (another try's pieces) skips ahead.
		offset = max(end, status.ReceivedBytes-status.ReceivedBytes%DraftUploadChunkBytes)
	}
	return digest, nil
}

// uploadAttempts is NodeSyncClient's maximumAttempts: an upload request goes at most twice.
const uploadAttempts = 2

// postUpload sends one upload request as NodeSyncClient.execute(retryable: true) does: a dropped connection after
// dispatch (a read: the session replays it or reports it consumed), a transport failure or an unavailable Node is
// asked once more; an unreachable Node, a cancellation or any other answer is returned. The answer must name this
// upload.
func postUpload(ctx context.Context, session Sender, path string, body []byte, digest [sha256.Size]byte, total int) (DraftUploadStatus, error) {
	for attempt := 1; ; attempt++ {
		response, err := session.Send(ctx, nodeclient.Request{Method: "POST", Path: path, Body: body})
		if err == nil && (response.Status < 200 || response.Status > 299) {
			err = NewResponseError(response)
		}
		if err == nil {
			status, decodeErr := DecodeDraftUploadStatus(response.Body)
			if decodeErr != nil || status.Digest != digest || status.TotalBytes != total {
				return DraftUploadStatus{}, invalidResponse(response)
			}
			return status, nil
		}
		if attempt >= uploadAttempts || !retryableUpload(ctx, err) {
			return DraftUploadStatus{}, err
		}
	}
}

func retryableUpload(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var response *ResponseError
	if errors.As(err, &response) {
		return response.Kind == KindProblem && response.Category == ProblemUnavailable
	}
	// Swift's NodeSyncClient.execute retries once after any thrown error except an unreachable Node, a
	// cancellation or a refused session (the same rule as reach's probe).
	switch nodeclient.RefusalOf(err) {
	case nodeclient.RefusalNotAdmitted, nodeclient.RefusalNoSession:
		return false
	}
	return !errors.Is(err, nodeclient.ErrNodeUnreachable) && !errors.Is(err, nodeclient.ErrAuthenticationRejected)
}
