package config

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreflightContractIsStrictAndReadOnly(t *testing.T) {
	repository := repositoryRoot(t)
	scriptPath := filepath.Join(repository, "Deploy", "sync-node", "scripts", "preflight-unraid-readonly.sh")
	script, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read Unraid preflight script: %v", err)
	}
	if output, err := exec.Command("bash", "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("preflight shell syntax: %v: %s", err, output)
	}

	text := string(script)
	for _, required := range []string{
		"usage: preflight-unraid-readonly.sh <bitwarden-ssh-agent-socket> <root@192.168.1.2>",
		`expected_target='root@192.168.1.2'`,
		`[[ "$target" == "$expected_target" ]]`,
		`[[ -S "$agent_socket" ]]`,
		"StrictHostKeyChecking=yes",
		"BatchMode=yes",
		"ConnectTimeout=10",
		"ConnectionAttempts=1",
		"RequestTTY=no",
		"ClearAllForwardings=yes",
		"ForwardAgent=no",
		"PermitLocalCommand=no",
		"SSH_AUTH_SOCK=$agent_socket",
		"tool=$(command -v",
		"preflight_status=blocked",
		"ssh_readonly_probe_failed",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("preflight lacks strict local contract %q", required)
		}
	}

	remote := readonlyRemoteCommand(t, text)
	for _, required := range []string{
		"hostname",
		"cat /etc/unraid-version",
		"docker version --format",
		"docker compose version --short",
		"docker buildx version",
		"nproc",
		"memory_total_bytes",
		"memory_available_bytes",
		"report_memory_kib_field",
		"report_memory_kib_field memory_total_bytes MemTotal:",
		"report_memory_kib_field memory_available_bytes MemAvailable:",
		"/proc/meminfo",
		"printf \"%.0f\\n\", $2 * 1024",
		"physical_cache_total_bytes",
		"physical_cache_available_bytes",
		"tailscale status --json | jq",
		".Self.DNSName",
		"ss -H -ltn",
		"ip route get 100.64.0.1",
		"docker ps -a",
		"docker network ls",
		"docker volume ls",
		"docker image ls",
		"wc -l",
		"stat -f",
		"stat -c",
		"physical_root_bundle",
		"physical_root_secrets",
		"physical_root_public",
		"physical_root_postgres",
		"physical_root_node",
		"physical_root_attachments",
		"physical_root_backups",
		"physical_root_receipts",
		"/mnt/cache/appdata/plainpost-sync-node",
		"/mnt/cache/appdata/plainpost-secrets",
		"/mnt/cache/appdata/plainpost-public",
		"/mnt/cache/appdata/plainpost-postgres",
		"/mnt/cache/appdata/plainpost-node",
		"/mnt/cache/appdata/plainpost-attachments",
		"/mnt/cache/appdata/plainpost-backups",
		"/mnt/cache/appdata/plainpost-receipts",
		"present_directory_",
		"preflight_status=completed_read_only",
		"planned_compose_subnet_collision=not_applicable_no_fixed_ipam_subnet",
	} {
		if !strings.Contains(remote, required) {
			t.Fatalf("preflight lacks allowlisted read-only probe %q", required)
		}
	}
	for _, forbidden := range []string{
		">", "<",
		"mkdir", "touch", " cp ", "\ncp ", " mv ", "\nmv ", " rm ", "\nrm ", "chmod", "chown",
		"docker pull", "docker load", "docker run", "docker exec", "docker start", "docker stop", "docker kill", "docker rm", "docker rmi", "docker system prune", "docker builder prune", "docker compose up", "docker compose down", "docker compose restart", "docker volume create", "docker volume rm", "docker volume prune", "docker network create", "docker network rm", "docker network prune",
		"apt", "apk", "yum", "dnf", "install ", "tailscale cert", "tailscale up", "tailscale down", "tailscale set", "iptables", "nft ", "ufw", "nsupdate", "resolvconf", "nmcli con", "systemctl", "service ", "mount", "umount",
		"/run/secrets", ".env", "printenv", "env", "docker inspect", "docker logs",
	} {
		if strings.Contains(remote, forbidden) {
			t.Fatalf("read-only remote command contains forbidden token %q", forbidden)
		}
	}
	for _, forbidden := range []string{"free -b --output", "cat /proc/meminfo", "print $0"} {
		if strings.Contains(remote, forbidden) {
			t.Fatalf("read-only remote command can expose raw or non-portable memory data: %q", forbidden)
		}
	}
	if strings.Count(remote, "/proc/meminfo") != 2 {
		t.Fatal("read-only remote command must read meminfo only through the bounded memory-field parser")
	}
	if strings.Contains(remote, "$target") || strings.Contains(remote, "$agent_socket") {
		t.Fatal("remote command interpolates an operator-controlled local value")
	}
	for _, forbidden := range []string{"if command -v", "tailscale status --self", "tailscale ip -4"} {
		if strings.Contains(remote, forbidden) {
			t.Fatalf("remote command can emit an unfiltered tool or Tailscale value: %q", forbidden)
		}
	}
}

