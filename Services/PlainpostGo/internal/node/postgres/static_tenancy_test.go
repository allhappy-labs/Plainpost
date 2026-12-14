package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5/pgxpool"
)

// rawAdminFunctions may use Repository.raw, each for a reason: building the
// repository, the single-mode tenant lookup, the migration ledger, the runtime
// lock, Close and the production authority check. Keyed by file base name,
// then function name.
var rawAdminFunctions = map[string]map[string]string{
	"repository.go": {
		"newRepository":               "builds the Repository around its raw pool",
		"installationTenant":          "single-mode resolver: looks the installation tenant up before any tenant is known",
		"tenancyMigrated":             "single-mode resolver: reads the migration ledger",
		"validateProductionAuthority": "reads the database and role identity, no tenant rows",
		"Close":                       "closes the pool",
		"AcquireRuntimeLock":          "installation-wide session lock on a dedicated connection",
	},
	"migration_ledger.go": {
		"migrateNodeSet": "migration connection and session lock; migrations stamp tenants themselves",
		"Ready":          "validates the migration ledger and pings",
	},
}

// rawHandOffs are the same-package helpers Repository.raw may be passed to.
// Any other hand-off (another package's constructor, an assignment, a return)
// would carry the raw pool out of the allowlist: *pgxpool.Pool satisfies
// tenantdb.DB structurally, so only this check catches it.
var rawHandOffs = map[string]bool{"validateNodeMigrations": true, "ensureInstallationTenant": true}

// rawDirectoryFiles may use Repository.raw only for tenant-less directory and
// claim queries. An empty function list allows every function in the file.
var rawDirectoryFiles = map[string][]string{
	"tenancy.go":                  nil,
	"tenant_runtime_leases.go":    nil,
	"tenant_erasures.go":          nil,
	"tenant_erase_schedules.go":   nil,
	"tenant_limits.go":            nil,
	"tenant_move.go":              nil,
	"scheduled_jobs.go":           {"DueJobTenants"},
	"due_work.go":                 {"DueWorkTenants"},
	"operational_metrics.go":      {"CellOperationalCounts"},
	"tenant_directory_notices.go": {"followNoticesOnce", "FollowTenantDirectory"},
	"secret_notices.go":           {"FollowSecretNotices"},
}

var nodeTablePattern = regexp.MustCompile(`\bnode_[a-z0-9_]+`)

var rawDirectoryTables = map[string]bool{"node_tenants": true, "node_tenant_runtime_leases": true, "node_tenant_runtime_holders": true, "node_tenant_erasures": true, "node_tenant_erase_schedules": true}

type parsedGoFile struct {
	path string
	file *ast.File
	fset *token.FileSet
}

func parseNonTestGoFiles(t *testing.T, root string) []parsedGoFile {
	t.Helper()
	var result []parsedGoFile
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		result = append(result, parsedGoFile{path: path, file: file, fset: fset})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func stringLiterals(node ast.Node) []string {
	var result []string
	ast.Inspect(node, func(n ast.Node) bool {
		if literal, ok := n.(*ast.BasicLit); ok && literal.Kind == token.STRING {
			if value, err := strconv.Unquote(literal.Value); err == nil {
				result = append(result, value)
			}
		}
		return true
	})
	return result
}

// rawPoolUse is one mention of Repository.raw: a selector or the field key of
// the Repository literal.
type rawPoolUse struct {
	node   ast.Node
	parent ast.Node
}

func rawPoolUses(declaration ast.Decl) []rawPoolUse {
	var uses []rawPoolUse
	var stack []ast.Node
	ast.Inspect(declaration, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		var parent ast.Node
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		switch value := n.(type) {
		case *ast.SelectorExpr:
			if value.Sel.Name == "raw" {
				uses = append(uses, rawPoolUse{node: value, parent: parent})
			}
		case *ast.KeyValueExpr:
			if key, ok := value.Key.(*ast.Ident); ok && key.Name == "raw" {
				uses = append(uses, rawPoolUse{node: value, parent: parent})
			}
		}
		stack = append(stack, n)
		return true
	})
	return uses
}

// rawHandOff reports how a Repository.raw selector leaves its expression, or
// "" when it stays put: a method call on the pool, a nil check, or an
// argument to a same-package rawHandOffs helper.
func rawHandOff(use rawPoolUse) string {
	selector, ok := use.node.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	switch parent := use.parent.(type) {
	case *ast.SelectorExpr:
		if parent.X == selector {
			return ""
		}
	case *ast.BinaryExpr:
		other := parent.X
		if other == selector {
			other = parent.Y
		}
		if ident, ok := other.(*ast.Ident); ok && ident.Name == "nil" {
			return ""
		}
	case *ast.CallExpr:
		if ident, ok := parent.Fun.(*ast.Ident); ok && rawHandOffs[ident.Name] {
			return ""
		}
		var callee bytes.Buffer
		_ = printer.Fprint(&callee, token.NewFileSet(), parent.Fun)
		return "passed to " + callee.String()
	}
	return fmt.Sprintf("used as %T", use.parent)
}

