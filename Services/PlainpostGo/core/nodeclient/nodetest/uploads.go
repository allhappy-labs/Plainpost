package nodetest

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"sync"
)

// Draft uploads as the Node serves them (internal/node/clientapi/draft_upload_wire.go over
// postgres/draft_uploads.go): POST /v1/draft-uploads/read and /chunk, keyed by (SHA-256, total bytes). Chunks
// may arrive in any order; the answer is the contiguous received prefix, which equals the total only once the
// bytes hash to the digest. A chunk with other bytes at a stored offset is 409 draft_upload_chunk_conflict; the
// chunk that completes bytes that don't match their digest drops the upload, 409 draft_upload_digest_mismatch; a
// new upload past the account's pending bound is 409 draft_upload_quota. A referenced save_draft reads its
// completed upload (a missing one is conflicted) and uses it up. RefuseDraftUploads makes an older Node: 404.

const (
	uploadChunkBytes       = 512 << 10
	maxUploadedDraftBytes  = 36_700_160
	maxPendingUploadBytes  = 160 << 20
	reasonUploadQuota      = "draft_upload_quota"
	reasonUploadMismatch   = "draft_upload_digest_mismatch"
	reasonUploadConflict   = "draft_upload_chunk_conflict"
	draftUploadStatusKind  = "node-sync.draft-upload.v1"
	draftUploadReadKind    = "node-sync.draft-upload-read-request.v1"
	draftUploadChunkKind   = "node-sync.draft-upload-chunk.v1"
	draftUploadsCapability = "draft_uploads.v1"
)

type uploadKey struct {
	digest [sha256.Size]byte
	total  int
}

type upload struct {
	chunks   map[int][]byte
	complete bool
}

// UploadFailure is a scripted answer to the chunk that would complete an upload.
type UploadFailure struct {
	Category, Reason string
}

type uploadState struct {
	mu          sync.Mutex
	refuse      bool
	uploads     map[uploadKey]*upload
	chunkPosts  int
	completions []UploadFailure
	referenced  map[string][]byte
}

func (s *uploadState) init() {
	s.uploads = map[uploadKey]*upload{}
	s.referenced = map[string][]byte{}
}

// DraftUploadsCapability is the feature a Node with draft uploads lists.
const DraftUploadsCapability = draftUploadsCapability

// RefuseDraftUploads makes the Node one from before draft uploads: both routes answer 404.
func (n *Node) RefuseDraftUploads(value bool) {
	n.uploads.mu.Lock()
	defer n.uploads.mu.Unlock()
	n.uploads.refuse = value
}

// FailUploadCompletions answers each of the next chunks that would complete an upload with failure's problem
// (nothing is stored; a digest mismatch also drops the upload, as the Node does).
func (n *Node) FailUploadCompletions(failure UploadFailure, times int) {
	n.uploads.mu.Lock()
	defer n.uploads.mu.Unlock()
	for range times {
		n.uploads.completions = append(n.uploads.completions, failure)
	}
}

// TruncateUploads keeps only each upload's first bytes (whole chunks): a dropped upload the Node held in part.
func (n *Node) TruncateUploads(keep int) {
	n.uploads.mu.Lock()
	defer n.uploads.mu.Unlock()
	for _, value := range n.uploads.uploads {
		value.complete = false
		for offset := range value.chunks {
			if offset >= keep {
				delete(value.chunks, offset)
			}
		}
	}
}

// DropUploads forgets every upload (they expired).
func (n *Node) DropUploads() {
	n.uploads.mu.Lock()
	defer n.uploads.mu.Unlock()
	clear(n.uploads.uploads)
}

// UploadChunkPosts is how many chunk requests reached the route.
func (n *Node) UploadChunkPosts() int {
	n.uploads.mu.Lock()
	defer n.uploads.mu.Unlock()
	return n.uploads.chunkPosts
}

// ReferencedSave is the bytes the last referenced save of draftID saved.
func (n *Node) ReferencedSave(draftID string) ([]byte, bool) {
	n.uploads.mu.Lock()
	defer n.uploads.mu.Unlock()
	content, ok := n.uploads.referenced[draftID]
	return content, ok
}

func (u *upload) received(total int) int {
	if u == nil {
		return 0
	}
	if u.complete {
		return total
	}
	offset := 0
	for offset < total {
		if _, ok := u.chunks[offset]; !ok {
			break
		}
		offset += uploadChunkBytes
	}
	return min(offset, total)
}

func (u *upload) assembled(total int) []byte {
	content := make([]byte, 0, total)
	for offset := 0; offset < total; offset += uploadChunkBytes {
		content = append(content, u.chunks[offset]...)
	}
	return content
}

