package enrollment

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"math/big"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var (
	ErrConflict = errors.New("node enrollment conflicts")
	ErrRejected = errors.New("node enrollment rejected")
	// ErrPreCleanupInstallation means the stored installation was written by
	// an earlier version: a Node set up through Plainpost Central (a Central
	// activation, or a Central claim still pending), or a Node account that
	// still kept Central fields. This version can't run it.
	ErrPreCleanupInstallation = errors.New("this Node was set up through Plainpost Central or by an earlier Plainpost version, which this version no longer supports; erase its data directory and database volume and set it up again with a new Server Setup file")
)

type InstallationStateStore interface {
	Load(context.Context) (InstallationState, error)
	LoadOrInitialize(context.Context) (InstallationState, error)
	BindBootstrap(context.Context, uint64, BootstrapState) (InstallationState, error)
}

type InstallationState struct {
	Revision  uint64
	Identity  Identity
	Active    *ActiveState
	Bootstrap *BootstrapState
}

// ActiveState is a Node that is the account: activated by the owner's
// genesis with a v3 Server Setup file (activation v4).
type ActiveState struct {
	AccountID                  identity.AccountID
	NodeID                     identity.DeviceID
	TrustEpoch                 identity.TrustEpoch
	TrustCommitWire            []byte
	EvidenceWire               []byte
	TrustCommitDigest          [32]byte
	ActivationTranscriptDigest [32]byte
	// ActivationVersion is always ActivationVersionNodeAccount.
	ActivationVersion uint16
	// CleanupCapabilityWire is the Node's own cleanup capability (backup,
	// restore and erase).
	CleanupCapabilityWire []byte
}

// EnrollmentService presents the Node to the holder of its Server Setup
// file and activates it with the owner's genesis.
type EnrollmentService struct {
	store    InstallationStateStore
	endpoint string
	clock    func() time.Time
	entropy  io.Reader
	// requireNoOperatorAdmission: this Node takes only a genesis that refuses server-added
	// devices, as every hosted Node does.
	requireNoOperatorAdmission bool
}

// RequireNoOperatorAdmission makes this Node refuse a genesis that lets a server add devices.
func (service *EnrollmentService) RequireNoOperatorAdmission() {
	service.requireNoOperatorAdmission = true
}

func NewEnrollmentService(store InstallationStateStore, endpoint string) (*EnrollmentService, error) {
	return newEnrollmentService(store, endpoint, time.Now, rand.Reader)
}

func newEnrollmentService(store InstallationStateStore, endpoint string, clock func() time.Time, entropy io.Reader) (*EnrollmentService, error) {
	canonical, err := CanonicalEndpoint(endpoint)
	if err != nil || store == nil || clock == nil || entropy == nil {
		return nil, ErrRejected
	}
	return &EnrollmentService{store: store, endpoint: canonical, clock: clock, entropy: entropy}, nil
}

func validState(value InstallationState) bool {
	if value.Revision == 0 || !validIdentity(value.Identity) {
		return false
	}
	if value.Bootstrap == nil {
		return true
	}
	return validBootstrapState(*value.Bootstrap, value.Identity) && value.Bootstrap.Consumed == (value.Active != nil)
}

func signLowS(scalar [32]byte, transcript []byte, entropy io.Reader) ([]byte, error) {
	d := new(big.Int).SetBytes(scalar[:])
	if d.Sign() <= 0 || d.Cmp(elliptic.P256().Params().N) >= 0 {
		return nil, ErrRejected
	}
	x, y := elliptic.P256().ScalarBaseMult(scalar[:])
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(entropy, &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, D: d}, digest[:])
	if err != nil {
		return nil, err
	}
	half := new(big.Int).Rsh(new(big.Int).Set(elliptic.P256().Params().N), 1)
	if s.Cmp(half) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature, nil
}
