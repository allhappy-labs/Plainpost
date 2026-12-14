package router_test

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// reportingDirect is a Direct route that reports what the provider did (EngineDirect's DirectReporting): a delete
// moved to Trash, a send whose Sent copy didn't reach the provider.
type reportingDirect struct {
	deleteOutcome string
	trash         string
	sentID        string
	appended      bool
	performs      int
	sends         int
}

func (d *reportingDirect) Perform(context.Context, string, sqlite.MailIntentKind, string, *string, int64) error {
	d.performs++
	return nil
}

func (d *reportingDirect) SaveDraft(context.Context, sqlite.DraftRecord, string, int64) error {
	return nil
}

func (d *reportingDirect) Send(context.Context, sqlite.DraftRecord, string, int64) error {
	d.sends++
	return nil
}

func (d *reportingDirect) PerformReporting(_ context.Context, _ string, kind sqlite.MailIntentKind, _ string, _ *string, _ int64) (router.DirectEffect, error) {
	d.performs++
	if kind == sqlite.MailIntentDelete {
		return router.DirectEffect{MailboxPath: d.trash, DeleteOutcome: d.deleteOutcome}, nil
	}
	return router.DirectEffect{}, nil
}

func (d *reportingDirect) SendReporting(context.Context, sqlite.DraftRecord, string, int64) (router.DirectEffect, error) {
	d.sends++
	appended := d.appended
	return router.DirectEffect{SentMessageID: d.sentID, RemoteSentCopyAppended: &appended}, nil
}

// P6-h2 review: a confirmed fallback delete says what the provider did (moved to Trash, and where), so the Mac's
// reply can answer the delete it was asked for; before, the dispatch carried nothing and the reply read the row.
func TestAFallbackDeleteReportsWhereTheProviderPutTheMessage(t *testing.T) {
	w := scenario(t, "fallback")
	direct := &reportingDirect{deleteOutcome: "moved_to_trash", trash: "Deleted Items"}
	w.rebuild(func(cfg *router.Config) { cfg.Direct = direct })
	id := w.seed("m1", 0, false)
	d := w.perform(sqlite.MailIntentDelete, id)
	eq(t, d.Outcome, router.OutcomeConfirmed, "outcome")
	eq(t, direct.performs, 1, "one provider write")
	if d.Direct == nil {
		t.Fatal("a confirmed Direct delete must report its effect")
	}
	eq(t, d.Direct.DeleteOutcome, "moved_to_trash", "delete outcome")
	eq(t, d.Direct.MailboxPath, "Deleted Items", "where it is now")
}

// P6-h2 review: a confirmed fallback send says whether its Sent copy reached the provider, never assumes it did.
func TestAFallbackSendReportsWhetherItsSentCopyWasAppended(t *testing.T) {
	w := scenario(t, "fallback")
	direct := &reportingDirect{sentID: "sent-copy-id", appended: false}
	w.rebuild(func(cfg *router.Config) { cfg.Direct = direct })
	d := w.sendDraft(w.newDraft("d1", "Hello"))
	eq(t, d.Outcome, router.OutcomeConfirmed, "outcome")
	eq(t, direct.sends, 1, "one send")
	if d.Direct == nil || d.Direct.RemoteSentCopyAppended == nil {
		t.Fatal("a confirmed Direct send must report its Sent copy")
	}
	eq(t, *d.Direct.RemoteSentCopyAppended, false, "the provider's Sent copy")
	eq(t, d.Direct.SentMessageID, "sent-copy-id", "the local Sent copy")
}

// A Node dispatch carries no Direct effect.
func TestANodeDispatchReportsNoDirectEffect(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	d := w.perform(sqlite.MailIntentDelete, id)
	if d.Direct != nil {
		t.Fatalf("a Node dispatch reported a Direct effect: %+v", d.Direct)
	}
}
