package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"math/big"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodeNotification "github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

type pushTestDevice struct {
	id                 identity.DeviceID
	signing, agreement *ecdsa.PrivateKey
}

func newPushTestDevice(t *testing.T, id string) pushTestDevice {
	t.Helper()
	parsed, _ := identity.ParseDeviceID(id)
	signing, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	agreement, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return pushTestDevice{id: parsed, signing: signing, agreement: agreement}
}

func (device pushTestDevice) bundle() account.DeviceBundle {
	return account.DeviceBundle{SigningKey: elliptic.Marshal(elliptic.P256(), device.signing.X, device.signing.Y), AgreementKey: elliptic.Marshal(elliptic.P256(), device.agreement.X, device.agreement.Y)}
}

func (device pushTestDevice) keys() accounttrust.NodeKeys {
	return accounttrust.NodeKeys{NodeID: device.id, SigningScalar: [32]byte(device.signing.D.FillBytes(make([]byte, 32))), AgreementScalar: [32]byte(device.agreement.D.FillBytes(make([]byte, 32)))}
}

// pushTestAccount is an account in miniature on a real Node database: a
// genesis head (the iPhones A and B and this Node), then, after
// joinAndRemove, iPhone D joined and B removed. The heads are written to the
// Node's trust store directly, as its own orderings write them, so the
// membership effects of each write apply.
type pushTestAccount struct {
	t             *testing.T
	accountID     identity.AccountID
	node          enrollment.Identity
	a, b, d       pushTestDevice
	person        account.PersonID
	store         *accounttrust.PostgresStore
	genesis, head account.TrustStateV2
}

// device is member as a trust v2 device of the account's one person.
func (w *pushTestAccount) device(member pushTestDevice, role string) trusttest.Device {
	return trusttest.Device{ID: member.id, PersonID: w.person, Kind: account.RecordKindDevice, Platform: "ios", Role: role, Signing: member.signing, Agreement: member.agreement}
}

func seedPushAccount(t *testing.T, ctx context.Context, resources nodeResources, node enrollment.Identity) *pushTestAccount {
	t.Helper()
	w := &pushTestAccount{t: t, node: node, person: trusttest.NewPerson()}
	w.accountID, _ = identity.ParseAccountID("81000000-0000-4000-8000-000000000001")
	w.a, w.b, w.d = newPushTestDevice(t, "81000000-0000-4000-8000-000000000003"), newPushTestDevice(t, "81000000-0000-4000-8000-000000000004"), newPushTestDevice(t, "81000000-0000-4000-8000-000000000005")
	nodeDevice := trusttest.Device{ID: node.NodeID, Kind: account.RecordKindNode, Signing: scalarSigningKey(node.SigningScalar), Agreement: scalarSigningKey(node.AgreementScalar)}
	genesis := trusttest.Genesis(w.accountID, account.TrustPolicyV2{Audience: account.AudiencePersonal, NoOperatorAdmission: true}, w.device(w.a, account.RoleAdmin), nodeDevice, nil)
	genesis = trusttest.Next(genesis, w.device(w.a, account.RoleAdmin), trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.device(w.b, account.RoleAdmin)}})
	var err error
	if w.store, err = accounttrust.NewPostgresStore(resources.secretStore, w.accountID, node.NodeID); err != nil {
		t.Fatal(err)
	}
	w.writeHead(ctx, 0, genesis, trust.CheckpointOfV2(genesis))
	w.genesis, w.head = genesis, genesis
	return w
}

// scalarSigningKey is the P-256 key of scalar.
func scalarSigningKey(scalar [32]byte) *ecdsa.PrivateKey {
	x, y := elliptic.P256().ScalarBaseMult(scalar[:])
	return &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, D: new(big.Int).SetBytes(scalar[:])}
}

func trustCheckpointOf(state account.TrustStateV2) trust.TrustCheckpoint {
	return trust.CheckpointOfV2(state)
}

// writeHead stores state as the head after the stored revision expected.
func (w *pushTestAccount) writeHead(ctx context.Context, expected uint64, state account.TrustStateV2, base trust.TrustCheckpoint) {
	w.t.Helper()
	commitWire, err := trust.EncodeTrustStateV2(state)
	if err != nil {
		w.t.Fatal(err)
	}
	checkpoint := trust.CheckpointOfV2(state)
	var previous *[32]byte
	if state.PreviousCommitDigest != nil {
		value := *state.PreviousCommitDigest
		previous = &value
	}
	if _, err := w.store.Write(ctx, expected, accounttrust.Head{Revision: expected + 1, Checkpoint: checkpoint, CommitWire: commitWire, Base: base, FromGenesis: true}, []accounttrust.Commit{{Checkpoint: checkpoint, Previous: previous, CommitWire: commitWire}}); err != nil {
		w.t.Fatal(err)
	}
}

// joinAndRemove admits iPhone D, then removes iPhone B.
func (w *pushTestAccount) joinAndRemove(ctx context.Context) {
	t := w.t
	t.Helper()
	base := trust.CheckpointOfV2(w.genesis)
	admin := w.device(w.a, account.RoleAdmin)
	admission := trusttest.Next(w.genesis, admin, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.device(w.d, account.RoleAdmin)}})
	current, err := w.store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w.writeHead(ctx, current.Revision, admission, base)
	removal := trusttest.Next(admission, admin, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.b.id}})
	w.writeHead(ctx, current.Revision+1, removal, base)
	w.head = removal
}

type pushTestContent struct{}

func (pushTestContent) NotificationContent(context.Context, identity.AccountID, mail.ProjectionChange) (nodeNotification.Content, bool, error) {
	return nodeNotification.Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message-token", Sender: "A Sender", Subject: "A subject", Preview: "A preview", Badge: 1}, true, nil
}

type pushTestOutbox struct {
	mu    sync.Mutex
	batch nodeNotification.StoredBatch
}

func (outbox *pushTestOutbox) Prepare(_ context.Context, key nodeNotification.PublicationKey, build func() (nodeNotification.PreparedBatch, error)) (nodeNotification.StoredBatch, error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if len(outbox.batch.Envelopes) != 0 || outbox.batch.Terminal {
		return outbox.batch, nil
	}
	prepared, err := build()
	if err != nil {
		return nodeNotification.StoredBatch{}, err
	}
	outbox.batch = nodeNotification.StoredBatch{Key: key, Envelopes: append([]nodeNotification.StoredEnvelope(nil), prepared.Envelopes...), Terminal: len(prepared.Envelopes) == 0}
	return outbox.batch, nil
}

func (outbox *pushTestOutbox) Claim(_ context.Context, _ nodeNotification.PublicationKey, lease nodeNotification.Lease, _ int) (nodeNotification.StoredBatch, error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	result := outbox.batch
	result.Envelopes = append([]nodeNotification.StoredEnvelope(nil), outbox.batch.Envelopes...)
	for index := range result.Envelopes {
		result.Envelopes[index].Lease = lease
	}
	return result, nil
}

func (outbox *pushTestOutbox) Mark(_ context.Context, update nodeNotification.DeliveryUpdate) (nodeNotification.Outcome, error) {
	return update.Outcome, nil
}