func b64url(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

func uploadDigest(value string) ([sha256.Size]byte, bool) {
	var digest [sha256.Size]byte
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(raw) != sha256.Size {
		return digest, false
	}
	copy(digest[:], raw)
	return digest, true
}

func validUploadChunk(total, offset, length int) bool {
	return total >= 1 && total <= maxUploadedDraftBytes && offset >= 0 && offset%uploadChunkBytes == 0 && offset < total &&
		length == min(uploadChunkBytes, total-offset)
}

func (n *Node) serveDraftUpload(writer http.ResponseWriter, request *http.Request, body []byte, chunk bool) {
	s := &n.uploads
	s.mu.Lock()
	refuse := s.refuse
	s.mu.Unlock()
	if refuse {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	if !requireMethod(writer, request, http.MethodPost) {
		return
	}
	var key uploadKey
	var offset int
	var piece []byte
	if chunk {
		var w struct {
			Chunk      string `json:"chunk"`
			ChunkBytes int    `json:"chunkBytes"`
			Digest     string `json:"digest"`
			Kind       string `json:"kind"`
			Offset     int    `json:"offset"`
			TotalBytes int    `json:"totalBytes"`
		}
		digest, ok := [sha256.Size]byte{}, false
		if decodeStrict(body, &w) == nil && w.Kind == draftUploadChunkKind && validUploadChunk(w.TotalBytes, w.Offset, w.ChunkBytes) {
			digest, ok = uploadDigest(w.Digest)
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(w.Chunk)
		if !ok || err != nil || len(raw) != w.ChunkBytes {
			writeProblem(writer, ProblemInvalidRequest, "")
			return
		}
		key, offset, piece = uploadKey{digest: digest, total: w.TotalBytes}, w.Offset, raw
	} else {
		var w struct {
			Digest     string `json:"digest"`
			Kind       string `json:"kind"`
			TotalBytes int    `json:"totalBytes"`
		}
		digest, ok := [sha256.Size]byte{}, false
		if decodeStrict(body, &w) == nil && w.Kind == draftUploadReadKind && w.TotalBytes >= 1 && w.TotalBytes <= maxUploadedDraftBytes {
			digest, ok = uploadDigest(w.Digest)
		}
		if !ok {
			writeProblem(writer, ProblemInvalidRequest, "")
			return
		}
		key = uploadKey{digest: digest, total: w.TotalBytes}
	}

	s.mu.Lock()
	current := s.uploads[key]
	if chunk {
		s.chunkPosts++
		if current == nil {
			pending := key.total
			for other := range s.uploads {
				pending += other.total
			}
			if pending > maxPendingUploadBytes {
				s.mu.Unlock()
				writeProblem(writer, ProblemConflict, reasonUploadQuota)
				return
			}
			current = &upload{chunks: map[int][]byte{}}
			s.uploads[key] = current
		}
		if stored, ok := current.chunks[offset]; ok {
			if !bytes.Equal(stored, piece) {
				s.mu.Unlock()
				writeProblem(writer, ProblemConflict, reasonUploadConflict)
				return
			}
		} else {
			completes := len(current.chunks)+1 == (key.total+uploadChunkBytes-1)/uploadChunkBytes
			if completes && len(s.completions) > 0 {
				failure := s.completions[0]
				s.completions = s.completions[1:]
				if failure.Reason == reasonUploadMismatch {
					delete(s.uploads, key)
				}
				s.mu.Unlock()
				writeProblem(writer, failure.Category, failure.Reason)
				return
			}
			current.chunks[offset] = append([]byte(nil), piece...)
			if completes {
				if sha256.Sum256(current.assembled(key.total)) != key.digest {
					delete(s.uploads, key)
					s.mu.Unlock()
					writeProblem(writer, ProblemConflict, reasonUploadMismatch)
					return
				}
				current.complete = true
			}
		}
	}
	received := current.received(key.total)
	s.mu.Unlock()
	writeJSON(writer, []byte(`{"digest":"`+b64url(key.digest[:])+`","kind":"`+draftUploadStatusKind+`","receivedBytes":`+
		strconv.Itoa(received)+`,"totalBytes":`+strconv.Itoa(key.total)+`}`))
}

// referencedUpload is a referenced save_draft's completed upload key; false when there is none (the Node settles the
// save conflicted).
func (n *Node) referencedUpload(digest *string, total int) (uploadKey, bool) {
	if digest == nil {
		return uploadKey{}, false
	}
	value, ok := uploadDigest(*digest)
	if !ok {
		return uploadKey{}, false
	}
	key := uploadKey{digest: value, total: total}
	s := &n.uploads
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.uploads[key]
	return key, current != nil && current.complete
}

// takeReferenced saves a referenced save_draft's bytes from its upload, which the save uses up (the Node's SaveDraft).
func (n *Node) takeReferenced(draftID string, key uploadKey) {
	s := &n.uploads
	s.mu.Lock()
	defer s.mu.Unlock()
	if current := s.uploads[key]; current != nil && current.complete {
		s.referenced[draftID] = current.assembled(key.total)
		delete(s.uploads, key)
	}
}
