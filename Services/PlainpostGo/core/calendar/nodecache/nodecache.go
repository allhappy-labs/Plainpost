// Package nodecache holds the row types of the Node accounts' calendar cache and intent ledger (phase 7 plan, P7-n1):
// core/store/calendarsqlite stores them (node_cache.go) and core/calendar/nodeclient reads and writes them through its
// Store port. It has no dependencies, so the client's package (which the Sync Node's acceptance tests import) never
// depends on the device store or its cgo driver.
package nodecache

import "time"

// State is an account's cached capabilities and connections (nil: never read).
type State struct {
	Capabilities   []byte
	CapabilitiesAt time.Time
	Connections    []byte
	ConnectionsAt  time.Time
}

// Window is one fetched window of an account.
type Window struct {
	Key         string
	FetchedAt   time.Time
	RefreshedAt string
	Coverage    string
	Failures    []byte
	Events      []Event
}

// Event is one cached event: its ID and canonical body.
type Event struct {
	ID   string
	Body []byte
}

// Invitations is one message's cached invitations.
type Invitations struct {
	Body      []byte
	FetchedAt time.Time
}

// Intent is one row of the intent ledger.
type Intent struct {
	Account, OperationID, Kind string
	NodeID                     string // Durable ownership; never inferred from another account.
	Command                    []byte
	State                      string
	Receipt                    []byte
	CreatedAt, SentAt          time.Time
	UpdatedAt                  time.Time
	// NextCheck is when the follow loop reads the receipt next; zero: never.
	NextCheck time.Time
	Checks    int
}

// Ledger states (Intent.State). They are checked in Go, not by the table, as the operation journal's are.
const (
	// Following: the receipt is read again at NextCheck.
	Following = "following"
	// Settled: the last receipt is final (the calendar failed, or confirmed with its delivery done), or the Node
	// pruned the operation after it finished.
	Settled = "settled"
	// Unknown: the Node said the account never admitted the operation.
	Unknown = "unknown"
	// Abandoned: followed too long; its last receipt stays readable.
	Abandoned = "abandoned"
)

// Ledger kinds (Intent.Kind): the command's one branch.
const (
	Create   = "create"
	Edit     = "edit"
	Response = "response"
)

// Followed reports that the follow loop still reads the intent's receipt.
func (i Intent) Followed() bool { return i.State == Following && !i.NextCheck.IsZero() }

// Unadmitted reports the Node's definitive "never received": unknown, with no receipt ever read.
func (i Intent) Unadmitted() bool { return i.State == Unknown && i.Receipt == nil }