// TestRawPoolConfinedToAdminFiles keeps every statement that reads or writes
// tenant data on the tenant-setting pool. The raw pool skips the setting, so
// it is confined to named admin functions and to tenant-less directory
// queries, and it never leaves them.
func TestRawPoolConfinedToAdminFiles(t *testing.T) {
	found := map[string]int{}
	for _, parsed := range parseNonTestGoFiles(t, ".") {
		name := filepath.Base(parsed.path)
		if filepath.Dir(parsed.path) != "." {
			continue
		}
		for _, declaration := range parsed.file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			uses := rawPoolUses(declaration)
			if len(uses) == 0 {
				continue
			}
			functionName := "<package>"
			if ok {
				functionName = function.Name.Name
			}
			found[name] += len(uses)
			found[name+":"+functionName] += len(uses)
			for _, use := range uses {
				if handOff := rawHandOff(use); handOff != "" {
					t.Errorf("raw pool in %s:%s is %s; only method calls, nil checks and %v may take Repository.raw", name, functionName, handOff, sortedKeys(rawHandOffs))
				}
			}
			if functions, admin := rawAdminFunctions[name]; admin {
				if _, allowed := functions[functionName]; !allowed {
					t.Errorf("raw pool in %s:%s: only %v may use Repository.raw in %s", name, functionName, sortedStringKeys(functions), name)
				}
				continue
			}
			allowed, listed := rawDirectoryFiles[name]
			permitted := listed && (len(allowed) == 0 || contains(allowed, functionName))
			if !permitted {
				t.Errorf("raw pool in %s:%s: only the admin functions %v and the directory files %v may use Repository.raw", name, functionName, rawAdminFunctions, rawDirectoryFiles)
				continue
			}
			for _, literal := range stringLiterals(declaration) {
				grant := functionName == "GrantRuntimeRole" && (strings.Contains(strings.ToUpper(literal), "GRANT") || strings.Contains(strings.ToUpper(literal), "REVOKE"))
				for _, table := range nodeTablePattern.FindAllString(literal, -1) {
					if !rawDirectoryTables[table] && !grant {
						t.Errorf("raw pool in %s:%s may only touch directory tables or SECURITY DEFINER functions (found %s)", name, functionName, table)
					}
				}
			}
		}
	}
	for name, functions := range rawAdminFunctions {
		for function := range functions {
			if found[name+":"+function] == 0 {
				t.Errorf("no Repository.raw use found in %s:%s; the allowlist entry is vacuous", name, function)
			}
		}
	}
	for name, functions := range rawDirectoryFiles {
		if _, err := os.Stat(name); err != nil {
			continue
		}
		if len(functions) > 0 && !fileDeclaresFunction(t, name, functions) {
			continue
		}
		if found[name] == 0 {
			t.Errorf("no Repository.raw use found in %s; the allowlist entry is vacuous", name)
		}
	}
}

// rawConnectionFiles may name pgxpool, or open a connection with pgx.Connect*
// or pgconn.Connect*, each for a reason. Everywhere else Node code takes
// tenantdb.DB. Paths are relative to Services/PlainpostGo.
var rawConnectionFiles = map[string]string{
	"internal/node/postgres/repository.go":       "opens the pools and holds the runtime lock connection",
	"internal/node/postgres/migration_ledger.go": "runs migrations on one pooled connection",
	"internal/node/postgres/reachability.go":     "one-shot reachability probe before any pool opens",
	"internal/node/tenantdb/db.go":               "the tenant-setting pool wrapper",
	"internal/node/tenantdb/tx.go":               "the tenant-setting pool wrapper's lazy transaction",
	"internal/node/backup/postgres.go":           "the dump preflight connects with pg_dump's settings on purpose",
	"internal/node/backup/postgres_restore.go":   "restores and resets the whole database (single mode)",
}

const moduleRoot = "../../.."

// parseNodeAndCommandFiles parses the non-test files under internal/node,
// cmd/plainpost-sync-node and core (the mail core the Node runs, which keys its
// per-tenant state by the context's account scope). Each path is relative to
// Services/PlainpostGo.
func parseNodeAndCommandFiles(t *testing.T) []parsedGoFile {
	t.Helper()
	module, err := filepath.Abs(moduleRoot)
	if err != nil {
		t.Fatal(err)
	}
	var result []parsedGoFile
	for _, root := range []string{filepath.Join(module, "internal", "node"), filepath.Join(module, "cmd", "plainpost-sync-node"), filepath.Join(module, "core")} {
		files := parseNonTestGoFiles(t, root)
		if len(files) == 0 {
			t.Fatalf("no Go files under %s", root)
		}
		for _, parsed := range files {
			relative, err := filepath.Rel(module, parsed.path)
			if err != nil {
				t.Fatal(err)
			}
			parsed.path = filepath.ToSlash(relative)
			result = append(result, parsed)
		}
	}
	return result
}

