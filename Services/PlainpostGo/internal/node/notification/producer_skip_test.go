package notification

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The provider's clock may run ahead of the Node's: an arrival up to five
// minutes in the future still notifies, a later one does not.
func TestNotificationProducerToleratesProviderClockAhead(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		ahead time.Duration
		want  int
	}{
		{0, 1},
		{90 * time.Second, 1},
		{5 * time.Minute, 1},
		{5*time.Minute + time.Second, 0},
	} {
		producer := testProducer(t, account)
		producer.content = producerContent{arrival: now.Add(test.ahead)}
		batch, err := producer.prepare(context.Background(), PublicationKey{Account: account, Revision: 42}, producerProjection(t, account))
		if err != nil || len(batch.Envelopes) != test.want {
			t.Fatalf("arrival %v ahead: envelopes=%d err=%v, want %d", test.ahead, len(batch.Envelopes), err, test.want)
		}
	}
}
