package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	heldDraftReadRequestKind  = "node-sync.held-draft-read-request.v1"
	heldDraftKind             = "node-sync.held-draft.v1"
	heldDraftChunkRequestKind = "node-sync.held-draft-chunk-request.v1"
	heldDraftChunkKind        = "node-sync.held-draft-chunk.v1"
)

// HeldDraftReadRequest names a draft an active scheduled_send job holds.
type HeldDraftReadRequest struct {
	LogicalMailboxID identity.LogicalMailboxID
	DraftID          string
}

// HeldDraft is a held draft's full composition in save_draft's encoding: the exact RFC 5322
// bytes (attachments are MIME parts in them), the envelope-only Bcc, the Markdown source
// when the save carried one (Task 1a; nil from older clients), and the revision a save
// must expect.
//
// A draft whose bytes and source together exceed the inline cap (maxRFC5322Bytes) comes
// back in the referenced form instead: RFC5322 is nil, RFC5322Digest is the SHA-256 of the
// RFC5322Bytes-long content, and the client reads that content with held-draft chunk
// reads at the same revision. The source stays inline (at most 96 KiB).
type HeldDraft struct {
	DraftID       string
	Revision      string
	RFC5322       []byte
	RFC5322Bytes  uint32
	RFC5322Digest []byte
	BCC           []string
	BodyMarkdown  []byte
}

// HeldDraftChunkRequest asks for the draftUploadChunkBytes-long piece at Offset of a held
// draft's RFC 5322 content, at the revision its held-draft read reported.
type HeldDraftChunkRequest struct {
	LogicalMailboxID identity.LogicalMailboxID
	DraftID          string
	Revision         string
	Offset           uint32
}

// HeldDraftChunk is min(draftUploadChunkBytes, total-Offset) bytes from Offset.
type HeldDraftChunk struct {
	Offset uint32
	Chunk  []byte
}

type heldDraftReadRequestWire struct {
	DraftID          string `json:"draftID"`
	Kind             string `json:"kind"`
	LogicalMailboxID string `json:"logicalMailboxID"`
}

type heldDraftWire struct {
	BCC               []string `json:"bcc,omitempty"`
	BodyMarkdown      string   `json:"bodyMarkdown,omitempty"`
	BodyMarkdownBytes uint32   `json:"bodyMarkdownBytes,omitempty"`
	DraftID           string   `json:"draftID"`
	Kind              string   `json:"kind"`
	Revision          string   `json:"revision"`
	RFC5322           string   `json:"rfc5322,omitempty"`
	RFC5322Bytes      uint32   `json:"rfc5322Bytes"`
	RFC5322Digest     string   `json:"rfc5322Digest,omitempty"`
}

type heldDraftChunkRequestWire struct {
	DraftID          string `json:"draftID"`
	Kind             string `json:"kind"`
	LogicalMailboxID string `json:"logicalMailboxID"`
	Offset           uint32 `json:"offset"`
	Revision         string `json:"revision"`
}

type heldDraftChunkWire struct {
	Chunk      string `json:"chunk"`
	ChunkBytes uint32 `json:"chunkBytes"`
	Kind       string `json:"kind"`
	Offset     uint32 `json:"offset"`
}

func DecodeHeldDraftReadRequestV1(raw []byte) (HeldDraftReadRequest, error) {
	var w heldDraftReadRequestWire
	if err := decodePlatformFamily(raw, heldDraftReadRequestKind, &w); err != nil || !validIdentifier(w.DraftID) {
		return HeldDraftReadRequest{}, invalid("held draft read request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return HeldDraftReadRequest{}, err
	}
	return HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: w.DraftID}, nil
}

func EncodeHeldDraftReadRequestV1(v HeldDraftReadRequest) ([]byte, error) {
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil || !validIdentifier(v.DraftID) {
		return nil, invalid("held draft read request")
	}
	return encodePlatformFamily(heldDraftReadRequestKind, heldDraftReadRequestWire{DraftID: v.DraftID, Kind: heldDraftReadRequestKind, LogicalMailboxID: logical})
}

