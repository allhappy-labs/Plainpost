package device

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	"github.com/allhappy-labs/plainpost/services/core/policy/draftsync"
	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// P4-d3: a draft's server copy (Swift's syncDraftToServer / saveDraftDirectly → appendDraftToServer +
// recordServerDraft) and a draft's send request (requestSend / the browser reply's authorization).

// DraftSync is SyncDraftToServer.
type DraftSync struct {
	DraftID string
	// Mailbox is the folder to append to; "" is the account's \Drafts folder, else "Drafts" (draftsMailboxPath).
	Mailbox string
	// ExpectedSourceGeneration pins the account's source generation the caller decided under (the router's Direct
	// route, P6-e): checked before the append and again in the transaction that records the copy (absent: any
	// eligible source).
	ExpectedSourceGeneration *int64
}

// DraftSyncResult is the copy appended: UID 0 when the server didn't say (no APPENDUID). Revision is the copy's
// X-Plainpost-Draft-Revision (the draft's base from now on); ConflictCopies counts the other copies of the draft
// left in the folder (a lost race, or copies from before revisions; draft-sync-v1 keep-both).
type DraftSyncResult struct {
	DraftID        string
	Mailbox        string
	UID            int64
	ContentHash    string
	Revision       int64
	ConflictCopies int
}

// ErrSourceChangedAfterAppend: the account's source moved past the caller's generation after the draft copy was
// appended. The copy is on the server but not recorded; unlike sqlite.ErrSourceChanged it is not pre-effect.
var ErrSourceChangedAfterAppend = errors.New("device: the account's mail source changed after the draft copy was appended")

// draftsPath is draftsMailboxPath: the cached \Drafts folder, else "Drafts".
func draftsPath(l mailboxList) string {
	for _, m := range l {
		if strings.EqualFold(m.SpecialUse, `\Drafts`) {
			return m.Path
		}
	}
	return "Drafts"
}