// importNames maps each import's local name in file to its path.
func importNames(file *ast.File) map[string]string {
	result := map[string]string{}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := filepath.Base(path)
		switch path {
		case "github.com/jackc/pgx/v5":
			name = "pgx"
		}
		if spec.Name != nil {
			name = spec.Name.Name
		}
		result[name] = path
	}
	return result
}

// TestRawPgxConnectionsConfined keeps raw pgx pools and connections in the
// files that must hold one: no other Node or command code can skip the tenant
// setting by opening its own.
func TestRawPgxConnectionsConfined(t *testing.T) {
	found := map[string]int{}
	for _, parsed := range parseNodeAndCommandFiles(t) {
		imports := importNames(parsed.file)
		for name, path := range imports {
			if (name == "." || name == "_") && (path == "github.com/jackc/pgx/v5/pgxpool" || path == "github.com/jackc/pgx/v5" || path == "github.com/jackc/pgx/v5/pgconn") {
				t.Errorf("%s: %s import of %s hides its selectors from this check", parsed.path, name, path)
			}
		}
		ast.Inspect(parsed.file, func(n ast.Node) bool {
			selector, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := selector.X.(*ast.Ident)
			if !ok {
				return true
			}
			raw := false
			switch imports[pkg.Name] {
			case "github.com/jackc/pgx/v5/pgxpool":
				raw = true
			case "github.com/jackc/pgx/v5", "github.com/jackc/pgx/v5/pgconn":
				raw = strings.HasPrefix(selector.Sel.Name, "Connect")
			}
			if !raw {
				return true
			}
			found[parsed.path]++
			if _, allowed := rawConnectionFiles[parsed.path]; !allowed {
				t.Errorf("%s mentions %s.%s; take tenantdb.DB instead (allowed only in %v)", parsed.path, pkg.Name, selector.Sel.Name, sortedStringKeys(rawConnectionFiles))
			}
			return true
		})
	}
	for path := range rawConnectionFiles {
		if found[path] == 0 {
			t.Errorf("no raw pgx pool or connection found in %s; the allowlist entry is vacuous", path)
		}
	}
}

func fileDeclaresFunction(t *testing.T, path string, functions []string) bool {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range file.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok && contains(functions, function.Name.Name) {
			return true
		}
	}
	return false
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func sortedKeys(values map[string]bool) []string {
	result := make([]string, 0, len(values))
	for key := range values {
		result = append(result, key)
	}
	sort.Strings(result)
	return result
}

var advisoryLockPattern = regexp.MustCompile(`advisory_(xact_)?lock`)

// sessionAdvisoryLocks are the installation-wide session locks, keyed by
// path:function. Each serializes the whole database, never one tenant.
var sessionAdvisoryLocks = map[string]string{
	"internal/node/postgres/repository.go:AcquireRuntimeLock":            "runtime lock: one Node process per database",
	"internal/node/postgres/migration_ledger.go:migrateNodeSet":          "migration lock: one migrator per database",
	"internal/node/backup/postgres_restore.go:fixedDatabaseResetQueries": "backup reset lock, taken by the reset session",
	"internal/node/backup/postgres_restore.go:VerifyFixedDatabase":       "backup reset lock, taken by the verification session",
}

// TestAdvisoryLocksAreTenantScoped keeps two tenants with the same account
// (or the installation-wide secret lock) from serializing on one key. Every
// advisory lock, try or not, transaction or session, is keyed by the tenant,
// except the installation-wide session locks.
func TestAdvisoryLocksAreTenantScoped(t *testing.T) {
	sites := 0
	found := map[string]int{}
	for _, parsed := range parseNodeAndCommandFiles(t) {
		for _, declaration := range parsed.file.Decls {
			functionName := "<package>"
			if function, ok := declaration.(*ast.FuncDecl); ok {
				functionName = function.Name.Name
			}
			key := parsed.path + ":" + functionName
			for _, literal := range stringLiterals(declaration) {
				if !advisoryLockPattern.MatchString(literal) {
					continue
				}
				if _, session := sessionAdvisoryLocks[key]; session {
					found[key]++
					if strings.Contains(literal, "xact") {
						t.Errorf("%s: %q is a transaction lock in a session-lock allowlist entry", key, literal)
					}
					continue
				}
				sites++
				if !strings.Contains(literal, "current_setting('plainpost.tenant_id', true)") {
					t.Errorf("%s: advisory lock %q is not keyed by the tenant", key, literal)
				}
			}
		}
	}
	if sites < 8 {
		t.Fatalf("found %d tenant-keyed advisory lock sites, want at least 8", sites)
	}
	for key := range sessionAdvisoryLocks {
		if found[key] == 0 {
			t.Errorf("no session advisory lock found in %s; the allowlist entry is vacuous", key)
		}
	}
}

