// Package config loads Sync Node configuration without retaining secret bytes.
package config

import (
	"bytes"
	"crypto/elliptic"
	"encoding/base64"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/retention"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

const (
	maxGoogleOAuthClientSecretBytes = 16 << 10
	ProductionNodeDatabase          = "plainpost_sync_node"
	ProductionNodeDatabaseRole      = "plainpost_sync_node"
	// ProductionNodeMigratorDatabaseRole is the hosted cell's migrator, as
	// its PostgreSQL bootstrap creates it: BYPASSRLS, owner of the Node
	// database. Only the readers of PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE
	// open it; serving never does.
	ProductionNodeMigratorDatabaseRole = "plainpost_node_migrator"
	ProductionNodeRootCert             = "/run/plainpost-public/postgres-ca.pem"
	// Provider-backed mutations can spend up to two minutes in SMTP DATA or
	// IMAP literal I/O, followed by bounded command windows and scheduling
	// between the provider and durable projection. Keep the client response
	// open for that finite operation budget; request admission and read/header
	// limits remain independently bounded below.
	ProviderMutationWriteTimeout = 5 * time.Minute
)

// TenantAdminConfig configures the tenant admin listener. The address and
// files are set together or not at all; the zero value means the listener is
// off. ClientCRLFile is optional (PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CRL_FILE):
// when set, a client certificate must pass that CRL file, which may appear
// after start (the OpenBao Agent renders it), and every client is refused
// until it does. A cell whose CA can revoke sets it.
type TenantAdminConfig struct {
	Address, CertFile, KeyFile, ClientCAFile, ClientCRLFile string
}

// CellListenerConfig configures the cell listener: the mutual-TLS listener
// the other processes of the cell proxy device requests to. All fields are
// set together or not at all; the zero value means the listener is off.
// CertFile and KeyFile are this process's cell certificate, presented both
// by the listener and by the cell transport (so it needs server and client
// use); ClientCAFile is the cell CA, the only authority either side trusts.
type CellListenerConfig struct {
	Address, CertFile, KeyFile, ClientCAFile string
}

// Tenant key destroyer values.
const (
	TenantKeyDestroyerNode     = "node"
	TenantKeyDestroyerExternal = "external"
)

// Config contains operator-controlled, non-secret node configuration. Secret
// values are intentionally absent: only mounted-file references survive Load.
type Config struct {
	Environment     string
	Production      bool
	DataDir         string
	DatabaseURLFile string
	// Restore administration and stage URLs are mounted secret files used
	// only by the offline restore command. They are deliberately absent from
	// ordinary daemon configuration and are never placed in journals.
	RestoreAdminDatabaseURLFile string
	RestoreStageDatabaseURLFile string
	// KeyProvider selects where tenant data keys come from: "file" (the
	// default, wrapped under the master key files below) or "openbao"
	// (wrapped by OpenBao Transit). The master key fields are set only for
	// "file"; the OpenBao fields only for "openbao".
	KeyProvider              string
	MasterKeyFile            string
	MasterKeyVersion         uint64
	PreviousMasterKeyFile    string
	PreviousMasterKeyVersion uint64
	// OpenBaoAddr is the OpenBao origin (https, or http on loopback outside
	// production). OpenBaoTokenFile and the optional OpenBaoCAFile are
	// mounted files; the token bytes are never retained by Config.
	OpenBaoAddr         string
	OpenBaoTokenFile    string
	OpenBaoTransitMount string
	OpenBaoCAFile       string
	BackupRoot          string
	BackupKeyFile       string
	AttachmentStorage   string
	AttachmentDirectory string
	// AttachmentDirectoryRelative is set only after a trusted production
	// restore reference selects a generated attachment stage below DataDir.
	// The attachment adapter resolves it descriptor-relatively beneath DataDir
	// so a mounted DataDir is not crossed as an intermediate path component.
	AttachmentDirectoryRelative string
	// FixedAttachmentDirectory is the durable installation identity retained
	// by the production restore registry. S3 remains the active blob backend;
	// this mount is only the fixed purge identity.
	FixedAttachmentDirectory string
	// S3StageDirectory is an optional direct-mounted local staging root for the
	// S3 adapter. It is separate from DataDir because the filesystem adapter
	// rejects mount transitions in intermediate path components.
	S3StageDirectory      string
	AttachmentQuotaBytes  uint64
	S3Endpoint            string
	S3Bucket              string
	S3Region              string
	S3Addressing          string
	S3AccessKeyFile       string
	S3SecretKeyFile       string
	ClientAddress         string
	AdminAddress          string
	MetricsAddress        string
	MetricsPrivateNetwork bool
	// Pprof serves net/http/pprof under /debug/pprof/ on the metrics
	// listener (PLAINPOST_NODE_PPROF=enabled). Off by default. It is allowed
	// in production because the metrics listener is loopback or private
	// network only.
	Pprof bool
	// DatabasePool bounds every PostgreSQL connection pool the process
	// opens (PLAINPOST_NODE_DATABASE_MAX_CONNS, _MIN_CONNS).
	DatabasePool DatabasePool
	// DatabaseTimeouts are the session timeouts of those pools' connections
	// and each migration's lock wait (database_timeouts.go).
	DatabaseTimeouts DatabaseTimeouts
	// OperatorAdmission turns on the setup tool's admit-device and
	// remove-device for a Node that is the account
	// (PLAINPOST_NODE_OPERATOR_ADMISSION=enabled). Off by default, and an
	// account whose genesis refuses them refuses them anyway.
	OperatorAdmission bool
	TailscaleHostname string
	ClientPublicURL   string
	ClientTLSCertFile string
	ClientTLSKeyFile  string
	// CentralAPIURL is the optional Central the Central link (push and
	// entitlements) uses; empty when none is configured.
	CentralAPIURL         string
	EnrollmentEndpoint    string
	BootstrapVerifierFile string
	// The optional account bootstrap authority is Central's root-signed key
	// manifests: the Central link verifies Central's documents with them.
	// Without them it pins the Central key a member device found (Batch 7).
	AccountBootstrapManifestFile    string
	AccountOfflineRootKeyID         string
	AccountOfflineRootPublicKeyFile string
	// The optional backup offline root (#40): pinned beside the primary with
	// equal authority, so a manifest the backup signs is accepted.
	AccountBackupRootKeyID         string
	AccountBackupRootPublicKeyFile string
	GoogleOAuthClientID            string
	GoogleOAuthRedirectURI         string
	GoogleOAuthClientSecretFile    string
	// Calendar consent uses a separately registered Google "Desktop app" OAuth
	// client and a connection-specific credential store; it never inherits Gmail
	// settings. Native clients use per-authorization loopback redirects, so no
	// redirect URI is configured.
	GoogleCalendarOAuthClientID string
	// GoogleCalendarOAuthClientSecretFile is the mounted Desktop-app client
	// secret used only by the Node's code exchange and token refresh.
	GoogleCalendarOAuthClientSecretFile string
	// MicrosoftOAuthClientID is this Node's own Entra app registration, a UUID.
	// Empty leaves Outlook accounts off. It is separate from the apps'
	// registration.
	MicrosoftOAuthClientID string
	// MicrosoftOAuthClientSecretFile is optional: without it the Node is a
	// public client.
	MicrosoftOAuthClientSecretFile string
	ReadHeaderTimeout              time.Duration
	ReadTimeout                    time.Duration
	WriteTimeout                   time.Duration
	IdleTimeout                    time.Duration
	MaxHeaderBytes                 int
	// FinishedRecordRetention is how long the Node keeps finished records (finished
	// scheduled jobs, ended snoozes and follow-ups, settled actions, relayed
	// notifications) before its hourly cleanup deletes them. 7 days, the most allowed,
	// unless PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS sets 2 to 7 days.
	FinishedRecordRetention time.Duration
	// IMAPDailyDownloadBudget caps, per mail account and rolling 24 hours,
	// the IMAP bytes after which a first sync pauses; zero keeps each
	// provider's default (1,500 MB for Gmail, none for the others).
	// PLAINPOST_NODE_IMAP_DAILY_DOWNLOAD_BUDGET_MB sets it for every account.
	IMAPDailyDownloadBudget uint64
	// Tenancy is single (default) or multi (PLAINPOST_NODE_TENANCY).
	Tenancy tenant.Mode
	// TenantAdmin is the mutual-TLS tenant admin listener (multi only); the
	// zero value leaves it off.
	TenantAdmin TenantAdminConfig
	// GmailOAuth is PLAINPOST_NODE_GMAIL_OAUTH. Every Node, self-hosted or
	// hosted, defaults to off and refuses on: Gmail mail signs in with an app
	// password over IMAP/SMTP like any IMAP account, and Google sign-in is
	// only for Google Calendar (owner rulings 2026-11-20 and 2026-11-21, issue
	// #50; no CASA at launch). Off refuses the Gmail OAuth routes; Gmail
	// accounts already on the Node with Google sign-in keep syncing and switch
	// to an app password in place. The Gmail OAuth code stays for later.
	GmailOAuth bool
	// SearchBodyIndexDefault is PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT:
	// true ("on", default) keeps a server-side body search index for an
	// account that never chose; false ("off") indexes headers only. Hosted
	// production cells require off.
	SearchBodyIndexDefault bool
	// SendingLimits are the per-tenant sending caps of
	// PLAINPOST_NODE_SENDING_LIMITS; the zero value is off.
	SendingLimits SendingLimits
	// TrustedEdgeCIDRs are the peers whose Plainpost-Edge-Client header the
	// client listener honours (PLAINPOST_NODE_TRUSTED_EDGE_CIDRS); empty is off.
	TrustedEdgeCIDRs []netip.Prefix
	// TenantKeyDestroyer is PLAINPOST_NODE_TENANT_KEY_DESTROYER: "node"
	// (default) or "external". Multi only.
	TenantKeyDestroyer string
	// TenantImportMaxBytes is PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES: the
	// largest tenant archive an import reads (the admin route and
	// operations tenant-import). Multi only; DefaultTenantImportMaxBytes
	// when unset.
	TenantImportMaxBytes int64
	// MigrationDatabaseURLFile is the mounted secret holding the migrator
	// role's URL. `operations migrate` reads it, and tenant-export,
	// tenant-import and tenant-remove-moved (the stated exception); in multi
	// mode they require it,
	// in single mode migrate takes it optionally.
	MigrationDatabaseURLFile string
	// CellAdvertiseURL is the https address, with explicit port, where other
	// processes of the cell reach this process: its cell listener when that
	// is configured, else its client listener. Multi only.
	CellAdvertiseURL string
	// CellListener is the mutual-TLS cell listener (multi only); the zero
	// value leaves it off. With it on, CellAdvertiseURL names it.
	CellListener CellListenerConfig
	// TenantDailyDownloadBudget caps, per tenant and rolling 24 hours, the
	// IMAP bytes downloaded; zero means none.
	TenantDailyDownloadBudget uint64
}

// DatabasePool is the size of a PostgreSQL connection pool: at most
// MaxConns connections, and MinConns kept open while idle.
type DatabasePool struct {
	MaxConns, MinConns int32
}

const (
	// MaxDatabaseMaxConns bounds PLAINPOST_NODE_DATABASE_MAX_CONNS.
	MaxDatabaseMaxConns = 1000
	// defaultDatabaseConnsPerCPU and the bounds below size the default pool.
	// A request holds a connection only per statement or transaction, never
	// across a long-poll, so the pool scales with the CPUs that run those
	// statements, not with the tenants or open requests.
	defaultDatabaseConnsPerCPU = 4
	minDefaultDatabaseMaxConns = 8
	maxDefaultDatabaseMaxConns = 64
)

// DefaultDatabasePool is the pool used when PLAINPOST_NODE_DATABASE_MAX_CONNS
// is unset: 4 connections per usable CPU (GOMAXPROCS, which follows the
// container's CPU limit), at least 8 and at most 64, none kept idle.
func DefaultDatabasePool() DatabasePool {
	return DatabasePool{MaxConns: defaultDatabaseMaxConns(runtime.GOMAXPROCS(0))}
}

func defaultDatabaseMaxConns(cpus int) int32 {
	return int32(min(max(defaultDatabaseConnsPerCPU*cpus, minDefaultDatabaseMaxConns), maxDefaultDatabaseMaxConns))
}

// loadDatabasePool reads PLAINPOST_NODE_DATABASE_MAX_CONNS (1 to 1000,
// default DefaultDatabasePool) and PLAINPOST_NODE_DATABASE_MIN_CONNS (0 to the
// maximum, default 0).
func loadDatabasePool() (DatabasePool, error) {
	pool := DefaultDatabasePool()
	if value := os.Getenv("PLAINPOST_NODE_DATABASE_MAX_CONNS"); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 32)
		if err != nil || parsed < 1 || parsed > MaxDatabaseMaxConns || strconv.FormatInt(parsed, 10) != value {
			return DatabasePool{}, fmt.Errorf("PLAINPOST_NODE_DATABASE_MAX_CONNS must be a whole number from 1 to %d", MaxDatabaseMaxConns)
		}
		pool.MaxConns = int32(parsed)
	}
	if value := os.Getenv("PLAINPOST_NODE_DATABASE_MIN_CONNS"); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 32)
		if err != nil || parsed < 0 || parsed > int64(pool.MaxConns) || strconv.FormatInt(parsed, 10) != value {
			return DatabasePool{}, fmt.Errorf("PLAINPOST_NODE_DATABASE_MIN_CONNS must be a whole number from 0 to PLAINPOST_NODE_DATABASE_MAX_CONNS (%d)", pool.MaxConns)
		}
		pool.MinConns = int32(parsed)
	}
	return pool, nil
}

