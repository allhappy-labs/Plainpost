package secrets

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/host"
)

// CorePort is the Node's implementation of the mail core's secret port (core/host.SecretStore) over
// a Node secret store. It translates each core reference into the Node reference of the same account,
// mailbox and kind; errors pass through unchanged (ErrNotFound and ErrConflict are the port's own
// values). When store can compare and swap, so can the port. A nil store is a nil port.
func CorePort(store SecretStore) host.SecretStore {
	if store == nil {
		return nil
	}
	port := corePort{store: store}
	if revisioned, ok := store.(RevisionedSecretStore); ok {
		return revisionedCorePort{corePort: port, revisioned: revisioned}
	}
	return port
}

// NodeRef is the Node secret reference a core reference names.
func NodeRef(ref host.SecretRef) (SecretRef, error) {
	if ref.MailboxScoped() {
		return NewMailboxSecretRef(ref.Account(), ref.Mailbox(), SecretKind(ref.Kind()))
	}
	return NewAccountSecretRef(ref.Account(), SecretKind(ref.Kind()))
}

type corePort struct{ store SecretStore }

func (port corePort) Put(ctx context.Context, ref host.SecretRef, value []byte) error {
	node, err := NodeRef(ref)
	if err != nil {
		return err
	}
	return port.store.Put(ctx, node, value)
}

func (port corePort) Get(ctx context.Context, ref host.SecretRef) ([]byte, error) {
	node, err := NodeRef(ref)
	if err != nil {
		return nil, err
	}
	return port.store.Get(ctx, node)
}

func (port corePort) Delete(ctx context.Context, ref host.SecretRef) error {
	node, err := NodeRef(ref)
	if err != nil {
		return err
	}
	return port.store.Delete(ctx, node)
}

type revisionedCorePort struct {
	corePort
	revisioned RevisionedSecretStore
}

func (port revisionedCorePort) GetRevision(ctx context.Context, ref host.SecretRef) ([]byte, uint64, error) {
	node, err := NodeRef(ref)
	if err != nil {
		return nil, 0, err
	}
	return port.revisioned.GetRevision(ctx, node)
}

func (port revisionedCorePort) PutIfRevision(ctx context.Context, ref host.SecretRef, value []byte, revision uint64) error {
	node, err := NodeRef(ref)
	if err != nil {
		return err
	}
	return port.revisioned.PutIfRevision(ctx, node, value, revision)
}
