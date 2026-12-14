package clientapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/authz"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// DataExportCapability is the /v1/capabilities feature every Node lists: it answers
// GET /v1/account/data-export.
const DataExportCapability = "data_export.v1"

const (
	dataExportPath = "/v1/account/data-export"
	dataExportKind = "node-account.data-export.v1"
	// MaxDataExportBytes is the most the encoded document may be: below the app's 8 MiB read,
	// with 1 MiB for transport framing.
	MaxDataExportBytes = 7 << 20
)

var errDataExportTooLarge = errors.New("data export too large")

// DataExportService is an optional HTTPService capability.
type DataExportService interface {
	// DataExport is the canonical document of the principal's account.
	DataExport(ctx context.Context, principal sessionauth.Principal) ([]byte, error)
}

// dataExportReader is what the export reads beyond the mail accounts and the search settings;
// *postgres.Repository implements it.
type dataExportReader interface {
	LiveUserRecords(context.Context, identity.AccountID, int) ([]userrecord.Record, error)
	ActiveScheduledJobs(context.Context, identity.AccountID) ([]postgres.ActiveScheduledJob, error)
	OpenFollowUps(context.Context, identity.AccountID) ([]postgres.FollowUp, error)
	LiveSnoozes(context.Context, identity.AccountID) ([]postgres.Snooze, error)
	LiveConversationObjects(context.Context, identity.AccountID, int) ([]convobjects.Object, error)
}

// DataExport is node-account.data-export.v1: everything the Node holds for a person that the
// person can read back, and nothing secret (no credentials, bodies, RFC 5322 bytes,
// attachments or drafts).
type DataExport struct {
	ExportedAt          time.Time
	UserRecords         []ExportedUserRecord
	ConversationObjects []ExportedConversationObject
	PendingJobs         ExportedPendingJobs
	Accounts            []ExportedAccount
	SearchSettings      SearchSettingsResult
}

// ExportedUserRecord is one live user record. Payload is the record's JSON object, keys sorted.
type ExportedUserRecord struct {
	RecordKind string
	RecordID   string
	Revision   uint64
	Payload    []byte
}

// ExportedConversationObject is one live conversation object (conversation-objects-v1), every
// person's included: the export is admin only. Payload is the kind's JSON as stored.
type ExportedConversationObject struct {
	Scope           string
	ObjectID        string
	ConversationKey string
	Keys            []string
	ObjectKind      string
	Owner           string
	Visibility      string
	Revision        uint64
	CreatedAt       time.Time
	UpdatedAt       time.Time
	Payload         []byte
}

// ExportedPendingJobs are the account's jobs that have not run yet.
type ExportedPendingJobs struct {
	FollowUps      []ExportedFollowUp
	Reminders      []ExportedReminder
	ScheduledSends []ExportedScheduledSend
	Snoozes        []ExportedSnooze
}

// ExportedFollowUp is a "remind me if no reply" waiting to fire (State pending or due).
type ExportedFollowUp struct {
	DueAt            time.Time
	ID               string
	LogicalMailboxID identity.LogicalMailboxID
	Recipient        string
	State            string
	Subject          string
}

// ExportedReminder is an active job of a kind other than scheduled send, snooze return and
// follow-up. None exists today.
type ExportedReminder struct {
	DueAt            time.Time
	ID               string
	Kind             string
	LogicalMailboxID identity.LogicalMailboxID
	State            string
}

// ExportedScheduledSend is a scheduled send (State scheduled or running).
type ExportedScheduledSend struct {
	DueAt            time.Time
	ID               string
	LogicalMailboxID identity.LogicalMailboxID
	State            string
}

// ExportedSnooze is a snooze that has not ended.
type ExportedSnooze struct {
	ID               string
	LogicalMailboxID identity.LogicalMailboxID
	Sender           string
	State            string
	Subject          string
	ThreadID         string
	WakeAt           time.Time
}

// ExportedAccount is one mail account and its folder setup. Address is empty for a generic
// account without a composing identity.
type ExportedAccount struct {
	Address     string
	ID          identity.LogicalMailboxID
	Provider    string
	Assignments []ExportedAssignment
	Primary     bool
}

// ExportedAssignment maps a role to a mailbox path.
type ExportedAssignment struct {
	Path string
	Role string
}

