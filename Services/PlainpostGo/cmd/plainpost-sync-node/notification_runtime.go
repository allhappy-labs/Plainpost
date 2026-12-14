package main

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodeNotification "github.com/allhappy-labs/plainpost/services/internal/node/notification"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// nodeNotificationPublisher sends push through the Node's Central link. It
// builds the producer on each publication from the installation state, so it
// never copies key material or binds to stale pairing state. Without an
// active link nothing is published.
type nodeNotificationPublisher struct {
	repository  *nodepostgres.Repository
	secretStore *secrets.PostgresSecretStore
	// badgeMu guards lastBadges, each account's last badge read for a typed event.
	badgeMu    sync.Mutex
	lastBadges map[identity.AccountID]uint16
	// linkHTTP is the client for the Central link's relay; nil uses the
	// Central link's default.
	linkHTTP *http.Client
	// linkRefusedMu guards linkRefused, the Central link manager's
	// RelayRefused (resync and resume after Central refused an envelope).
	linkRefusedMu sync.Mutex
	linkRefused   func(status int, code string)
}

// setLinkRefused installs the Central link manager's refusal hook.
func (publisher *nodeNotificationPublisher) setLinkRefused(hook func(status int, code string)) {
	if publisher == nil {
		return
	}
	publisher.linkRefusedMu.Lock()
	publisher.linkRefused = hook
	publisher.linkRefusedMu.Unlock()
}

func (publisher *nodeNotificationPublisher) relayRefused(status int, code string) {
	publisher.linkRefusedMu.Lock()
	hook := publisher.linkRefused
	publisher.linkRefusedMu.Unlock()
	if hook != nil {
		hook(status, code)
	}
}

func newNodeNotificationPublisher(repository *nodepostgres.Repository, secretStore *secrets.PostgresSecretStore) nodesync.Publisher {
	if repository == nil || secretStore == nil {
		return nil
	}
	return &nodeNotificationPublisher{repository: repository, secretStore: secretStore}
}

func (publisher *nodeNotificationPublisher) Publish(ctx context.Context, delta nodesync.Delta) error {
	if publisher == nil || publisher.repository == nil || publisher.secretStore == nil || ctx == nil || delta.Account.IsZero() || !delta.Committed {
		return errors.New("node notification publisher is unavailable")
	}
	producer, ok, err := publisher.producer(ctx, delta.Account)
	if err != nil || !ok {
		return err
	}
	return producer.Publish(ctx, delta.Publication)
}

// producer builds the current producer for account; ok is false when the
// Node has no active Central link or no routed iOS recipient (push is
// optional).
func (publisher *nodeNotificationPublisher) producer(ctx context.Context, accountID identity.AccountID) (*nodeNotification.Producer, bool, error) {
	producer, ok, _, err := publisher.linkedProducer(ctx, accountID)
	return producer, ok, err
}

// installationSigner signs with the Node's installation identity key, the one
// Central and every device hold for it; no account-scoped copy of it is ever
// stored.
func installationSigner(installation *enrollment.PostgresInstallationStateStore, nodeID identity.DeviceID) (*nodeNotification.LoadedScalarSigner, error) {
	return nodeNotification.NewLoadedScalarSigner(nodeID, func(ctx context.Context) ([32]byte, error) {
		current, err := installation.Load(ctx)
		if err != nil || current.Active == nil || current.Active.NodeID != nodeID {
			return [32]byte{}, errors.New("node notification installation is unavailable")
		}
		return current.Identity.SigningScalar, nil
	})
}

// PublishEvents relays recorded typed events, oldest first. Without a paired
// recipient they are marked skipped, so the queue never grows unbounded.
func (publisher *nodeNotificationPublisher) PublishEvents(ctx context.Context, account identity.AccountID) error {
	events, err := publisher.repository.PendingNotificationEvents(ctx, account, 20)
	if err != nil || len(events) == 0 {
		return err
	}
	producer, ok, err := publisher.producer(ctx, account)
	if err != nil {
		return err
	}
	for _, event := range events {
		if !ok {
			if err := publisher.repository.MarkNotificationEvent(ctx, account, event.EventID, "skipped"); err != nil {
				return err
			}
			continue
		}
		badge, err := publisher.eventBadge(ctx, account, publisher.repository.NotificationBadge)
		if err != nil {
			return err // the event stays pending: the next drain tries it again
		}
		event.Badge = badge
		// A panic building or relaying one event fails that event (skipped below, as a
		// refused one is), so a poison event never holds back the queue (OPS-2).
		var delivered bool
		err = safego.Call(safego.EventDrain, func() error {
			var publishErr error
			delivered, publishErr = producer.PublishEvent(ctx, event)
			return publishErr
		})
		if err != nil {
			if errors.Is(err, nodeNotification.ErrRetryable) || ctx.Err() != nil {
				return err
			}
			delivered = false
		}
		// An event that was stale, switched off by the mailbox policy, or
		// refused by the relay never reached a device: record it as skipped.
		outcome := "skipped"
		if delivered {
			outcome = "published"
		}
		if err := publisher.repository.MarkNotificationEvent(ctx, account, event.EventID, outcome); err != nil {
			return err
		}
	}
	return nil
}