// SendingLimits are the per-tenant caps of spec §12.5, all on or all off with
// PLAINPOST_NODE_SENDING_LIMITS. A zero field is off.
type SendingLimits struct {
	ScheduledSendsPerDay int // PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY
	RecipientsPerMessage int // PLAINPOST_NODE_RECIPIENTS_PER_MESSAGE
	MailboxesPerTenant   int // PLAINPOST_NODE_MAILBOXES_PER_TENANT: provider accounts per tenant
	// The per-tenant budget for provider operations a user starts (mail
	// changes and search v2's provider searches; never IDLE, sync or a
	// scheduled send): a token bucket of ProviderOpsPerMinute with
	// ProviderOpsBurst back to back, an operation waiting at most
	// ProviderOpsWait for its turn. Permissive defaults for the load test to
	// tune.
	ProviderOpsPerMinute int           // PLAINPOST_NODE_PROVIDER_OPS_PER_MINUTE
	ProviderOpsBurst     int           // PLAINPOST_NODE_PROVIDER_OPS_BURST
	ProviderOpsWait      time.Duration // PLAINPOST_NODE_PROVIDER_OPS_WAIT_MS
}

// Load validates file-mounted sources, then discards all secret bytes. Cloud
// secret-manager adapters are deliberately deferred; this scaffold accepts
// mounted files only.
func Load() (Config, error) {
	if err := rejectCredentialEnvironment(); err != nil {
		return Config{}, err
	}
	environment := os.Getenv("PLAINPOST_NODE_ENV")
	if environment != "development" && environment != "production" {
		return Config{}, fmt.Errorf("PLAINPOST_NODE_ENV must be development or production")
	}
	if environment == "production" && os.Getenv("PLAINPOST_NODE_DEBUG") == "enabled" {
		return Config{}, fmt.Errorf("PLAINPOST_NODE_DEBUG is prohibited in production")
	}
	if debug := os.Getenv("PLAINPOST_NODE_DEBUG"); debug != "" && debug != "enabled" && debug != "disabled" {
		return Config{}, fmt.Errorf("PLAINPOST_NODE_DEBUG must be enabled or disabled")
	}

	tenancy, err := tenant.ParseMode(os.Getenv("PLAINPOST_NODE_TENANCY"))
	if err != nil {
		return Config{}, fmt.Errorf("PLAINPOST_NODE_TENANCY must be single or multi")
	}
	dataDir := os.Getenv("PLAINPOST_NODE_DATA_DIR")
	if err := validateWritableDirectory(dataDir); err != nil {
		return Config{}, fmt.Errorf("PLAINPOST_NODE_DATA_DIR: %w", err)
	}
	keys, err := loadKeyProviderConfig(tenancy, environment == "production")
	if err != nil {
		return Config{}, err
	}
	databaseURLFile := os.Getenv("PLAINPOST_NODE_DATABASE_URL_FILE")
	if err := validateDatabaseURLFile(databaseURLFile, environment == "production"); err != nil {
		return Config{}, fmt.Errorf("PLAINPOST_NODE_DATABASE_URL_FILE: %w", err)
	}
	restoreAdminURLFile := os.Getenv("PLAINPOST_NODE_RESTORE_ADMIN_DATABASE_URL_FILE")
	restoreStageURLFile := os.Getenv("PLAINPOST_NODE_RESTORE_STAGE_DATABASE_URL_FILE")
	if (restoreAdminURLFile == "") != (restoreStageURLFile == "") {
		return Config{}, fmt.Errorf("restore admin and stage database URL files must be paired")
	}
	if restoreAdminURLFile != "" {
		if err := validateRestoreDatabaseURLFile(restoreAdminURLFile, environment == "production", ValidateProductionRestoreAdminDatabaseURL); err != nil {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_RESTORE_ADMIN_DATABASE_URL_FILE: %w", err)
		}
		if err := validateRestoreDatabaseURLFile(restoreStageURLFile, environment == "production", ValidateProductionRestoreStageDatabaseURL); err != nil {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_RESTORE_STAGE_DATABASE_URL_FILE: %w", err)
		}
	}

	clientAddress, err := validateAddress("PLAINPOST_NODE_CLIENT_ADDR", os.Getenv("PLAINPOST_NODE_CLIENT_ADDR"), false)
	if err != nil {
		return Config{}, err
	}
	adminAddress, err := validateAddress("PLAINPOST_NODE_ADMIN_ADDR", os.Getenv("PLAINPOST_NODE_ADMIN_ADDR"), true)
	if err != nil {
		return Config{}, err
	}
	metricsPrivateNetwork, err := enabledSetting("PLAINPOST_NODE_METRICS_PRIVATE_NETWORK")
	if err != nil {
		return Config{}, err
	}
	operatorAdmission, err := enabledSetting("PLAINPOST_NODE_OPERATOR_ADMISSION")
	if err != nil {
		return Config{}, err
	}
	pprof, err := enabledSetting("PLAINPOST_NODE_PPROF")
	if err != nil {
		return Config{}, err
	}
	databasePool, err := loadDatabasePool()
	if err != nil {
		return Config{}, err
	}
	databaseTimeouts, err := loadDatabaseTimeouts()
	if err != nil {
		return Config{}, err
	}
	metricsAddress, err := validateMetricsAddress(os.Getenv("PLAINPOST_NODE_METRICS_ADDR"), metricsPrivateNetwork)
	if err != nil {
		return Config{}, err
	}
	if clientAddress == adminAddress || clientAddress == metricsAddress || adminAddress == metricsAddress {
		return Config{}, fmt.Errorf("client, admin, and metrics listeners must be distinct")
	}
	tenantAdmin, err := loadTenantAdminConfig(tenancy, clientAddress, adminAddress, metricsAddress)
	if err != nil {
		return Config{}, err
	}
	cellListener, err := loadCellListenerConfig(tenancy, clientAddress, adminAddress, metricsAddress, tenantAdmin.Address)
	if err != nil {
		return Config{}, err
	}
	gmailOAuth, err := parseGmailOAuth(tenancy, os.Getenv("PLAINPOST_NODE_GMAIL_OAUTH"))
	if err != nil {
		return Config{}, err
	}
	searchBodyIndexDefault, err := parseSearchBodyIndexDefault(os.Getenv("PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT"))
	if err != nil {
		return Config{}, err
	}
	sendingLimits, err := parseSendingLimits()
	if err != nil {
		return Config{}, err
	}
	trustedEdge, err := parseTrustedEdgeCIDRs(os.Getenv("PLAINPOST_NODE_TRUSTED_EDGE_CIDRS"))
	if err != nil {
		return Config{}, err
	}
	keyDestroyer, err := parseTenantKeyDestroyer(tenancy, os.Getenv("PLAINPOST_NODE_TENANT_KEY_DESTROYER"))
	if err != nil {
		return Config{}, err
	}
	importMaxBytes, err := parseTenantImportMaxBytes(tenancy, os.Getenv("PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES"))
	if err != nil {
		return Config{}, err
	}
	// Central is optional for a self-hosted Node: only the Central link (push
	// and entitlements) uses it. Production multi mode requires it, so no
	// member device can choose the origin the link talks to.
	centralURL := ""
	if raw := os.Getenv("PLAINPOST_NODE_CENTRAL_API_URL"); raw != "" {
		if centralURL, err = validateCentralURL(raw); err != nil {
			return Config{}, err
		}
	}
	if err := validateCentralCAFile(environment, os.Getenv("PLAINPOST_ENV"), os.Getenv("PLAINPOST_NODE_CENTRAL_CA_FILE")); err != nil {
		return Config{}, err
	}
	if tenancy == tenant.Multi && environment == "production" {
		if err := validateProductionMultiSettings(tenantAdmin, cellListener, gmailOAuth, searchBodyIndexDefault, keyDestroyer, sendingLimits, trustedEdge, centralURL); err != nil {
			return Config{}, err
		}
	}
	publicURL := os.Getenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL")
	certFile, keyFile := os.Getenv("PLAINPOST_NODE_CLIENT_TLS_CERT_FILE"), os.Getenv("PLAINPOST_NODE_CLIENT_TLS_KEY_FILE")
	if err := validatePublicClientTLS(publicURL, certFile, keyFile, !isLoopbackListener(clientAddress)); err != nil {
		return Config{}, err
	}
	tailscaleHostname := os.Getenv("PLAINPOST_TAILSCALE_HOSTNAME")
	if environment == "production" && tenancy == tenant.Multi {
		if err := validateProductionMultiClientOrigin(publicURL); err != nil {
			return Config{}, err
		}
	} else if environment == "production" {
		if err := validateProductionClientAuthority(clientAddress, publicURL, tailscaleHostname); err != nil {
			return Config{}, err
		}
	}

	storage, attachmentDirectory, attachmentQuota, s3Endpoint, s3Bucket, s3Region, s3Addressing, accessKeyFile, secretKeyFile, err := loadAttachmentConfig(environment == "production")
	if err != nil {
		return Config{}, err
	}
	fixedAttachmentDirectory := os.Getenv("PLAINPOST_NODE_FIXED_ATTACHMENT_DIR")
	if fixedAttachmentDirectory != "" {
		if err := validateWritableDirectory(fixedAttachmentDirectory); err != nil {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_FIXED_ATTACHMENT_DIR: %w", err)
		}
	}
	s3StageDirectory := os.Getenv("PLAINPOST_NODE_S3_STAGE_DIR")
	if s3StageDirectory != "" {
		if err := validateWritableDirectory(s3StageDirectory); err != nil {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_S3_STAGE_DIR: %w", err)
		}
	}
	cellAdvertiseURL, err := validateCellAdvertiseURL(tenancy, os.Getenv("PLAINPOST_NODE_CELL_ADVERTISE_URL"))
	if err != nil {
		return Config{}, err
	}
	migrationURLFile := os.Getenv("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE")
	if migrationURLFile != "" {
		if err := validateMountedSecretFile(migrationURLFile); err != nil {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE: %w", err)
		}
		if tenancy != tenant.Multi && !sameDatabaseURLUser(databaseURLFile, migrationURLFile) {
			return Config{}, fmt.Errorf("%s", singleModeMigrationUserMessage)
		}
		// Production holds the migration URL to the runtime URL's rules: the
		// migrator in multi mode, the Node role itself in single mode.
		if environment == "production" {
			validate := ValidateProductionDatabaseURL
			if tenancy == tenant.Multi {
				validate = ValidateProductionMigratorDatabaseURL
			}
			if value, err := os.ReadFile(migrationURLFile); err != nil || validate(strings.TrimSpace(string(value))) != nil {
				return Config{}, fmt.Errorf("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE: must contain the Node production migration PostgreSQL authority")
			}
		}
	}
	enrollmentEndpoint := ""
	if tenancy == tenant.Multi {
		// Per-tenant state: the stored verifier and the tenant record's origin.
		for _, name := range []string{"PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE", "PLAINPOST_NODE_ENROLLMENT_ENDPOINT"} {
			if os.Getenv(name) != "" {
				return Config{}, fmt.Errorf("%s must be unset when PLAINPOST_NODE_TENANCY=multi", name)
			}
		}
		if operatorAdmission {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_OPERATOR_ADMISSION must not be enabled when PLAINPOST_NODE_TENANCY=multi")
		}
	} else if enrollmentEndpoint, err = validateEnrollmentEndpoint(environment == "production", clientAddress, publicURL, tailscaleHostname); err != nil {
		return Config{}, err
	}
	bootstrapVerifierFile := os.Getenv("PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE")
	if bootstrapVerifierFile != "" {
		if err := validateMountedSecretFile(bootstrapVerifierFile); err != nil {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE: %w", err)
		}
	}
	authorityFiles, err := validateAccountAuthorityConfig(centralURL != "")
	if err != nil {
		return Config{}, err
	}
	googleClientID, googleRedirectURI, googleClientSecretFile, err := validateGoogleOAuthConfig()
	if err != nil {
		return Config{}, err
	}
	calendarClientID, err := validateGoogleCalendarOAuthConfig()
	if err != nil {
		return Config{}, err
	}
	calendarSecretFile := os.Getenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE")
	if calendarSecretFile != "" {
		if calendarClientID == "" {
			return Config{}, fmt.Errorf("Google Calendar OAuth client secret requires a configured client")
		}
		value, err := readGoogleOAuthClientSecret(calendarSecretFile)
		if err != nil {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE is invalid")
		}
		for index := range value {
			value[index] = 0
		}
	}
	microsoftClientID, microsoftSecretFile, err := validateMicrosoftOAuthConfig()
	if err != nil {
		return Config{}, err
	}
	backupRoot := os.Getenv("PLAINPOST_NODE_BACKUP_ROOT")
	backupKeyFile := os.Getenv("PLAINPOST_NODE_BACKUP_KEY_FILE")
	if (backupRoot == "") != (backupKeyFile == "") {
		return Config{}, fmt.Errorf("backup root and key file must be paired")
	}
	finishedRecordRetention, err := parseFinishedRecordRetention(os.Getenv("PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS"))
	if err != nil {
		return Config{}, err
	}
	downloadBudget, err := parseIMAPDailyDownloadBudget(os.Getenv("PLAINPOST_NODE_IMAP_DAILY_DOWNLOAD_BUDGET_MB"))
	if err != nil {
		return Config{}, err
	}
	tenantBudget, err := parseDailyDownloadBudget("PLAINPOST_NODE_TENANT_DAILY_DOWNLOAD_BUDGET_MB", os.Getenv("PLAINPOST_NODE_TENANT_DAILY_DOWNLOAD_BUDGET_MB"))
	if err != nil {
		return Config{}, err
	}
	if backupRoot != "" {
		if err := validateWritableDirectory(backupRoot); err != nil {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_BACKUP_ROOT: %w", err)
		}
		if err := validateMountedSecretFile(backupKeyFile); err != nil {
			return Config{}, fmt.Errorf("PLAINPOST_NODE_BACKUP_KEY_FILE: %w", err)
		}
	}
	return Config{
		Environment: environment, Production: environment == "production", DataDir: dataDir,
		DatabaseURLFile: databaseURLFile, RestoreAdminDatabaseURLFile: restoreAdminURLFile, RestoreStageDatabaseURLFile: restoreStageURLFile,
		KeyProvider: keys.KeyProvider, MasterKeyFile: keys.MasterKeyFile, MasterKeyVersion: keys.MasterKeyVersion, PreviousMasterKeyFile: keys.PreviousMasterKeyFile, PreviousMasterKeyVersion: keys.PreviousMasterKeyVersion,
		OpenBaoAddr: keys.OpenBaoAddr, OpenBaoTokenFile: keys.OpenBaoTokenFile, OpenBaoTransitMount: keys.OpenBaoTransitMount, OpenBaoCAFile: keys.OpenBaoCAFile,
		BackupRoot: backupRoot, BackupKeyFile: backupKeyFile,
		AttachmentStorage: storage, AttachmentDirectory: attachmentDirectory, FixedAttachmentDirectory: fixedAttachmentDirectory, S3StageDirectory: s3StageDirectory, AttachmentQuotaBytes: attachmentQuota,
		S3Endpoint: s3Endpoint, S3Bucket: s3Bucket, S3Region: s3Region, S3Addressing: s3Addressing, S3AccessKeyFile: accessKeyFile, S3SecretKeyFile: secretKeyFile,
		ClientAddress: clientAddress, AdminAddress: adminAddress, MetricsAddress: metricsAddress, MetricsPrivateNetwork: metricsPrivateNetwork, Pprof: pprof, DatabasePool: databasePool, OperatorAdmission: operatorAdmission, TailscaleHostname: tailscaleHostname,
		ClientPublicURL: publicURL, ClientTLSCertFile: certFile, ClientTLSKeyFile: keyFile, CentralAPIURL: centralURL,
		EnrollmentEndpoint: enrollmentEndpoint, BootstrapVerifierFile: bootstrapVerifierFile,
		AccountBootstrapManifestFile: authorityFiles.manifestFile, AccountOfflineRootKeyID: authorityFiles.rootID, AccountOfflineRootPublicKeyFile: authorityFiles.rootFile,
		AccountBackupRootKeyID: authorityFiles.backupID, AccountBackupRootPublicKeyFile: authorityFiles.backupFile,
		GoogleOAuthClientID: googleClientID, GoogleOAuthRedirectURI: googleRedirectURI, GoogleOAuthClientSecretFile: googleClientSecretFile,
		GoogleCalendarOAuthClientID: calendarClientID, GoogleCalendarOAuthClientSecretFile: calendarSecretFile,
		MicrosoftOAuthClientID: microsoftClientID, MicrosoftOAuthClientSecretFile: microsoftSecretFile,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: ProviderMutationWriteTimeout,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024,
		FinishedRecordRetention: finishedRecordRetention,
		IMAPDailyDownloadBudget: downloadBudget,
		Tenancy:                 tenancy, MigrationDatabaseURLFile: migrationURLFile, CellAdvertiseURL: cellAdvertiseURL, CellListener: cellListener, TenantDailyDownloadBudget: tenantBudget,
		TenantAdmin: tenantAdmin, GmailOAuth: gmailOAuth, SearchBodyIndexDefault: searchBodyIndexDefault, SendingLimits: sendingLimits, TrustedEdgeCIDRs: trustedEdge, TenantKeyDestroyer: keyDestroyer,
		TenantImportMaxBytes: importMaxBytes,
		DatabaseTimeouts:     databaseTimeouts,
	}, nil
}

