package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestOperationsDispatchesAdmitAndRemoveDevice(t *testing.T) {
	var admits int
	var removed identity.DeviceID
	runners := operationsCommandRunners{
		admitDevice: func(context.Context, *account.PersonID, io.Writer) error { admits++; return nil },
		removeDevice: func(_ context.Context, device identity.DeviceID, _ io.Writer) error {
			removed = device
			return nil
		},
	}
	run := func(args ...string) error {
		return runOperationsCommandWithTerminalInputAndRunners(context.Background(), args, strings.NewReader(""), &strings.Builder{}, func(io.Reader) bool { return false }, func() (io.ReadCloser, error) {
			return nil, errors.New("no terminal")
		}, runners)
	}
	if err := run("admit-device"); err != nil || admits != 1 {
		t.Fatalf("admit-device = %v after %d calls", err, admits)
	}
	if err := run("admit-device", "extra"); err == nil || !strings.Contains(err.Error(), operationsAdmitDeviceUsage) {
		t.Fatalf("admit-device with an argument = %v", err)
	}
	const device = "11111111-2222-4333-8444-555555555555"
	if err := run("remove-device", device); err != nil || removed.String() != device {
		t.Fatalf("remove-device = %v, %s", err, removed)
	}
	if err := run("remove-device"); err == nil || !strings.Contains(err.Error(), operationsRemoveDeviceUsage) {
		t.Fatalf("remove-device without an ID = %v", err)
	}
	if err := run("remove-device", "not-a-device"); err == nil || !strings.Contains(err.Error(), "device ID is not valid") {
		t.Fatalf("remove-device with a bad ID = %v", err)
	}
	if diagnostic, ok := operationsFailureDiagnostic([]string{"remove-device"}, errors.New(operatorAdmissionOffMessage)); !ok || !strings.Contains(diagnostic, "turned off") {
		t.Fatalf("diagnostic = %q, %t", diagnostic, ok)
	}
}

// On a chain that says no, the tool says plainly what it can't do, and doesn't
// tell the operator to turn on a setting that wouldn't help.
func TestOperatorCommandsSayWhatAChainThatRefusesThemMeans(t *testing.T) {
	err := operatorError(accounttrust.ErrChainRefusesOperator)
	if err == nil || err.Error() != operatorChainRefusesMessage || strings.Contains(err.Error(), "turned off") {
		t.Fatalf("message = %v", err)
	}
	if diagnostic, ok := operationsFailureDiagnostic([]string{"remove-device"}, err); !ok || !strings.Contains(diagnostic, "can't add or remove a device") {
		t.Fatalf("diagnostic = %q, %t", diagnostic, ok)
	}
}

func TestOperatorCommandsAreRefusedWhenOperatorAdmissionIsOff(t *testing.T) {
	cfg := config.Config{}
	var output strings.Builder
	if err := runLocalAdmitDeviceWithConfig(context.Background(), cfg, nil, &output, time.Millisecond); err == nil || err.Error() != operatorAdmissionOffMessage {
		t.Fatalf("admit-device with the flag off = %v", err)
	}
	device, _ := identity.ParseDeviceID("11111111-2222-4333-8444-555555555555")
	if err := runLocalRemoveDeviceWithConfig(context.Background(), cfg, device, &output); err == nil || err.Error() != operatorAdmissionOffMessage {
		t.Fatalf("remove-device with the flag off = %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("a refused command printed %q", output.String())
	}
}