func TestPreflightContractRunbooksUseAcceptedEvidenceAndStayPreparatory(t *testing.T) {
	repository := repositoryRoot(t)
	installPath := filepath.Join(repository, "Deploy", "sync-node", "runbooks", "unraid-install.md")
	upgradePath := filepath.Join(repository, "Deploy", "sync-node", "runbooks", "unraid-upgrade-rollback.md")
	install, err := os.ReadFile(installPath)
	if err != nil {
		t.Fatalf("read install runbook: %v", err)
	}
	upgrade, err := os.ReadFile(upgradePath)
	if err != nil {
		t.Fatalf("read upgrade/rollback runbook: %v", err)
	}
	combined := string(install) + "\n" + string(upgrade)
	for _, required := range []string{
		"approved release commit", "approved_release_commit: ____",
		"/private/tmp/plainpost-release-$approved_release_commit/build-a",
		"central runnable digest: ____", "node runnable digest: ____",
		"initial API OCI SHA-256: ____", "initial Node OCI SHA-256: ____",
		"A/B OCI bytes legitimately differ",
		"semantic digest: ____",
		"root@192.168.1.2",
		"/mnt/cache/appdata/plainpost-sync-node",
		"/mnt/cache/appdata/plainpost-secrets",
		"/mnt/cache/appdata/plainpost-public",
		"/mnt/cache/appdata/plainpost-postgres",
		"/mnt/cache/appdata/plainpost-node",
		"/mnt/cache/appdata/plainpost-attachments",
		"/mnt/cache/appdata/plainpost-backups",
		"/mnt/cache/appdata/plainpost-receipts",
		"18081", "18443",
		"plainpost_central", "plainpost_sync_node",
		"account",
		"plainpost_central", "plainpost_sync_node", "plainpost_backup",
		"postgres-superuser-password", "central-db-password", "node-db-password", "backup-db-password",
		"postgres-server.key", "account-identity-pepper", "account-pagination-keys.json",
		"central-database-url", "node-database-url", "node-master-key",
		"central-tls.key", "node-tls.key", "central-rate-limit-pepper",
		"postgres-ca.pem", "postgres-server.crt", "central-tls.crt", "node-tls.crt",
		"account-offline-root.pub", "account-manifest.json",
		"backup identifier", "would mutate", "rollback", "acceptance",
		"outside `/mnt/user`", "0600", "UID-owned", "exactly 32",
		"Bootstrap `postgres`", "do not own", "scoped CONNECT/USAGE/CREATE", "read-only",
		"NOT-TO-EXECUTE", "install -d", "scp", "docker load", "docker compose",
		"StrictHostKeyChecking=yes", "BatchMode=yes", "ClearAllForwardings=yes", "ForwardAgent=no",
		"chown", "chmod 0600", "chmod 0444", "70:70", "65532:65532", "root:root", "Public-leaf transfer",
		"only after approved transport/import mapping", "liveness/read-only probes only", "not Task 6 acceptance",
		"Central Compose image ref: ____", "Node Compose image ref: ____", "transport/import mapping",
		"[backup/restore contract](backup-restore.md)", "migration-compatible",
		"remaining blocker is the in-process operations assembly", "Do not execute",
	} {
		if !strings.Contains(combined, required) {
			t.Fatalf("runbooks lack required approval-packet contract %q", required)
		}
	}
	for _, forbidden := range []string{
		"cat /mnt/cache/appdata/plainpost-secrets", "printenv",
		"e72e330087a440a119472e0514c65c4b03cfd41e",
		"7d147683f854a608b81907980d0aa7b69f792ec7cee6b025bed6bc3ad3e34139",
		"09d823c1e78f36dabaf6848e2633728669366c8977785ef6c056dd4f76550c7e",
		"a9514eb75fe4e48e2c7948dd8b35512e23149d36941be722546016d7c0659ca5",
		"baf5f73a4df32377a5205d6f433cf11622aea1306de2ac74330c1987bcccfedf",
		"be6f6206fb8718fc53fb160ee87918084468b909196b94f48acd2e48bb571b54",
	} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("runbooks contain forbidden secret-exposure instruction %q", forbidden)
		}
	}
	if strings.Contains(string(upgrade), "all UID-owned 0600 private and public") {
		t.Fatal("upgrade packet incorrectly applies private-leaf mode policy to public leaves")
	}
	for _, required := range []string{
		"approved_release_commit=____",
		"approved_release_commit_pattern='^[0-9a-f]{40}$'",
		"\"$approved_release_commit\" =~ $approved_release_commit_pattern",
		"release_evidence=\"/private/tmp/plainpost-release-${approved_release_commit}/build-a\"",
		"release_checkout=____",
		"set -euo pipefail",
		"git -C \"$release_checkout\" rev-parse HEAD)\" == \"$approved_release_commit\"",
		"git -C \"$release_checkout\" symbolic-ref -q HEAD",
		"git -C \"$release_checkout\" status --porcelain",
		"verify-release.sh\" \"$release_evidence\"",
		"current\ncheckout is not release evidence",
		"Do not create a worktree",
	} {
		if !strings.Contains(string(install), required) {
			t.Fatalf("install packet lacks exact Task 4 verification boundary %q", required)
		}
	}
}