const (
	// KeyProviderFile wraps tenant data keys under the mounted master key files.
	KeyProviderFile = "file"
	// KeyProviderOpenBao wraps each tenant's data key with its own OpenBao
	// Transit key.
	KeyProviderOpenBao = "openbao"
	// DefaultOpenBaoTransitMount is the Transit mount used when
	// PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT is unset.
	DefaultOpenBaoTransitMount = "transit"
)

// keyProviderConfig is the key provider part of Config.
type keyProviderConfig struct {
	KeyProvider                                string
	MasterKeyFile, PreviousMasterKeyFile       string
	MasterKeyVersion, PreviousMasterKeyVersion uint64
	OpenBaoAddr, OpenBaoTokenFile              string
	OpenBaoTransitMount, OpenBaoCAFile         string
}

var masterKeyVariables = []string{
	"PLAINPOST_NODE_MASTER_KEY_FILE",
	"PLAINPOST_NODE_MASTER_KEY_VERSION",
	"PLAINPOST_NODE_PREVIOUS_MASTER_KEY_FILE",
	"PLAINPOST_NODE_PREVIOUS_MASTER_KEY_VERSION",
}

// loadKeyProviderConfig reads PLAINPOST_NODE_KEY_PROVIDER and the settings of
// the selected provider. Multi mode requires openbao. Load never contacts
// OpenBao; it only validates the settings and the mounted files, so
// `operations migrate`, which loads the full configuration, validates the
// OpenBao settings in multi mode without reaching OpenBao.
func loadKeyProviderConfig(tenancy tenant.Mode, production bool) (keyProviderConfig, error) {
	provider := os.Getenv("PLAINPOST_NODE_KEY_PROVIDER")
	switch provider {
	case "":
		provider = KeyProviderFile
	case KeyProviderFile, KeyProviderOpenBao:
	default:
		return keyProviderConfig{}, fmt.Errorf("PLAINPOST_NODE_KEY_PROVIDER must be file or openbao")
	}
	if tenancy == tenant.Multi && provider != KeyProviderOpenBao {
		return keyProviderConfig{}, fmt.Errorf("PLAINPOST_NODE_TENANCY=multi requires PLAINPOST_NODE_KEY_PROVIDER=openbao")
	}
	if provider == KeyProviderFile {
		return loadMasterKeyConfig()
	}
	for _, name := range masterKeyVariables {
		if os.Getenv(name) != "" {
			return keyProviderConfig{}, fmt.Errorf("%s must be unset when PLAINPOST_NODE_KEY_PROVIDER=openbao", name)
		}
	}
	addr, err := validateOpenBaoAddr(os.Getenv("PLAINPOST_NODE_OPENBAO_ADDR"), production)
	if err != nil {
		return keyProviderConfig{}, err
	}
	tokenFile := os.Getenv("PLAINPOST_NODE_OPENBAO_TOKEN_FILE")
	if tokenFile == "" {
		return keyProviderConfig{}, fmt.Errorf("PLAINPOST_NODE_OPENBAO_TOKEN_FILE is required when PLAINPOST_NODE_KEY_PROVIDER=openbao")
	}
	if err := validateMountedSecretFile(tokenFile); err != nil {
		return keyProviderConfig{}, fmt.Errorf("PLAINPOST_NODE_OPENBAO_TOKEN_FILE: %w", err)
	}
	mount := os.Getenv("PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT")
	if mount == "" {
		mount = DefaultOpenBaoTransitMount
	}
	if !validTransitMount(mount) {
		return keyProviderConfig{}, fmt.Errorf("PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT must match ^[a-z0-9][a-z0-9_-]{0,63}$")
	}
	caFile := os.Getenv("PLAINPOST_NODE_OPENBAO_CA_FILE")
	if caFile != "" {
		if err := validateMountedSecretFile(caFile); err != nil {
			return keyProviderConfig{}, fmt.Errorf("PLAINPOST_NODE_OPENBAO_CA_FILE: %w", err)
		}
	}
	return keyProviderConfig{KeyProvider: KeyProviderOpenBao, OpenBaoAddr: addr, OpenBaoTokenFile: tokenFile, OpenBaoTransitMount: mount, OpenBaoCAFile: caFile}, nil
}