func DecodeHeldDraftV1(raw []byte) (HeldDraft, error) {
	var w heldDraftWire
	if err := decodePlatformFamily(raw, heldDraftKind, &w); err != nil || !validIdentifier(w.DraftID) || !validDecimal(w.Revision, true) {
		return HeldDraft{}, invalid("held draft")
	}
	var content, digest []byte
	var err error
	switch {
	case w.RFC5322 != "" && w.RFC5322Digest == "":
		content, err = base64.RawURLEncoding.Strict().DecodeString(w.RFC5322)
		if err != nil || len(content) == 0 || uint64(len(content)) != uint64(w.RFC5322Bytes) {
			return HeldDraft{}, invalid("held draft content")
		}
	case w.RFC5322 == "" && w.RFC5322Digest != "":
		digest, err = decodeBase64URL(w.RFC5322Digest)
		if err != nil || len(digest) != sha256.Size {
			return HeldDraft{}, invalid("held draft digest")
		}
	default:
		return HeldDraft{}, invalid("held draft content")
	}
	var markdown []byte
	if w.BodyMarkdown != "" || w.BodyMarkdownBytes != 0 {
		markdown, err = base64.RawURLEncoding.DecodeString(w.BodyMarkdown)
		if err != nil || len(markdown) == 0 || uint64(len(markdown)) != uint64(w.BodyMarkdownBytes) {
			return HeldDraft{}, invalid("held draft markdown")
		}
	}
	value := HeldDraft{DraftID: w.DraftID, Revision: w.Revision, RFC5322: content, RFC5322Bytes: w.RFC5322Bytes, RFC5322Digest: digest, BCC: w.BCC, BodyMarkdown: markdown}
	if !heldDraftWithinCap(value) {
		return HeldDraft{}, invalid("held draft content")
	}
	return value, nil
}

// heldDraftWithinCap is save_draft's content rule (validSaveDraftContent). Inline: bytes
// and Markdown source together within maxRFC5322Bytes. Referenced: a digest of an
// RFC5322Bytes-long content no larger than maxDraftBytes, the source within 96 KiB, and
// only when the inline form would not fit, so each draft has exactly one encoding. An
// inline value's RFC5322Bytes is ignored: the encoding is len(RFC5322).
func heldDraftWithinCap(v HeldDraft) bool {
	if v.RFC5322Digest != nil {
		return v.RFC5322 == nil && validSaveDraftContent(nil, v.RFC5322Bytes, v.RFC5322Digest, v.BodyMarkdown) && uint64(v.RFC5322Bytes)+uint64(len(v.BodyMarkdown)) > maxRFC5322Bytes
	}
	return validSaveDraftContent(v.RFC5322, uint32(len(v.RFC5322)), nil, v.BodyMarkdown)
}

func EncodeHeldDraftV1(v HeldDraft) ([]byte, error) {
	if !validIdentifier(v.DraftID) || !validDecimal(v.Revision, true) || !heldDraftWithinCap(v) {
		return nil, invalid("held draft")
	}
	wire := heldDraftWire{BCC: v.BCC, DraftID: v.DraftID, Kind: heldDraftKind, Revision: v.Revision, RFC5322Bytes: v.RFC5322Bytes}
	if v.RFC5322Digest != nil {
		wire.RFC5322Digest = base64.RawURLEncoding.EncodeToString(v.RFC5322Digest)
	} else {
		wire.RFC5322 = base64.RawURLEncoding.EncodeToString(v.RFC5322)
		wire.RFC5322Bytes = uint32(len(v.RFC5322))
	}
	if len(v.BodyMarkdown) > 0 {
		wire.BodyMarkdown = base64.RawURLEncoding.EncodeToString(v.BodyMarkdown)
		wire.BodyMarkdownBytes = uint32(len(v.BodyMarkdown))
	}
	return encodePlatformFamily(heldDraftKind, wire)
}

type HeldDraftReader interface {
	ReadHeldDraft(context.Context, sessionauth.Principal, HeldDraftReadRequest) (HeldDraft, error)
}

type heldDraftStore interface {
	ReadDraft(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, error)
	ScheduledSendHolder(ctx context.Context, account identity.AccountID, draft mail.DraftID) (string, bool, error)
}

type heldDraftReader struct{ store heldDraftStore }

