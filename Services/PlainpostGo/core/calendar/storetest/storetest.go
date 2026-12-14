// Package storetest is the calendar store conformance suite (phase 7 plan, decision 7): one set of cases every
// calendar store adapter must pass, so the Sync Node's Postgres repository and the device's core-calendar.sqlite
// behave the same behind the core/calendar interfaces. core/store/calendarsqlite runs it in go test;
// internal/node/postgres/calendar_conformance_test.go runs it on a live Postgres.
//
// It imports neither adapter (the Node can't depend on the device store's cgo driver, and core tests never import
// internal/...): an adapter's test hands Run a Harness.
package storetest

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Store is every calendar store interface an adapter implements.
type Store interface {
	calendar.Store
	calendar.SetupStore
	calendar.InvitationPartStore
	calendar.InvitationDiscoveryStore
	calendar.InvitationIndexStore
	calendar.EventLinkStore
	calendar.InvitationReconciliationStore
	calendar.ResponseInvitationStore
	calendar.ResponseEventStore
	calendar.HiddenResourceStore
	calendar.CollectionSyncFailureStore
	CalendarResourceHidden(context.Context, calendar.Resource) (bool, error)
	InvitationMessageIdentity(context.Context, identity.AccountID, string) (calendar.MessageProvenance, error)
}

// Fixture is one fresh, empty store and its accounts.
type Fixture struct {
	Store Store
	// Account holds the messages; Other is a second account for isolation cases.
	Account, Other identity.AccountID
	// AddMessage makes a message of Account present (imported in an active mailbox) with its thread, sender and
	// recipients.
	AddMessage func(t *testing.T, id, thread, from string, to []string)
	// RemoveMessage makes a message of Account absent (erased, or in no active mailbox).
	RemoveMessage func(t *testing.T, id string)
}

// Harness makes a fresh Fixture for one case.
type Harness func(t *testing.T) Fixture

// Run runs every case against h.
func Run(t *testing.T, h Harness) {
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.run(t, h(t)) })
	}
}

type testCase struct {
	name string
	run  func(*testing.T, Fixture)
}

var cases = []testCase{
	{"ConnectionGenerationFence", testConnectionGenerationFence},
	{"AccountIsolation", testAccountIsolation},
	{"BatchesAndCheckpoints", testBatchesAndCheckpoints},
	{"ProjectionFences", testProjectionFences},
	{"OperationJournal", testOperationJournal},
	{"ClaimLeasesAndExpiry", testClaimLeasesAndExpiry},
	{"IntentAliasAndHiddenCopy", testIntentAliasAndHiddenCopy},
	{"CreateInvitationAllowance", testCreateInvitationAllowance},
	{"DisconnectKeepsStartedWork", testDisconnectKeepsStartedWork},
	{"SetupJournal", testSetupJournal},
	{"FailedCreationSupersedes", testFailedCreationSupersedes},
	{"InvitationsFollowMessagePresence", testInvitationsFollowMessagePresence},
	{"InvitationJobs", testInvitationJobs},
	{"PartsAndDiscovery", testPartsAndDiscovery},
	{"UIDIndexResolution", testUIDIndexResolution},
	{"IndexPendingAndUnsyncable", testIndexPendingAndUnsyncable},
	{"ExpiredDeliveryInFlight", testExpiredDeliveryInFlight},
	{"ClaimSkipsDisabledAndStaleConnections", testClaimSkipsDisabledAndStaleConnections},
	{"ClaimStopsAfterReconcileAttempts", testClaimStopsAfterReconcileAttempts},
	{"UIDReadsEdges", testUIDReadsEdges},
	{"WindowReadsEdges", testWindowReadsEdges},
}