func TestPreflightContractUpgradeKeepsAnImmutablePriorRollbackBundle(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "runbooks", "unraid-upgrade-rollback.md"))
	if err != nil {
		t.Fatalf("read upgrade/rollback runbook: %v", err)
	}
	upgrade := string(contents)
	for _, required := range []string{
		"prior_rollback_bundle=/mnt/cache/appdata/plainpost-sync-node/releases/____",
		"candidate_bundle=/mnt/cache/appdata/plainpost-sync-node/releases/____",
		"prior_bundle_manifest_sha256=____",
		"prior_api_oci_sha256=____",
		"prior_node_oci_sha256=____",
		"prior_import_mapping_sha256=____",
		"candidate_bundle_manifest_sha256=____",
		"candidate_api_oci_sha256=____",
		"candidate_node_oci_sha256=____",
		"candidate_import_mapping_sha256=____",
		"release_bundle_pattern='^/mnt/cache/appdata/plainpost-sync-node/releases/[0-9a-f]{40}$'",
		"sha256_pattern='^[0-9a-f]{64}$'",
		"\"$prior_rollback_bundle\" =~ $release_bundle_pattern",
		"\"$candidate_bundle\" =~ $release_bundle_pattern",
		"\"$prior_bundle_manifest_sha256\" =~ $sha256_pattern",
		"\"$candidate_bundle_manifest_sha256\" =~ $sha256_pattern",
		"prior rollback bundle manifest SHA-256: ____",
		"prior Compose SHA-256: ____",
		"prior env SHA-256: ____",
		"prior PostgreSQL init tree SHA-256: ____",
		"prior image/import mapping: ____",
		"candidate Compose SHA-256: ____",
		"candidate env SHA-256: ____",
		"sha256sum -c SHA256SUMS",
		"sha256sum '$prior_rollback_bundle/SHA256SUMS'",
		"sha256sum '$candidate_bundle/SHA256SUMS'",
		"sha256sum '$prior_rollback_bundle/image-import-mapping.txt'",
		"sha256sum '$candidate_bundle/image-import-mapping.txt'",
		"PLAINPOST_BUNDLE_ROOT=$prior_rollback_bundle",
		"PLAINPOST_BUNDLE_ROOT=$candidate_bundle",
		"$prior_rollback_bundle/compose.unraid.yml",
		"$prior_rollback_bundle/env.unraid",
		"$candidate_bundle/compose.unraid.yml",
		"$candidate_bundle/env.unraid",
		"verified before candidate transfer",
		"migration-compatible",
		"[backup/restore contract](backup-restore.md)",
	} {
		if !strings.Contains(upgrade, required) {
			t.Fatalf("upgrade packet lacks immutable rollback-bundle contract %q", required)
		}
	}
	if strings.Contains(upgrade, "/mnt/cache/appdata/plainpost-sync-node/env.prior -f /mnt/cache/appdata/plainpost-sync-node/compose.unraid.yml") {
		t.Fatal("upgrade rollback still combines prior environment with an overwritten fixed compose bundle")
	}
	for _, variable := range []string{
		"prior_bundle_manifest_sha256", "prior_api_oci_sha256", "prior_node_oci_sha256", "prior_import_mapping_sha256",
		"candidate_bundle_manifest_sha256", "candidate_api_oci_sha256", "candidate_node_oci_sha256", "candidate_import_mapping_sha256",
	} {
		if !strings.Contains(upgrade, `"$`+variable+`" =~ $sha256_pattern`) {
			t.Fatalf("upgrade packet does not validate hostile %s as a lowercase SHA-256", variable)
		}
	}
	for _, variable := range []string{"prior_rollback_bundle", "candidate_bundle"} {
		if !strings.Contains(upgrade, `"$`+variable+`" =~ $release_bundle_pattern`) {
			t.Fatalf("upgrade packet does not validate hostile %s as a release-bundle path", variable)
		}
	}
	if strings.Index(upgrade, "sha256sum '$candidate_bundle/SHA256SUMS'") > strings.Index(upgrade, "docker load -i '$candidate_bundle/plainpost-api.oci.tar'") {
		t.Fatal("upgrade packet can load candidate images before checksum verification")
	}
	if strings.Count(upgrade, "docker compose --project-name plainpost-sync-node") != 3 {
		t.Fatal("upgrade packet must use the fixed Compose project name for candidate, rollback, and status")
	}
	rollbackLoad := strings.Index(upgrade, "docker load -i '$prior_rollback_bundle/plainpost-api.oci.tar'")
	rollbackUp := strings.Index(upgrade, "docker compose --project-name plainpost-sync-node --env-file '$prior_rollback_bundle/env.unraid'")
	if rollbackLoad < 0 || rollbackUp < 0 || rollbackLoad > rollbackUp {
		t.Fatal("upgrade rollback must reload verified prior OCI archives before the prior Compose project starts")
	}
}

