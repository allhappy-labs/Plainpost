package wire

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/policy/draftsync"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Session is what the encoder needs of a nodeclient.Session (core/nodeclient/lane.go).
type Session interface {
	Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error)
	SetAuthorityEpoch(logical identity.LogicalMailboxID, epoch uint64)
	SignMutation(ctx context.Context, logical identity.LogicalMailboxID, idempotencyKey string, variant []byte, actor activity.OperationActor) ([]byte, error)
}

// IntentKind names a mail intent (Swift's MailMutationIntent cases).
type IntentKind string

const (
	IntentSetRead     IntentKind = "setRead"
	IntentArchive     IntentKind = "archive"
	IntentDelete      IntentKind = "delete"
	IntentSetLabels   IntentKind = "setLabels"
	IntentSetFlagged  IntentKind = "setFlagged"
	IntentMove        IntentKind = "move"
	IntentSaveDraft   IntentKind = "saveDraft"
	IntentSend        IntentKind = "send"
	IntentDeleteDraft IntentKind = "deleteDraft"
)

// Intent is Swift's MailMutationIntent: Kind says which members are read.
type Intent struct {
	Kind                    IntentKind
	MessageIDs              []string
	Read, Flagged           bool
	AddLabels, RemoveLabels []string
	Path                    string // move
	Draft                   *Draft // saveDraft, send
	DraftID                 string // deleteDraft
	// Actor is who the change is for (node-sync.operation.v2): the journaled actor of a PerformAction, an
	// agent run's or a rule's. The zero value is the person's own change.
	Actor activity.OperationActor
}

// Draft is what the encoder renders (compose.Render with compose.StableSaveDateHeader, draft-render-v1).
type Draft struct {
	ID, From           string
	To, Cc, Bcc        []string
	Subject, BodyPlain string
	BodyMarkdown       *string
	InReplyTo          *string
	References         []string
	// Attachments and RecipientNames render as Swift's DraftRenderer renders the whole Draft: the saved bytes carry
	// the attachments (what makes most drafts large) and the recipients' display names.
	Attachments    []compose.Attachment
	RecipientNames map[string]string
}

// EncodeError is an authoritative refusal before signing (encoder-v1's refused {error, message}): Kind is
// validationFailed, notFound or draftRefusal; Message the copy. Swift's router fails a row on notFound and
// draftRefusal with Message and treats validationFailed as "not reachable now"
// (MailIntentRouter.classifyEncodeFailure). Node answers to the encoder's reads are *ResponseError
// (a draft the Node doesn't have is Kind notFound there); anything else (lane, transport, custody) is
// returned as it came.
type EncodeError struct{ Kind, Message string }

func (e *EncodeError) Error() string { return "wire: " + e.Kind + ": " + e.Message }

// EncodeError kinds.
const (
	ErrorValidationFailed = "validationFailed"
	ErrorNotFound         = "notFound"
	ErrorDraftRefusal     = "draftRefusal"
)

// Wording is PlainpostNodeWording: a self-hosted Node ("your server") or the hosted Plainpost Sync.
type Wording struct{ Hosted bool }

const productName = "Plainpost Sync"

func (w Wording) theName() string {
	if w.Hosted {
		return productName
	}
	return "your server"
}

func (w Wording) theNameCapitalized() string {
	if w.Hosted {
		return productName
	}
	return "Your server"
}

func (w Wording) yourNameCapitalized() string {
	if w.Hosted {
		return productName
	}
	return "Your own server"
}

func (w Wording) yourName() string {
	if w.Hosted {
		return productName
	}
	return "your own server"
}

// TooLargeToScheduleMessage refuses a Send Later save whose Markdown source passes what a referenced save
// carries.
const TooLargeToScheduleMessage = "This message is too large to schedule."

// TooLargeForNodeMessage refuses a save whose bytes pass the Node's draft cap.
func (w Wording) TooLargeForNodeMessage() string {
	return "This message is too large to send through " + w.yourName() + " (max 25 MB)."
}

// NodeTakesNoLargeDraftsMessage refuses a save over the inline cap whose upload the Node answered 404: it predates
// draft uploads.
func (w Wording) NodeTakesNoLargeDraftsMessage() string {
	if w.Hosted {
		return "Plainpost Sync can't take messages this large yet. Try sending it again later."
	}
	return "Your server can't take messages this large yet. Update your server, then send it again."
}

// UploadRefusedMessage refuses a save whose upload the Node turned down for good: the bytes it got didn't match
// (twice), or it refused them as invalid.
func (w Wording) UploadRefusedMessage() string {
	return "This message couldn't be uploaded to " + w.yourName() + ". Try again; if it keeps happening, remove an attachment."
}

// UploadQuotaMessage refuses a save when the account's uploads waiting on the Node are full (draft_upload_quota's
// plain message).
func (w Wording) UploadQuotaMessage() string {
	return w.yourNameCapitalized() + " has too many large messages waiting. Send or delete one, then try again."
}