type exportRecordWire struct {
	Payload    json.RawMessage `json:"payload"`
	RecordID   string          `json:"recordID"`
	RecordKind string          `json:"recordKind"`
	Revision   string          `json:"revision"`
}

type exportConversationObjectWire struct {
	ConversationKey string   `json:"conversationKey"`
	CreatedAt       string   `json:"createdAt"`
	Keys            []string `json:"keys"`
	ObjectID        string   `json:"objectID"`
	ObjectKind      string   `json:"objectKind"`
	Owner           string   `json:"owner"`
	Payload         string   `json:"payload"`
	Revision        string   `json:"revision"`
	Scope           string   `json:"scope"`
	UpdatedAt       string   `json:"updatedAt"`
	Visibility      string   `json:"visibility"`
}

type exportFollowUpWire struct {
	DueAt            string `json:"dueAt"`
	ID               string `json:"id"`
	LogicalMailboxID string `json:"logicalMailboxID"`
	Recipient        string `json:"recipient"`
	State            string `json:"state"`
	Subject          string `json:"subject"`
}

type exportReminderWire struct {
	DueAt            string `json:"dueAt"`
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	LogicalMailboxID string `json:"logicalMailboxID"`
	State            string `json:"state"`
}

type exportScheduledSendWire struct {
	DueAt            string `json:"dueAt"`
	ID               string `json:"id"`
	LogicalMailboxID string `json:"logicalMailboxID"`
	State            string `json:"state"`
}

type exportSnoozeWire struct {
	ID               string `json:"id"`
	LogicalMailboxID string `json:"logicalMailboxID"`
	Sender           string `json:"sender"`
	State            string `json:"state"`
	Subject          string `json:"subject"`
	ThreadID         string `json:"threadID"`
	WakeAt           string `json:"wakeAt"`
}

type exportPendingWire struct {
	FollowUps      []exportFollowUpWire      `json:"followUps"`
	Reminders      []exportReminderWire      `json:"reminders"`
	ScheduledSends []exportScheduledSendWire `json:"scheduledSends"`
	Snoozes        []exportSnoozeWire        `json:"snoozes"`
}

type exportAssignmentWire struct {
	Path string `json:"path"`
	Role string `json:"role"`
}

type exportAccountSettingsWire struct {
	Assignments []exportAssignmentWire `json:"assignments"`
	Primary     bool                   `json:"primary"`
}

type exportAccountWire struct {
	Address  string                    `json:"address"`
	ID       string                    `json:"id"`
	Provider string                    `json:"provider"`
	Settings exportAccountSettingsWire `json:"settings"`
}

type dataExportWire struct {
	Accounts            []exportAccountWire            `json:"accounts"`
	ConversationObjects []exportConversationObjectWire `json:"conversationObjects"`
	ExportedAt          string                         `json:"exportedAt"`
	Kind                string                         `json:"kind"`
	PendingJobs         exportPendingWire              `json:"pendingJobs"`
	SearchSettings      searchSettingsWire             `json:"searchSettings"`
	UserRecords         []exportRecordWire             `json:"userRecords"`
}

func exportTime(value time.Time) string { return value.UTC().Format(hostedTimeLayout) }

func parseExportTime(value string) (time.Time, error) {
	parsed, err := time.Parse(hostedTimeLayout, value)
	if err != nil {
		return time.Time{}, invalid("data export time")
	}
	return parsed, nil
}

// normalizeExportPayload is a JSON object with its keys sorted and its number lexemes kept.
func normalizeExportPayload(raw []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, invalid("data export payload")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid("data export payload")
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, invalid("data export payload")
	}
	return marshalExport(value)
}

func marshalExport(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte{'\n'}), nil
}