// readHeldDraft serves only a saved draft of that logical mailbox that an active
// scheduled_send job holds; anything else is "not found", so this is never a general draft
// download. "Saved" is appended, or append_pending: an edit the Node took
// (mutation/service.go:1093) and hasn't filed in the provider's Drafts yet. Its bytes and
// revision are already the latest, and another device must be able to open it.
func (r heldDraftReader) readHeldDraft(ctx context.Context, account identity.AccountID, request HeldDraftReadRequest) (HeldDraft, error) {
	if r.store == nil {
		return HeldDraft{}, serviceProblem(ProblemUnavailable)
	}
	draft, size, err := r.readDraftHead(ctx, account, mail.DraftID(request.DraftID))
	if errors.Is(err, mail.ErrNotFound) {
		return HeldDraft{}, errDraftNotFound
	}
	if err != nil {
		return HeldDraft{}, serviceProblem(ProblemUnavailable)
	}
	saved := draft.SyncState == mail.DraftAppended || draft.SyncState == mail.DraftAppendPending
	if draft.LogicalMailbox != request.LogicalMailboxID || !saved || draft.DeletedAt != nil || size == 0 {
		return HeldDraft{}, errDraftNotFound
	}
	if _, held, err := r.store.ScheduledSendHolder(ctx, account, draft.ID); err != nil {
		return HeldDraft{}, serviceProblem(ProblemUnavailable)
	} else if !held {
		return HeldDraft{}, errDraftNotFound
	}
	bcc := make([]string, 0, len(draft.BCC))
	for _, address := range draft.BCC {
		bcc = append(bcc, address.Mailbox)
	}
	if len(bcc) == 0 {
		bcc = nil
	}
	var markdown []byte
	if draft.MarkdownBody != "" {
		markdown = []byte(draft.MarkdownBody)
	}
	held := HeldDraft{DraftID: string(draft.ID), Revision: strconv.FormatUint(draft.Revision, 10), RFC5322Bytes: uint32(size), BCC: bcc, BodyMarkdown: markdown}
	if size+int64(len(markdown)) <= maxRFC5322Bytes {
		if int64(len(draft.RFC5322)) != size {
			return HeldDraft{}, serviceProblem(ProblemUnavailable)
		}
		held.RFC5322 = draft.RFC5322
	} else {
		held.RFC5322Digest = append([]byte(nil), draft.ContentDigest...)
	}
	return held, nil
}

// heldDraftHeadStore is the repository's narrow read: a held draft read by reference never
// loads its content. A store without it (test doubles) is read whole.
type heldDraftHeadStore interface {
	ReadDraftHead(ctx context.Context, account identity.AccountID, id mail.DraftID, inlineBytes int64) (postgres.DraftHead, error)
}

// readDraftHead is the draft with its content only when the read carries it inline
// (content and Markdown within maxRFC5322Bytes), and the content's size.
func (r heldDraftReader) readDraftHead(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, int64, error) {
	if narrow, ok := r.store.(heldDraftHeadStore); ok {
		head, err := narrow.ReadDraftHead(ctx, account, id, maxRFC5322Bytes)
		return head.Draft, head.RFC5322Bytes, err
	}
	draft, err := r.store.ReadDraft(ctx, account, id)
	return draft, int64(len(draft.RFC5322)), err
}

// heldDraftRangeStore is the repository's range read: a chunk read never loads a 35 MiB
// draft whole. A store without it (test doubles) is read whole and sliced.
type heldDraftRangeStore interface {
	ReadDraftContentRange(ctx context.Context, account identity.AccountID, id mail.DraftID, offset, length int64) (postgres.DraftContentRange, error)
}

