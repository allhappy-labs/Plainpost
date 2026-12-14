package sync

import (
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The projection carries the provider's List-Unsubscribe headers to storage.
func TestProjectionMessageCarriesListUnsubscribe(t *testing.T) {
	n, err := provider.NormalizeMIMEMessage(strings.NewReader("From: news@lists.example.com\r\n" +
		"List-Unsubscribe: <https://lists.example.com/u>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" +
		"Content-Type: text/plain\r\n\r\nHello\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	n.ProviderStableID, n.ProviderThreadID, n.ReceivedAt = "m", "t", time.Now()
	m, err := projectionMessage(&n, identity.LogicalMailboxID{}, rawProviderIdentities)
	if err != nil {
		t.Fatal(err)
	}
	if m.ListUnsubscribe != "<https://lists.example.com/u>" || m.ListUnsubscribePost != "List-Unsubscribe=One-Click" {
		t.Fatalf("projection = %q %q", m.ListUnsubscribe, m.ListUnsubscribePost)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
}