// allowedBackground names each context.Background() left in non-test files
// under internal/node and cmd/plainpost-sync-node (path:function, methods as
// Type.Method) and why it carries no tenant. Every other detached context is
// context.WithoutCancel(ctx), so it keeps the caller's tenant.
var allowedBackground = map[string]string{
	// Process entry and signal setup.
	"core/engine/device/engine.go:New":                                                      "the device sync engine's lifetime root (an app process's embedded core): the apps have no tenants and no Postgres",
	"core/nodeclient/router/router.go:Router.SetVaultOpen":                                  "the apps' embedded core: the vault opening (a host call with no context of its own) wakes the held Direct changes; the apps have no tenants and no Postgres",
	"core/ffi/ffi.go:Open":                                                                  "app process entry: the embedded core's root context; the apps have no tenants and no Postgres",
	"core/engine/calendar/credentials.go:Engine.SecretsRetired":                             "the device calendar's after-commit password deletion (P7-e1): the apps have no tenants and no Postgres",
	"core/engine/calendar/engine.go:Engine.Close":                                           "the device calendar's close (P7-e1): the apps have no tenants and no Postgres",
	"core/engine/calendar/engine.go:Engine.SettleMail":                                      "the device outbox's outcome hook (P7-e1), called with no request context: the apps have no tenants",
	"core/ffi/calendar_direct.go:core.detachDirect":                                         "the device calendar's detach at reset and close (P7-e1): the apps have no tenants and no Postgres",
	"core/ffi/calendar_node.go:openNodeCalendar":                                            "the Node calendar engine's Changed callback (P7-u1), called with no request context to find a removed account's heir: the apps have no tenants and no Postgres",
	"core/ffi/debug_node_http.go:debugNodeRoundTripper.RoundTrip":                           "a DEBUG core's fixture Node round trip (P6-h1): the apps have no tenants and no Postgres",
	"core/engine/accounts/accounts.go:Engine.Register":                                      "the account registry's write-through (CR-3), from RegisterAccount, a bounded call with no request context: the apps have no tenants and no Postgres",
	"core/engine/wake/group.go:Group.ensureRunningLocked":                                   "a writer core's lifecycle-owned loops (wake.Group): the run outlives every caller and is ended by Stop; the apps have no tenants and no Postgres",
	"cmd/plainpost-sync-node/main.go:main":                                                  "process entry: healthcheck, readyz and operations commands",
	"cmd/plainpost-sync-node/main.go:run":                                                   "process entry: startup bound and signal context",
	"cmd/plainpost-sync-node/main.go:newNodeRuntimeContext":                                 "nil-parent fallback for the process runtime context",
	"cmd/plainpost-sync-node/activation_lifecycle.go:activationCoordinator.EnsurePublished": "nil wait context: waits on a channel, no database",
	"cmd/plainpost-sync-node/tenant_leaser.go:newTenantLease":                               "the tenure's end signal: never carries work, only its Done and AfterFunc callbacks",
	// Shutdown and lock-check bounds.
	"cmd/plainpost-sync-node/main.go:runNodeWithActivationLifecycle":                 "shutdown bound after the process context ended",
	"cmd/plainpost-sync-node/main.go:nodeResources.Close":                            "process shutdown: closes the operations owner",
	"cmd/plainpost-sync-node/node_operations.go:productionNodeOperations.forAccount": "shutdown of an uncommitted saga: wipes memory, no database",
	"internal/node/sync/runtime.go:Runtime.Run":                                      "shutdown bound after the run context ended",
	"internal/node/sync/runtime.go:Runtime.ReconcileWorkers":                         "waits for retired workers to exit, no database",
	"internal/node/sync/runtime.go:confirmProcessLeaseOnFailure":                     "lock-check bound that a canceled run context cannot stop",
	"internal/node/postgres/repository.go:runtimeLockLease.check":                    "lock check on the runtime lock connection (raw pool, installation-wide)",
	// Advisory unlocks on the raw pool.
	"internal/node/postgres/repository.go:runtimeLockLease.Release":        "runtime lock unlock on the raw pool",
	"internal/node/postgres/migration_ledger.go:Repository.migrateNodeSet": "migration lock unlock on the raw pool",
	// File-backed stores and blob backends.
	"internal/node/lifecycle/file_checkpoint.go:FileCheckpointJournal.Load": "file-backed store",
	"internal/node/lifecycle/file_checkpoint.go:FileCheckpointJournal.Save": "file-backed store",
	"cmd/plainpost-sync-node/main.go:openProductionRestoreReferences":       "file-backed restore reference store",
	"internal/node/attachment/filesystem_unix.go:filesystemBlobStore.Close": "filesystem blob store: aborts open stages",
	"internal/node/attachment/s3.go:s3BlobStore.Begin":                      "S3 blob store: aborts a stage it failed to begin",
	"internal/node/attachment/s3.go:s3BlobStore.Probe":                      "S3 blob store: probe cleanup bound",
	"internal/node/attachment/s3.go:s3BlobStore.commitMultipartAttempt":     "S3 blob store: multipart abort bound",
	"internal/node/attachment/repository.go:Repository.Close":               "waits for open readers to close, no database",
	// iCal expansion.
	"core/calendar/ical/edit.go:editableCopy":                           "iCal expansion, no database",
	"core/calendar/ical/identity.go:recurrenceIdentityKey":              "iCal expansion, no database",
	"core/calendar/ical/identity.go:OccurrenceRecurrenceID":             "iCal expansion, no database",
	"core/calendar/ical/invitations.go:ParseInvitations":                "iCal expansion, no database",
	"core/calendar/ical/invitations.go:materializeInvitationOccurrence": "iCal expansion, no database",
	"core/calendar/ical/invitations.go:reconcileInvitationZones":        "iCal expansion, no database",
	"core/calendar/ical/invitations.go:invitationDetails":               "iCal expansion, no database",
	"core/store/calendarsqlite/published.go:DB.readerVersion":           "the device reader's data_version on its own connection; no Node tenant",
	// IMAP wire cleanup.
	"core/provider/imap/wire/client.go:Client.IdleUntilChange": "IMAP DONE cleanup after the caller canceled",
	// Restore cleanup.
	"internal/node/backup/restore.go:RestoreCoordinator.cleanupContext":       "restore cleanup bound",
	"internal/node/backup/restore_state.go:cleanupStaleRestoreStateTemps":     "restore state temp cleanup, files only",
	"internal/node/backup/postgres.go:verifyDumpTenant":                       "closes the dump preflight connection",
	"cmd/plainpost-sync-node/activated_node_start.go:initializeActivatedNode": "restore readiness cleanup bound",
	"cmd/plainpost-sync-node/main.go:newProductionRestoreReadiness":           "restore readiness cleanup bound",
	"cmd/plainpost-sync-node/main.go:productionRestoreReadiness.Close":        "restore readiness close",
	// Debug logging.
	"internal/node/clientapi/http.go:logHTTPAttachmentStream": "debug logging",
}