// eventBadge is the app badge a typed event carries: the account's unread Inbox count. The
// payload always sets the badge, so when the count can't be read the account's last known
// count stands in, rather than 0, which would clear the badge on every device; with none known
// yet the error holds the event back for the next drain, as new-mail pushes are held back.
func (publisher *nodeNotificationPublisher) eventBadge(ctx context.Context, account identity.AccountID, read func(context.Context, identity.AccountID) (uint16, error)) (uint16, error) {
	badge, err := read(ctx, account)
	publisher.badgeMu.Lock()
	defer publisher.badgeMu.Unlock()
	if err == nil {
		if publisher.lastBadges == nil {
			publisher.lastBadges = map[identity.AccountID]uint16{}
		}
		publisher.lastBadges[account] = badge
		return badge, nil
	}
	if last, known := publisher.lastBadges[account]; known {
		return last, nil
	}
	return 0, err
}

var _ nodesync.Publisher = (*nodeNotificationPublisher)(nil)

// linkedProducer builds the producer under the Node's Central link. linked
// is false when the Node has no active link (no push); err is a failure to
// read whether it has one, which holds the publication back.
func (publisher *nodeNotificationPublisher) linkedProducer(ctx context.Context, accountID identity.AccountID) (*nodeNotification.Producer, bool, bool, error) {
	installation, err := enrollment.NewPostgresInstallationStateStore(publisher.secretStore)
	if err != nil {
		return nil, false, false, nil
	}
	state, err := installation.Load(ctx)
	if err != nil || state.Active == nil || state.Active.AccountID != accountID || state.Active.NodeID.IsZero() {
		return nil, false, false, nil
	}
	return publisher.linkedProducerFor(ctx, accountID, state, func() (nodeNotification.NodeSigner, error) {
		return installationSigner(installation, state.Active.NodeID)
	})
}

// linkedProducerFor is linkedProducer for an installation state and signer.
func (publisher *nodeNotificationPublisher) linkedProducerFor(ctx context.Context, accountID identity.AccountID, state enrollment.InstallationState, newSigner func() (nodeNotification.NodeSigner, error)) (*nodeNotification.Producer, bool, bool, error) {
	store, err := centrallink.NewPostgresStore(publisher.secretStore, accountID, state.Active.NodeID)
	if err != nil {
		return nil, false, false, nil
	}
	record, _, found, err := store.Load(ctx)
	if err != nil {
		return nil, false, true, errors.New("node central link is unavailable")
	}
	if !found || !record.Active() {
		return nil, false, false, nil
	}
	trustStore, err := accounttrust.NewPostgresStore(publisher.secretStore, accountID, state.Active.NodeID)
	if err != nil {
		return nil, false, true, errors.New("node trust store is unavailable")
	}
	recipients := centrallink.Recipients{Source: publisher.repository, Trust: trustStore, Account: accountID}
	if _, err := recipients.Current(ctx, accountID); errors.Is(err, nodeNotification.ErrNotConfigured) {
		return nil, false, true, nil
	} else if err != nil {
		return nil, false, true, err
	}
	signer, err := newSigner()
	if err != nil {
		return nil, false, true, err
	}
	outbox, err := publisher.repository.NewNotificationOutbox()
	if err != nil {
		return nil, false, true, err
	}
	client, _, err := newCentralLinkClient(state)
	if err != nil {
		return nil, false, true, err
	}
	httpClient := publisher.linkHTTP
	if httpClient == nil {
		httpClient = centralLinkHTTPClient()
	}
	relay, err := nodeNotification.NewLinkHTTPRelay(record.Origin, centrallink.RelayAuthorizer{Store: store, Client: client, Refused: publisher.relayRefused}, httpClient)
	if err != nil {
		return nil, false, true, err
	}
	producer, err := nodeNotification.NewProducer(nodeNotification.ProducerDependencies{
		Recipients: recipients,
		Content:    publisher.repository,
		Signer:     signer,
		Outbox:     outbox,
		Relay:      relay,
		Policy:     publisher.repository,
		Watermarks: publisher.repository,
		// Each iPhone's own Important / All mail / None: mail it wouldn't alert on is not pushed.
		Filters: publisher.repository,
	})
	if err != nil {
		return nil, false, true, err
	}
	return producer, true, true, nil
}
