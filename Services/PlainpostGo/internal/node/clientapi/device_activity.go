package clientapi

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// DeviceActivityCapability is the /v1/capabilities feature a Node lists when
// it answers GET /v1/devices/activity.
const DeviceActivityCapability = "device_activity.v1"

const (
	deviceActivityPath = "/v1/devices/activity"
	deviceActivityKind = "node-sync.device-activity.v1"
	// deviceActivityDayLayout is the wire day, a UTC calendar date.
	deviceActivityDayLayout = "2006-01-02"

	maxDeviceActivityDevices = nodesyncv1.PlatformDeviceActivityDevicesMaxItems
)

// DeviceActivityResult is node-sync.device-activity.v1: when the Node last
// heard from each member device. Devices holds the trust head's macos and ios
// members the Node has an accepted signed request from, sorted by device ID.
type DeviceActivityResult struct {
	Devices []DeviceActivity
}

// DeviceActivity is one member device's last accepted signed request,
// coarsened to its UTC day ("2006-01-02"). A day is all the device list's
// "not seen for N days" hint needs, and the Node hands out no finer record of
// when a device is in use.
type DeviceActivity struct {
	DeviceID    identity.DeviceID
	LastSeenDay string
}

// DeviceActivityService is an optional HTTPService capability.
type DeviceActivityService interface {
	DeviceActivity(context.Context, sessionauth.Principal) (DeviceActivityResult, error)
}

// deviceActivityStore reads when each client of the account last had a
// signed request accepted by this Node; *postgres.Repository implements it.
type deviceActivityStore interface {
	ClientLastSeen(context.Context, identity.AccountID, identity.DeviceID) (map[identity.DeviceID]time.Time, error)
}

type deviceActivityDeviceWire struct {
	DeviceID    string `json:"deviceID"`
	LastSeenDay string `json:"lastSeenDay"`
}

type deviceActivityWire struct {
	Devices []deviceActivityDeviceWire `json:"devices"`
	Kind    string                     `json:"kind"`
}

// validDeviceActivityDay reports whether value is a real calendar day in the
// wire layout.
func validDeviceActivityDay(value string) bool {
	parsed, err := time.Parse(deviceActivityDayLayout, value)
	return err == nil && parsed.Format(deviceActivityDayLayout) == value
}

func (value DeviceActivityResult) validate() error {
	if len(value.Devices) > maxDeviceActivityDevices {
		return invalid("device activity devices")
	}
	for index, device := range value.Devices {
		if device.DeviceID.IsZero() || !validDeviceActivityDay(device.LastSeenDay) {
			return invalid("device activity device")
		}
		if index > 0 && bytes.Compare([]byte(value.Devices[index-1].DeviceID.String()), []byte(device.DeviceID.String())) >= 0 {
			return invalid("device activity order")
		}
	}
	return nil
}

func EncodeDeviceActivityV1(value DeviceActivityResult) ([]byte, error) {
	if err := value.validate(); err != nil {
		return nil, err
	}
	wire := deviceActivityWire{Devices: make([]deviceActivityDeviceWire, len(value.Devices)), Kind: deviceActivityKind}
	for index, device := range value.Devices {
		wire.Devices[index] = deviceActivityDeviceWire{DeviceID: device.DeviceID.String(), LastSeenDay: device.LastSeenDay}
	}
	return encodePlatformFamily(deviceActivityKind, wire)
}

// DecodeDeviceActivityV1 is the strict reader (tests and fixtures; the app
// reads the family forward-compatibly).
func DecodeDeviceActivityV1(raw []byte) (DeviceActivityResult, error) {
	var wire deviceActivityWire
	if err := decodePlatformFamily(raw, deviceActivityKind, &wire); err != nil || wire.Kind != deviceActivityKind {
		return DeviceActivityResult{}, invalid("device activity")
	}
	value := DeviceActivityResult{Devices: make([]DeviceActivity, len(wire.Devices))}
	for index, device := range wire.Devices {
		id, err := identity.ParseDeviceID(device.DeviceID)
		if err != nil {
			return DeviceActivityResult{}, invalid("device activity device")
		}
		value.Devices[index] = DeviceActivity{DeviceID: id, LastSeenDay: device.LastSeenDay}
	}
	return value, value.validate()
}

// DeviceActivity answers, for each macos and ios member of the current trust
// head, the UTC day of its last signed request this Node accepted (every
// trust epoch counts). A member the Node has no request from is left out, so
// the app shows nothing for it rather than "not seen". The Sync Node and a
// recovery key are never listed: neither signs client requests.
func (service *Service) DeviceActivity(ctx context.Context, principal sessionauth.Principal) (DeviceActivityResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return DeviceActivityResult{}, err
	}
	if service == nil || service.deviceActivity == nil || service.currentAuthority == nil {
		return DeviceActivityResult{}, serviceProblem(ProblemUnavailable)
	}
	head, err := service.currentAuthority.Load(ctx)
	if err != nil {
		return DeviceActivityResult{}, serviceProblem(ProblemUnavailable)
	}
	if head.Checkpoint.Epoch.Uint64() != principal.TrustEpoch.Uint64() || head.Checkpoint.Revision == 0 || len(head.CommitWire) == 0 {
		return DeviceActivityResult{}, serviceProblem(ProblemConflict)
	}
	state, err := trust.DecodeTrustStateV2(head.CommitWire)
	if err != nil || state.AccountID != principal.AccountID {
		return DeviceActivityResult{}, serviceProblem(ProblemConflict)
	}
	seen, err := service.deviceActivity.ClientLastSeen(ctx, principal.AccountID, principal.NodeID)
	if err != nil {
		return DeviceActivityResult{}, serviceProblem(ProblemUnavailable)
	}
	return deviceActivityResult(state.Members, seen)
}

// deviceActivityResult keeps the device members the Node has heard from,
// each with its UTC day, sorted by device ID. Only a device signs requests,
// so only a device is ever seen.
func deviceActivityResult(members []account.DeviceTrustRecordV2, seen map[identity.DeviceID]time.Time) (DeviceActivityResult, error) {
	result := DeviceActivityResult{Devices: []DeviceActivity{}}
	for _, member := range members {
		if member.Kind != account.RecordKindDevice {
			continue
		}
		at, ok := seen[member.DeviceID]
		if !ok || at.IsZero() {
			continue
		}
		result.Devices = append(result.Devices, DeviceActivity{DeviceID: member.DeviceID, LastSeenDay: at.UTC().Format(deviceActivityDayLayout)})
	}
	sort.Slice(result.Devices, func(i, j int) bool {
		return result.Devices[i].DeviceID.String() < result.Devices[j].DeviceID.String()
	})
	if result.validate() != nil {
		return DeviceActivityResult{}, serviceProblem(ProblemConflict)
	}
	return result, nil
}

var _ DeviceActivityService = (*Service)(nil)

// serveDeviceActivityHTTP is GET /v1/devices/activity, with ordinary session
// admission. Only a failure is logged, in fixed vocabulary.
func serveDeviceActivityHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	if !requireHTTPMethod(writer, request, http.MethodGet) || !requireEmptyHTTPBody(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	service, ok := dependencies.Service.(DeviceActivityService)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	result, err := service.DeviceActivity(request.Context(), principal)
	if err != nil {
		slog.Warn("sync node device activity route", "route", "device_activity", "outcome", "failed", "category", string(ProblemCategory(err)))
	}
	writeHTTPJSONResult(writer, result, err, EncodeDeviceActivityV1)
}
