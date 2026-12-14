package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
)

func TestInstallationIdentityLoadsExistingStateWithoutInitialization(t *testing.T) {
	local, err := enrollment.GenerateIdentity(bytes.NewReader(bytes.Repeat([]byte{21}, 256)))
	if err != nil {
		t.Fatal(err)
	}
	loader := &installationIdentityLoaderStub{state: enrollment.InstallationState{Revision: 3, Identity: local}}
	var output bytes.Buffer
	if err := writeInstallationIdentity(context.Background(), loader, &output); err != nil {
		t.Fatal(err)
	}
	if loader.loads != 1 {
		t.Fatalf("installation identity loads = %d", loader.loads)
	}
	var document map[string]string
	if err := json.Unmarshal(output.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	public := local.Public()
	digest := sha256.Sum256(public.SigningPublic)
	want := map[string]string{
		"kind":             "sync-node.installation-identity.v1",
		"nodeDeviceID":     local.NodeID.String(),
		"signingPublicKey": base64.RawURLEncoding.EncodeToString(public.SigningPublic),
		"signingKeyDigest": base64.RawURLEncoding.EncodeToString(digest[:]),
	}
	if len(document) != len(want) {
		t.Fatal("installation identity document has an open shape")
	}
	for key, value := range want {
		if document[key] != value {
			t.Fatalf("installation identity field %s mismatch", key)
		}
	}
	for _, private := range [][32]byte{local.SigningScalar, local.AgreementScalar, local.NoiseStaticScalar, local.SetupSeed} {
		if bytes.Contains(output.Bytes(), []byte(base64.RawURLEncoding.EncodeToString(private[:]))) {
			t.Fatal("installation identity document exposed private material")
		}
	}
	if output.Len() > 1024 || output.Bytes()[output.Len()-1] != '\n' {
		t.Fatal("installation identity document is not bounded newline-delimited JSON")
	}
}

func TestInstallationIdentityFailureWritesNothing(t *testing.T) {
	for _, loader := range []*installationIdentityLoaderStub{
		{err: errors.New("load failed")},
		{state: enrollment.InstallationState{}},
	} {
		var output bytes.Buffer
		if err := writeInstallationIdentity(context.Background(), loader, &output); err == nil {
			t.Fatal("unavailable installation identity accepted")
		}
		if output.Len() != 0 {
			t.Fatal("failed installation identity wrote partial output")
		}
	}
}

type installationIdentityLoaderStub struct {
	state enrollment.InstallationState
	err   error
	loads int
}

func (loader *installationIdentityLoaderStub) Load(context.Context) (enrollment.InstallationState, error) {
	loader.loads++
	return loader.state, loader.err
}