// UnsignableDraftMessage refuses a save whose bytes can't be signed (the Node would refuse them too).
func (w Wording) UnsignableDraftMessage() string {
	return "This message can't be saved to " + w.yourName() + "."
}

// UnencodableChangeMessage refuses an operation the codec rejects: the same bytes fail on every try.
func (w Wording) UnencodableChangeMessage() string {
	return "This change can't be sent to " + w.yourName() + "."
}

// Encoder encodes and signs one mail intent as a node-sync operation for an explicit logical mailbox
// (NodeMailMutationEncoder). It owns the draft-local CAS revisions, keyed by logical mailbox and draft;
// callers that dispatch operations report applied ones with RecordApplied. Safe for concurrent use.
type Encoder struct {
	session Session
	wording Wording
	// strictBase: a save that names no revision, of a draft this encoder holds none for, never expects the Node's
	// current one (SetStrictDraftBase); redoesLostCreate: unless it is what this save's lost create left.
	strictBase, redoesLostCreate bool

	mu        sync.Mutex
	revisions map[ledgerKey]string
}

type ledgerKey struct {
	logical identity.LogicalMailboxID
	draftID string
}

// NewEncoder is an encoder over session, worded for a self-hosted Node (SetWording changes it).
func NewEncoder(session Session) *Encoder {
	return &Encoder{session: session, revisions: map[ledgerKey]string{}}
}

// SetWording sets the copy of the encoder's refusals (call before use).
func (e *Encoder) SetWording(wording Wording) { e.wording = wording }

// SetStrictDraftBase makes a save that names no revision, of a draft this encoder holds none for, follow
// draftsync.NodeSaveBase (Protocol/draft-sync-v1 node-base-v1): 0, a create, when the Node doesn't have the draft;
// a *DraftBaseConflict naming its revision when it does, nothing signed. Without it such a save expects the Node's
// current revision (node-client-v1 encoder-v1 save-draft-known-revision), which overwrites an edit made elsewhere
// that the caller never saw. redoesLostCreate: the save redoes one whose answer was lost, a create from 0, so a Node
// at draftsync.RevisionAfterCreate holds what it left and the save expects that. Call before use.
func (e *Encoder) SetStrictDraftBase(strict, redoesLostCreate bool) {
	e.strictBase, e.redoesLostCreate = strict, redoesLostCreate
}

// DraftBaseConflict is a strict save (SetStrictDraftBase) of a draft the Node holds that names no revision: the
// caller never read the draft at a known revision. Revision is the Node's (0 when it said none).
type DraftBaseConflict struct{ Revision int64 }

func (e *DraftBaseConflict) Error() string {
	return "wire: the draft is at revision " + strconv.FormatInt(e.Revision, 10) + " on the Node, and the save names none"
}

// Operation signs intent for logical. Draft intents need the account's drafts mailbox.
func (e *Encoder) Operation(ctx context.Context, intent Intent, logical identity.LogicalMailboxID, idempotencyKey string) ([]byte, error) {
	return e.operation(ctx, intent, logical, idempotencyKey, false, nil)
}

// SaveOperation signs a Send Later save of draft. With expectedRevision it expects exactly that revision
// (the one the edit started from), whatever the ledger holds; if another device saved since, the Node
// answers conflicted. With includesMarkdown it carries the draft's (non-empty) Markdown source.
func (e *Encoder) SaveOperation(ctx context.Context, draft Draft, expectedRevision *string, includesMarkdown bool,
	logical identity.LogicalMailboxID, idempotencyKey string) ([]byte, error) {
	if expectedRevision != nil {
		if _, err := strconv.ParseUint(*expectedRevision, 10, 64); err != nil {
			return nil, &EncodeError{Kind: ErrorValidationFailed, Message: "Invalid draft revision."}
		}
	}
	return e.operation(ctx, Intent{Kind: IntentSaveDraft, Draft: &draft}, logical, idempotencyKey, includesMarkdown, expectedRevision)
}

// SendOperation signs a send of draftID at exactly expectedRevision (the revision the approved save
// produced), not the Node's current one; if the draft changed since, the Node answers conflicted.
func (e *Encoder) SendOperation(ctx context.Context, draftID, expectedRevision string, logical identity.LogicalMailboxID,
	idempotencyKey string) ([]byte, error) {
	if _, err := strconv.ParseUint(expectedRevision, 10, 64); err != nil {
		return nil, &EncodeError{Kind: ErrorValidationFailed, Message: "Invalid draft revision."}
	}
	if err := e.resolve(ctx, logical, "drafts"); err != nil {
		return nil, err
	}
	return e.sign(ctx, sendVariant{DraftID: draftID, ExpectedRevision: expectedRevision, Kind: "send"}, logical, idempotencyKey, activity.OperationActor{})
}

