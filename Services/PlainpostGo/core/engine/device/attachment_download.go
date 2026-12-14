package device

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Attachments left for later (issue #60). The sync stores a part over LazyAttachmentBytes without its bytes
// (fetchAttachments); DownloadAttachments reads it from the account's server when the person opens it, or opens the
// message whose body shows it, and stores it. Nothing downloads in the background, and nothing is retried here: a
// download that fails is asked for again by the next open.

// AttachmentDownload names what to download: PartPaths of a message, or with InlineWithin above zero the images its
// body can show inline (image parts of at most that many bytes, the host's inline bound).
type AttachmentDownload struct {
	AccountID    string
	MessageID    string
	PartPaths    []string
	InlineWithin int64
}

// The outcomes of a download.
const (
	// AttachmentsDownloaded: every part asked for is on the device (downloaded now, or it was already).
	AttachmentsDownloaded = "downloaded"
	// AttachmentsUnavailable: the server could not be read now (offline, a sign-in it refused, a failed read). The
	// parts not in Stored are still waiting, and opening them again tries again.
	AttachmentsUnavailable = "unavailable"
	// AttachmentsGone: the server has no copy of the message any more, so a part still waiting can't be downloaded.
	AttachmentsGone = "gone"
)

// AttachmentDownloadResult is the outcome, the parts stored by this call, and the seq of the last change they
// logged (zero when none was stored).
type AttachmentDownloadResult struct {
	Outcome string
	Stored  []string
	Seq     int64
}

// DownloadAttachments downloads the parts request names that still wait for their bytes, from any copy of the
// message the account's server holds, and stores each as it arrives. It is a pass like a sync: a suspend or Close
// stops it, and what it stored stays.
func (e *Engine) DownloadAttachments(ctx context.Context, request AttachmentDownload) (AttachmentDownloadResult, error) {
	run, done, err := e.begin(ctx)
	if err != nil {
		return AttachmentDownloadResult{}, err
	}
	defer done()
	pending, err := e.cfg.Store.PendingAttachments(run, request.MessageID, request.PartPaths, request.InlineWithin)
	if err != nil {
		return AttachmentDownloadResult{}, err
	}
	result := AttachmentDownloadResult{Outcome: AttachmentsDownloaded, Stored: []string{}}
	if len(pending) == 0 {
		return result, nil
	}
	copies, err := e.cfg.Store.Memberships(run, sqlite.MembershipQuery{Pick: sqlite.PickCopies, MessageID: request.MessageID})
	if err != nil {
		return AttachmentDownloadResult{}, err
	}
	var refs []provider.ProviderMessageRef
	for _, copy := range copies {
		if copy.AccountID == request.AccountID && copy.UIDValidity > 0 && copy.UID > 0 {
			refs = append(refs, provider.ProviderMessageRef{
				Mailbox: mailboxRef(request.AccountID, copy.MailboxPath, uint32(copy.UIDValidity)), RawID: strconv.FormatInt(copy.UID, 10)})
		}
	}
	if len(refs) == 0 {
		result.Outcome = AttachmentsGone
		return result, nil
	}
	gone := false
	var storeErr error
	err = e.withSession(run, request.AccountID, func(session provider.ProviderSession) error {
		for _, part := range pending {
			payload, found, err := downloadPart(run, session, refs, part.PartPath)
			if err != nil {
				return err
			}
			if !found {
				gone = true
				continue
			}
			digest := sha256.Sum256(payload)
			seq, err := e.cfg.Store.StoreAttachmentPayload(run, request.MessageID, part.PartPath, payload, hex.EncodeToString(digest[:]))
			if err != nil {
				storeErr = err
				return err
			}
			if seq > 0 {
				result.Stored, result.Seq = append(result.Stored, part.PartPath), seq
			}
		}
		return nil
	})
	switch {
	case err == nil && gone:
		result.Outcome = AttachmentsGone
	case err == nil:
	case run.Err() != nil:
		return AttachmentDownloadResult{}, context.Cause(run)
	case errors.Is(err, store.ErrInvalidAttachments), errors.Is(err, errAttachmentTooLarge):
		// The part is larger than a message's attachments may be: it can't be kept, whatever is tried.
		result.Outcome = AttachmentsGone
	case storeErr != nil:
		return AttachmentDownloadResult{}, storeErr
	default:
		// Whatever the server, the network or the sign-in did: not now. The next open asks again.
		e.log("device attachments: a download could not read the server")
		result.Outcome = AttachmentsUnavailable
	}
	return result, nil
}

var errAttachmentTooLarge = errors.New("the attachment is over the size limit")

// downloadPart reads one part from the first of the message's copies that still has it. found is false when no
// copy does (each is gone from its mailbox, or its mailbox is).
func downloadPart(ctx context.Context, session provider.ProviderSession, refs []provider.ProviderMessageRef, path string) (payload []byte, found bool, err error) {
	for _, ref := range refs {
		payload, err := fetchPartPayload(ctx, session, ref, path)
		if err == nil {
			if len(payload) == 0 {
				continue // a copy that reads as nothing is no copy of this part
			}
			if len(payload) > maxAttachmentBytes {
				return nil, false, errAttachmentTooLarge
			}
			return payload, true, nil
		}
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		var providerErr *provider.ProviderError
		if errors.As(err, &providerErr) && providerErr.Tag == provider.TagNotFound {
			continue
		}
		return nil, false, err
	}
	return nil, false, nil
}
