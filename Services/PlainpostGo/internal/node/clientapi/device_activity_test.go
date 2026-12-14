package clientapi

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

type deviceActivityStoreStub struct {
	seen    map[identity.DeviceID]time.Time
	err     error
	reads   int
	account identity.AccountID
	node    identity.DeviceID
}

func (stub *deviceActivityStoreStub) ClientLastSeen(_ context.Context, accountID identity.AccountID, node identity.DeviceID) (map[identity.DeviceID]time.Time, error) {
	stub.reads++
	stub.account, stub.node = accountID, node
	return stub.seen, stub.err
}

type activityMember struct {
	id identity.DeviceID
	// platform is a device's platform, or the record kind "node" or
	// "recovery".
	platform string
}

func activityDevice(t *testing.T, value string) identity.DeviceID {
	t.Helper()
	id, err := identity.ParseDeviceID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func activityKeys(t *testing.T, id identity.DeviceID) accounttrust.NodeKeys {
	t.Helper()
	signing, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	agreement, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return accounttrust.NodeKeys{NodeID: id, SigningScalar: [32]byte(signing.D.FillBytes(make([]byte, 32))), AgreementScalar: [32]byte(agreement.Bytes())}
}

// activityHead is a structurally valid trust head listing members (its
// signatures are never checked here: the current authority already was).
func activityHead(t *testing.T, accountID identity.AccountID, epoch identity.TrustEpoch, members ...activityMember) accounttrust.Head {
	t.Helper()
	records := make([]account.DeviceTrustRecordV2, 0, len(members))
	for index, member := range members {
		keys := activityKeys(t, member.id)
		record := account.DeviceTrustRecordV2{AccountID: accountID, Epoch: epoch, Revision: 1, DeviceID: member.id, PersonID: account.PersonID(member.id), Kind: account.RecordKindDevice, Platform: member.platform, Role: account.RoleMember, Suite: account.SuiteP256V1, PublicBundle: account.DeviceBundle{SigningKey: keys.SigningPublic(), AgreementKey: keys.AgreementPublic()}, SignerDeviceID: members[0].id, Signature: bytes.Repeat([]byte{1}, 64)}
		if index == 0 {
			record.Role = account.RoleAdmin
		}
		switch member.platform {
		case "node":
			record.Kind, record.Platform, record.Role, record.PersonID = account.RecordKindNode, "", "", account.PersonID{}
		case "recovery":
			record.Kind, record.Platform = account.RecordKindRecovery, ""
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return bytes.Compare(records[i].DeviceID[:], records[j].DeviceID[:]) < 0 })
	targets := make([]identity.DeviceID, 0, len(records))
	for _, record := range records {
		targets = append(targets, record.DeviceID)
	}
	state := account.TrustStateV2{AccountID: accountID, Epoch: epoch, Revision: 4, Transition: account.TrustTransitionV2{Kind: account.TransitionV2Genesis, TargetDeviceIDs: targets, PriorRecordDigests: []account.PriorRecordDigest{}}, Policy: account.TrustPolicyV2{Audience: account.AudienceTeam}, Members: records, SignerDeviceID: members[0].id, Signature: bytes.Repeat([]byte{2}, 64)}
	wire, err := trust.EncodeTrustStateV2(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trust.DecodeTrustStateV2(wire); err != nil {
		t.Fatalf("head wire: %v", err)
	}
	return accounttrust.Head{Revision: 9, Checkpoint: trust.TrustCheckpoint{Epoch: epoch, Revision: 4}, CommitWire: wire}
}

func serveDeviceActivity(t *testing.T, service HTTPService, method string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var request *http.Request
	if body == nil {
		request = httptest.NewRequest(method, "/v1/devices/activity", nil)
	} else {
		request = httptest.NewRequest(method, "/v1/devices/activity", bytes.NewReader(body))
	}
	response := httptest.NewRecorder()
	mailModeHTTPHandler(t, service, clientAPIHTTPReady).ServeHTTP(response, request)
	return response
}

// The head's macos and ios members the Node heard from, each with the UTC day
// of its last accepted request, in the fixture's exact bytes. The Sync Node,
// a recovery key, a device the head no longer lists and a member never heard
// from are left out.
func TestDeviceActivityRouteListsMembersByUTCDay(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	phone := activityDevice(t, "11111111-1111-4111-8111-111111111111")
	mac := activityDevice(t, "33333333-3333-4333-8333-333333333333")
	silent := activityDevice(t, "44444444-4444-4444-8444-444444444444")
	removed := activityDevice(t, "55555555-5555-4555-8555-555555555555")
	recovery := activityDevice(t, "66666666-6666-4666-8666-666666666666")
	head := activityHead(t, principal.AccountID, principal.TrustEpoch,
		activityMember{phone, "ios"}, activityMember{mac, "macos"}, activityMember{silent, "ios"},
		activityMember{recovery, "recovery"}, activityMember{principal.NodeID, "node"})
	berlin := time.FixedZone("CET", 3600)
	stub := &deviceActivityStoreStub{seen: map[identity.DeviceID]time.Time{
		phone: time.Date(2026, 10, 20, 23, 59, 59, 0, time.UTC),
		// 00:30 on the 13th in Berlin is still the 12th in UTC.
		mac:              time.Date(2026, 11, 13, 0, 30, 0, 0, berlin),
		removed:          time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC),
		recovery:         time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC),
		principal.NodeID: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC),
	}}
	service := &Service{deviceActivity: stub, currentAuthority: currentAuthorityLoaderStub{state: head}}

	want := platformVector(t, "deviceActivity", "valid", "2026-10-20")
	response := serveDeviceActivity(t, service, http.MethodGet, nil)
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), want) {
		t.Fatalf("GET = %d %s, want %s", response.Code, response.Body.String(), want)
	}
	if stub.reads != 1 || stub.account != principal.AccountID || stub.node != principal.NodeID {
		t.Fatalf("read %d times for %v on %v", stub.reads, stub.account, stub.node)
	}
	decoded, err := DecodeDeviceActivityV1(response.Body.Bytes())
	if err != nil || len(decoded.Devices) != 2 || decoded.Devices[1] != (DeviceActivity{DeviceID: mac, LastSeenDay: "2026-11-12"}) {
		t.Fatalf("decoded = %#v, %v", decoded, err)
	}
	if again, err := EncodeDeviceActivityV1(decoded); err != nil || !bytes.Equal(again, want) {
		t.Fatalf("re-encoded = %s, %v", again, err)
	}

	// Nothing heard from anyone yet: an empty list, never an error.
	stub.seen = map[identity.DeviceID]time.Time{}
	response = serveDeviceActivity(t, service, http.MethodGet, nil)
	if response.Code != http.StatusOK || response.Body.String() != `{"devices":[],"kind":"node-sync.device-activity.v1"}` {
		t.Fatalf("GET with no requests = %d %s", response.Code, response.Body.String())
	}
}