func (e *Encoder) operation(ctx context.Context, intent Intent, logical identity.LogicalMailboxID, idempotencyKey string,
	includesMarkdown bool, expectedSaveRevision *string) ([]byte, error) {
	role := ""
	switch intent.Kind {
	case IntentSaveDraft, IntentSend, IntentDeleteDraft:
		role = "drafts"
	case IntentSetRead, IntentArchive, IntentDelete, IntentSetLabels, IntentSetFlagged, IntentMove:
	default:
		return nil, fmt.Errorf("wire: unknown intent %q", intent.Kind)
	}
	if err := e.resolve(ctx, logical, role); err != nil {
		return nil, err
	}
	variant, err := e.variant(ctx, intent, logical, includesMarkdown, expectedSaveRevision)
	if err != nil {
		return nil, err
	}
	return e.sign(ctx, variant, logical, idempotencyKey, intent.Actor)
}

// resolve proves logical is an account of the session (with role, when set) from GET /v1/mail/accounts,
// or the legacy assignments read model when the Node answers 404. Both reads install authority epochs.
func (e *Encoder) resolve(ctx context.Context, logical identity.LogicalMailboxID, role string) error {
	accounts, err := ReadMailAccounts(ctx, e.session)
	if isNotFound(err) {
		assignments, err := ReadMailboxAssignments(ctx, e.session)
		if err != nil {
			return err
		}
		return e.requireOwned(logical, role, assignments)
	}
	if err != nil {
		return err
	}
	for _, account := range accounts {
		if account.Logical == logical {
			return e.requireOwned(logical, role, account.Assignments)
		}
	}
	return &EncodeError{Kind: ErrorNotFound, Message: e.wording.theNameCapitalized() + " no longer lists this mail account."}
}

func (e *Encoder) requireOwned(logical identity.LogicalMailboxID, role string, assignments []Assignment) error {
	owned := false
	hasRole := role == ""
	for _, assignment := range assignments {
		if assignment.Logical != nil && *assignment.Logical == logical {
			owned = true
			hasRole = hasRole || assignment.Role == role
		}
	}
	if !owned {
		name := "Node"
		if e.wording.Hosted {
			name = productName
		}
		return &EncodeError{Kind: ErrorNotFound, Message: name + " mailbox assignment was unavailable."}
	}
	if !hasRole {
		return &EncodeError{Kind: ErrorNotFound, Message: "The mail account has no " + productName + " " + role + " mailbox."}
	}
	return nil
}

func isNotFound(err error) bool {
	var failure *ResponseError
	return errors.As(err, &failure) && failure.Kind == KindNotFound
}

// The operation variants, clientapi/model.go's (declaration order is the canonical order).
type messageIDsVariant struct {
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
}

type setReadVariant struct {
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
	Read       bool     `json:"read"`
}

type setFlaggedVariant struct {
	Flagged    bool     `json:"flagged"`
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
}

type setLabelsVariant struct {
	AddLabelIDs    []string `json:"addLabelIDs"`
	Kind           string   `json:"kind"`
	MessageIDs     []string `json:"messageIDs"`
	RemoveLabelIDs []string `json:"removeLabelIDs"`
}

type moveVariant struct {
	DestinationMailboxPath string   `json:"destinationMailboxPath"`
	Kind                   string   `json:"kind"`
	MessageIDs             []string `json:"messageIDs"`
}

type saveDraftVariant struct {
	Bcc               []string `json:"bcc,omitempty"`
	BodyMarkdown      string   `json:"bodyMarkdown,omitempty"`
	BodyMarkdownBytes int      `json:"bodyMarkdownBytes,omitempty"`
	DraftID           string   `json:"draftID"`
	ExpectedRevision  string   `json:"expectedRevision"`
	Kind              string   `json:"kind"`
	RFC5322           string   `json:"rfc5322"`
	RFC5322Bytes      int      `json:"rfc5322Bytes"`
}

// saveDraftReferenceVariant is a save over the inline cap: its bytes went up as a draft upload and it names them by
// SHA-256 (rfc5322Digest) and length.
type saveDraftReferenceVariant struct {
	Bcc               []string `json:"bcc,omitempty"`
	BodyMarkdown      string   `json:"bodyMarkdown,omitempty"`
	BodyMarkdownBytes int      `json:"bodyMarkdownBytes,omitempty"`
	DraftID           string   `json:"draftID"`
	ExpectedRevision  string   `json:"expectedRevision"`
	Kind              string   `json:"kind"`
	RFC5322Bytes      int      `json:"rfc5322Bytes"`
	RFC5322Digest     string   `json:"rfc5322Digest"`
}

// sendVariant is send and delete_draft.
type sendVariant struct {
	DraftID          string `json:"draftID"`
	ExpectedRevision string `json:"expectedRevision"`
	Kind             string `json:"kind"`
}

func sorted(values []string) []string {
	out := append([]string{}, values...)
	sort.Strings(out)
	return out
}