// loadMasterKeyConfig reads the file provider's master key settings exactly
// as the Node always has.
func loadMasterKeyConfig() (keyProviderConfig, error) {
	masterKeyFile := os.Getenv("PLAINPOST_NODE_MASTER_KEY_FILE")
	masterKeyVersion, err := parseKeyVersion(os.Getenv("PLAINPOST_NODE_MASTER_KEY_VERSION"))
	if err != nil {
		return keyProviderConfig{}, fmt.Errorf("PLAINPOST_NODE_MASTER_KEY_VERSION: %w", err)
	}
	previousFile := os.Getenv("PLAINPOST_NODE_PREVIOUS_MASTER_KEY_FILE")
	previousVersionText := os.Getenv("PLAINPOST_NODE_PREVIOUS_MASTER_KEY_VERSION")
	var previousVersion uint64
	if (previousFile == "") != (previousVersionText == "") {
		return keyProviderConfig{}, fmt.Errorf("previous master key file and version must be paired")
	}
	if previousFile != "" {
		previousVersion, err = parseKeyVersion(previousVersionText)
		if err != nil || previousVersion+1 != masterKeyVersion {
			return keyProviderConfig{}, fmt.Errorf("previous master key version must precede current")
		}
	}
	return keyProviderConfig{KeyProvider: KeyProviderFile, MasterKeyFile: masterKeyFile, MasterKeyVersion: masterKeyVersion, PreviousMasterKeyFile: previousFile, PreviousMasterKeyVersion: previousVersion}, nil
}

// validateOpenBaoAddr accepts an https origin, or an http origin on a loopback
// host outside production. The error never echoes the value.
func validateOpenBaoAddr(raw string, production bool) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("PLAINPOST_NODE_OPENBAO_ADDR is required when PLAINPOST_NODE_KEY_PROVIDER=openbao")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Opaque != "" ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", fmt.Errorf("PLAINPOST_NODE_OPENBAO_ADDR must be an https URL without user info, path, query or fragment")
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if production || !s3LoopbackHost(parsed.Hostname()) {
			return "", fmt.Errorf("PLAINPOST_NODE_OPENBAO_ADDR must use https; http is allowed only on a loopback host outside production")
		}
	default:
		return "", fmt.Errorf("PLAINPOST_NODE_OPENBAO_ADDR must be an https URL without user info, path, query or fragment")
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

