package centrallink

import (
	"context"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// maxPushRecipients is the producer's per-publication recipient bound.
const maxPushRecipients = 5

// RecipientSource is what the link-mode recipient authority reads.
type RecipientSource interface {
	PushTokens(context.Context, identity.AccountID) ([]nodepostgres.PushTokenRow, error)
}

// Recipients is the producer's recipient authority under the link: every
// iPhone of the Node's current head whose push token Central gave a route
// to. Each
// recipient is stamped with the head it registered with, the one its
// notification extension compares. A device the head doesn't hold gets
// nothing, whatever its rows say.
type Recipients struct {
	Source  RecipientSource
	Trust   accounttrust.Store
	Account identity.AccountID
}

func stampOf(epoch identity.TrustEpoch, revision uint64, head [32]byte) notification.RecipientStamp {
	return notification.RecipientStamp{Epoch: epoch, Revision: revision, Head: head}
}

func (source Recipients) Current(ctx context.Context, accountID identity.AccountID) (notification.RecipientSet, error) {
	if accountID != source.Account || source.Source == nil || source.Trust == nil {
		return notification.RecipientSet{}, notification.ErrConflict
	}
	head, err := source.Trust.Load(ctx)
	if err != nil {
		return notification.RecipientSet{}, notification.ErrRetryable
	}
	state, err := accounttrust.ParseHeadState(head.CommitWire)
	if err != nil {
		return notification.RecipientSet{}, notification.ErrRetryable
	}
	members := iosMembers(state)
	set := notification.RecipientSet{Account: accountID, Epoch: head.Checkpoint.Epoch, Revision: head.Checkpoint.Revision, Head: head.Checkpoint.CommitDigest}
	tokens, err := source.Source.PushTokens(ctx, accountID)
	if err != nil {
		return notification.RecipientSet{}, notification.ErrRetryable
	}
	for _, token := range tokens {
		if !members[token.DeviceID] {
			continue
		}
		if token.RoutingHandle == nil {
			// Not routed under the link yet: no push until it is.
			continue
		}
		set.Recipients = append(set.Recipients, notification.Recipient{DeviceID: token.DeviceID, RoutingHandle: *token.RoutingHandle, AgreementPublicKey: append([]byte(nil), token.AgreementPublicKey...), Stamp: stampOf(token.TrustHead.Epoch, token.TrustHead.Revision, token.TrustHead.CommitDigest)})
	}
	sort.Slice(set.Recipients, func(i, j int) bool { return set.Recipients[i].DeviceID.String() < set.Recipients[j].DeviceID.String() })
	set.Recipients = capPushRecipients(set.Recipients)
	if len(set.Recipients) == 0 {
		return notification.RecipientSet{}, notification.ErrNotConfigured
	}
	if _, err := notification.CanonicalRecipientSetDigest(set); err != nil {
		return notification.RecipientSet{}, err
	}
	return set, nil
}

// capPushRecipients keeps the first maxPushRecipients recipients (sorted by
// device ID): one publication holds at most that many envelopes per message
// (the producer's bound), and the iPhones after them get no push. The
// overflow is logged as counts only: device IDs are stable identifiers, kept
// out of shipped logs (TM-H14).
func capPushRecipients(recipients []notification.Recipient) []notification.Recipient {
	if len(recipients) <= maxPushRecipients {
		return recipients
	}
	slog.Warn("more iPhones than one publication holds; some get no push", "recipients", len(recipients), "dropped_count", len(recipients)-maxPushRecipients)
	return recipients[:maxPushRecipients]
}

var _ notification.RecipientAuthority = Recipients{}

// RelayAuthorizer signs relay requests under the stored link. It reads the
// record on every request, so a rotated credential is used at once.
type RelayAuthorizer struct {
	Store  Store
	Client *Client
	Clock  func() time.Time
	// Refused is told when Central refused an envelope under the link (the
	// manager's RelayRefused), with Central's status and problem code.
	Refused func(status int, code string)
}

// RelayRefused implements notification.RelayRefusalObserver.
func (authorizer RelayAuthorizer) RelayRefused(status int, code string) {
	if authorizer.Refused != nil {
		authorizer.Refused(status, code)
	}
}

func (authorizer RelayAuthorizer) AuthorizeRelayHeaders(ctx context.Context, method, target string, body []byte) (http.Header, error) {
	record, _, found, err := authorizer.Store.Load(ctx)
	if err != nil {
		return nil, notification.ErrRetryable
	}
	if !found || !record.Active() {
		return nil, notification.ErrUnauthorized
	}
	clock := authorizer.Clock
	if clock == nil {
		clock = time.Now
	}
	if !clock().Before(record.CredentialExpiresAt) {
		// The manager resumes it; until then the envelope waits.
		return nil, notification.ErrRetryable
	}
	return authorizer.Client.LinkHeaders(record.LinkID, &record.Credential, method, target, body)
}

var _ notification.RelayHeaderAuthenticator = RelayAuthorizer{}
var _ notification.RelayRefusalObserver = RelayAuthorizer{}