// The draft caps (NodeSyncLimits).
const (
	maxInlineDraftBytes      = nodesyncv1.SyncSaveDraftOperationOption0Rfc5322BytesMaximum
	maxUploadedDraftBytes    = nodesyncv1.SyncSaveDraftOperationRfc5322BytesMaximum
	maxReferencedMarkdown    = nodesyncv1.SyncSaveDraftOperationOption1BodyMarkdownBytesMaximum
	maxSaveDraftBcc          = nodesyncv1.SyncSaveDraftOperationBccMaxItems
	maxOperationIdentifiers  = nodesyncv1.SyncPageLimitMaximum
	maxDraftSourceRecipients = 256
)

func (e *Encoder) variant(ctx context.Context, intent Intent, logical identity.LogicalMailboxID, includesMarkdown bool,
	expectedSaveRevision *string) (any, error) {
	refuse := func(message string) error { return &EncodeError{Kind: ErrorValidationFailed, Message: message} }
	switch intent.Kind {
	case IntentSaveDraft:
		if intent.Draft == nil {
			return nil, errors.New("wire: saveDraft without a draft")
		}
		draft := *intent.Draft
		// A retried save reuses its idempotency key, so its bytes must not change between attempts: the
		// stable Date header these saves always carried.
		rendered, err := compose.Render(compose.Draft{ID: draft.ID, From: draft.From, To: draft.To, Cc: draft.Cc, Bcc: draft.Bcc,
			Subject: draft.Subject, BodyPlain: draft.BodyPlain, BodyMarkdown: draft.BodyMarkdown, InReplyTo: draft.InReplyTo,
			References: draft.References, Attachments: draft.Attachments, RecipientNames: draft.RecipientNames}, compose.StableSaveDateHeader)
		if err != nil {
			var invalid *compose.ValidationError
			if errors.As(err, &invalid) {
				return nil, refuse(invalid.Message)
			}
			return nil, err
		}
		rfc5322 := rendered.Bytes()
		var expectedRevision string
		switch cached, ok := e.Revision(draft.ID, logical); {
		case expectedSaveRevision != nil:
			expectedRevision = *expectedSaveRevision
		case ok:
			expectedRevision = cached
		default:
			state, err := ReadDraftState(ctx, e.session, draft.ID)
			switch {
			case isNotFound(err):
				expectedRevision = "0"
			case err != nil:
				return nil, err
			case e.strictBase:
				// Read now, never read before: the Node's revision is no base (but for a lost create's).
				revision, err := strconv.ParseInt(state.Revision, 10, 64)
				if err != nil || revision < 0 {
					return nil, &ResponseError{Kind: KindInvalidResponse}
				}
				decision := draftsync.NodeSaveBase(0, draftsync.NodeDraft{Held: true, Revision: revision}, e.redoesLostCreate)
				if decision.Action == draftsync.NodeSaveConflict {
					return nil, &DraftBaseConflict{Revision: decision.Current}
				}
				expectedRevision = strconv.FormatInt(decision.ExpectedRevision, 10)
			default:
				e.Hydrate(draft.ID, logical, state.Revision)
				expectedRevision = state.Revision
			}
		}
		// Only a Send Later save carries the Markdown source; ordinary saves sign today's bytes.
		markdown := ""
		if includesMarkdown && draft.BodyMarkdown != nil {
			markdown = *draft.BodyMarkdown
		}
		bcc := make([]string, len(draft.Bcc))
		for i, address := range draft.Bcc {
			bcc[i] = trimAddress(address)
		}
		if len(rfc5322) == 0 || !draftSource(rfc5322, bcc) {
			return nil, &EncodeError{Kind: ErrorDraftRefusal, Message: e.wording.UnsignableDraftMessage()}
		}
		if len(rfc5322)+len(markdown) > maxInlineDraftBytes {
			// Over the inline cap: the bytes go up first, and the save names them.
			if len(rfc5322) > maxUploadedDraftBytes {
				return nil, &EncodeError{Kind: ErrorDraftRefusal, Message: e.wording.TooLargeForNodeMessage()}
			}
			if len(markdown) > maxReferencedMarkdown {
				return nil, &EncodeError{Kind: ErrorDraftRefusal, Message: TooLargeToScheduleMessage}
			}
			digest, err := e.uploadForSave(ctx, rfc5322)
			if err != nil {
				return nil, err
			}
			variant := saveDraftReferenceVariant{DraftID: draft.ID, ExpectedRevision: expectedRevision, Kind: "save_draft",
				RFC5322Bytes: len(rfc5322), RFC5322Digest: b64(digest[:])}
			if len(bcc) > 0 {
				variant.Bcc = bcc
			}
			if markdown != "" {
				variant.BodyMarkdown, variant.BodyMarkdownBytes = b64([]byte(markdown)), len(markdown)
			}
			return variant, nil
		}
		variant := saveDraftVariant{DraftID: draft.ID, ExpectedRevision: expectedRevision, Kind: "save_draft",
			RFC5322: b64(rfc5322), RFC5322Bytes: len(rfc5322)}
		if len(bcc) > 0 {
			variant.Bcc = bcc
		}
		if markdown != "" {
			variant.BodyMarkdown, variant.BodyMarkdownBytes = b64([]byte(markdown)), len(markdown)
		}
		return variant, nil
	case IntentSend:
		if intent.Draft == nil {
			return nil, errors.New("wire: send without a draft")
		}
		draftID := intent.Draft.ID
		state, err := ReadDraftState(ctx, e.session, draftID)
		if err != nil {
			return nil, err
		}
		// A draft held for Send Later goes out through its job (Send Now), never twice.
		if state.State == "send_scheduled" {
			return nil, refuse("This message is scheduled. Use Send Now in Scheduled.")
		}
		e.Hydrate(draftID, logical, state.Revision)
		return sendVariant{DraftID: draftID, ExpectedRevision: state.Revision, Kind: "send"}, nil
	case IntentDeleteDraft:
		// Deletion is authorized only for the revision this composer saved: a restored draft without a
		// known CAS head is refused, since the latest revision alone could erase unseen remote edits.
		saved, ok := e.Revision(intent.DraftID, logical)
		if !ok {
			return nil, refuse("Save this draft before deleting it from " + e.wording.theName() + ".")
		}
		state, err := ReadDraftState(ctx, e.session, intent.DraftID)
		if err != nil {
			return nil, err
		}
		if revision, err := strconv.ParseUint(state.Revision, 10, 64); state.State != "appended" || err != nil || revision == 0 {
			return nil, refuse("The " + productName + " draft is not ready to delete.")
		}
		if state.Revision != saved {
			return nil, refuse("This draft changed on another device. Reopen it before deleting.")
		}
		return sendVariant{DraftID: intent.DraftID, ExpectedRevision: saved, Kind: "delete_draft"}, nil
	case IntentSetRead:
		return setReadVariant{Kind: "set_read", MessageIDs: sorted(intent.MessageIDs), Read: intent.Read}, nil
	case IntentArchive:
		return messageIDsVariant{Kind: "archive", MessageIDs: sorted(intent.MessageIDs)}, nil
	case IntentDelete:
		return messageIDsVariant{Kind: "delete", MessageIDs: sorted(intent.MessageIDs)}, nil
	case IntentSetLabels:
		return setLabelsVariant{AddLabelIDs: sorted(intent.AddLabels), Kind: "set_labels", MessageIDs: sorted(intent.MessageIDs),
			RemoveLabelIDs: sorted(intent.RemoveLabels)}, nil
	case IntentSetFlagged:
		return setFlaggedVariant{Flagged: intent.Flagged, Kind: "set_flagged", MessageIDs: sorted(intent.MessageIDs)}, nil
	case IntentMove:
		return moveVariant{DestinationMailboxPath: intent.Path, Kind: "move", MessageIDs: sorted(intent.MessageIDs)}, nil
	}
	return nil, fmt.Errorf("wire: unknown intent %q", intent.Kind)
}

