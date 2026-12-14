package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"strings"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// Startup error classes are a closed vocabulary: they are logged without the
// error text (which can carry host names and addresses) and shown in the
// admin readiness detail.
const (
	startupErrorNone                = "none"
	startupErrorCanceled            = "canceled"
	startupErrorTimeout             = "timeout"
	startupErrorDatabaseUnreachable = "database_unreachable"
	startupErrorProcessLock         = "process_lock"
	startupErrorErased              = "erased"
	startupErrorCentralUnavailable  = "central_unavailable"
	startupErrorPreCleanup          = "pre_cleanup_installation"
	startupErrorConflict            = "conflict"
	startupErrorRejected            = "rejected"
	startupErrorRestoreRecovery     = "restore_recovery"
	startupErrorMaintenanceLocked   = "maintenance_locked"
	startupErrorTLS                 = "tls"
	startupErrorNetwork             = "network"
	startupErrorStalled             = "stalled"
	startupErrorKeyDestroyed        = "key_destroyed"
	startupErrorKeyNotProvisioned   = "key_not_provisioned"
	startupErrorKeyRotated          = "key_rotated"
	startupErrorUnavailable         = "unavailable"
	startupErrorOther               = "other"
)

// classifyStartupError maps a startup failure onto the closed class
// vocabulary using the real sentinels; only a final fallback reads the text,
// for the many "... is unavailable" failures that have no sentinel.
func classifyStartupError(err error) string {
	var unknownAuthority x509.UnknownAuthorityError
	var invalidCertificate x509.CertificateInvalidError
	var hostname x509.HostnameError
	var verification *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var alert tls.AlertError
	var dns *net.DNSError
	var operation *net.OpError
	switch {
	case err == nil:
		return startupErrorNone
	case errors.Is(err, context.Canceled):
		return startupErrorCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return startupErrorTimeout
	case errors.Is(err, errNodeDatabaseUnreachable), errors.Is(err, nodepostgres.ErrDatabaseUnreachable):
		return startupErrorDatabaseUnreachable
	case errors.Is(err, errNodeStartupStalled):
		return startupErrorStalled
	case errors.Is(err, tenantkeys.ErrDestroyed):
		return startupErrorKeyDestroyed
	case errors.Is(err, tenantkeys.ErrNotProvisioned):
		return startupErrorKeyNotProvisioned
	case errors.Is(err, errTenantKeyRotated):
		return startupErrorKeyRotated
	case errors.Is(err, nodesync.ErrProcessLockLost), errors.Is(err, nodesync.ErrProcessLockUnavailable), errors.Is(err, nodepostgres.ErrRuntimeLockHeld):
		return startupErrorProcessLock
	case errors.Is(err, enrollment.ErrPreCleanupInstallation):
		return startupErrorPreCleanup
	case errors.Is(err, lifecycle.ErrErased), errors.Is(err, lifecycle.ErrErasurePending):
		return startupErrorErased
	case errors.Is(err, lifecycle.ErrUnavailable), errors.Is(err, accounttrust.ErrUnavailable), errors.Is(err, enrollment.ErrBootstrapUnavailable), errors.Is(err, sessionauth.ErrSequenceUnavailable):
		return startupErrorCentralUnavailable
	case errors.Is(err, lifecycle.ErrConflict), errors.Is(err, enrollment.ErrConflict):
		return startupErrorConflict
	case errors.Is(err, enrollment.ErrRejected), errors.Is(err, sessionauth.ErrRejected):
		return startupErrorRejected
	case errors.Is(err, lifecycle.ErrRecoveryPending), errors.Is(err, backup.ErrRestoreRecoveryRequired), errors.Is(err, backup.ErrRestoreStateUncertain):
		return startupErrorRestoreRecovery
	case errors.Is(err, lifecycle.ErrMaintenanceLocked):
		return startupErrorMaintenanceLocked
	case errors.As(err, &unknownAuthority), errors.As(err, &invalidCertificate), errors.As(err, &hostname), errors.As(err, &verification), errors.As(err, &record), errors.As(err, &alert):
		return startupErrorTLS
	case errors.As(err, &dns), errors.As(err, &operation):
		return startupErrorNetwork
	case strings.Contains(err.Error(), "unavailable"):
		return startupErrorUnavailable
	default:
		return startupErrorOther
	}
}