func (value DataExport) wire() (dataExportWire, error) {
	settings, err := searchSettingsToWire(value.SearchSettings)
	if err != nil {
		return dataExportWire{}, err
	}
	wire := dataExportWire{
		Accounts:            make([]exportAccountWire, len(value.Accounts)),
		ExportedAt:          exportTime(value.ExportedAt),
		Kind:                dataExportKind,
		SearchSettings:      settings,
		UserRecords:         make([]exportRecordWire, len(value.UserRecords)),
		ConversationObjects: make([]exportConversationObjectWire, len(value.ConversationObjects)),
		PendingJobs: exportPendingWire{
			FollowUps:      make([]exportFollowUpWire, len(value.PendingJobs.FollowUps)),
			Reminders:      make([]exportReminderWire, len(value.PendingJobs.Reminders)),
			ScheduledSends: make([]exportScheduledSendWire, len(value.PendingJobs.ScheduledSends)),
			Snoozes:        make([]exportSnoozeWire, len(value.PendingJobs.Snoozes)),
		},
	}
	for index, record := range value.UserRecords {
		payload, err := normalizeExportPayload(record.Payload)
		if err != nil {
			return dataExportWire{}, err
		}
		wire.UserRecords[index] = exportRecordWire{Payload: payload, RecordID: record.RecordID, RecordKind: record.RecordKind, Revision: strconv.FormatUint(record.Revision, 10)}
	}
	for index, object := range value.ConversationObjects {
		if len(object.Payload) == 0 || object.Revision == 0 {
			return dataExportWire{}, invalid("data export conversation object")
		}
		wire.ConversationObjects[index] = exportConversationObjectWire{ConversationKey: object.ConversationKey, CreatedAt: exportTime(object.CreatedAt), Keys: append([]string(nil), object.Keys...),
			ObjectID: object.ObjectID, ObjectKind: object.ObjectKind, Owner: object.Owner, Payload: base64.RawURLEncoding.EncodeToString(object.Payload),
			Revision: strconv.FormatUint(object.Revision, 10), Scope: object.Scope, UpdatedAt: exportTime(object.UpdatedAt), Visibility: object.Visibility}
	}
	for index, job := range value.PendingJobs.FollowUps {
		logical, err := encodeLogicalMailboxIDV1(job.LogicalMailboxID)
		if err != nil {
			return dataExportWire{}, err
		}
		wire.PendingJobs.FollowUps[index] = exportFollowUpWire{DueAt: exportTime(job.DueAt), ID: job.ID, LogicalMailboxID: logical, Recipient: job.Recipient, State: job.State, Subject: job.Subject}
	}
	for index, job := range value.PendingJobs.Reminders {
		logical, err := encodeLogicalMailboxIDV1(job.LogicalMailboxID)
		if err != nil {
			return dataExportWire{}, err
		}
		wire.PendingJobs.Reminders[index] = exportReminderWire{DueAt: exportTime(job.DueAt), ID: job.ID, Kind: job.Kind, LogicalMailboxID: logical, State: job.State}
	}
	for index, job := range value.PendingJobs.ScheduledSends {
		logical, err := encodeLogicalMailboxIDV1(job.LogicalMailboxID)
		if err != nil {
			return dataExportWire{}, err
		}
		wire.PendingJobs.ScheduledSends[index] = exportScheduledSendWire{DueAt: exportTime(job.DueAt), ID: job.ID, LogicalMailboxID: logical, State: job.State}
	}
	for index, snooze := range value.PendingJobs.Snoozes {
		logical, err := encodeLogicalMailboxIDV1(snooze.LogicalMailboxID)
		if err != nil {
			return dataExportWire{}, err
		}
		wire.PendingJobs.Snoozes[index] = exportSnoozeWire{ID: snooze.ID, LogicalMailboxID: logical, Sender: snooze.Sender, State: snooze.State, Subject: snooze.Subject, ThreadID: snooze.ThreadID, WakeAt: exportTime(snooze.WakeAt)}
	}
	for index, account := range value.Accounts {
		logical, err := encodeLogicalMailboxIDV1(account.ID)
		if err != nil {
			return dataExportWire{}, err
		}
		assignments := make([]exportAssignmentWire, len(account.Assignments))
		for position, assignment := range account.Assignments {
			assignments[position] = exportAssignmentWire{Path: assignment.Path, Role: assignment.Role}
		}
		wire.Accounts[index] = exportAccountWire{Address: account.Address, ID: logical, Provider: account.Provider, Settings: exportAccountSettingsWire{Assignments: assignments, Primary: account.Primary}}
	}
	return wire, nil
}

func searchSettingsToWire(value SearchSettingsResult) (searchSettingsWire, error) {
	if err := value.validate(); err != nil {
		return searchSettingsWire{}, err
	}
	wire := searchSettingsWire{Accounts: make([]searchAccountStateWire, len(value.Accounts)), BodyIndex: value.BodyIndex, Kind: searchSettingsKind}
	for index, account := range value.Accounts {
		logical, err := encodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return searchSettingsWire{}, err
		}
		wire.Accounts[index] = searchAccountStateWire{BodyIndex: account.BodyIndex, LogicalMailboxID: logical, Override: account.Override, Rebuilding: account.Rebuilding}
	}
	return wire, nil
}