func TestPreflightContractInstallUsesAVersionedImmutableBundle(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "runbooks", "unraid-install.md"))
	if err != nil {
		t.Fatalf("read install runbook: %v", err)
	}
	install := string(contents)
	for _, required := range []string{
		"initial_bundle=/mnt/cache/appdata/plainpost-sync-node/releases/____",
		"initial_bundle_manifest_sha256=____",
		"initial_api_oci_sha256=____",
		"initial_node_oci_sha256=____",
		"initial_import_mapping_sha256=____",
		"release_bundle_pattern='^/mnt/cache/appdata/plainpost-sync-node/releases/[0-9a-f]{40}$'",
		"sha256_pattern='^[0-9a-f]{64}$'",
		"\"$initial_bundle\" =~ $release_bundle_pattern",
		"\"$initial_bundle_manifest_sha256\" =~ $sha256_pattern",
		"sha256sum '$initial_bundle/SHA256SUMS'",
		"sha256sum '$initial_bundle/image-import-mapping.txt'",
		"sha256sum -c SHA256SUMS",
		"image-import-mapping.txt",
		"PLAINPOST_BUNDLE_ROOT=$initial_bundle",
		"$initial_bundle/compose.unraid.yml",
		"$initial_bundle/env.unraid",
		"$initial_bundle/postgres/init",
		"versioned release subdirectory",
	} {
		if !strings.Contains(install, required) {
			t.Fatalf("install packet lacks versioned immutable bundle contract %q", required)
		}
	}
	for _, variable := range []string{
		"initial_bundle_manifest_sha256", "initial_api_oci_sha256", "initial_node_oci_sha256", "initial_import_mapping_sha256",
	} {
		if !strings.Contains(install, `"$`+variable+`" =~ $sha256_pattern`) {
			t.Fatalf("install packet does not validate hostile %s as a lowercase SHA-256", variable)
		}
	}
	if strings.Index(install, "sha256sum '$initial_bundle/SHA256SUMS'") > strings.Index(install, "docker load -i '$initial_bundle/plainpost-api.oci.tar'") {
		t.Fatal("install packet can load initial images before checksum verification")
	}
	if strings.Count(install, "docker compose --project-name plainpost-sync-node") != 3 {
		t.Fatal("install packet must use the fixed Compose project name for startup, rollback, and status")
	}
}