// declarationName is a function's name, as Type.Method for a method.
func declarationName(declaration ast.Decl) string {
	function, ok := declaration.(*ast.FuncDecl)
	if !ok {
		return "<package>"
	}
	if function.Recv == nil || len(function.Recv.List) == 0 {
		return function.Name.Name
	}
	receiver := function.Recv.List[0].Type
	if star, ok := receiver.(*ast.StarExpr); ok {
		receiver = star.X
	}
	switch generic := receiver.(type) {
	case *ast.IndexExpr:
		receiver = generic.X
	case *ast.IndexListExpr:
		receiver = generic.X
	}
	if ident, ok := receiver.(*ast.Ident); ok {
		return ident.Name + "." + function.Name.Name
	}
	return function.Name.Name
}

// TestDetachedContextsKeepTheTenant keeps database work from starting on a
// context without the caller's tenant: a detached context is
// context.WithoutCancel(ctx), and each remaining context.Background() (or
// context.TODO()) is named in allowedBackground with its reason.
func TestDetachedContextsKeepTheTenant(t *testing.T) {
	found := map[string]int{}
	calls := 0
	for _, parsed := range parseNodeAndCommandFiles(t) {
		contextName := ""
		for name, path := range importNames(parsed.file) {
			if path == "context" {
				contextName = name
			}
		}
		if contextName == "" {
			continue
		}
		for _, declaration := range parsed.file.Decls {
			key := parsed.path + ":" + declarationName(declaration)
			ast.Inspect(declaration, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || (selector.Sel.Name != "Background" && selector.Sel.Name != "TODO") {
					return true
				}
				if pkg, ok := selector.X.(*ast.Ident); !ok || pkg.Name != contextName {
					return true
				}
				calls++
				found[key]++
				if _, allowed := allowedBackground[key]; !allowed {
					t.Errorf("%s: context.%s() loses the tenant; detach with context.WithoutCancel(ctx) (or tenant.WithID), or name it in allowedBackground with a reason (%s)", key, selector.Sel.Name, parsed.fset.Position(call.Pos()))
				}
				return true
			})
		}
	}
	for key, reason := range allowedBackground {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("allowedBackground[%s] has no reason", key)
		}
		if found[key] == 0 {
			t.Errorf("allowedBackground[%s] matches no context.Background() call; the entry is stale", key)
		}
	}
	if calls < len(allowedBackground) {
		t.Fatalf("walker found %d context.Background() calls, fewer than the %d allowlist entries", calls, len(allowedBackground))
	}
}