// readHeldDraftChunk serves one chunk of a held draft's content under the read's rule (a
// saved draft of that logical mailbox an active scheduled_send job holds) and only at the
// draft's current revision: a newer save is "not found", and the client reads it again.
func (r heldDraftReader) readHeldDraftChunk(ctx context.Context, account identity.AccountID, request HeldDraftChunkRequest) (HeldDraftChunk, error) {
	if r.store == nil {
		return HeldDraftChunk{}, serviceProblem(ProblemUnavailable)
	}
	revision, err := strconv.ParseUint(request.Revision, 10, 64)
	if err != nil {
		return HeldDraftChunk{}, serviceProblem(ProblemInvalidRequest)
	}
	var current HeldDraftChunk
	var state mail.DraftSyncState
	var logical []byte
	var deleted bool
	var total, draftRevision uint64
	if ranged, ok := r.store.(heldDraftRangeStore); ok {
		value, err := ranged.ReadDraftContentRange(ctx, account, mail.DraftID(request.DraftID), int64(request.Offset), draftUploadChunkBytes)
		if errors.Is(err, mail.ErrNotFound) {
			return HeldDraftChunk{}, errDraftNotFound
		}
		if err != nil {
			return HeldDraftChunk{}, serviceProblem(ProblemUnavailable)
		}
		current = HeldDraftChunk{Offset: request.Offset, Chunk: value.Chunk}
		state, logical, deleted, total, draftRevision = value.SyncState, value.LogicalMailbox, value.Deleted, uint64(value.TotalBytes), value.Revision
	} else {
		draft, err := r.store.ReadDraft(ctx, account, mail.DraftID(request.DraftID))
		if errors.Is(err, mail.ErrNotFound) {
			return HeldDraftChunk{}, errDraftNotFound
		}
		if err != nil {
			return HeldDraftChunk{}, serviceProblem(ProblemUnavailable)
		}
		if int(request.Offset) < len(draft.RFC5322) {
			current = HeldDraftChunk{Offset: request.Offset, Chunk: draft.RFC5322[request.Offset:min(len(draft.RFC5322), int(request.Offset)+draftUploadChunkBytes)]}
		}
		state, logical, deleted, total, draftRevision = draft.SyncState, draft.LogicalMailbox.Bytes(), draft.DeletedAt != nil, uint64(len(draft.RFC5322)), draft.Revision
	}
	saved := state == mail.DraftAppended || state == mail.DraftAppendPending
	if !bytes.Equal(logical, request.LogicalMailboxID.Bytes()) || !saved || deleted || total == 0 || draftRevision != revision {
		return HeldDraftChunk{}, errDraftNotFound
	}
	if uint64(request.Offset) >= total || uint64(len(current.Chunk)) != min(total-uint64(request.Offset), draftUploadChunkBytes) {
		return HeldDraftChunk{}, serviceProblem(ProblemInvalidRequest)
	}
	if _, held, err := r.store.ScheduledSendHolder(ctx, account, mail.DraftID(request.DraftID)); err != nil {
		return HeldDraftChunk{}, serviceProblem(ProblemUnavailable)
	} else if !held {
		return HeldDraftChunk{}, errDraftNotFound
	}
	return current, nil
}

func (service *Service) ReadHeldDraft(ctx context.Context, principal sessionauth.Principal, request HeldDraftReadRequest) (HeldDraft, error) {
	if err := validatePrincipal(principal); err != nil {
		return HeldDraft{}, err
	}
	if service == nil || service.currentAuthority == nil {
		return HeldDraft{}, serviceProblem(ProblemUnavailable)
	}
	if err := service.requireCurrentPolicyAuthority(ctx, principal); err != nil {
		return HeldDraft{}, err
	}
	return service.heldDrafts.readHeldDraft(ctx, principal.AccountID, request)
}

var _ HeldDraftReader = (*Service)(nil)

// HeldDraftChunkReader is the optional chunk read of a referenced held draft. Separate
// from HeldDraftReader so the closed test doubles stay closed.
type HeldDraftChunkReader interface {
	ReadHeldDraftChunk(context.Context, sessionauth.Principal, HeldDraftChunkRequest) (HeldDraftChunk, error)
}

func (service *Service) ReadHeldDraftChunk(ctx context.Context, principal sessionauth.Principal, request HeldDraftChunkRequest) (HeldDraftChunk, error) {
	if err := validatePrincipal(principal); err != nil {
		return HeldDraftChunk{}, err
	}
	if service == nil || service.currentAuthority == nil {
		return HeldDraftChunk{}, serviceProblem(ProblemUnavailable)
	}
	if err := service.requireCurrentPolicyAuthority(ctx, principal); err != nil {
		return HeldDraftChunk{}, err
	}
	return service.heldDrafts.readHeldDraftChunk(ctx, principal.AccountID, request)
}

