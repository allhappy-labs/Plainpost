package postgres

import (
	"bytes"
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/notifyfilter"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestNotificationFilterKindsAgree(t *testing.T) {
	if notifyfilter.RecordKind != userrecord.KindNotificationFilter || !userrecord.ValidKind(userrecord.KindNotificationFilter) || userrecord.NodeAuthored(userrecord.KindNotificationFilter) {
		t.Fatalf("kind %q / %q", notifyfilter.RecordKind, userrecord.KindNotificationFilter)
	}
}

func TestLiveNotificationFilterRecordIsTheDevicesOwn(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000901")
	other, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000902")
	payload := []byte(`{"accounts":{"me@example.test":{"policy":"none","claimingCategories":[],"pinnedImportant":[],"pinnedElsewhere":[]}}}`)
	write := func(op string, author identity.DeviceID, recordID string, body []byte) {
		t.Helper()
		if _, err := repository.ApplyUserRecordWrite(ctx, liveAccount, userrecord.Write{OperationID: op, Kind: userrecord.KindNotificationFilter, RecordID: recordID, Payload: body, Device: author}); err != nil {
			t.Fatalf("write %s: %v", op, err)
		}
	}
	if _, found, err := repository.NotificationFilterRecord(ctx, liveAccount, device); err != nil || found {
		t.Fatalf("before any write: found=%v err=%v", found, err)
	}
	write("filter-1", device, device.String(), payload)
	got, found, err := repository.NotificationFilterRecord(ctx, liveAccount, device)
	if err != nil || !found || !bytes.Equal(got, payload) {
		t.Fatalf("own record = %q found=%v err=%v", got, found, err)
	}
	// Another device writing under this device's ID is not trusted.
	write("filter-2", other, device.String(), payload)
	if _, found, err := repository.NotificationFilterRecord(ctx, liveAccount, device); err != nil || found {
		t.Fatalf("record by another device: found=%v err=%v", found, err)
	}
	// The other device's own record is its own, not this device's.
	write("filter-3", other, other.String(), payload)
	if _, found, _ := repository.NotificationFilterRecord(ctx, liveAccount, other); !found {
		t.Fatal("the other device's own record was not found")
	}
	// A delete ends it.
	write("filter-4", device, device.String(), payload)
	if _, err := repository.ApplyUserRecordWrite(ctx, liveAccount, userrecord.Write{OperationID: "filter-5", Kind: userrecord.KindNotificationFilter, RecordID: device.String(), Device: device}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := repository.NotificationFilterRecord(ctx, liveAccount, device); err != nil || found {
		t.Fatalf("deleted record: found=%v err=%v", found, err)
	}
}