// EncodeDataExportV1 is the canonical document: sorted keys, every member present. A document
// over MaxDataExportBytes is never produced. Payloads are embedded as they are (the wire
// schema checks the envelope, not the user's JSON).
func EncodeDataExportV1(value DataExport) ([]byte, error) {
	wire, err := value.wire()
	if err != nil {
		return nil, err
	}
	raw, err := marshalExport(wire)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxDataExportBytes {
		return nil, errDataExportTooLarge
	}
	// The schema reads the envelope: the same document with an empty object in place of each
	// payload (a payload is the user's own JSON, validated as an object only).
	envelope := wire
	envelope.UserRecords = make([]exportRecordWire, len(wire.UserRecords))
	for index, record := range wire.UserRecords {
		record.Payload = json.RawMessage("{}")
		envelope.UserRecords[index] = record
	}
	check, err := marshalExport(envelope)
	if err != nil {
		return nil, err
	}
	if err := loadedPlatformSchema.validateFamily(check, dataExportKind); err != nil {
		return nil, invalid("data export schema")
	}
	return raw, nil
}

// DecodeDataExportV1 is the strict reader (tests and vectors): the document must be exactly
// what EncodeDataExportV1 writes.
func DecodeDataExportV1(raw []byte) (DataExport, error) {
	if len(raw) == 0 || len(raw) > MaxDataExportBytes {
		return DataExport{}, invalid("data export size")
	}
	// The envelope goes through the schema with each payload replaced by an empty object, as
	// EncodeDataExportV1 validates it: a payload is the user's own JSON object (any string,
	// NUL included), checked as an object only.
	var tree map[string]any
	treeDecoder := json.NewDecoder(bytes.NewReader(raw))
	treeDecoder.UseNumber()
	if err := treeDecoder.Decode(&tree); err != nil {
		return DataExport{}, invalid("data export")
	}
	if records, ok := tree["userRecords"].([]any); ok {
		for _, entry := range records {
			if record, ok := entry.(map[string]any); ok {
				if _, isObject := record["payload"].(map[string]any); isObject {
					record["payload"] = map[string]any{}
				}
			}
		}
	}
	envelope, err := marshalExport(tree)
	if err != nil {
		return DataExport{}, invalid("data export")
	}
	if err := loadedPlatformSchema.validateFamily(envelope, dataExportKind); err != nil {
		return DataExport{}, invalid("data export schema")
	}
	var wire dataExportWire
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil || wire.Kind != dataExportKind {
		return DataExport{}, invalid("data export")
	}
	exportedAt, err := parseExportTime(wire.ExportedAt)
	if err != nil {
		return DataExport{}, err
	}
	settings := SearchSettingsResult{BodyIndex: wire.SearchSettings.BodyIndex, Accounts: make([]SearchAccountState, len(wire.SearchSettings.Accounts))}
	if wire.SearchSettings.Kind != searchSettingsKind {
		return DataExport{}, invalid("data export search settings")
	}
	for index, account := range wire.SearchSettings.Accounts {
		logical, err := DecodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return DataExport{}, err
		}
		settings.Accounts[index] = SearchAccountState{LogicalMailboxID: logical, Override: account.Override, BodyIndex: account.BodyIndex, Rebuilding: account.Rebuilding}
	}
	value := DataExport{
		ExportedAt:          exportedAt,
		SearchSettings:      settings,
		UserRecords:         make([]ExportedUserRecord, len(wire.UserRecords)),
		ConversationObjects: make([]ExportedConversationObject, len(wire.ConversationObjects)),
		Accounts:            make([]ExportedAccount, len(wire.Accounts)),
		PendingJobs: ExportedPendingJobs{
			FollowUps:      make([]ExportedFollowUp, len(wire.PendingJobs.FollowUps)),
			Reminders:      make([]ExportedReminder, len(wire.PendingJobs.Reminders)),
			ScheduledSends: make([]ExportedScheduledSend, len(wire.PendingJobs.ScheduledSends)),
			Snoozes:        make([]ExportedSnooze, len(wire.PendingJobs.Snoozes)),
		},
	}
	for index, record := range wire.UserRecords {
		revision, err := strconv.ParseUint(record.Revision, 10, 64)
		if err != nil {
			return DataExport{}, invalid("data export revision")
		}
		value.UserRecords[index] = ExportedUserRecord{RecordKind: record.RecordKind, RecordID: record.RecordID, Revision: revision, Payload: append([]byte(nil), record.Payload...)}
	}
	for index, object := range wire.ConversationObjects {
		revision, err := strconv.ParseUint(object.Revision, 10, 64)
		if err != nil {
			return DataExport{}, invalid("data export revision")
		}
		payload, err := base64.RawURLEncoding.Strict().DecodeString(object.Payload)
		if err != nil || len(payload) == 0 {
			return DataExport{}, invalid("data export payload")
		}
		created, err := parseExportTime(object.CreatedAt)
		if err != nil {
			return DataExport{}, err
		}
		updated, err := parseExportTime(object.UpdatedAt)
		if err != nil {
			return DataExport{}, err
		}
		value.ConversationObjects[index] = ExportedConversationObject{Scope: object.Scope, ObjectID: object.ObjectID, ConversationKey: object.ConversationKey, Keys: object.Keys,
			ObjectKind: object.ObjectKind, Owner: object.Owner, Visibility: object.Visibility, Revision: revision, CreatedAt: created, UpdatedAt: updated, Payload: payload}
	}
	for index, job := range wire.PendingJobs.FollowUps {
		logical, err := DecodeLogicalMailboxIDV1(job.LogicalMailboxID)
		if err != nil {
			return DataExport{}, err
		}
		due, err := parseExportTime(job.DueAt)
		if err != nil {
			return DataExport{}, err
		}
		value.PendingJobs.FollowUps[index] = ExportedFollowUp{DueAt: due, ID: job.ID, LogicalMailboxID: logical, Recipient: job.Recipient, State: job.State, Subject: job.Subject}
	}
	for index, job := range wire.PendingJobs.Reminders {
		logical, err := DecodeLogicalMailboxIDV1(job.LogicalMailboxID)
		if err != nil {
			return DataExport{}, err
		}
		due, err := parseExportTime(job.DueAt)
		if err != nil {
			return DataExport{}, err
		}
		value.PendingJobs.Reminders[index] = ExportedReminder{DueAt: due, ID: job.ID, Kind: job.Kind, LogicalMailboxID: logical, State: job.State}
	}
	for index, job := range wire.PendingJobs.ScheduledSends {
		logical, err := DecodeLogicalMailboxIDV1(job.LogicalMailboxID)
		if err != nil {
			return DataExport{}, err
		}
		due, err := parseExportTime(job.DueAt)
		if err != nil {
			return DataExport{}, err
		}
		value.PendingJobs.ScheduledSends[index] = ExportedScheduledSend{DueAt: due, ID: job.ID, LogicalMailboxID: logical, State: job.State}
	}
	for index, snooze := range wire.PendingJobs.Snoozes {
		logical, err := DecodeLogicalMailboxIDV1(snooze.LogicalMailboxID)
		if err != nil {
			return DataExport{}, err
		}
		wake, err := parseExportTime(snooze.WakeAt)
		if err != nil {
			return DataExport{}, err
		}
		value.PendingJobs.Snoozes[index] = ExportedSnooze{ID: snooze.ID, LogicalMailboxID: logical, Sender: snooze.Sender, State: snooze.State, Subject: snooze.Subject, ThreadID: snooze.ThreadID, WakeAt: wake}
	}
	for index, account := range wire.Accounts {
		logical, err := DecodeLogicalMailboxIDV1(account.ID)
		if err != nil {
			return DataExport{}, err
		}
		assignments := make([]ExportedAssignment, len(account.Settings.Assignments))
		for position, assignment := range account.Settings.Assignments {
			assignments[position] = ExportedAssignment{Path: assignment.Path, Role: assignment.Role}
		}
		value.Accounts[index] = ExportedAccount{Address: account.Address, ID: logical, Provider: account.Provider, Assignments: assignments, Primary: account.Settings.Primary}
	}
	// Exactly the canonical bytes: sorted keys at every level, nothing extra.
	canonical, err := EncodeDataExportV1(value)
	if err != nil || !bytes.Equal(canonical, raw) {
		return DataExport{}, invalid("noncanonical data export")
	}
	return value, nil
}