var _ HeldDraftChunkReader = (*Service)(nil)

func DecodeHeldDraftChunkRequestV1(raw []byte) (HeldDraftChunkRequest, error) {
	var w heldDraftChunkRequestWire
	if err := decodePlatformFamily(raw, heldDraftChunkRequestKind, &w); err != nil || !validIdentifier(w.DraftID) || !validDecimal(w.Revision, false) || w.Offset%draftUploadChunkBytes != 0 || w.Offset >= maxDraftBytes {
		return HeldDraftChunkRequest{}, invalid("held draft chunk request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return HeldDraftChunkRequest{}, err
	}
	return HeldDraftChunkRequest{LogicalMailboxID: logical, DraftID: w.DraftID, Revision: w.Revision, Offset: w.Offset}, nil
}

func EncodeHeldDraftChunkRequestV1(v HeldDraftChunkRequest) ([]byte, error) {
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil || !validIdentifier(v.DraftID) || !validDecimal(v.Revision, false) || v.Offset%draftUploadChunkBytes != 0 || v.Offset >= maxDraftBytes {
		return nil, invalid("held draft chunk request")
	}
	return encodePlatformFamily(heldDraftChunkRequestKind, heldDraftChunkRequestWire{DraftID: v.DraftID, Kind: heldDraftChunkRequestKind, LogicalMailboxID: logical, Offset: v.Offset, Revision: v.Revision})
}

func validHeldDraftChunk(v HeldDraftChunk) bool {
	return len(v.Chunk) > 0 && len(v.Chunk) <= draftUploadChunkBytes && v.Offset%draftUploadChunkBytes == 0 && uint64(v.Offset)+uint64(len(v.Chunk)) <= maxDraftBytes
}

func DecodeHeldDraftChunkV1(raw []byte) (HeldDraftChunk, error) {
	var w heldDraftChunkWire
	if err := decodePlatformFamily(raw, heldDraftChunkKind, &w); err != nil {
		return HeldDraftChunk{}, invalid("held draft chunk")
	}
	chunk, err := decodeBase64URL(w.Chunk)
	if err != nil || uint64(len(chunk)) != uint64(w.ChunkBytes) {
		return HeldDraftChunk{}, invalid("held draft chunk bytes")
	}
	value := HeldDraftChunk{Offset: w.Offset, Chunk: chunk}
	if !validHeldDraftChunk(value) {
		return HeldDraftChunk{}, invalid("held draft chunk")
	}
	return value, nil
}

func EncodeHeldDraftChunkV1(v HeldDraftChunk) ([]byte, error) {
	if !validHeldDraftChunk(v) {
		return nil, invalid("held draft chunk")
	}
	return encodePlatformFamily(heldDraftChunkKind, heldDraftChunkWire{Chunk: base64.RawURLEncoding.EncodeToString(v.Chunk), ChunkBytes: uint32(len(v.Chunk)), Kind: heldDraftChunkKind, Offset: v.Offset})
}

func serveHeldDraftChunkHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	reader, ok := dependencies.Service.(HeldDraftChunkReader)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	raw, ok := readHTTPJSON(writer, request)
	if !ok {
		return
	}
	value, err := DecodeHeldDraftChunkRequestV1(raw)
	if err != nil {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	result, err := reader.ReadHeldDraftChunk(request.Context(), principal, value)
	if errors.Is(err, errDraftNotFound) {
		writeHTTPProblem(writer, http.StatusNotFound, ProblemConflict)
		return
	}
	writeHTTPJSONResult(writer, result, err, EncodeHeldDraftChunkV1)
}

func serveHeldDraftReadHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	reader, ok := dependencies.Service.(HeldDraftReader)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	raw, ok := readHTTPJSON(writer, request)
	if !ok {
		return
	}
	value, err := DecodeHeldDraftReadRequestV1(raw)
	if err != nil {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	result, err := reader.ReadHeldDraft(request.Context(), principal, value)
	if errors.Is(err, errDraftNotFound) {
		writeHTTPProblem(writer, http.StatusNotFound, ProblemConflict)
		return
	}
	writeHTTPJSONResult(writer, result, err, EncodeHeldDraftV1)
}