// uploadForSave puts a save's bytes on the Node (UploadDraftContent; NodeMailMutationEncoder.uploadForSave). What no
// retry changes is a draftRefusal: a Node without uploads (404), bytes it calls invalid (400), a full quota. A 409
// means the Node dropped what it had (the assembled bytes didn't match their digest) or holds other bytes under a
// piece: one fresh upload, then a refusal. Anything else passes as it came (the Node is away or busy): the save is
// tried later. The save's idempotency key is unchanged either way; nothing is kept on the device.
func (e *Encoder) uploadForSave(ctx context.Context, content []byte) ([sha256.Size]byte, error) {
	refuse := func(message string) error { return &EncodeError{Kind: ErrorDraftRefusal, Message: message} }
	for conflicts := 0; ; {
		digest, err := UploadDraftContent(ctx, e.session, content)
		var response *ResponseError
		if err == nil || !errors.As(err, &response) {
			return digest, err
		}
		switch {
		case response.Kind == KindNotFound:
			return digest, refuse(e.wording.NodeTakesNoLargeDraftsMessage())
		case response.Kind == KindProblem && response.Category == ProblemInvalidRequest:
			return digest, refuse(e.wording.UploadRefusedMessage())
		case response.Kind == KindProblem && response.Category == ProblemConflict && response.Reason == string(mailmode.ReasonDraftUploadQuota):
			return digest, refuse(e.wording.UploadQuotaMessage())
		case response.Kind == KindConflict || (response.Kind == KindProblem && response.Category == ProblemConflict):
			if conflicts++; conflicts >= 2 {
				return digest, refuse(e.wording.UploadRefusedMessage())
			}
		default:
			return digest, err
		}
	}
}

// sign validates the variant as NodeSyncValidation.operationVariant does (a value the codec rejects is a
// draftRefusal: every retry signs the same invalid value) and has the session sign it for actor. Session and custody
// errors pass as they are.
func (e *Encoder) sign(ctx context.Context, variant any, logical identity.LogicalMailboxID, idempotencyKey string,
	actor activity.OperationActor) ([]byte, error) {
	unencodable := &EncodeError{Kind: ErrorDraftRefusal, Message: e.wording.UnencodableChangeMessage()}
	if !validVariant(variant) {
		return nil, unencodable
	}
	raw, err := canonicalJSON(variant)
	if err != nil {
		return nil, unencodable
	}
	signed, err := e.session.SignMutation(ctx, logical, idempotencyKey, raw, actor)
	if err != nil {
		return nil, err
	}
	if len(signed) > MaxCanonicalOperationBytes {
		return nil, unencodable
	}
	return signed, nil
}