func sortedStringKeys(values map[string]string) []string {
	result := make([]string, 0, len(values))
	for key := range values {
		result = append(result, key)
	}
	sort.Strings(result)
	return result
}

// A multi-mode repository with no tenant in the context fails before it
// acquires a connection: the pool is closed, yet the error is ErrNoTenant.
func TestLiveMultiModeWithoutTenantFailsBeforeQuery(t *testing.T) {
	migrated, schema := liveSchema(t)
	ctx := context.Background()
	if err := migrated.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(os.Getenv("TEST_POSTGRES_URL"))
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	repository, err := OpenTenancy(ctx, parsed.String(), tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	withLiveSealer(repository)
	if repository.Tenancy() != tenant.Multi {
		t.Fatalf("Tenancy() = %q, want multi", repository.Tenancy())
	}
	repository.Close()
	if err := repository.EnsureAccount(ctx, liveAccount); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("EnsureAccount without a tenant = %v, want ErrNoTenant", err)
	}
	if _, err := repository.ClientProjectionHead(ctx, liveAccount); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("ClientProjectionHead without a tenant = %v, want ErrNoTenant", err)
	}
}

// The unstarted-head clock is process-local and keyed by tenant: the same
// account and mailbox under two tenants are two observations.
func TestUnstartedHeadsAreTenantScoped(t *testing.T) {
	var observations unstartedHeadObservations
	account := identity.AccountID{1}
	logical := identity.LogicalMailboxID{1}
	head := mail.OperationJournal{ID: "head", Digest: mail.Digest([]byte("head")), LogicalMailbox: logical, State: mail.OperationPending}
	tenantA, tenantB := tenant.NewID(), tenant.NewID()

	for _, id := range []tenant.ID{tenantA, tenantB} {
		attempt := observations.beginTenant(id)
		attempt.observe(account, head)
		attempt.apply()
	}
	if got := len(observations.heads); got != 2 {
		t.Fatalf("observations = %d, want one per tenant (2)", got)
	}
	reset := observations.beginTenant(tenantA)
	reset.forgetMailbox(account, logical)
	reset.apply()
	if _, found := observations.heads[unstartedHeadKey{tenant: tenantB, account: account, logical: logical}]; !found {
		t.Fatal("forgetting tenant A's mailbox dropped tenant B's observation")
	}
	if _, found := observations.heads[unstartedHeadKey{tenant: tenantA, account: account, logical: logical}]; found {
		t.Fatal("tenant A's observation survived forgetMailbox")
	}
}