// DataExport reads the principal's account into the canonical document. It stops reading as
// soon as the data is known not to fit, and never returns a partial document. Only an admin
// device may export (team-foundations design §2.4, owner decision 2026-11-20): in a team
// tenant the export holds every person's mail, so a member is refused as unauthorized
// before anything is read.
func (service *Service) DataExport(ctx context.Context, principal sessionauth.Principal) ([]byte, error) {
	if err := validatePrincipal(principal); err != nil {
		return nil, err
	}
	if !authz.Decide(authz.Device(principal), authz.ActAccountExport, authz.Resource{}) {
		return nil, serviceProblem(ProblemUnauthorized)
	}
	if service == nil || service.dataExport == nil || service.accounts == nil || service.searchSettings == nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	account := principal.AccountID
	records, err := service.dataExport.LiveUserRecords(ctx, account, MaxDataExportBytes)
	if err != nil {
		return nil, mapDataExportError(err)
	}
	objects, err := service.dataExport.LiveConversationObjects(ctx, account, MaxDataExportBytes)
	if err != nil {
		return nil, mapDataExportError(err)
	}
	jobs, err := service.dataExport.ActiveScheduledJobs(ctx, account)
	if err != nil {
		return nil, mapDataExportError(err)
	}
	followUps, err := service.dataExport.OpenFollowUps(ctx, account)
	if err != nil {
		return nil, mapDataExportError(err)
	}
	snoozes, err := service.dataExport.LiveSnoozes(ctx, account)
	if err != nil {
		return nil, mapDataExportError(err)
	}
	rows, err := service.accounts.LoadMailAccounts(ctx, account)
	if err != nil {
		return nil, mapDataExportError(err)
	}
	settings, err := service.SearchSettings(ctx, principal)
	if err != nil {
		return nil, err
	}
	now := time.Now
	if service.now != nil {
		now = service.now
	}
	document := DataExport{ExportedAt: now().UTC().Truncate(time.Second), SearchSettings: settings}
	document.UserRecords = make([]ExportedUserRecord, len(records))
	for index, record := range records {
		document.UserRecords[index] = ExportedUserRecord{RecordKind: record.Kind, RecordID: record.RecordID, Revision: record.Revision, Payload: record.Payload}
	}
	document.ConversationObjects = make([]ExportedConversationObject, len(objects))
	for index, object := range objects {
		revision, err := strconv.ParseUint(object.Revision, 10, 64)
		if err != nil {
			return nil, serviceProblem(ProblemUnavailable)
		}
		document.ConversationObjects[index] = ExportedConversationObject{Scope: object.Scope, ObjectID: object.ObjectID, ConversationKey: object.ConversationKey, Keys: object.Keys,
			ObjectKind: object.ObjectKind, Owner: object.Owner, Visibility: string(object.Visibility), Revision: revision, CreatedAt: object.CreatedAt, UpdatedAt: object.UpdatedAt, Payload: object.Payload}
	}
	document.PendingJobs = ExportedPendingJobs{
		FollowUps:      make([]ExportedFollowUp, 0, len(followUps)),
		Reminders:      []ExportedReminder{},
		ScheduledSends: []ExportedScheduledSend{},
		Snoozes:        make([]ExportedSnooze, 0, len(snoozes)),
	}
	for _, job := range jobs {
		switch job.Kind {
		case scheduler.KindScheduledSend:
			document.PendingJobs.ScheduledSends = append(document.PendingJobs.ScheduledSends, ExportedScheduledSend{DueAt: job.DueAt, ID: job.ID, LogicalMailboxID: job.LogicalMailbox, State: job.State})
		case scheduler.KindSnoozeReturn, scheduler.KindFollowUp:
			// Reported as snoozes and follow-ups.
		default:
			document.PendingJobs.Reminders = append(document.PendingJobs.Reminders, ExportedReminder{DueAt: job.DueAt, ID: job.ID, Kind: job.Kind, LogicalMailboxID: job.LogicalMailbox, State: job.State})
		}
	}
	for _, followUp := range followUps {
		document.PendingJobs.FollowUps = append(document.PendingJobs.FollowUps, ExportedFollowUp{DueAt: followUp.DueAt, ID: followUp.FollowUpID, LogicalMailboxID: followUp.LogicalMailbox, Recipient: followUp.Recipient, State: followUp.State, Subject: followUp.Subject})
	}
	for _, snooze := range snoozes {
		document.PendingJobs.Snoozes = append(document.PendingJobs.Snoozes, ExportedSnooze{ID: snooze.JobID, LogicalMailboxID: snooze.LogicalMailbox, Sender: snooze.Sender, State: snooze.State, Subject: snooze.Subject, ThreadID: snooze.ThreadID, WakeAt: snooze.WakeAt})
	}
	document.Accounts = make([]ExportedAccount, 0, len(rows))
	for _, row := range rows {
		exported := ExportedAccount{Address: row.ProviderIdentity, ID: row.LogicalMailboxID, Assignments: []ExportedAssignment{}, Primary: row.Primary}
		switch row.ProviderKind {
		case provider.ProviderGmail:
			exported.Provider = "gmail"
		case provider.ProviderGeneric:
			exported.Provider = "generic"
		default:
			// A kind the wire has no name for: refuse rather than misreport it.
			return nil, serviceProblem(ProblemUnavailable)
		}
		for _, assignment := range row.Assignments {
			if mapped, ok := mapMailboxAssignment(assignment); ok {
				exported.Assignments = append(exported.Assignments, ExportedAssignment{Path: mapped.MailboxHandle, Role: mapped.Role})
			}
		}
		sort.SliceStable(exported.Assignments, func(a, b int) bool {
			if exported.Assignments[a].Path != exported.Assignments[b].Path {
				return exported.Assignments[a].Path < exported.Assignments[b].Path
			}
			return exported.Assignments[a].Role < exported.Assignments[b].Role
		})
		document.Accounts = append(document.Accounts, exported)
	}
	sort.SliceStable(document.Accounts, func(a, b int) bool {
		return bytes.Compare(document.Accounts[a].ID.Bytes(), document.Accounts[b].ID.Bytes()) < 0
	})
	raw, err := EncodeDataExportV1(document)
	if errors.Is(err, errDataExportTooLarge) {
		return nil, serviceProblemBecause(ProblemConflict, ReasonDataExportTooLarge)
	}
	if err != nil {
		return nil, serviceProblem(ProblemUnavailable)
	}
	return raw, nil
}