func validVariant(variant any) bool {
	ids := func(values []string) bool {
		return len(values) <= maxOperationIdentifiers && sortedUniqueIdentifiers(values)
	}
	switch v := variant.(type) {
	case messageIDsVariant:
		return len(v.MessageIDs) > 0 && ids(v.MessageIDs)
	case setReadVariant:
		return len(v.MessageIDs) > 0 && ids(v.MessageIDs)
	case setFlaggedVariant:
		return len(v.MessageIDs) > 0 && ids(v.MessageIDs)
	case moveVariant:
		return len(v.MessageIDs) > 0 && ids(v.MessageIDs) && identifier(v.DestinationMailboxPath)
	case setLabelsVariant:
		if len(v.MessageIDs) == 0 || !ids(v.MessageIDs) || !ids(v.AddLabelIDs) || !ids(v.RemoveLabelIDs) ||
			len(v.AddLabelIDs)+len(v.RemoveLabelIDs) == 0 {
			return false
		}
		for _, add := range v.AddLabelIDs {
			for _, remove := range v.RemoveLabelIDs {
				if add == remove {
					return false
				}
			}
		}
		return true
	case sendVariant:
		_, ok := decimal(v.ExpectedRevision, false)
		return identifier(v.DraftID) && ok
	case saveDraftVariant:
		_, ok := decimal(v.ExpectedRevision, true)
		return identifier(v.DraftID) && ok && !strings.ContainsRune(v.BodyMarkdown, 0)
	case saveDraftReferenceVariant:
		_, ok := decimal(v.ExpectedRevision, true)
		_, digestOK := decodeDigest(v.RFC5322Digest)
		return identifier(v.DraftID) && ok && digestOK && v.RFC5322Bytes >= 1 && v.RFC5322Bytes <= maxUploadedDraftBytes &&
			v.BodyMarkdownBytes <= maxReferencedMarkdown
	}
	return false
}

func sortedUniqueIdentifiers(values []string) bool {
	for i, value := range values {
		if !identifier(value) || (i > 0 && values[i-1] >= value) {
			return false
		}
	}
	return true
}

// trimAddress is EmailAddress's trimming (whitespace and newlines).
func trimAddress(value string) string { return strings.TrimFunc(value, unicode.IsSpace) }

// draftSource is NodeSyncValidation.draftSource: the visible To/Cc envelope in the signed source's
// headers is well formed and, with Bcc, names 1–256 distinct recipients; no Bcc header.
func draftSource(rfc5322 []byte, bcc []string) bool {
	if len(bcc) > maxSaveDraftBcc || !uniqueEnvelopeAddresses(bcc) {
		return false
	}
	for _, address := range bcc {
		if !envelopeAddress(address) {
			return false
		}
	}
	visible, ok := draftHeaderRecipients(string(rfc5322))
	if !ok {
		return false
	}
	recipients := append(visible, bcc...)
	return len(recipients) > 0 && len(recipients) <= maxDraftSourceRecipients && uniqueEnvelopeAddresses(recipients)
}

func trimHorizontal(value string) string {
	return strings.TrimFunc(value, func(r rune) bool { return r == '\t' || unicode.Is(unicode.Zs, r) })
}

func draftHeaderRecipients(text string) ([]string, bool) {
	end := strings.Index(text, "\r\n\r\n")
	if end < 0 {
		return nil, false
	}
	fields := map[string]string{}
	current := ""
	for _, line := range strings.Split(text[:end], "\r\n") {
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if current == "" {
				return nil, false
			}
			fields[current] += " " + trimHorizontal(line)
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			return nil, false
		}
		key := strings.ToLower(line[:colon])
		if _, seen := fields[key]; key == "" || seen {
			return nil, false
		}
		fields[key] = trimHorizontal(line[colon+1:])
		current = key
	}
	// Blind recipients are envelope-only and never carried in the signed source.
	if _, ok := fields["bcc"]; ok {
		return nil, false
	}
	var recipients []string
	for _, key := range []string{"to", "cc"} {
		raw := fields[key]
		if raw == "" {
			continue
		}
		for _, part := range mailboxList(raw) {
			value := trimHorizontal(part)
			if start, stop := strings.LastIndexByte(value, '<'), strings.LastIndexByte(value, '>'); start >= 0 && stop >= 0 && start < stop {
				value = value[start+1 : stop]
			}
			if !envelopeAddress(value) {
				return nil, false
			}
			recipients = append(recipients, value)
		}
	}
	return recipients, true
}