func TestPreflightContractBackupRestoreHandoffFailsClosed(t *testing.T) {
	repository := repositoryRoot(t)
	backupRestorePath := filepath.Join(repository, "Deploy", "sync-node", "runbooks", "backup-restore.md")
	backupRestore, err := os.ReadFile(backupRestorePath)
	if err != nil {
		t.Fatalf("read backup/restore handoff runbook: %v", err)
	}
	install, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "runbooks", "unraid-install.md"))
	if err != nil {
		t.Fatalf("read install runbook: %v", err)
	}
	upgrade, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "runbooks", "unraid-upgrade-rollback.md"))
	if err != nil {
		t.Fatalf("read upgrade/rollback runbook: %v", err)
	}
	contract := string(backupRestore)
	for _, required := range []string{
		"separate encrypted backup root and backup encryption key",
		"Node backup boundary", "Central backup boundary",
		"verified backup ID", "backup digest", "account identity", "trust", "epoch/head", "migration ledger",
		"PostgreSQL 18", "Encrypt before any persistent write", "offline before", "Migrations are forward-only",
		"exact prior", "immutable bundle", "verified backup", "wrong key", "wrong account", "wrong trust", "operator_action_required",
		"Integrate Wave 1B through `e21fd922ff9b999eb441dfdafdcd3ceadec3b6fa`",
		"in-process command/API assembly", "Node binary", "PostgreSQL 18 client tools", "one-off Compose profile/job", "backup/restore/rollback acceptance",
	} {
		if !strings.Contains(contract, required) {
			t.Fatalf("backup/restore handoff lacks required fail-closed contract %q", required)
		}
	}
	for _, forbidden := range []string{
		"plainpost-sync-node backup", "plainpost-sync-node restore", "pg_dump >", "pg_restore <", "backup-id=", "backup_id=",
		"Task 6 passed", "restore passed", "backup-service:",
	} {
		if strings.Contains(contract, forbidden) {
			t.Fatalf("backup/restore handoff contains forbidden executable placeholder or success claim %q", forbidden)
		}
	}
	for _, runbook := range []string{string(install), string(upgrade)} {
		if !strings.Contains(runbook, "[backup/restore contract](backup-restore.md)") {
			t.Fatal("install and upgrade runbooks must link the backup/restore handoff")
		}
		for _, stale := range []string{"Node listener/enrollment mismatch", "official Central authority"} {
			if strings.Contains(runbook, stale) {
				t.Fatalf("runbook retains repaired release blocker %q", stale)
			}
		}
	}
}

func TestPreflightContractActiveOperationsDocsUsePostgreSQL18(t *testing.T) {
	repository := repositoryRoot(t)
	paths := []string{
		filepath.Join(repository, "Deploy", "sync-node", "README.md"),
		filepath.Join(repository, "Deploy", "sync-node", "runbooks", "backup-restore.md"),
		filepath.Join(repository, "Deploy", "sync-node", "runbooks", "unraid-upgrade-rollback.md"),
		filepath.Join(repository, "docs", "verification", "sync-node-unraid-private-beta.md"),
		filepath.Join(repository, "docs", "verification", "postgresql-18-local-release-lab.md"),
	}
	for _, path := range paths {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read active operations document %s: %v", path, err)
		}
		text := string(contents)
		for _, stale := range []string{
			"pinned PostgreSQL 17",
			"PostgreSQL 17 custom dump",
			"PostgreSQL 17 client tools are fixed",
			"PostgreSQL 17 client tools, including",
			"postgres:17",
			"/usr/lib/postgresql/17",
		} {
			if strings.Contains(text, stale) {
				t.Fatalf("active operations document %s retains PostgreSQL 17 guidance %q", path, stale)
			}
		}
	}
	readme, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("read Sync Node README: %v", err)
	}
	for _, required := range []string{
		"postgres:18.6-alpine3.24@sha256:",
		"/var/lib/postgresql",
		"fresh-major cut",
		"PostgreSQL 17 clusters are not opened",
	} {
		if !strings.Contains(string(readme), required) {
			t.Fatalf("Sync Node README lacks PostgreSQL 18 operations contract %q", required)
		}
	}
	backup, err := os.ReadFile(paths[1])
	if err != nil {
		t.Fatalf("read backup/restore runbook: %v", err)
	}
	for _, required := range []string{
		"PostgreSQL 18 custom dump",
		"PostgreSQL 18 client tools",
		"Restore rejects PostgreSQL 17 and",
	} {
		if !strings.Contains(string(backup), required) {
			t.Fatalf("backup/restore runbook lacks PostgreSQL 18 operations contract %q", required)
		}
	}
	verification, err := os.ReadFile(paths[4])
	if err != nil {
		t.Fatalf("read PostgreSQL 18 verification document: %v", err)
	}
	verificationText := string(verification)
	verificationNormalized := strings.Join(strings.Fields(verificationText), " ")
	for _, required := range []string{
		"Status: **LOCAL PREFLIGHT COMPLETE; FINAL IMMUTABLE CANDIDATE PENDING**",
		"GreenMail",
		"gmail-e2e",
		"Deployment approval boundary",
		"final local main HEAD",
		"/private/tmp/plainpost-release-<final-main-commit>/attempt-root-a",
		"/private/tmp/plainpost-release-<final-main-commit>/attempt-root-b",
		"source.commit",
		"Both manifests",
		"Each artifact must be verified offline",
		"packaged owner runs against A",
		"native-TLS release contract passed",
		"exited 75 solely",
		"PLAINPOST_NATIVE_TLS_TAILSCALE_IPV4",
		"PLAINPOST_NATIVE_TLS_TAILSCALE_HOSTNAME",
		"manual gate",
		"No deployment or push occurred",
		"pre-final",
		"Physical-iPhone/APNs development and production-shaped relay acceptance",
		"manual/incomplete",
		"Gmail, native TLS, and physical iPhone/APNs",
	} {
		if !strings.Contains(verificationText, required) {
			t.Fatalf("PostgreSQL 18 verification document lacks bounded gate contract %q", required)
		}
	}
	if !strings.Contains(verificationNormalized, "Both manifests must have `source.commit` equal to the final local main HEAD") {
		t.Fatal("PostgreSQL 18 verification document lacks manifest-to-final-main equality")
	}
	if !strings.Contains(verificationNormalized, "The semantic comparison must pass") {
		t.Fatal("PostgreSQL 18 verification document lacks semantic comparison requirement")
	}
	if strings.Contains(verificationText, "The exact integrated code commit is\n`5401f95291afbc10bc5a9c01bc86d3dce539af7b`") {
		t.Fatal("PostgreSQL 18 verification document treats a pre-final commit as the release authority")
	}
	if strings.Contains(verificationText, "including immutable A/B artifacts and the exact release-image functional owner, is complete") {
		t.Fatal("PostgreSQL 18 verification document claims pre-final artifacts are the final candidate")
	}
}