// A body, another method, a head of another epoch and a store that can't be
// read are refused; nothing is guessed.
func TestDeviceActivityRefusals(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	phone := activityDevice(t, "11111111-1111-4111-8111-111111111111")
	head := activityHead(t, principal.AccountID, principal.TrustEpoch, activityMember{phone, "ios"})
	stub := &deviceActivityStoreStub{seen: map[identity.DeviceID]time.Time{phone: time.Now()}}
	service := &Service{deviceActivity: stub, currentAuthority: currentAuthorityLoaderStub{state: head}}

	if response := serveDeviceActivity(t, service, http.MethodGet, []byte(`{}`)); response.Code != http.StatusBadRequest {
		t.Fatalf("GET with a body = %d %s", response.Code, response.Body.String())
	}
	if response := serveDeviceActivity(t, service, http.MethodPost, nil); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d %s", response.Code, response.Body.String())
	}
	if stub.reads != 0 {
		t.Fatalf("a refused request read the store %d times", stub.reads)
	}

	stale := head
	stale.Checkpoint.Epoch = principal.TrustEpoch + 1
	if _, err := (&Service{deviceActivity: stub, currentAuthority: currentAuthorityLoaderStub{state: stale}}).DeviceActivity(context.Background(), principal); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("another epoch's head = %v", err)
	}
	other := clientAPIHTTPPrincipal2()
	if _, err := service.DeviceActivity(context.Background(), other); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("another account's head = %v", err)
	}
	stub.err = errors.New("database is down")
	if _, err := service.DeviceActivity(context.Background(), principal); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("an unreadable store = %v", err)
	}
	if _, err := (&Service{currentAuthority: currentAuthorityLoaderStub{state: head}}).DeviceActivity(context.Background(), principal); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("no store = %v", err)
	}
}

// The codec refuses what the fixture can't carry: more members than a head
// holds, an unsorted or repeated device, a day that isn't a calendar day.
func TestDeviceActivityCodecBounds(t *testing.T) {
	devices := make([]DeviceActivity, maxDeviceActivityDevices+1)
	for index := range devices {
		devices[index] = DeviceActivity{DeviceID: activityDevice(t, "00000000-0000-4000-8000-0000000000"+string(rune('a'+index/10))+string(rune('0'+index%10))), LastSeenDay: "2026-11-12"}
	}
	if _, err := EncodeDeviceActivityV1(DeviceActivityResult{Devices: devices[:maxDeviceActivityDevices]}); err != nil {
		t.Fatalf("a full head's devices: %v", err)
	}
	for name, value := range map[string]DeviceActivityResult{
		"too many": {Devices: devices},
		"unsorted": {Devices: []DeviceActivity{devices[1], devices[0]}},
		"repeated": {Devices: []DeviceActivity{devices[0], devices[0]}},
		"no day":   {Devices: []DeviceActivity{{DeviceID: devices[0].DeviceID, LastSeenDay: "2026-02-30"}}},
		"time":     {Devices: []DeviceActivity{{DeviceID: devices[0].DeviceID, LastSeenDay: "2026-11-12T08"}}},
		"zero":     {Devices: []DeviceActivity{{LastSeenDay: "2026-11-12"}}},
	} {
		if _, err := EncodeDeviceActivityV1(value); err == nil {
			t.Errorf("%s encoded", name)
		}
	}
}