// validTransitMount reports whether value matches ^[a-z0-9][a-z0-9_-]{0,63}$.
func validTransitMount(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for index, character := range []byte(value) {
		alphanumeric := (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9')
		if !alphanumeric && (index == 0 || (character != '_' && character != '-')) {
			return false
		}
	}
	return true
}

// parseIMAPDailyDownloadBudget reads a whole number of megabytes; unset keeps
// each provider's default.
func parseIMAPDailyDownloadBudget(value string) (uint64, error) {
	return parseDailyDownloadBudget("PLAINPOST_NODE_IMAP_DAILY_DOWNLOAD_BUDGET_MB", value)
}

// parseDailyDownloadBudget reads a whole number of megabytes for the named variable.
func parseDailyDownloadBudget(name, value string) (uint64, error) {
	if value == "" {
		return 0, nil
	}
	megabytes, err := strconv.ParseUint(value, 10, 32)
	if err != nil || strconv.FormatUint(megabytes, 10) != value || megabytes < 100 || megabytes > 1_000_000 {
		return 0, fmt.Errorf("%s must be a whole number of megabytes from 100 to 1000000", name)
	}
	return megabytes << 20, nil
}

// parseFinishedRecordRetention reads a whole number of days; unset means the 7-day default.
func parseFinishedRecordRetention(value string) (time.Duration, error) {
	if value == "" {
		return retention.DefaultRetention, nil
	}
	minDays, maxDays := int(retention.MinRetention/(24*time.Hour)), int(retention.MaxRetention/(24*time.Hour))
	days, err := strconv.Atoi(value)
	if err != nil || strconv.Itoa(days) != value || days < minDays || days > maxDays {
		return 0, fmt.Errorf("PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS must be a whole number of days from %d to %d", minDays, maxDays)
	}
	return time.Duration(days) * 24 * time.Hour, nil
}

// validateGoogleCalendarOAuthConfig reads the optional Desktop-app client ID.
// The retired PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_REDIRECT_URI is ignored so an
// upgraded Node that still sets it starts.
func validateGoogleCalendarOAuthConfig() (string, error) {
	clientID := os.Getenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID")
	if clientID == "" {
		return "", nil
	}
	if len(clientID) > 512 || !utf8.ValidString(clientID) || strings.TrimSpace(clientID) != clientID || strings.ContainsAny(clientID, " \t\r\n\x00") {
		return "", fmt.Errorf("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID is invalid")
	}
	return clientID, nil
}

// LoadGoogleOAuthClientSecret reads the optional mounted confidential-client
// credential only at its point of use. Config deliberately stores a path, not
// the credential bytes. Callers own wiping the returned buffer.
func (config Config) LoadGoogleOAuthClientSecret() ([]byte, error) {
	if config.GoogleOAuthClientSecretFile == "" {
		return nil, nil
	}
	value, err := readGoogleOAuthClientSecret(config.GoogleOAuthClientSecretFile)
	if err != nil {
		return nil, fmt.Errorf("Google OAuth client secret is unavailable")
	}
	return value, nil
}

// LoadGoogleCalendarOAuthClientSecret reads the calendar client secret at its
// point of use. It is never logged, stored with credentials or sent to clients.
func (config Config) LoadGoogleCalendarOAuthClientSecret() ([]byte, error) {
	if config.GoogleCalendarOAuthClientSecretFile == "" {
		return nil, nil
	}
	value, err := readGoogleOAuthClientSecret(config.GoogleCalendarOAuthClientSecretFile)
	if err != nil {
		return nil, fmt.Errorf("Google Calendar OAuth client secret is unavailable")
	}
	return value, nil
}

// GoogleDesktopOAuthRuntime returns the Desktop-app OAuth client that issued
// imported Gmail refresh tokens (PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_*), and
// reports whether it is configured. The loader is nil for a public client and
// otherwise reads the mounted secret only at its point of use. The web Gmail
// client never substitutes for it.
func (config Config) GoogleDesktopOAuthRuntime() (clientID string, loader func() ([]byte, error), ok bool) {
	if config.GoogleCalendarOAuthClientID == "" {
		return "", nil, false
	}
	if config.GoogleCalendarOAuthClientSecretFile != "" {
		loader = config.LoadGoogleCalendarOAuthClientSecret
	}
	return config.GoogleCalendarOAuthClientID, loader, true
}

// validateMicrosoftOAuthConfig reads the optional Microsoft client: a canonical
// UUID, and an optional secret file (0600) that requires the ID.
func validateMicrosoftOAuthConfig() (clientID, secretFile string, err error) {
	clientID = os.Getenv("PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_ID")
	secretFile = os.Getenv("PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_SECRET_FILE")
	if clientID == "" {
		if secretFile != "" {
			return "", "", fmt.Errorf("Microsoft OAuth client secret requires a configured client")
		}
		return "", "", nil
	}
	if _, parseErr := uuid.Parse(clientID); parseErr != nil || len(clientID) != 36 {
		return "", "", fmt.Errorf("PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_ID is invalid")
	}
	if secretFile != "" {
		value, readErr := readGoogleOAuthClientSecret(secretFile)
		if readErr != nil {
			return "", "", fmt.Errorf("PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_SECRET_FILE is invalid")
		}
		for index := range value {
			value[index] = 0
		}
	}
	return clientID, secretFile, nil
}

// MicrosoftOAuthRuntime returns the Node's Microsoft client and reports whether
// it is configured. The loader is nil for a public client and otherwise reads
// the mounted secret only at its point of use.
func (config Config) MicrosoftOAuthRuntime() (clientID string, loader func() ([]byte, error), ok bool) {
	if config.MicrosoftOAuthClientID == "" {
		return "", nil, false
	}
	if config.MicrosoftOAuthClientSecretFile != "" {
		loader = func() ([]byte, error) {
			value, err := readGoogleOAuthClientSecret(config.MicrosoftOAuthClientSecretFile)
			if err != nil {
				return nil, fmt.Errorf("Microsoft OAuth client secret is unavailable")
			}
			return value, nil
		}
	}
	return config.MicrosoftOAuthClientID, loader, true
}

func validateGoogleOAuthConfig() (string, string, string, error) {
	clientID := os.Getenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_ID")
	redirectURI := os.Getenv("PLAINPOST_NODE_GOOGLE_OAUTH_REDIRECT_URI")
	secretFile := os.Getenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_SECRET_FILE")
	if (clientID == "") != (redirectURI == "") {
		return "", "", "", fmt.Errorf("Google OAuth client ID and redirect URI must be paired")
	}
	if clientID == "" {
		if secretFile != "" {
			return "", "", "", fmt.Errorf("Google OAuth client secret requires a configured client")
		}
		return "", "", "", nil
	}
	if len(clientID) > 512 || strings.TrimSpace(clientID) != clientID || strings.ContainsAny(clientID, " \t\r\n\x00") {
		return "", "", "", fmt.Errorf("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_ID is invalid")
	}
	parsed, err := url.Parse(redirectURI)
	if len(redirectURI) == 0 || len(redirectURI) > 2048 || !utf8.ValidString(redirectURI) || err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsAny(redirectURI, "\r\n\x00") {
		return "", "", "", fmt.Errorf("PLAINPOST_NODE_GOOGLE_OAUTH_REDIRECT_URI is invalid")
	}
	if secretFile != "" {
		value, err := readGoogleOAuthClientSecret(secretFile)
		if err != nil {
			return "", "", "", fmt.Errorf("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_SECRET_FILE is invalid")
		}
		for index := range value {
			value[index] = 0
		}
	}
	return clientID, redirectURI, secretFile, nil
}

func validGoogleOAuthClientSecret(value []byte) bool {
	return len(value) > 0 && len(value) <= maxGoogleOAuthClientSecretBytes && !bytes.ContainsAny(value, "\r\n\x00")
}

// readGoogleOAuthClientSecret binds validation and reading to one descriptor.
// A second Lstat plus SameFile prevents accepting bytes after a mounted path
// has been replaced by a symlink or another inode between validation and use.
func readGoogleOAuthClientSecret(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("secret file is unavailable")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() < 1 || info.Size() > maxGoogleOAuthClientSecretBytes {
		return nil, fmt.Errorf("secret file is invalid")
	}
	pathInfo, err := os.Lstat(path)
	if err != nil || !pathInfo.Mode().IsRegular() || pathInfo.Mode().Perm() != 0o600 || !os.SameFile(info, pathInfo) {
		return nil, fmt.Errorf("secret file changed")
	}
	value, err := io.ReadAll(io.LimitReader(file, maxGoogleOAuthClientSecretBytes+1))
	if err != nil || !validGoogleOAuthClientSecret(value) {
		for index := range value {
			value[index] = 0
		}
		return nil, fmt.Errorf("secret file is invalid")
	}
	return value, nil
}

// validateAccountAuthorityConfig reads the optional Central manifests:
// all three settings or none, and only with a Central.
type accountAuthorityFiles struct {
	manifestFile, rootID, rootFile, backupID, backupFile string
}

func validateAccountAuthorityConfig(central bool) (accountAuthorityFiles, error) {
	files := accountAuthorityFiles{
		manifestFile: os.Getenv("PLAINPOST_NODE_ACCOUNT_BOOTSTRAP_MANIFEST_FILE"),
		rootID:       os.Getenv("PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID"),
		rootFile:     os.Getenv("PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE"),
		backupID:     os.Getenv("PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_KEY_ID"),
		backupFile:   os.Getenv("PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_PUBLIC_KEY_FILE"),
	}
	if files == (accountAuthorityFiles{}) {
		return files, nil
	}
	if !central {
		return accountAuthorityFiles{}, fmt.Errorf("Central account authority settings require PLAINPOST_NODE_CENTRAL_API_URL")
	}
	if files.manifestFile == "" || files.rootID == "" || files.rootFile == "" {
		return accountAuthorityFiles{}, fmt.Errorf("Central account authority settings must be set together")
	}
	if (files.backupID == "") != (files.backupFile == "") {
		return accountAuthorityFiles{}, fmt.Errorf("PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_KEY_ID and PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_PUBLIC_KEY_FILE must be set together")
	}
	if _, err := readPublicInputFile(files.manifestFile, 64*1024); err != nil {
		return accountAuthorityFiles{}, fmt.Errorf("PLAINPOST_NODE_ACCOUNT_BOOTSTRAP_MANIFEST_FILE is invalid")
	}
	if !validKeyID(files.rootID) {
		return accountAuthorityFiles{}, fmt.Errorf("PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID is invalid")
	}
	if _, err := readP256PublicKey(files.rootFile); err != nil {
		return accountAuthorityFiles{}, fmt.Errorf("PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE is invalid")
	}
	if files.backupID != "" {
		if !validKeyID(files.backupID) {
			return accountAuthorityFiles{}, fmt.Errorf("PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_KEY_ID is invalid")
		}
		if _, err := readP256PublicKey(files.backupFile); err != nil {
			return accountAuthorityFiles{}, fmt.Errorf("PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_PUBLIC_KEY_FILE is invalid")
		}
		if _, err := files.roots(); err != nil {
			return accountAuthorityFiles{}, fmt.Errorf("the account offline and backup roots must be distinct")
		}
	}
	return files, nil
}

func (files accountAuthorityFiles) roots() (account.RootSet, error) {
	return pinnedRoots(files.rootID, files.rootFile, files.backupID, files.backupFile)
}

// pinnedRoots reads the primary root and, when configured, the backup into
// one set.
func pinnedRoots(rootID, rootFile, backupID, backupFile string) (account.RootSet, error) {
	primary, err := readP256PublicKey(rootFile)
	if err != nil {
		return account.RootSet{}, err
	}
	roots := []account.PinnedRoot{{KeyID: rootID, Suite: account.SuiteP256V1, PublicKey: primary}}
	if backupID != "" || backupFile != "" {
		backup, err := readP256PublicKey(backupFile)
		if err != nil {
			return account.RootSet{}, err
		}
		roots = append(roots, account.PinnedRoot{KeyID: backupID, Suite: account.SuiteP256V1, PublicKey: backup})
	}
	return account.NewRootSet(roots...)
}

// CentralConfigured reports whether this Node has Central settings at all.
func (config Config) CentralConfigured() bool { return config.CentralAPIURL != "" }

// AccountAuthority is Central's root-authenticated key manifest bundle and
// its pinned offline roots (the primary and an optional backup), public
// inputs the Central link verifies Central's documents with.
type AccountAuthority struct {
	BootstrapManifest []byte
	Roots             account.RootSet
}

func (config Config) LoadAccountAuthority() (AccountAuthority, error) {
	if config.AccountBootstrapManifestFile == "" || config.AccountOfflineRootKeyID == "" || config.AccountOfflineRootPublicKeyFile == "" {
		return AccountAuthority{}, fmt.Errorf("account authority is incomplete")
	}
	manifest, err := readPublicInputFile(config.AccountBootstrapManifestFile, 64*1024)
	if err != nil {
		return AccountAuthority{}, fmt.Errorf("account bootstrap manifest is unavailable")
	}
	roots, err := pinnedRoots(config.AccountOfflineRootKeyID, config.AccountOfflineRootPublicKeyFile, config.AccountBackupRootKeyID, config.AccountBackupRootPublicKeyFile)
	if err != nil {
		return AccountAuthority{}, fmt.Errorf("account offline root public keys are unavailable")
	}
	return AccountAuthority{BootstrapManifest: manifest, Roots: roots}, nil
}

// LoadCentralManifests reads the mounted Central manifests and checks every
// manifest's root signature (no validity-window check: the link checks the
// key it uses). It is unavailable when none are configured.
func (config Config) LoadCentralManifests(now time.Time) ([]account.SignedManifest, error) {
	authority, err := config.LoadAccountAuthority()
	if err != nil {
		return nil, err
	}
	manifests, err := account.ParseManifestResponse(authority.BootstrapManifest)
	if err != nil || len(manifests) == 0 || len(manifests) > 5 {
		return nil, fmt.Errorf("Central manifests are invalid")
	}
	now = now.UTC().Truncate(time.Second)
	if _, err := account.NewManifestService(account.ManifestConfig{Roots: authority.Roots, Manifests: manifests, Clock: func() time.Time { return now }}); err != nil {
		return nil, fmt.Errorf("Central manifests are not root-authenticated")
	}
	return manifests, nil
}

// LoadBootstrapVerifier reads and validates the verifier-only deployment
// descriptor at its point of use. Config retains only the mounted path.
func (config Config) LoadBootstrapVerifier() (enrollment.BootstrapDescriptor, error) {
	if config.BootstrapVerifierFile == "" {
		return enrollment.BootstrapDescriptor{}, fmt.Errorf("bootstrap verifier is unavailable")
	}
	file, err := os.Open(config.BootstrapVerifierFile)
	if err != nil {
		return enrollment.BootstrapDescriptor{}, fmt.Errorf("bootstrap verifier is unavailable")
	}
	defer file.Close()
	wire, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(wire) == 0 || len(wire) > 4096 {
		wipeConfigBytes(wire)
		return enrollment.BootstrapDescriptor{}, fmt.Errorf("bootstrap verifier is unavailable")
	}
	defer wipeConfigBytes(wire)
	descriptor, err := enrollment.DecodeBootstrapDescriptor(wire)
	if err != nil {
		return enrollment.BootstrapDescriptor{}, fmt.Errorf("bootstrap verifier is unavailable")
	}
	return descriptor, nil
}

// validateCellAdvertiseURL requires an https URL with an explicit port in multi
// mode and rejects the setting in single mode.
func validateCellAdvertiseURL(mode tenant.Mode, raw string) (string, error) {
	if mode != tenant.Multi {
		if raw != "" {
			return "", fmt.Errorf("PLAINPOST_NODE_CELL_ADVERTISE_URL requires PLAINPOST_NODE_TENANCY=multi")
		}
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.Port() == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("PLAINPOST_NODE_CELL_ADVERTISE_URL must be an https URL with an explicit port")
	}
	return "https://" + parsed.Host, nil
}

func validateEnrollmentEndpoint(production bool, listener, publicURL, tailscaleHostname string) (string, error) {
	endpoint, err := enrollment.CanonicalEndpoint(os.Getenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT"))
	if err != nil {
		return "", fmt.Errorf("PLAINPOST_NODE_ENROLLMENT_ENDPOINT is invalid")
	}
	if production {
		tailscale := listener == "0.0.0.0:8080" && endpoint == "https://"+tailscaleHostname+":18443"
		public := tailscaleHostname == "" && publicHTTPSOrigin(publicURL)
		if endpoint != publicURL || !tailscale && !public {
			return "", fmt.Errorf("production enrollment endpoint must equal the advertised Tailscale TLS origin or the public HTTPS origin")
		}
	}
	return endpoint, nil
}

func readPublicInputFile(path string, maximum int) ([]byte, error) {
	if path == "" || maximum <= 0 {
		return nil, fmt.Errorf("public input is invalid")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("public input is invalid")
	}
	value, err := os.ReadFile(path)
	if err != nil || len(value) == 0 || len(value) > maximum {
		return nil, fmt.Errorf("public input is invalid")
	}
	return append([]byte(nil), value...), nil
}

func readP256PublicKey(path string) ([]byte, error) {
	value, err := readPublicInputFile(path, 256)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(string(value))
	decoded, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil || base64.RawURLEncoding.EncodeToString(decoded) != text || len(decoded) != 65 {
		return nil, fmt.Errorf("root key is invalid")
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), decoded)
	if x == nil || y == nil {
		return nil, fmt.Errorf("root key is invalid")
	}
	return decoded, nil
}

func validKeyID(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}
func parseKeyVersion(value string) (uint64, error) {
	if value == "" || value == "0" || strings.HasPrefix(value, "0") {
		return 0, fmt.Errorf("must be a canonical positive UInt64")
	}
	v, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("must be a canonical positive UInt64")
	}
	return v, nil
}