// SyncDraftToServer renders the stored draft (DraftRenderer, now's Date), APPENDs it to the Drafts folder with
// \Draft, and records the copy in the draft (recordServerDraft). The copy it replaces is erased from the server
// afterwards by the journal (device_server_drafts.go). A Node-backed account's draft goes through its Node (Swift's
// routedDraftSync), so here its source must be Direct (ErrSourceChanged otherwise).
//
// The save is a compare-and-set on the draft's base revision (Protocol/draft-sync-v1, core/policy/draftsync): it
// first reads the draft's copies in the folder (UID SEARCH HEADER Message-ID, then each one's
// X-Plainpost-Draft-Revision), and when the newest isn't the base, or the base's copy is gone, it appends nothing
// and answers a *sqlite.DraftRevisionConflict (server) naming the newest revision; RebaseDraft is "keep mine". The
// copy it appends carries a revision above every copy it read. A server that can't search keeps the save unchecked.
func (e *Engine) SyncDraftToServer(ctx context.Context, request DraftSync) (DraftSyncResult, error) {
	run, done, err := e.beginCommit(ctx)
	if err != nil {
		return DraftSyncResult{}, err
	}
	defer done()
	ctx = run
	draft, found, err := e.cfg.Store.LoadDraft(ctx, request.DraftID)
	if err != nil {
		return DraftSyncResult{}, err
	}
	if !found {
		return DraftSyncResult{}, sqlite.ErrDraftNotFound
	}
	accountID := draft.AccountID
	if _, ok := e.cfg.Accounts.Account(accountID); !ok {
		return DraftSyncResult{}, refused("Account not found.")
	}
	// refuseNodeModeAccount: an account its Node serves takes no direct provider write.
	source, err := e.cfg.Store.AccountDirectSource(ctx, accountID)
	if err != nil {
		return DraftSyncResult{}, err
	}
	if !source.Eligible(true) || (request.ExpectedSourceGeneration != nil && (!source.Present || source.Generation != *request.ExpectedSourceGeneration)) {
		return DraftSyncResult{}, sqlite.ErrSourceChanged
	}
	var fence *sqlite.SourceFence
	if request.ExpectedSourceGeneration != nil {
		fence = &sqlite.SourceFence{AccountID: accountID, Generation: *request.ExpectedSourceGeneration}
	}
	mailbox := strings.TrimSpace(request.Mailbox)
	if mailbox == "" {
		cached, err := e.cachedList(ctx, accountID)
		if err != nil {
			return DraftSyncResult{}, err
		}
		mailbox = draftsPath(cached)
	}
	message, err := compose.Render(ComposeDraft(draft), compose.DateHeader(e.cfg.Now()))
	if err != nil {
		var invalid *compose.ValidationError
		if errors.As(err, &invalid) {
			return DraftSyncResult{}, refused(invalid.Message)
		}
		return DraftSyncResult{}, err
	}
	revisions, _, err := e.cfg.Store.DraftRevisionOf(ctx, draft.ID)
	if err != nil {
		return DraftSyncResult{}, err
	}
	recorded, hasRecorded, err := e.cfg.Store.ServerDraftOf(ctx, draft.ID)
	if err != nil {
		return DraftSyncResult{}, err
	}
	messageID := "<" + draft.ID + "@plainpost.local>"
	var validity uint32
	var uid int64
	var decision draftsync.Decision
	err = e.withSession(ctx, accountID, func(session provider.ProviderSession) error {
		validity, err = e.uidValidity(ctx, session, mailbox)
		if err != nil {
			return mapRefusal(err, "save")
		}
		var known []string
		if hasRecorded && strings.EqualFold(recorded.MailboxPath, mailbox) && recorded.UIDValidity == int64(validity) {
			known = []string{strconv.FormatInt(recorded.UID, 10)}
		}
		decision, err = e.draftCopiesDecision(ctx, session, mailbox, messageID, validity, revisions, known)
		if err != nil {
			return err
		}
		if decision.Action == draftsync.Conflict {
			return &sqlite.DraftRevisionConflict{Where: sqlite.DraftConflictServer, Current: decision.Current}
		}
		serverCopy := compose.WithDraftRevision(message, decision.AppendRevision)
		outcome, err := session.Apply(ctx, provider.Operation{ID: "draft-" + newID(), Kind: provider.OperationAppend, Append: &provider.AppendOperation{
			Destination: mailboxRef(accountID, mailbox, validity), Flags: []provider.MessageFlag{provider.FlagDraft},
			Message: serverCopy.Bytes(), MessageID: messageID, Purpose: provider.AppendDraft}})
		if err := mapRefusalOutcome(outcome, err, "save"); err != nil {
			return err
		}
		if outcome.DestinationRawID != "" {
			uid, _ = strconv.ParseInt(outcome.DestinationRawID, 10, 64)
		}
		return nil
	})
	if err != nil {
		return DraftSyncResult{}, err
	}
	persist := context.WithoutCancel(ctx)
	hash, seq, err := e.cfg.Store.RecordServerDraft(persist, sqlite.ServerDraftAppend{DraftID: draft.ID, AccountID: accountID, MailboxPath: mailbox,
		UIDValidity: validity, UID: uid, Revision: decision.AppendRevision, Replaces: decision.Replaces, Fence: fence})
	e.KickJournal()
	if errors.Is(err, sqlite.ErrSourceChanged) {
		// The copy is on the server: the flip landed after the append, so this is no pre-effect refusal.
		return DraftSyncResult{}, ErrSourceChangedAfterAppend
	}
	if err != nil {
		return DraftSyncResult{}, err
	}
	e.changed(accountID, seq)
	conflictCopies := 0
	for _, other := range decision.ConflictCopies {
		// The copy the core recorded is erased now, so it is no conflict copy.
		if !hasRecorded || other != recorded.UID || !strings.EqualFold(recorded.MailboxPath, mailbox) || recorded.UIDValidity != int64(validity) {
			conflictCopies++
		}
	}
	return DraftSyncResult{DraftID: draft.ID, Mailbox: mailbox, UID: uid, ContentHash: hash, Revision: decision.AppendRevision,
		ConflictCopies: conflictCopies}, nil
}

