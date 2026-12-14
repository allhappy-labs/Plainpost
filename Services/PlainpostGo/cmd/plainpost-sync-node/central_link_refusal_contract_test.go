package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
	nodeNotification "github.com/allhappy-labs/plainpost/services/internal/node/notification"
)

type refusalContractHeaders struct {
	mu      sync.Mutex
	refused []centrallink.RelayRefusal
}

func (headers *refusalContractHeaders) AuthorizeRelayHeaders(context.Context, string, string, []byte) (http.Header, error) {
	header := http.Header{}
	header.Set("Authorization", "PlainpostLink none")
	header.Set("Plainpost-Link-Proof", "x")
	return header, nil
}

func (headers *refusalContractHeaders) RelayRefused(status int, code string) {
	headers.mu.Lock()
	headers.refused = append(headers.refused, centrallink.ClassifyRelayRefusal(status, code))
	headers.mu.Unlock()
}

// Central's real relay handler and the Node's real link relay agree on what
// a lapsed push entitlement looks like (an entitlement refusal: no resume)
// and on what a link refusal looks like (resync and resume).
func TestCentralAndNodeAgreeOnRelayRefusals(t *testing.T) {
	for name, want := range map[string]struct {
		refusal string
		class   centrallink.RelayRefusal
	}{
		"lapsed entitlement": {"not_entitled", centrallink.RefusalEntitlement},
		"refused link":       {"unauthorized", centrallink.RefusalLink},
	} {
		t.Run(name, func(t *testing.T) {
			central := startE2ECentral(t, e2eCentralOptions{RelayRefusal: want.refusal})
			headers := &refusalContractHeaders{}
			relay, err := nodeNotification.NewLinkHTTPRelay(central.origin, headers, central.client)
			if err != nil {
				t.Fatal(err)
			}
			envelope := make([]byte, 64)
			_, _ = rand.Read(envelope)
			if _, err := relay.Submit(context.Background(), nodeNotification.Submission{Envelope: envelope}); !errors.Is(err, nodeNotification.ErrRetryable) {
				t.Fatalf("submit = %v, want retryable", err)
			}
			headers.mu.Lock()
			defer headers.mu.Unlock()
			if len(headers.refused) != 1 || headers.refused[0] != want.class {
				t.Fatalf("refusals = %v, want %v", headers.refused, want.class)
			}
		})
	}
}
