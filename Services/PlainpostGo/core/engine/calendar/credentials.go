package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Credentials (decision 8): a CalDAV connection's password lives in the account's calendar scope of the host's
// SecretStore (host.NewDeviceCalendarSecretRef, one record per connection), never in core-calendar.sqlite, and never
// crosses the ABI after CalendarConfigure. The record holds the connection's stored credentials by generation
// (setup.StoredCredential, as the Node stores one per generation): a reconnect writes the new generation beside the
// working one before its setup completes, and the old one goes once it did, so a failed reconnect leaves the working
// generation's password in place. A Google connection holds no secret: it runs on the account's own grant
// (setup.ExistingGrantCredential).

// credentialRecord is a CalDAV connection's calendar-scope secret.
type credentialRecord struct {
	// Generations maps a generation (decimal) to its setup.StoredCredential bytes.
	Generations map[string]json.RawMessage `json:"generations"`
}

func (e *Engine) credentialRef(deviceID string, connection calendar.ConnectionID) (host.SecretRef, error) {
	return host.NewDeviceCalendarSecretRef(deviceID, host.CalendarScope(connection), host.SecretKindCalendarPassword)
}

func (e *Engine) readCredentials(ctx context.Context, ref host.SecretRef) (credentialRecord, error) {
	record := credentialRecord{Generations: map[string]json.RawMessage{}}
	if e.cfg.Secrets == nil {
		return record, calendar.ErrSchedulingUnavailable
	}
	raw, err := e.cfg.Secrets.Get(ctx, ref)
	if errors.Is(err, host.ErrSecretNotFound) {
		return record, nil
	}
	if err != nil {
		return record, err
	}
	if json.Unmarshal(raw, &record) != nil {
		return credentialRecord{Generations: map[string]json.RawMessage{}}, calendar.ErrInvalid
	}
	if record.Generations == nil {
		record.Generations = map[string]json.RawMessage{}
	}
	return record, nil
}