func mapDataExportError(err error) error {
	if errors.Is(err, postgres.ErrDataExportTooLarge) {
		return serviceProblemBecause(ProblemConflict, ReasonDataExportTooLarge)
	}
	return serviceProblem(ProblemUnavailable)
}

var _ DataExportService = (*Service)(nil)

// dataExportRunning holds the accounts with an export under way in this process: building
// one reads up to 7 MiB, so a second at once is refused rather than queued.
var dataExportRunning sync.Map

// maxConcurrentDataExports bounds the exports running at once in a process (a hosted process
// serves many tenants, and each export holds several copies of up to 7 MiB); one more is
// refused like a second export of the same account.
const maxConcurrentDataExports = 2

var dataExportSlots = make(chan struct{}, maxConcurrentDataExports)

// serveDataExportHTTP is GET /v1/account/data-export with ordinary session admission. Only a
// failure is logged, in fixed vocabulary.
func serveDataExportHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	writer.Header().Set("Cache-Control", "no-store")
	if !requireHTTPMethod(writer, request, http.MethodGet) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	if !requireEmptyHTTPBody(writer, request) {
		return
	}
	service, ok := dependencies.Service.(DataExportService)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	if _, busy := dataExportRunning.LoadOrStore(principal.AccountID, struct{}{}); busy {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	defer dataExportRunning.Delete(principal.AccountID)
	select {
	case dataExportSlots <- struct{}{}:
		defer func() { <-dataExportSlots }()
	default:
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	raw, err := service.DataExport(request.Context(), principal)
	if err == nil && len(raw) > MaxDataExportBytes {
		err = serviceProblemBecause(ProblemConflict, ReasonDataExportTooLarge)
	}
	if err != nil {
		slog.Warn("sync node data export route", "route", "data_export", "outcome", "failed", "category", string(ProblemCategory(err)), "reason", string(ProblemReasonOf(err)))
		writeHTTPServiceError(writer, err)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(raw)
}