// draftCopiesDecision reads the draft's copies in mailbox and decides the save (draftsync.Decide). known is the copy
// the core recorded (read whatever the search finds, so a server whose search index lags never makes it look gone).
// A server that can't search or fetch the copies' headers, or copies read under another UIDVALIDITY than the
// append's (the folder was rebuilt in between), leave the save unchecked: base unknown, above the draft's revision.
func (e *Engine) draftCopiesDecision(ctx context.Context, session provider.ProviderSession, mailbox, messageID string, validity uint32,
	revisions sqlite.DraftRevisionState, known []string) (draftsync.Decision, error) {
	unchecked := draftsync.Decide(nil, 0, revisions.Revision)
	finder, ok := session.(provider.HeaderFinder)
	if !ok {
		return unchecked, nil
	}
	seen, found, err := finder.FindMessageHeader(ctx, mailbox, messageID, compose.DraftRevisionHeader, known)
	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) && providerErr.Tag == provider.TagUnsupported {
		return unchecked, nil
	}
	if err != nil {
		return draftsync.Decision{}, mapRefusal(err, "save")
	}
	if seen != validity {
		return unchecked, nil
	}
	copies := make([]draftsync.Copy, 0, len(found))
	for _, f := range found {
		number, err := strconv.ParseInt(f.UID, 10, 64)
		if err != nil || number <= 0 {
			continue
		}
		c := draftsync.Copy{UID: number}
		if f.Present {
			c.Revision = draftsync.ParseRevision(f.Value)
		}
		copies = append(copies, c)
	}
	return draftsync.Decide(copies, revisions.BaseRevision, revisions.Revision), nil
}

// runServerDraftErase erases a replaced, sent or discarded draft's server copy: exactly its UID, under the
// UIDVALIDITY it was appended with. A rebuilt folder (another UIDVALIDITY) or a copy already gone leaves nothing
// to do; a server without UIDPLUS can't erase one UID, so the copy stays (as Swift left every copy).
func (e *Engine) runServerDraftErase(ctx context.Context, row sqlite.Mutation) error {
	var sd sqlite.ServerDraft
	if err := json.Unmarshal([]byte(row.PayloadJSON), &sd); err != nil || sd.UID <= 0 || sd.UIDValidity <= 0 {
		return refused("unreadable server draft erase")
	}
	if source, err := e.cfg.Store.AccountDirectSource(ctx, sd.AccountID); err != nil {
		return err
	} else if !source.Eligible(true) {
		return sqlite.ErrSourceChanged
	}
	err := e.withSession(ctx, sd.AccountID, func(session provider.ProviderSession) error {
		ops, ok := session.(provider.DeviceMailboxOps)
		if !ok {
			return provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil)
		}
		ref := provider.ProviderMessageRef{Mailbox: mailboxRef(sd.AccountID, sd.MailboxPath, uint32(sd.UIDValidity)), RawID: strconv.FormatInt(sd.UID, 10)}
		return ops.EraseMessages(ctx, ref, nil)
	})
	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) {
		switch providerErr.Tag {
		case provider.TagConflict, provider.TagNotFound:
			return e.cfg.Store.FinishMutation(ctx, row.ID, sqlite.MutationCompleted, "the copy is gone")
		case provider.TagUnsupported, provider.TagPermission:
			return refused("The mail server can't erase the earlier draft copy.")
		}
	}
	if err != nil {
		return err
	}
	return e.cfg.Store.FinishMutation(ctx, row.ID, sqlite.MutationCompleted, "")
}

// SendRequestCommand is RequestSend.
type SendRequestCommand struct {
	DraftID               string
	ExpectedHash          *string
	Actor                 sendrequest.Actor
	Reason                *string
	IdempotencyKey        string
	RequiredDraftIDPrefix *string
}

// RequestSend writes a draft's pending send request (SendRequestPolicy), or answers the earlier delivery an
// idempotency key names (the receipt). It is a local write.
func (e *Engine) RequestSend(ctx context.Context, command SendRequestCommand) (sqlite.RequestSendResult, error) {
	result, err := e.cfg.Store.RequestSend(ctx, sqlite.RequestSendInput{DraftID: command.DraftID, ExpectedHash: command.ExpectedHash, Actor: command.Actor,
		Reason: command.Reason, IdempotencyKey: command.IdempotencyKey, RequiredDraftIDPrefix: command.RequiredDraftIDPrefix, Now: e.cfg.Now()})
	if err == nil {
		e.changed(result.Request.AccountID, result.Seq)
	}
	return result, err
}
