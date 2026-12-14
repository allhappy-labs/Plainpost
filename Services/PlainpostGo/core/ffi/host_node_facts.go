package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/switcher"
)

// The facts the Node client's router, supervisor and switcher read right before each source op and each Direct send
// or draft append (phase 6 plan, decision 5): an account's unresolved delivery jobs, a deletion under way, its Sent
// folder and its Drafts path. Until CR-5 the host answered them (NodeHostFacts, from the app DB); now they are the
// core's own tables (core_jobs, core_account_deletions, core_accounts, mailboxes; sqlite.AccountHostFacts), and the
// source ops read the job and deletion facts again in their transaction.

// storeFacts is nodeclient.HostFacts over the core's store. It reads on the read-only connections, never the
// writer's held store: its callers (the router inside a submit, the supervisor's loop) may already hold that one.
type storeFacts struct{ c *core }

var _ nodeclient.HostFacts = storeFacts{}

func (f storeFacts) NodeHostFacts(ctx context.Context, account string) (nodeclient.AccountFacts, error) {
	db, release, err := f.c.readStore(ctx)
	if err != nil {
		return nodeclient.AccountFacts{}, &switcher.HostError{Err: err}
	}
	defer release()
	facts, err := db.AccountHostFacts(ctx, account)
	if err != nil {
		return nodeclient.AccountFacts{}, &switcher.HostError{Err: err}
	}
	return nodeclient.AccountFacts{DeliveryJobsUnresolved: facts.DeliveryJobsUnresolved, JobsUnresolved: facts.JobsUnresolved,
		DeletionPending: facts.DeletionPending, SentMailbox: facts.SentMailbox, DraftsMailboxPath: facts.DraftsMailboxPath}, nil
}