// The single-mode resolver reports no tenant until the schema can name the
// installation tenant, then caches it and refuses a different context tenant.
func TestLiveSingleModeResolverFindsInstallationTenant(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if _, ok, err := repository.resolveTenant(ctx); ok || err != nil {
		t.Fatalf("resolveTenant before the tenant schema = %t, %v; want no tenant", ok, err)
	}
	installation := tenant.NewID()
	if _, err := repository.raw.Exec(ctx, "CREATE TABLE node_tenants (tenant_id uuid, installation boolean); INSERT INTO node_tenants VALUES ('"+installation.String()+"', true)"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := repository.resolveTenant(ctx)
	if err != nil || !ok || got != installation {
		t.Fatalf("resolveTenant = %v, %t, %v; want the installation tenant", got, ok, err)
	}
	var setting string
	if err := repository.pool.QueryRow(ctx, "SELECT current_setting('plainpost.tenant_id', true)").Scan(&setting); err != nil || setting != installation.String() {
		t.Fatalf("statement setting = %q, %v; want %s", setting, err, installation)
	}
	if _, err := repository.raw.Exec(ctx, "DROP TABLE node_tenants"); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := repository.resolveTenant(tenant.WithID(ctx, installation)); err != nil || !ok || got != installation {
		t.Fatalf("cached resolveTenant = %v, %t, %v", got, ok, err)
	}
	if _, _, err := repository.resolveTenant(tenant.WithID(ctx, tenant.NewID())); !errors.Is(err, tenant.ErrTenantMismatch) {
		t.Fatalf("resolveTenant(other tenant) = %v, want ErrTenantMismatch", err)
	}
}

var onConflictTargetPattern = regexp.MustCompile(`(?i)ON\s+CONFLICT\s*\(\s*([a-z_]+)`)

// legacyConflictTargets run before tenant_id exists (inside migration 2), so
// they keep their pre-tenant target. Keyed by file base name and function.
var legacyConflictTargets = map[string]string{"migration_ledger.go": "copyLegacyNodeMessageBodies"}

// TestOnConflictTargetsLeadWithTenant keeps every conflict target matching the
// tenant-leading unique indexes of migration 0071.
func TestOnConflictTargetsLeadWithTenant(t *testing.T) {
	targets, legacy := 0, 0
	for _, parsed := range parseNonTestGoFiles(t, "..") {
		name := filepath.Base(parsed.path)
		for _, declaration := range parsed.file.Decls {
			functionName := "<package>"
			if function, ok := declaration.(*ast.FuncDecl); ok {
				functionName = function.Name.Name
			}
			for _, literal := range stringLiterals(declaration) {
				for _, match := range onConflictTargetPattern.FindAllStringSubmatch(literal, -1) {
					if legacyConflictTargets[name] == functionName {
						legacy++
						continue
					}
					targets++
					if match[1] != "tenant_id" {
						t.Errorf("%s:%s: conflict target %q does not lead with tenant_id", parsed.path, functionName, match[0])
					}
				}
			}
		}
	}
	if legacy != 1 {
		t.Errorf("found %d legacy conflict targets, want exactly the migration 2 body copy", legacy)
	}
	if targets+legacy < 48 {
		t.Errorf("walker found %d literal ON CONFLICT targets, want at least 48", targets+legacy)
	}

	// secrets/repository.go builds its target from a variable named conflict.
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "secrets", "repository.go"), nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	built := 0
	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}
		if ident, ok := assign.Lhs[0].(*ast.Ident); !ok || ident.Name != "conflict" {
			return true
		}
		literal, ok := assign.Rhs[0].(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			t.Errorf("secrets/repository.go: conflict is assigned a non-literal")
			return true
		}
		value, err := strconv.Unquote(literal.Value)
		if err != nil {
			t.Fatal(err)
		}
		built++
		if !strings.HasPrefix(value, "(tenant_id,") {
			t.Errorf("secrets/repository.go: built conflict target %q does not start with (tenant_id,", value)
		}
		return true
	})
	if built != 2 {
		t.Errorf("secrets/repository.go: found %d built conflict targets, want 2", built)
	}
}

type cleanupTenancySecretStore struct{}

func (cleanupTenancySecretStore) Put(context.Context, secrets.SecretRef, []byte) error {
	return secrets.ErrNotFound
}
func (cleanupTenancySecretStore) Get(context.Context, secrets.SecretRef) ([]byte, error) {
	return nil, secrets.ErrNotFound
}
func (cleanupTenancySecretStore) Delete(context.Context, secrets.SecretRef) error  { return nil }
func (cleanupTenancySecretStore) Rotate(context.Context, secrets.KeyVersion) error { return nil }

type cleanupTenancyPartSource struct{}

func (cleanupTenancyPartSource) FetchPart(context.Context, identity.LogicalMailboxID, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("the hydration in this test never reaches the provider")
}

