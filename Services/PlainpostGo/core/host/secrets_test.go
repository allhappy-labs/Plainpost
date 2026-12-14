package host

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestDeviceSecretRefs(t *testing.T) {
	for _, kind := range []SecretKind{SecretKindIMAPPassword, SecretKindSMTPPassword, SecretKindGoogleRefreshToken, SecretKindMicrosoftRefreshToken} {
		ref, err := NewDeviceSecretRef("acc_someone_example_com", kind)
		if err != nil || !ref.IsDevice() || ref.DeviceAccount() != "acc_someone_example_com" || ref.Kind() != kind || !ref.Account().IsZero() || ref.MailboxScoped() {
			t.Fatalf("NewDeviceSecretRef(%s) = %+v, %v", kind, ref, err)
		}
	}
	for name, build := range map[string]func() (SecretRef, error){
		"empty account": func() (SecretRef, error) { return NewDeviceSecretRef("", SecretKindIMAPPassword) },
		"long account": func() (SecretRef, error) {
			return NewDeviceSecretRef(strings.Repeat("a", MaxDeviceAccountBytes+1), SecretKindIMAPPassword)
		},
		"node kind": func() (SecretRef, error) { return NewDeviceSecretRef("acc_x", SecretKindProviderPassword) },
		"device kind node": func() (SecretRef, error) {
			return NewAccountSecretRef(identity.AccountID(uuid.New()), SecretKindGoogleRefreshToken)
		},
		"device kind mailbox": func() (SecretRef, error) {
			return NewMailboxSecretRef(identity.AccountID(uuid.New()), identity.LogicalMailboxID{1}, SecretKindIMAPPassword)
		},
	} {
		if _, err := build(); !errors.Is(err, ErrSecretInvalid) {
			t.Errorf("%s: err = %v, want ErrSecretInvalid", name, err)
		}
	}
	// A device ref and a Node ref never compare equal, and two device refs compare by account and kind.
	a, _ := NewDeviceSecretRef("acc_x", SecretKindIMAPPassword)
	b, _ := NewDeviceSecretRef("acc_x", SecretKindIMAPPassword)
	c, _ := NewDeviceSecretRef("acc_x", SecretKindSMTPPassword)
	if a != b || a == c {
		t.Fatal("device refs don't compare by account and kind")
	}
}