func TestPreflightContractBundleRejectsFourthLongRunningService(t *testing.T) {
	repository := repositoryRoot(t)
	root := filepath.Join(repository, "Deploy", "sync-node")
	composePath := filepath.Join(root, "compose.unraid.yml")
	envPath := filepath.Join(root, "env.unraid.example")
	render := exec.Command("docker", "compose", "--env-file", envPath, "-f", composePath, "config", "--format", "json")
	render.Dir = root
	rendered, err := render.Output()
	if err != nil {
		t.Fatalf("render Unraid Compose: %v", err)
	}
	var config map[string]any
	if err := json.Unmarshal(rendered, &config); err != nil {
		t.Fatalf("decode rendered Compose: %v", err)
	}
	services, ok := config["services"].(map[string]any)
	if !ok {
		t.Fatal("rendered Compose services are unavailable")
	}
	node, ok := services["sync-node"]
	if !ok {
		t.Fatal("rendered Compose sync-node service is unavailable")
	}
	copyBytes, err := json.Marshal(node)
	if err != nil {
		t.Fatalf("encode sync-node service: %v", err)
	}
	var copied any
	if err := json.Unmarshal(copyBytes, &copied); err != nil {
		t.Fatalf("copy sync-node service: %v", err)
	}
	services["backup-restore"] = copied
	mutated, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("encode mutated Compose: %v", err)
	}
	fixture := filepath.Join(t.TempDir(), "fourth-service.json")
	if err := os.WriteFile(fixture, mutated, 0o600); err != nil {
		t.Fatalf("write fourth-service fixture: %v", err)
	}
	validate := exec.Command("python3", filepath.Join(root, "scripts", "validate_unraid_bundle.py"), fixture, composePath, envPath)
	output, err := validate.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "exactly postgres, central, and sync-node services are required") {
		t.Fatalf("bundle validator accepted a fourth long-running service: %v: %s", err, output)
	}
}

func readonlyRemoteCommand(t *testing.T, script string) string {
	t.Helper()
	const begin = "# BEGIN READ_ONLY_REMOTE_COMMAND"
	const end = "# END READ_ONLY_REMOTE_COMMAND"
	start := strings.Index(script, begin)
	finish := strings.Index(script, end)
	if start < 0 || finish < 0 || finish <= start {
		t.Fatal("preflight script lacks delimited remote command")
	}
	return script[start+len(begin) : finish]
}