// liveMultiModeServing migrates a fresh schema through a multi-mode
// repository as the (RLS-bypassing) owner, inserts tenants A and B into
// node_tenants directly as the owner (not through CreateTenant), and opens a
// multi-mode repository as a role that cannot bypass row-level security.
func liveMultiModeServing(t *testing.T) (*Repository, tenant.ID, tenant.ID) {
	t.Helper()
	owner, schema := liveSchema(t)
	ctx := context.Background()
	var superuser bool
	if err := owner.raw.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil {
		t.Fatal(err)
	}
	if !superuser {
		t.Skip("the multi-mode fixture needs a superuser TEST_POSTGRES_URL to create its serving role")
	}
	parsed, err := url.Parse(os.Getenv("TEST_POSTGRES_URL"))
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	migrator, err := OpenTenancy(ctx, parsed.String(), tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(migrator.Close)
	if err := migrator.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	tenantA, tenantB := tenant.NewID(), tenant.NewID()
	for index, id := range []tenant.ID{tenantA, tenantB} {
		if _, err := owner.raw.Exec(ctx, "INSERT INTO node_tenants (tenant_id, origin) VALUES ($1, $2)", id.String(), fmt.Sprintf("https://tenant-%d.example.test", index)); err != nil {
			t.Fatal(err)
		}
	}
	var owners int
	if err := owner.raw.QueryRow(ctx, "SELECT count(*) FROM node_tenants WHERE NOT installation").Scan(&owners); err != nil || owners != 2 {
		t.Fatalf("node_tenants = %d, %v; want tenants A and B", owners, err)
	}
	role := fmt.Sprintf("node_t9_serving_%d", time.Now().UnixNano())
	if _, err := owner.raw.Exec(ctx, "CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = owner.raw.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = owner.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	if err := migrator.GrantRuntimeRole(ctx, role); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_POSTGRES_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["role"] = role
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	serving := withLiveSealer(newRepository(pool, tenant.Multi))
	var bypass bool
	if err := serving.raw.QueryRow(ctx, "SELECT rolbypassrls OR rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&bypass); err != nil || bypass {
		t.Fatalf("serving role bypass=%t err=%v; want a role under RLS", bypass, err)
	}
	return serving, tenantA, tenantB
}

// Detached ledger cleanup keeps the tenant it was started from. Tenant A's
// attachment repository is built from a context that is then canceled; a
// hydration that cannot proceed releases its claim on the ledger's detached
// base. The release reaches A's rows (binding back to remote, reservation
// returned) and no others: tenant B holds the same account, message and
// part, and its rows stay untouched.
func TestLiveMultiModeCleanupKeepsTenant(t *testing.T) {
	serving, tenantA, tenantB := liveMultiModeServing(t)
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	for _, id := range []tenant.ID{tenantA, tenantB} {
		ctx := tenant.WithID(context.Background(), id)
		if err := serving.EnsureAccount(ctx, liveAccount); err != nil {
			t.Fatal(err)
		}
		if err := serving.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
			t.Fatal(err)
		}
		delta := testDelta(logical, 1, "cleanup-message", "cleanup-thread", "cleanup-raw", "cleanup", 0)
		delta.BaselineComplete = true
		delta.Messages[0].Attachments[0].PartID = "1.2"
		if _, err := serving.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
			t.Fatal(err)
		}
	}
	root := attachmenttest.Root(t)
	blobs, err := attachment.NewFilesystemBlobStore(root, attachment.InstallationNamespace)
	if err != nil {
		t.Fatal(err)
	}
	constructed, cancelConstructed := context.WithCancel(tenant.WithID(context.Background(), tenantA))
	attachments, err := serving.NewAttachmentRepository(constructed, cleanupTenancySecretStore{}, cleanupTenancyPartSource{}, blobs, 100<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = attachments.Close() })
	cancelConstructed()

	ref, err := attachment.NewAttachmentRef(liveAccount, logical, "cleanup-message", "1.2")
	if err != nil {
		t.Fatal(err)
	}
	// rows renders a tenant's binding and quota rows, every column that a
	// claim or a release changes.
	rows := func(id tenant.ID) string {
		t.Helper()
		var bindings, quota string
		ctx := tenant.WithID(context.Background(), id)
		if err := serving.pool.QueryRow(ctx, `SELECT coalesce(string_agg(concat_ws('/', state, claim_token IS NULL, reserved_bytes, lease_expires_at, updated_at), ','), '')
			FROM node_attachment_bindings WHERE account_id = $1`, liveAccount.String()).Scan(&bindings); err != nil {
			t.Fatal(err)
		}
		if err := serving.pool.QueryRow(ctx, `SELECT coalesce(string_agg(concat_ws('/', reserved_bytes, used_bytes, updated_at), ','), '')
			FROM node_attachment_quota WHERE account_id = $1`, liveAccount.String()).Scan(&quota); err != nil {
			t.Fatal(err)
		}
		return "bindings[" + bindings + "] quota[" + quota + "]"
	}
	beforeB := rows(tenantB)
	if !strings.HasPrefix(beforeB, "bindings[remote/t/0/") || strings.Contains(beforeB, ",") {
		t.Fatalf("tenant B before the hydration = %s; want one remote binding", beforeB)
	}

	// No maintenance has installed key material, so the claimed hydration
	// stops at once and its cleanup releases the claim.
	if _, err := attachments.Hydrate(tenant.WithID(context.Background(), tenantA), ref); err == nil {
		t.Fatal("Hydrate without key material succeeded")
	}

	ctxA := tenant.WithID(context.Background(), tenantA)
	var state string
	var released bool
	var reservedBinding, reservedQuota int64
	if err := serving.pool.QueryRow(ctxA, `SELECT binding.state, binding.claim_token IS NULL AND binding.lease_expires_at IS NULL, binding.reserved_bytes, quota.reserved_bytes
		FROM node_attachment_bindings AS binding JOIN node_attachment_quota AS quota USING (tenant_id, account_id)
		WHERE binding.account_id = $1`, liveAccount.String()).Scan(&state, &released, &reservedBinding, &reservedQuota); err != nil {
		t.Fatalf("tenant A's binding and quota after the hydration: %v", err)
	}
	if state != "remote" || !released || reservedBinding != 0 || reservedQuota != 0 {
		t.Fatalf("tenant A after the canceled-context cleanup: state=%s released=%t binding reserved=%d quota reserved=%d; want the claim released and the reservation returned", state, released, reservedBinding, reservedQuota)
	}
	if afterB := rows(tenantB); afterB != beforeB {
		t.Fatalf("tenant B changed under tenant A's cleanup:\nbefore %s\nafter  %s", beforeB, afterB)
	}
}