// putCredential stores a generation's credential beside the ones in keep (the generation still working); every
// other generation goes.
func (e *Engine) putCredential(ctx context.Context, deviceID string, connection calendar.ConnectionID, generation uint64, stored []byte, keep ...uint64) error {
	ref, err := e.credentialRef(deviceID, connection)
	if err != nil {
		return err
	}
	record, err := e.readCredentials(ctx, ref)
	if err != nil && !errors.Is(err, calendar.ErrInvalid) {
		return err
	}
	next := credentialRecord{Generations: map[string]json.RawMessage{strconv.FormatUint(generation, 10): stored}}
	for _, g := range keep {
		key := strconv.FormatUint(g, 10)
		if raw, ok := record.Generations[key]; ok {
			next.Generations[key] = raw
		}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return e.cfg.Secrets.Put(ctx, ref, raw)
}

// pruneCredentials keeps only generation's credential (after a reconnect completed).
func (e *Engine) pruneCredentials(ctx context.Context, deviceID string, connection calendar.ConnectionID, generation uint64) {
	ref, err := e.credentialRef(deviceID, connection)
	if err != nil {
		return
	}
	record, err := e.readCredentials(ctx, ref)
	key := strconv.FormatUint(generation, 10)
	raw, ok := record.Generations[key]
	if err != nil || !ok || len(record.Generations) == 1 {
		return
	}
	encoded, _ := json.Marshal(credentialRecord{Generations: map[string]json.RawMessage{key: raw}})
	if err := e.cfg.Secrets.Put(ctx, ref, encoded); err != nil {
		e.log("calendar credentials: " + err.Error())
	}
}

// dropCredentials deletes a connection's calendar-scope secret (calendarsqlite's SecretsRetired: a disconnect, a
// failed creation, a removed account, a switch to the Node). A secret already gone is fine.
func (e *Engine) dropCredentials(ctx context.Context, a identity.AccountID, connections []calendar.ConnectionID) error {
	deviceID, ok := e.deviceAccount(a)
	if !ok {
		return calendar.ErrSchedulingUnavailable
	}
	return e.dropDeviceCredentials(ctx, deviceID, connections)
}

// dropDeviceCredentials is dropCredentials by device account ID (a deleted account's is no longer registered).
func (e *Engine) dropDeviceCredentials(ctx context.Context, deviceID string, connections []calendar.ConnectionID) error {
	if e.cfg.Secrets == nil {
		return calendar.ErrSchedulingUnavailable
	}
	for _, connection := range connections {
		ref, err := e.credentialRef(deviceID, connection)
		if err != nil {
			continue
		}
		if err := e.cfg.Secrets.Delete(ctx, ref); err != nil && !errors.Is(err, host.ErrSecretNotFound) {
			return err
		}
	}
	return nil
}

// SecretsRetired is calendarsqlite's Options.SecretsRetired: called after commit, it deletes the retired
// connections' passwords in the background (it must not block the store's caller). A deleted account's (EraseAccount)
// are recorded in the store until the host confirmed their deletion: they are forgotten here once it did, and the
// pass retries what is left (retryRetiredCredentials).
func (e *Engine) SecretsRetired(a identity.AccountID, connections []calendar.ConnectionID) {
	if len(connections) == 0 {
		return
	}
	connections = append([]calendar.ConnectionID(nil), connections...)
	e.background("calendar credentials: retirement", func() {
		ctx := context.Background()
		deviceID, ok := e.deviceAccount(a)
		if !ok {
			e.log("calendar credentials: retirement pending")
			return
		}
		if err := e.dropDeviceCredentials(ctx, deviceID, connections); err != nil {
			e.log("calendar credentials: retirement pending")
			return
		}
		if inst := e.current(); inst != nil {
			for _, connection := range connections {
				_ = inst.store.ForgetRetiredSecret(ctx, deviceID, connection)
			}
		}
	})
}

// providerFactory opens a connection's provider: Google on the account's calendar grant (SPEC-H 8.1, adopting the
// mail grant it ran on before, once; never assembly's Google branch, which would read an empty credential), CalDAV
// with its generation's stored password.
func (e *Engine) providerFactory() calendar.ProviderFactory {
	return func(ctx context.Context, c calendar.Connection) (calendar.Provider, error) {
		deviceID, ok := e.deviceAccount(c.Account)
		if !ok {
			return nil, calendar.ErrStaleGeneration
		}
		if c.Kind == "google" {
			return google.NewClientWithTokenSource(NewConnectedGoogleTokenSource(e.cfg.Accounts, deviceID), e.cfg.Network.Google), nil
		}
		ref, err := e.credentialRef(deviceID, c.ID)
		if err != nil {
			return nil, err
		}
		record, err := e.readCredentials(ctx, ref)
		if err != nil {
			return nil, err
		}
		raw, ok := record.Generations[strconv.FormatUint(c.Generation, 10)]
		if !ok {
			return nil, calendar.ErrStaleGeneration
		}
		var stored setup.StoredCredential
		if json.Unmarshal(raw, &stored) != nil || stored.Generation != c.Generation {
			return nil, calendar.ErrStaleGeneration
		}
		var cfg setup.CalDAVConfiguration
		if json.Unmarshal(stored.Credential, &cfg) != nil {
			return nil, calendar.ErrInvalid
		}
		endpoint, err := url.Parse(c.Endpoint)
		if err != nil {
			return nil, err
		}
		return e.cfg.Network.CalDAVClient(endpoint, c.Username, cfg.Password, cfg.ApprovedRedirectOrigins...)
	}
}

// Disabled connection UUIDs are durable tombstones and cannot be revived. Retry
// their idempotent vault deletions after a lost callback, host failure or crash.
func (e *Engine) retryRetiredCredentials(ctx context.Context, inst *instance) {
	e.setupMu.Lock()
	defer e.setupMu.Unlock()
	for _, id := range e.cfg.Accounts.IDs() {
		if ctx.Err() != nil {
			return
		}
		a := e.accountID(id)
		rows, err := inst.store.Connections(ctx, a)
		if err != nil {
			continue
		}
		for _, c := range rows {
			if !c.Enabled && c.Kind == "caldav" {
				_ = e.dropCredentials(ctx, a, []calendar.ConnectionID{c.ID})
			}
		}
	}
	// A deleted account's connections are gone with it: the store kept its retired CalDAV secrets (EraseAccount).
	// A rotating cursor, as queuedAfter: each pass takes the next batch, and wraps after the last.
	retired, err := inst.store.RetiredSecretsAfter(ctx, retiredSecretsBatch, inst.retiredAfter)
	if err != nil {
		return
	}
	if len(retired) < retiredSecretsBatch {
		inst.retiredAfter = calendarsqlite.RetiredSecret{}
	}
	for _, s := range retired {
		if ctx.Err() != nil {
			return
		}
		if len(retired) == retiredSecretsBatch {
			inst.retiredAfter = s // advance even when this one can't go yet
		}
		if e.dropDeviceCredentials(ctx, s.DeviceAccount, []calendar.ConnectionID{s.Connection}) == nil {
			_ = inst.store.ForgetRetiredSecret(ctx, s.DeviceAccount, s.Connection)
		}
	}
}

// retiredSecretsBatch bounds one pass's retries of deleted accounts' secrets (the rest wait for the next pass).
var retiredSecretsBatch = 64