func rejectCredentialEnvironment() error {
	for _, name := range []string{"PLAINPOST_NODE_DATABASE_URL", "PLAINPOST_NODE_MASTER_KEY", "PLAINPOST_NODE_S3_ACCESS_KEY", "PLAINPOST_NODE_S3_SECRET_KEY", "PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_SECRET", "PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET", "PLAINPOST_NODE_BOOTSTRAP_CAPABILITY", "PLAINPOST_NODE_BOOTSTRAP_VERIFIER", "PLAINPOST_NODE_OPENBAO_TOKEN"} {
		if os.Getenv(name) != "" {
			return fmt.Errorf("%s is forbidden; use its mounted *_FILE source", name)
		}
	}
	return nil
}

func wipeConfigBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func validateWritableDirectory(path string) error {
	if path == "" {
		return fmt.Errorf("is required")
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("must be an existing directory")
	}
	probe, err := os.CreateTemp(path, ".plainpost-write-check-")
	if err != nil {
		return fmt.Errorf("is not writable")
	}
	name := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("is not writable")
	}
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("is not writable")
	}
	return nil
}

func validateExactSecretFile(path string, wantBytes int) error {
	if err := validateMountedSecretFile(path); err != nil {
		return err
	}
	value, err := os.ReadFile(path)
	if err != nil || (wantBytes >= 0 && len(value) != wantBytes) {
		return fmt.Errorf("must contain exactly %d bytes", wantBytes)
	}
	if wantBytes == 32 && weakMasterKey(value) {
		return fmt.Errorf("must not contain a trivial key")
	}
	return nil
}

func weakMasterKey(value []byte) bool {
	if len(value) != 32 {
		return false
	}
	for _, item := range value[1:] {
		if item != value[0] {
			return false
		}
	}
	return true
}

// singleModeMigrationUserMessage refuses a single-mode migration URL for a
// user other than the Node's: single mode requires the Node role to own its
// tables, so it migrates as that role. It never names a user or URL.
const singleModeMigrationUserMessage = "PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE must name the user of PLAINPOST_NODE_DATABASE_URL_FILE when PLAINPOST_NODE_TENANCY=single: single mode requires the Node role to own its tables"

// sameDatabaseURLUser reports whether both files hold PostgreSQL URLs naming
// the same, non-empty user.
func sameDatabaseURLUser(a, b string) bool {
	user := func(path string) string {
		value, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		parsed, err := url.Parse(strings.TrimSpace(string(value)))
		if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.User == nil {
			return ""
		}
		return parsed.User.Username()
	}
	first := user(a)
	return first != "" && first == user(b)
}

func validateMountedSecretFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("must be a regular mounted file")
	}
	if info.Mode().Perm() != 0o600 {
		return fmt.Errorf("must have mode 0600")
	}
	return nil
}

func validateDatabaseURLFile(path string, production bool) error {
	if err := validateMountedSecretFile(path); err != nil {
		return err
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("must be readable")
	}
	parsed, err := url.Parse(strings.TrimSpace(string(value)))
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.Host == "" {
		return fmt.Errorf("must contain a PostgreSQL URL")
	}
	if production && ValidateProductionDatabaseURL(strings.TrimSpace(string(value))) != nil {
		return fmt.Errorf("must contain the isolated Node production PostgreSQL authority")
	}
	return nil
}

// ValidateProductionDatabaseURL verifies the canonical mounted authority used
// by the Node production opener. The opener additionally verifies pgx's
// parsed authority and the live PostgreSQL role before migration.
func ValidateProductionDatabaseURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !productionNodeDatabaseURLIsCanonical(parsed) {
		return fmt.Errorf("production Node database URL is unavailable")
	}
	return nil
}

// ValidateProductionMigratorDatabaseURL is ValidateProductionDatabaseURL for
// the hosted migrator role: same TLS, root certificate, host and database
// rules, never a restore database.
func ValidateProductionMigratorDatabaseURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !productionDatabaseURLIsCanonical(parsed, ProductionNodeMigratorDatabaseRole, false, "") {
		return fmt.Errorf("production Node migration database URL is unavailable")
	}
	return nil
}

// ValidateProductionRestoreDatabaseURL accepts the isolated Node role and TLS
// authority for the database selected by the durable restore reference.
func ValidateProductionRestoreDatabaseURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !productionDatabaseURLIsCanonical(parsed, ProductionNodeDatabaseRole, true, "") {
		return fmt.Errorf("production restore database URL is unavailable")
	}
	return nil
}

// ValidateProductionRestoreAdminDatabaseURL and
// ValidateProductionRestoreStageDatabaseURL keep the restore coordinator's
// two maintenance authorities separate from the ordinary Node role.
func ValidateProductionRestoreAdminDatabaseURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !productionDatabaseURLIsCanonical(parsed, "plainpost_restore_admin", false, "postgres") {
		return fmt.Errorf("production restore administration URL is unavailable")
	}
	return nil
}

func ValidateProductionRestoreStageDatabaseURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !productionDatabaseURLIsCanonical(parsed, "plainpost_restore_stage", false, ProductionNodeDatabase) {
		return fmt.Errorf("production restore stage URL is unavailable")
	}
	return nil
}

// productionNodeDatabaseURLIsCanonical permits one PostgreSQL connection
// authority only. Runtime parameters and host fallbacks are deliberately
// excluded: the production opener repeats these checks after it rereads the
// mounted file, before any migration can run.
func productionNodeDatabaseURLIsCanonical(parsed *url.URL, allowRestore ...bool) bool {
	return productionDatabaseURLIsCanonical(parsed, ProductionNodeDatabaseRole, len(allowRestore) != 0 && allowRestore[0], "")
}

func productionDatabaseURLIsCanonical(parsed *url.URL, role string, allowRestore bool, exactDatabase string) bool {
	if parsed == nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.Hostname() == "" || strings.Contains(parsed.Host, ",") || parsed.User == nil || parsed.User.Username() != role || parsed.Fragment != "" {
		return false
	}
	database := strings.TrimPrefix(parsed.Path, "/")
	validDatabase := exactDatabase == "" && database == ProductionNodeDatabase || exactDatabase != "" && database == exactDatabase
	if allowRestore && strings.HasPrefix(database, "restore_") && len(database) == len("restore_")+32 {
		validDatabase = true
		for _, c := range database[len("restore_"):] {
			if !((c >= 'a' && c <= 'f') || (c >= '0' && c <= '9')) {
				validDatabase = false
				break
			}
		}
	}
	if !validDatabase {
		return false
	}
	query := parsed.Query()
	if len(query) != 1 && len(query) != 2 {
		return false
	}
	for name, values := range query {
		if len(values) != 1 {
			return false
		}
		switch name {
		case "sslmode":
			if values[0] != "verify-full" {
				return false
			}
		case "sslrootcert":
			if values[0] != ProductionNodeRootCert {
				return false
			}
		default:
			return false
		}
	}
	return len(query["sslmode"]) == 1 && query["sslmode"][0] == "verify-full"
}

func validateRestoreDatabaseURLFile(path string, production bool, validator func(string) error) error {
	if err := validateMountedSecretFile(path); err != nil {
		return err
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("must be readable")
	}
	if production && validator != nil && validator(strings.TrimSpace(string(value))) != nil {
		return fmt.Errorf("must contain the isolated Node production PostgreSQL restore authority")
	}
	parsed, parseErr := url.Parse(strings.TrimSpace(string(value)))
	if parseErr != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.Host == "" {
		return fmt.Errorf("must contain a PostgreSQL URL")
	}
	return nil
}

func validateAddress(name, value string, loopbackOnly bool) (string, error) {
	host, port, err := net.SplitHostPort(value)
	if err != nil || host == "" || port == "" {
		return "", fmt.Errorf("%s must be a host:port listener", name)
	}
	if loopbackOnly && host != "127.0.0.1" && host != "::1" && host != "localhost" {
		return "", fmt.Errorf("%s must bind only to loopback", name)
	}
	return value, nil
}

func enabledSetting(name string) (bool, error) {
	switch os.Getenv(name) {
	case "enabled":
		return true, nil
	case "", "disabled":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be enabled or disabled", name)
	}
}

func validateMetricsAddress(value string, privateNetwork bool) (string, error) {
	host, _, err := net.SplitHostPort(value)
	if err != nil || host == "" {
		return "", fmt.Errorf("PLAINPOST_NODE_METRICS_ADDR must be a host:port listener")
	}
	if isLoopbackListener(value) {
		return value, nil
	}
	if !privateNetwork {
		return "", fmt.Errorf("PLAINPOST_NODE_METRICS_ADDR must bind only to loopback without private-network contract")
	}
	address, err := netip.ParseAddr(host)
	if err != nil || !address.IsPrivate() {
		return "", fmt.Errorf("PLAINPOST_NODE_METRICS_ADDR must use a private network address")
	}
	return value, nil
}

func isLoopbackListener(address string) bool {
	host, _, err := net.SplitHostPort(address)
	return err == nil && (host == "127.0.0.1" || host == "::1" || host == "localhost")
}

