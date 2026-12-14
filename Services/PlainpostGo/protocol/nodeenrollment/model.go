// Package nodeenrollment holds the Sync Node admission evidence a trust
// history entry can carry and the Node's cleanup capability.
package nodeenrollment

import (
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/accountlifecycle"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type Action string

const (
	ActionEnroll  Action = "enroll"
	ActionReplace Action = "replace"
)

type AdmissionEvidenceV1 struct {
	AccountID                                                  account.ID
	TrustEpoch                                                 identity.TrustEpoch
	ApproverDeviceID                                           identity.DeviceID
	ClaimID                                                    identity.ClaimID
	NodeDeviceID                                               identity.DeviceID
	Action                                                     Action
	ReplacedNodeID                                             *identity.DeviceID
	SigningPublicKey, AgreementPublicKey, NoiseStaticPublicKey []byte
	EndpointDigest, MatchingTranscriptDigest                   [32]byte
	StepUp                                                     accountlifecycle.StepUpAuthorization
}

func canonicalTime(value time.Time) []byte { return []byte(value.UTC().Format(time.RFC3339)) }
