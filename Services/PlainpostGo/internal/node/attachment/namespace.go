package attachment

import (
	"strings"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// Namespace selects the disjoint part of a shared filesystem root or S3
// bucket that one blob store owns. A store lists, parses, discards and
// deletes only inside its namespace, so a tenant's reconcile can never see,
// and therefore never delete, another tenant's objects or stages, and equal
// BlobKeys in different namespaces always name different stored objects.
//
// The zero Namespace is invalid; every constructor refuses it.
type Namespace struct {
	tenant tenant.ID
	valid  bool
}

// InstallationNamespace is today's frozen single-mode layout,
// "plainpost/attachments/v1/". With it no stored object moves.
var InstallationNamespace = Namespace{valid: true}

const (
	tenantNamespacePrefix = "plainpost/tenants/"
	tenantNamespaceSuffix = "/attachments/v1/"
)

// TenantNamespace is the multi-mode layout of one tenant,
// "plainpost/tenants/<tenant id>/attachments/v1/". The zero tenant yields the
// invalid zero Namespace.
func TenantNamespace(id tenant.ID) Namespace {
	if id.IsZero() {
		return Namespace{}
	}
	return Namespace{tenant: id, valid: true}
}

// String and GoString keep the tenant ID out of formatted values and logs.
func (Namespace) String() string   { return "attachment namespace" }
func (Namespace) GoString() string { return "attachment.Namespace{}" }

func (ns Namespace) installation() bool { return ns.valid && ns.tenant.IsZero() }

// prefix is the namespace's object key prefix; empty when invalid.
func (ns Namespace) prefix() string {
	switch {
	case !ns.valid:
		return ""
	case ns.installation():
		return attachmentObjectStoragePrefix
	default:
		return tenantNamespacePrefix + ns.tenant.String() + tenantNamespaceSuffix
	}
}

func (ns Namespace) objectStorageKey(key BlobKey) string {
	shard, name, _ := attachmentObjectStorageComponents(key)
	return ns.prefix() + shard + "/" + name
}

func (ns Namespace) parseObjectStorageKey(value string) (BlobKey, bool) {
	prefix := ns.prefix()
	if prefix == "" || !strings.HasPrefix(value, prefix) {
		return BlobKey{}, false
	}
	return parseAttachmentObjectStorageKey(attachmentObjectStoragePrefix + strings.TrimPrefix(value, prefix))
}

// namespaceForPrefix recovers the namespace of an exact canonical prefix. The
// tenant ID must be in its canonical lowercase form, so one tenant has
// exactly one prefix.
func namespaceForPrefix(prefix string) (Namespace, bool) {
	if prefix == attachmentObjectStoragePrefix {
		return InstallationNamespace, true
	}
	if !strings.HasPrefix(prefix, tenantNamespacePrefix) || !strings.HasSuffix(prefix, tenantNamespaceSuffix) {
		return Namespace{}, false
	}
	value := strings.TrimSuffix(strings.TrimPrefix(prefix, tenantNamespacePrefix), tenantNamespaceSuffix)
	id, err := tenant.ParseID(value)
	if err != nil || id.IsZero() || id.String() != value {
		return Namespace{}, false
	}
	return TenantNamespace(id), true
}