// mailboxList splits an address header at commas outside quoted strings and angle brackets; empty pieces
// are kept (and then refused).
func mailboxList(raw string) []string {
	var parts []string
	var current strings.Builder
	inQuotes, escaped, depth := false, false, 0
	for _, r := range raw {
		switch {
		case escaped:
			escaped = false
		case inQuotes && r == '\\':
			escaped = true
		case r == '"':
			inQuotes = !inQuotes
		case !inQuotes && r == '<':
			depth++
		case !inQuotes && r == '>':
			depth = max(0, depth-1)
		case !inQuotes && depth == 0 && r == ',':
			parts = append(parts, current.String())
			current.Reset()
			continue
		}
		current.WriteRune(r)
	}
	return append(parts, current.String())
}

func envelopeAddress(value string) bool {
	parts := strings.Split(value, "@")
	return len(parts) == 2 && parts[0] != "" && parts[1] != "" && len(value) <= 320 && !strings.ContainsAny(value, "\x00 \r\n")
}

func uniqueEnvelopeAddresses(values []string) bool {
	seen := map[string]bool{}
	for _, value := range values {
		local, domain, ok := strings.Cut(value, "@")
		if !ok {
			return false
		}
		canonical := local + "@" + strings.ToLower(domain)
		if seen[canonical] {
			return false
		}
		seen[canonical] = true
	}
	return true
}

// Revision is the draft revision this encoder holds for draftID in logical (the ledger).
func (e *Encoder) Revision(draftID string, logical identity.LogicalMailboxID) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	revision, ok := e.revisions[ledgerKey{logical, draftID}]
	return revision, ok
}

// Hydrate records a draft revision the Node reported (NodeDraftRevisionLedger.hydrate): only a newer one
// replaces what the ledger holds; a non-decimal revision is ignored. It is also the ledger seed.
func (e *Encoder) Hydrate(draftID string, logical identity.LogicalMailboxID, revision string) {
	incoming, err := strconv.ParseUint(revision, 10, 64)
	if err != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	key := ledgerKey{logical, draftID}
	if current, err := strconv.ParseUint(e.revisions[key], 10, 64); err == nil && current >= incoming {
		return
	}
	e.revisions[key] = revision
}

// RecordApplied records the CAS head after an applied save_draft operation (expected + 2: append-pending,
// then provider-appended); other operations leave the ledger unchanged.
func (e *Encoder) RecordApplied(canonical []byte) {
	operation, draftID, expected, ok := draftSave(canonical)
	if !ok || expected > ^uint64(0)-2 {
		return
	}
	e.Hydrate(draftID, operation.Logical, strconv.FormatUint(expected+2, 10))
}

// ResetDraftRevisions empties the ledger.
func (e *Encoder) ResetDraftRevisions() {
	e.mu.Lock()
	defer e.mu.Unlock()
	clear(e.revisions)
}

// draftSave reads a signed save_draft operation: the operation, its draft and expected revision.
func draftSave(canonical []byte) (Operation, string, uint64, bool) {
	operation, err := DecodeOperation(canonical)
	if err != nil || operation.VariantKind != "save_draft" {
		return Operation{}, "", 0, false
	}
	var save struct {
		DraftID          string `json:"draftID"`
		ExpectedRevision string `json:"expectedRevision"`
	}
	if json.Unmarshal(operation.Variant, &save) != nil {
		return Operation{}, "", 0, false
	}
	expected, err := strconv.ParseUint(save.ExpectedRevision, 10, 64)
	if err != nil {
		return Operation{}, "", 0, false
	}
	return operation, save.DraftID, expected, true
}

// RevisionAfterSave is the Node draft revision an applied save_draft operation produces (expected + 2).
func RevisionAfterSave(canonical []byte) (string, bool) {
	_, _, expected, ok := draftSave(canonical)
	if !ok || expected > ^uint64(0)-2 {
		return "", false
	}
	return strconv.FormatUint(expected+2, 10), true
}

// DraftPin is what a scheduled send pins after an applied save: the revision the save leaves the draft at
// and the base64url SHA-256 of the RFC 5322 bytes it saved.
type DraftPin struct{ Revision, Digest string }

// PinAfterSave is NodeMailMutationEncoder.pinAfterSave over signed canonical bytes: an inline save's digest
// is computed from its bytes; a referenced save names it (rfc5322Digest).
func PinAfterSave(canonical []byte) (DraftPin, bool) {
	revision, ok := RevisionAfterSave(canonical)
	if !ok {
		return DraftPin{}, false
	}
	operation, _ := DecodeOperation(canonical)
	var save struct {
		RFC5322       *string `json:"rfc5322"`
		RFC5322Digest *string `json:"rfc5322Digest"`
	}
	if json.Unmarshal(operation.Variant, &save) != nil {
		return DraftPin{}, false
	}
	switch {
	case save.RFC5322 != nil && save.RFC5322Digest == nil:
		raw, err := base64.RawURLEncoding.Strict().DecodeString(*save.RFC5322)
		if err != nil {
			return DraftPin{}, false
		}
		digest := sha256.Sum256(raw)
		return DraftPin{Revision: revision, Digest: b64(digest[:])}, true
	case save.RFC5322Digest != nil && save.RFC5322 == nil:
		raw, err := base64.RawURLEncoding.Strict().DecodeString(*save.RFC5322Digest)
		if err != nil || len(raw) != sha256.Size {
			return DraftPin{}, false
		}
		return DraftPin{Revision: revision, Digest: b64(raw)}, true
	}
	return DraftPin{}, false
}