func validatePublicClientTLS(publicURL, certFile, keyFile string, required bool) error {
	if publicURL == "" {
		if required {
			return fmt.Errorf("PLAINPOST_NODE_CLIENT_PUBLIC_URL is required for a non-loopback client listener")
		}
		return nil
	}
	parsed, err := url.Parse(publicURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return fmt.Errorf("PLAINPOST_NODE_CLIENT_PUBLIC_URL must be an HTTPS origin")
	}
	for name, path := range map[string]string{"PLAINPOST_NODE_CLIENT_TLS_CERT_FILE": certFile, "PLAINPOST_NODE_CLIENT_TLS_KEY_FILE": keyFile} {
		if err := validateMountedSecretFile(path); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// validateProductionMultiSettings is what a multi-tenant Node needs in
// production: the tenant admin and cell listeners, Gmail OAuth off (which
// parseGmailOAuth already holds in every multi environment), the body
// search index off by default (an account opts in), and the key destroyer
// outside the Node (Node tokens never delete keys).
func validateProductionMultiSettings(admin TenantAdminConfig, cell CellListenerConfig, gmailOAuth, searchBodyIndexDefault bool, keyDestroyer string, limits SendingLimits, trustedEdge []netip.Prefix, centralURL string) error {
	switch {
	case admin.Address == "":
		return fmt.Errorf("PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_TENANT_ADMIN_ADDR")
	case gmailOAuth:
		return fmt.Errorf("PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_GMAIL_OAUTH=off")
	case searchBodyIndexDefault:
		return fmt.Errorf("PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT=off")
	case keyDestroyer != TenantKeyDestroyerExternal:
		return fmt.Errorf("PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_TENANT_KEY_DESTROYER=external")
	case cell.Address == "":
		return fmt.Errorf("PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_CELL_ADDR")
	case limits == (SendingLimits{}):
		return fmt.Errorf("PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_SENDING_LIMITS=on")
	case limits.MailboxesPerTenant <= 0:
		return fmt.Errorf("PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_MAILBOXES_PER_TENANT")
	case len(trustedEdge) == 0:
		return fmt.Errorf("PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_TRUSTED_EDGE_CIDRS")
	case centralURL == "":
		return fmt.Errorf("PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_CENTRAL_API_URL")
	}
	return nil
}

// validateCentralCAFile keeps PLAINPOST_NODE_CENTRAL_CA_FILE, an extra CA the
// Central link trusts beside the system roots, out of production: it exists
// for the acceptance stack's per-run Central proxy, and a production Node
// trusting a mounted CA could be pointed at any Central that CA signs.
func validateCentralCAFile(environment, platformEnvironment, path string) error {
	if path != "" && environment == "production" && platformEnvironment != "acceptance" {
		return fmt.Errorf("PLAINPOST_NODE_CENTRAL_CA_FILE is for acceptance only: unset it in production, or set PLAINPOST_ENV=acceptance")
	}
	return nil
}

// validateProductionMultiClientOrigin requires the cell's own HTTPS name as
// the client public URL; its TLS files were checked with it, and without it
// the client listener would serve plain HTTP.
func validateProductionMultiClientOrigin(publicURL string) error {
	if _, err := enrollment.CanonicalEndpoint(publicURL); err != nil {
		return fmt.Errorf("PLAINPOST_NODE_CLIENT_PUBLIC_URL must be the cell's public HTTPS origin when PLAINPOST_NODE_TENANCY=multi in production")
	}
	return nil
}

// validateProductionClientAuthority accepts, in production single mode, one of
// two client authorities: the advertised Tailscale TLS origin (the bridge
// listener, a MagicDNS hostname and its :18443 origin), or a public HTTPS
// origin with no Tailscale hostname. A public origin's TLS certificate and key
// are already required by validatePublicClientTLS.
func validateProductionClientAuthority(listener, publicURL, hostname string) error {
	tailscale := listener == "0.0.0.0:8080" && validMagicDNSHostname(hostname) && publicURL == "https://"+hostname+":18443"
	public := hostname == "" && publicHTTPSOrigin(publicURL)
	if !tailscale && !public {
		return fmt.Errorf("production Node client authority must be the advertised Tailscale TLS origin or a public HTTPS origin")
	}
	return nil
}

// publicHTTPSOrigin reports a canonical Node origin whose host is not under
// ts.net.
func publicHTTPSOrigin(value string) bool {
	canonical, err := enrollment.CanonicalEndpoint(value)
	if err != nil {
		return false
	}
	parsed, err := url.Parse(canonical)
	return err == nil && !enrollment.IsTailscaleHost(parsed.Hostname())
}

func validMagicDNSHostname(value string) bool {
	if len(value) == 0 || len(value) > 253 || strings.ToLower(value) != value {
		return false
	}
	labels := strings.Split(value, ".")
	if len(labels) < 3 || labels[len(labels)-2] != "ts" || labels[len(labels)-1] != "net" {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

func loadAttachmentConfig(production bool) (storage, directory string, quota uint64, endpoint, bucket, region, addressing, accessKeyFile, secretKeyFile string, _ error) {
	storage = os.Getenv("PLAINPOST_NODE_ATTACHMENT_STORAGE")
	directory = os.Getenv("PLAINPOST_NODE_ATTACHMENT_DIR")
	var err error
	quota, err = parseAttachmentQuota(os.Getenv("PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES"))
	if err != nil {
		return "", "", 0, "", "", "", "", "", "", fmt.Errorf("PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES: %w", err)
	}
	endpoint, bucket = os.Getenv("PLAINPOST_NODE_S3_ENDPOINT"), os.Getenv("PLAINPOST_NODE_S3_BUCKET")
	region, addressing = os.Getenv("PLAINPOST_NODE_S3_REGION"), os.Getenv("PLAINPOST_NODE_S3_ADDRESSING")
	accessKeyFile, secretKeyFile = os.Getenv("PLAINPOST_NODE_S3_ACCESS_KEY_FILE"), os.Getenv("PLAINPOST_NODE_S3_SECRET_KEY_FILE")
	switch storage {
	case "filesystem":
		if strings.TrimSpace(directory) == "" {
			return "", "", 0, "", "", "", "", "", "", fmt.Errorf("PLAINPOST_NODE_ATTACHMENT_DIR is required for filesystem storage")
		}
		if endpoint != "" || bucket != "" || region != "" || addressing != "" || accessKeyFile != "" || secretKeyFile != "" {
			return "", "", 0, "", "", "", "", "", "", fmt.Errorf("filesystem and S3 attachment configuration are mutually exclusive")
		}
	case "s3":
		if directory != "" {
			return "", "", 0, "", "", "", "", "", "", fmt.Errorf("filesystem and S3 attachment configuration are mutually exclusive")
		}
		validatedEndpoint, err := validateS3Endpoint(endpoint, production)
		if err != nil || bucket == "" {
			return "", "", 0, "", "", "", "", "", "", fmt.Errorf("S3 endpoint and bucket are required")
		}
		endpoint = validatedEndpoint
		if !validS3Region(region) {
			return "", "", 0, "", "", "", "", "", "", fmt.Errorf("PLAINPOST_NODE_S3_REGION must be a canonical region")
		}
		if addressing != "path" && addressing != "virtual" {
			return "", "", 0, "", "", "", "", "", "", fmt.Errorf("PLAINPOST_NODE_S3_ADDRESSING must be path or virtual")
		}
		for name, path := range map[string]string{"PLAINPOST_NODE_S3_ACCESS_KEY_FILE": accessKeyFile, "PLAINPOST_NODE_S3_SECRET_KEY_FILE": secretKeyFile} {
			if err := validateMountedSecretFile(path); err != nil {
				return "", "", 0, "", "", "", "", "", "", fmt.Errorf("%s: %w", name, err)
			}
		}
	default:
		return "", "", 0, "", "", "", "", "", "", fmt.Errorf("PLAINPOST_NODE_ATTACHMENT_STORAGE must be filesystem or s3")
	}
	return storage, directory, quota, endpoint, bucket, region, addressing, accessKeyFile, secretKeyFile, nil
}

func parseAttachmentQuota(value string) (uint64, error) {
	if value == "" || strings.HasPrefix(value, "0") {
		return 0, fmt.Errorf("must be a canonical base-10 byte count")
	}
	quota, err := strconv.ParseUint(value, 10, 64)
	if err != nil || quota < 100<<20 || quota > math.MaxInt64 {
		return 0, fmt.Errorf("must be between 104857600 and 9223372036854775807")
	}
	return quota, nil
}

func validateS3Endpoint(value string, production bool) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed == nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("invalid S3 endpoint")
	}
	switch parsed.Scheme {
	case "https":
		return parsed.String(), nil
	case "http":
		if production || !s3LoopbackHost(parsed.Hostname()) {
			return "", fmt.Errorf("plaintext S3 endpoint is restricted to loopback development MinIO")
		}
		return parsed.String(), nil
	default:
		return "", fmt.Errorf("invalid S3 endpoint scheme")
	}
}

func s3LoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	address, err := netip.ParseAddr(host)
	return err == nil && address.IsLoopback()
}

func validS3Region(value string) bool {
	if len(value) < 3 || len(value) > 64 || value[0] == '-' || value[len(value)-1] == '-' {
		return false
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '-' {
			return false
		}
	}
	return true
}

// validateCentralURL accepts a Central origin in canonical form only: https,
// a lowercase host, an optional port other than 443, and nothing else (no
// trailing slash, path, query, fragment or userinfo). Which origin is the
// deployment's choice. The Node reports it in its link challenge and the apps
// refuse a link whose origin differs from the one they are built with, so a
// Node and its apps must be configured with the same Central.
func validateCentralURL(value string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Opaque != "" || parsed.User != nil || parsed.Hostname() == "" || parsed.Host != strings.ToLower(parsed.Host) || parsed.Port() == "443" || value != "https://"+parsed.Host {
		return "", fmt.Errorf("PLAINPOST_NODE_CENTRAL_API_URL must be a canonical https origin (lowercase host, no trailing slash, path, query, fragment, userinfo or :443)")
	}
	return value, nil
}

func loadTenantAdminConfig(tenancy tenant.Mode, others ...string) (TenantAdminConfig, error) {
	address, files, err := loadMutualTLSListener(tenancy, "PLAINPOST_NODE_TENANT_ADMIN_ADDR", "PLAINPOST_NODE_TENANT_ADMIN_TLS_", "PLAINPOST_NODE_TENANT_ADMIN_ADDR must differ from the client, admin, and metrics listeners", others)
	if err != nil {
		return TenantAdminConfig{}, err
	}
	crlFile := os.Getenv("PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CRL_FILE")
	if address == "" {
		if crlFile != "" {
			return TenantAdminConfig{}, fmt.Errorf("PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CRL_FILE requires PLAINPOST_NODE_TENANT_ADMIN_ADDR")
		}
		return TenantAdminConfig{}, nil
	}
	if crlFile != "" && !filepath.IsAbs(crlFile) {
		return TenantAdminConfig{}, fmt.Errorf("PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CRL_FILE must be an absolute path")
	}
	return TenantAdminConfig{Address: address, CertFile: files[0], KeyFile: files[1], ClientCAFile: files[2], ClientCRLFile: crlFile}, nil
}

// loadCellListenerConfig reads PLAINPOST_NODE_CELL_ADDR and its three
// PLAINPOST_NODE_CELL_TLS_* files: all four or none, multi only, on an
// address no other listener uses (an unset tenant admin address is skipped).
func loadCellListenerConfig(tenancy tenant.Mode, others ...string) (CellListenerConfig, error) {
	address, files, err := loadMutualTLSListener(tenancy, "PLAINPOST_NODE_CELL_ADDR", "PLAINPOST_NODE_CELL_TLS_", "PLAINPOST_NODE_CELL_ADDR must differ from the client, admin, metrics, and tenant admin listeners", others)
	if err != nil || address == "" {
		return CellListenerConfig{}, err
	}
	return CellListenerConfig{Address: address, CertFile: files[0], KeyFile: files[1], ClientCAFile: files[2]}, nil
}

// loadMutualTLSListener reads a multi-only mutual-TLS listener: the address
// variable addressName and the files prefix+CERT_FILE, KEY_FILE and
// CLIENT_CA_FILE, all set or none. An empty address means the listener is
// off; it must differ from every non-empty address in others.
func loadMutualTLSListener(tenancy tenant.Mode, addressName, prefix, distinctMessage string, others []string) (string, [3]string, error) {
	var values [3]string
	names := [3]string{prefix + "CERT_FILE", prefix + "KEY_FILE", prefix + "CLIENT_CA_FILE"}
	for index, name := range names {
		values[index] = os.Getenv(name)
	}
	raw := os.Getenv(addressName)
	if raw == "" {
		for index, name := range names {
			if values[index] != "" {
				return "", values, fmt.Errorf("%s requires %s", name, addressName)
			}
		}
		return "", values, nil
	}
	if tenancy != tenant.Multi {
		return "", values, fmt.Errorf("%s requires PLAINPOST_NODE_TENANCY=multi", addressName)
	}
	address, err := validateAddress(addressName, raw, false)
	if err != nil {
		return "", values, err
	}
	for _, other := range others {
		if other != "" && other == address {
			return "", values, fmt.Errorf("%s", distinctMessage)
		}
	}
	for index, name := range names {
		if values[index] == "" {
			return "", values, fmt.Errorf("%s is required when %s is set", name, addressName)
		}
		if err := validateMountedSecretFile(values[index]); err != nil {
			return "", values, fmt.Errorf("%s: %w", name, err)
		}
	}
	return address, values, nil
}

// parseGmailOAuth reads PLAINPOST_NODE_GMAIL_OAUTH: unset or "off" is off,
// and "on" is refused in every mode (see Config.GmailOAuth).
func parseGmailOAuth(tenancy tenant.Mode, value string) (bool, error) {
	switch value {
	case "", "off":
		return false, nil
	case "on":
		if tenancy == tenant.Multi {
			return false, fmt.Errorf("PLAINPOST_NODE_TENANCY=multi requires PLAINPOST_NODE_GMAIL_OAUTH=off: hosted Gmail mail signs in with an app password")
		}
		return false, fmt.Errorf("PLAINPOST_NODE_GMAIL_OAUTH=on is no longer supported: Gmail mail signs in with an app password; unset it or set off")
	default:
		return false, fmt.Errorf("PLAINPOST_NODE_GMAIL_OAUTH must be off or unset")
	}
}

func parseSearchBodyIndexDefault(value string) (bool, error) {
	switch value {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT must be on or off")
	}
}

const (
	defaultScheduledSendsPerDay = 500
	maxScheduledSendsPerDay     = 100000
	defaultRecipientsPerMessage = 100
	// defaultMailboxesPerTenant is index Q7's recommendation, for the load
	// test to re-examine; 200 is the mail-accounts listing bound.
	defaultMailboxesPerTenant = 10
	maxMailboxesPerTenant     = 200
	// Provider operations: permissive, so only a client hammering its
	// providers meets them (P3-7 Decision 3); the load test tunes them.
	defaultProviderOpsPerMinute = 120
	maxProviderOpsPerMinute     = 60000
	defaultProviderOpsBurst     = 60
	maxProviderOpsBurst         = 10000
	defaultProviderOpsWaitMS    = 2000
	maxProviderOpsWaitMS        = 30000
)

// parseSendingLimits reads PLAINPOST_NODE_SENDING_LIMITS (off by default) and
// its numbers, which are valid only while the limits are on.
func parseSendingLimits() (SendingLimits, error) {
	switch mode := os.Getenv("PLAINPOST_NODE_SENDING_LIMITS"); mode {
	case "", "off":
		for _, name := range []string{"PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY", "PLAINPOST_NODE_RECIPIENTS_PER_MESSAGE", "PLAINPOST_NODE_MAILBOXES_PER_TENANT",
			"PLAINPOST_NODE_PROVIDER_OPS_PER_MINUTE", "PLAINPOST_NODE_PROVIDER_OPS_BURST", "PLAINPOST_NODE_PROVIDER_OPS_WAIT_MS"} {
			if os.Getenv(name) != "" {
				return SendingLimits{}, fmt.Errorf("%s requires PLAINPOST_NODE_SENDING_LIMITS=on", name)
			}
		}
		return SendingLimits{}, nil
	case "on":
		perDay, err := parseLimitNumber("PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY", defaultScheduledSendsPerDay, maxScheduledSendsPerDay)
		if err != nil {
			return SendingLimits{}, err
		}
		recipients, err := parseLimitNumber("PLAINPOST_NODE_RECIPIENTS_PER_MESSAGE", defaultRecipientsPerMessage, mail.MaxListEntries)
		if err != nil {
			return SendingLimits{}, err
		}
		mailboxes, err := parseLimitNumber("PLAINPOST_NODE_MAILBOXES_PER_TENANT", defaultMailboxesPerTenant, maxMailboxesPerTenant)
		if err != nil {
			return SendingLimits{}, err
		}
		perMinute, err := parseLimitNumber("PLAINPOST_NODE_PROVIDER_OPS_PER_MINUTE", defaultProviderOpsPerMinute, maxProviderOpsPerMinute)
		if err != nil {
			return SendingLimits{}, err
		}
		burst, err := parseLimitNumber("PLAINPOST_NODE_PROVIDER_OPS_BURST", defaultProviderOpsBurst, maxProviderOpsBurst)
		if err != nil {
			return SendingLimits{}, err
		}
		waitMS, err := parseLimitNumber("PLAINPOST_NODE_PROVIDER_OPS_WAIT_MS", defaultProviderOpsWaitMS, maxProviderOpsWaitMS)
		if err != nil {
			return SendingLimits{}, err
		}
		return SendingLimits{ScheduledSendsPerDay: perDay, RecipientsPerMessage: recipients, MailboxesPerTenant: mailboxes,
			ProviderOpsPerMinute: perMinute, ProviderOpsBurst: burst, ProviderOpsWait: time.Duration(waitMS) * time.Millisecond}, nil
	default:
		return SendingLimits{}, fmt.Errorf("PLAINPOST_NODE_SENDING_LIMITS must be on or off")
	}
}

func parseLimitNumber(name string, fallback, max int) (int, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > max {
		return 0, fmt.Errorf("%s must be an integer from 1 to %d", name, max)
	}
	return n, nil
}

// DefaultTenantImportMaxBytes bounds a tenant import when
// PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES is unset: 256 GiB, room for any
// tenant a cell holds, while a wrong file cannot fill the cell's disk.
const DefaultTenantImportMaxBytes int64 = 256 << 30

func parseTenantImportMaxBytes(tenancy tenant.Mode, value string) (int64, error) {
	if value == "" {
		return DefaultTenantImportMaxBytes, nil
	}
	if tenancy != tenant.Multi {
		return 0, fmt.Errorf("PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES requires PLAINPOST_NODE_TENANCY=multi")
	}
	limit, err := strconv.ParseInt(value, 10, 64)
	if err != nil || limit < 1<<20 {
		return 0, fmt.Errorf("PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES must be a whole number of bytes, at least 1048576")
	}
	return limit, nil
}

func parseTenantKeyDestroyer(tenancy tenant.Mode, value string) (string, error) {
	switch value {
	case "", TenantKeyDestroyerNode:
		return TenantKeyDestroyerNode, nil
	case TenantKeyDestroyerExternal:
		if tenancy != tenant.Multi {
			return "", fmt.Errorf("PLAINPOST_NODE_TENANT_KEY_DESTROYER=external requires PLAINPOST_NODE_TENANCY=multi")
		}
		return value, nil
	default:
		return "", fmt.Errorf("PLAINPOST_NODE_TENANT_KEY_DESTROYER must be node or external")
	}
}

const maxTrustedEdgeCIDRs = 32

// parseTrustedEdgeCIDRs reads PLAINPOST_NODE_TRUSTED_EDGE_CIDRS: empty (off)
// or at most 32 comma-separated CIDRs. It mirrors Central's parseProxyCIDRs;
// the hardening below (broad prefixes, 4in6 prefixes) was applied here first.
// A broad prefix would let any client set Plainpost-Edge-Client and escape
// the per-source limits, so it is refused: IPv4 shorter than /8, IPv6 shorter
// than /16. An IPv4-mapped IPv6 prefix would silently match nothing (peers
// are unmapped), so it is refused too.
func parseTrustedEdgeCIDRs(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > maxTrustedEdgeCIDRs {
		return nil, fmt.Errorf("PLAINPOST_NODE_TRUSTED_EDGE_CIDRS has too many entries")
	}
	prefixes := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(part))
		if err != nil {
			return nil, fmt.Errorf("PLAINPOST_NODE_TRUSTED_EDGE_CIDRS contains an invalid prefix")
		}
		switch {
		case prefix.Addr().Is4In6():
			return nil, fmt.Errorf("PLAINPOST_NODE_TRUSTED_EDGE_CIDRS must not contain an IPv4-mapped IPv6 prefix; use the IPv4 form")
		case prefix.Addr().Is4() && prefix.Bits() < 8, prefix.Addr().Is6() && prefix.Bits() < 16:
			return nil, fmt.Errorf("PLAINPOST_NODE_TRUSTED_EDGE_CIDRS contains a prefix too broad to trust (IPv4 shorter than /8 or IPv6 shorter than /16)")
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, nil
}