// Assignment is one discovered mailbox of an account (or of the legacy assignments read model).
// AuthorityEpoch is 0 when the Node lists none.
type Assignment struct {
	DisplayName    string
	Logical        *identity.LogicalMailboxID
	MailboxHandle  string
	Role           string
	AuthorityEpoch uint64
}

// discoveredMailboxWire and the legacy assignments result are clientapi's (model.go); the mail accounts result is
// accounts.go's, over wire/mailmode.
type discoveredMailboxWire struct {
	AuthorityEpoch   *string `json:"authorityEpoch"`
	DisplayName      string  `json:"displayName"`
	LogicalMailboxID *string `json:"logicalMailboxID"`
	MailboxHandle    string  `json:"mailboxHandle"`
	Role             string  `json:"role"`
}

func get(ctx context.Context, session Session, path string) (nodeclient.Response, error) {
	response, err := session.Send(ctx, nodeclient.Request{Method: "GET", Path: path})
	if err != nil {
		return nodeclient.Response{}, err
	}
	if response.Status < 200 || response.Status > 299 {
		return response, NewResponseError(response)
	}
	return response, nil
}

func invalidResponse(response nodeclient.Response) *ResponseError {
	return &ResponseError{Status: response.Status, Kind: KindInvalidResponse}
}

func assignments(response nodeclient.Response, values []discoveredMailboxWire) ([]Assignment, error) {
	out := make([]Assignment, 0, len(values))
	for _, value := range values {
		assignment := Assignment{DisplayName: value.DisplayName, MailboxHandle: value.MailboxHandle, Role: value.Role}
		if value.LogicalMailboxID != nil {
			logical, err := identity.ParseLogicalMailboxID(*value.LogicalMailboxID)
			if err != nil {
				return nil, invalidResponse(response)
			}
			assignment.Logical = &logical
		}
		if value.AuthorityEpoch != nil {
			epoch, err := strconv.ParseUint(*value.AuthorityEpoch, 10, 64)
			if err != nil {
				return nil, invalidResponse(response)
			}
			assignment.AuthorityEpoch = epoch
		}
		out = append(out, assignment)
	}
	return out, nil
}

// installEpochs installs the authenticated authority epochs of assignments on the session for later
// signing (NodeSyncClient.installAuthorityEpochs); the session keeps the highest.
func installEpochs(session Session, values []Assignment) {
	for _, assignment := range values {
		if assignment.Logical != nil && assignment.AuthorityEpoch > 0 {
			session.SetAuthorityEpoch(*assignment.Logical, assignment.AuthorityEpoch)
		}
	}
}

// ReadMailboxAssignments is the legacy GET /v1/mailboxes/assignments read model
// (NodeSyncClient.mailboxAssignments); it installs the assignments' authority epochs on the session.
func ReadMailboxAssignments(ctx context.Context, session Session) ([]Assignment, error) {
	response, err := get(ctx, session, "/v1/mailboxes/assignments")
	if err != nil {
		return nil, err
	}
	var w struct {
		Assignments []discoveredMailboxWire `json:"assignments"`
		Kind        string                  `json:"kind"`
	}
	if decodeStrict(response.Body, &w) != nil || w.Kind != "node-sync.mailbox-assignments-result.v1" || w.Assignments == nil {
		return nil, invalidResponse(response)
	}
	listed, err := assignments(response, w.Assignments)
	if err != nil {
		return nil, err
	}
	installEpochs(session, listed)
	return listed, nil
}

// DraftState is node-sync.draft-state.v1.
type DraftState struct{ DraftID, Revision, State string }

// ReadDraftState is GET /v1/drafts/<id> (NodeSyncClient.draftState). A draft the Node doesn't have is a
// *ResponseError of Kind notFound.
func ReadDraftState(ctx context.Context, session Session, draftID string) (DraftState, error) {
	if draftID == "" || strings.ContainsAny(draftID, "/?#") || trimAddress(draftID) != draftID {
		return DraftState{}, &ResponseError{Kind: KindInvalidResponse}
	}
	response, err := get(ctx, session, "/v1/drafts/"+draftID)
	if err != nil {
		return DraftState{}, err
	}
	var w struct {
		DraftID  string `json:"draftID"`
		Kind     string `json:"kind"`
		Revision string `json:"revision"`
		State    string `json:"state"`
	}
	if decodeStrict(response.Body, &w) != nil || w.Kind != "node-sync.draft-state.v1" {
		return DraftState{}, invalidResponse(response)
	}
	return DraftState{DraftID: w.DraftID, Revision: w.Revision, State: w.State}, nil
}
