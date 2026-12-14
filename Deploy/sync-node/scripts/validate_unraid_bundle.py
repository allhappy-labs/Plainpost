#!/usr/bin/env python3
import ipaddress
import json
import posixpath
import re
import sys

POSTGRES_IMAGE = "postgres:18.6-alpine3.24@sha256:d3e1620b530c944afa6e887d22eb899824da68e19c52024bf98f5220c88a65b2"
APPLICATION_IMAGE = re.compile(r"^[^\s@]+@sha256:[0-9a-f]{64}$")
TMPFS = "/tmp:rw,noexec,nosuid,size=16m"
POSTGRES_TMPFS = "/var/run/postgresql:rw,noexec,nosuid,size=8m"
POSTGRES_ENV = {"POSTGRES_USER", "POSTGRES_PASSWORD_FILE", "POSTGRES_INITDB_ARGS", "PLAINPOST_CENTRAL_DB_PASSWORD_FILE", "PLAINPOST_NODE_DB_PASSWORD_FILE", "PLAINPOST_BACKUP_DB_PASSWORD_FILE", "PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE", "PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE"}
CENTRAL_ENV = {"PLAINPOST_ENV", "PLAINPOST_API_ADDR", "PLAINPOST_API_TAILSCALE_ADDR", "PLAINPOST_TAILSCALE_HOSTNAME", "PLAINPOST_API_PUBLIC_URL", "PLAINPOST_DATABASE_URL_FILE", "PLAINPOST_RATE_LIMIT_PEPPER_FILE", "PLAINPOST_NOTIFICATION_APNS", "PLAINPOST_NOTIFICATION_APNS_TEAM_ID", "PLAINPOST_NOTIFICATION_APNS_KEY_ID", "PLAINPOST_NOTIFICATION_APNS_KEY_FILE", "PLAINPOST_NOTIFICATION_TOKEN_KEY_FILE", "PLAINPOST_TLS_CERT_FILE", "PLAINPOST_TLS_KEY_FILE", "PLAINPOST_CENTRAL_LINKS", "PLAINPOST_ACCOUNT_IDENTITY_PEPPER_FILE", "PLAINPOST_ACCOUNT_OFFLINE_ROOT_KEY_ID", "PLAINPOST_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE", "PLAINPOST_ACCOUNT_MANIFEST_FILE", "PLAINPOST_ACCOUNT_PAGINATION_KEYS_FILE", "PLAINPOST_ACCOUNT_APPLE_MACOS_AUDIENCE", "PLAINPOST_ACCOUNT_APPLE_IOS_AUDIENCE", "PLAINPOST_ACCOUNT_APPLE_IPADOS_AUDIENCE"}
NODE_ENV = {"PLAINPOST_NODE_ENV", "PLAINPOST_NODE_DEBUG", "PLAINPOST_NODE_DATA_DIR", "PLAINPOST_NODE_DATABASE_URL_FILE", "PLAINPOST_NODE_RESTORE_ADMIN_DATABASE_URL_FILE", "PLAINPOST_NODE_RESTORE_STAGE_DATABASE_URL_FILE", "PLAINPOST_NODE_MASTER_KEY_FILE", "PLAINPOST_NODE_MASTER_KEY_VERSION", "PLAINPOST_NODE_BACKUP_ROOT", "PLAINPOST_NODE_BACKUP_KEY_FILE", "PLAINPOST_NODE_ATTACHMENT_STORAGE", "PLAINPOST_NODE_ATTACHMENT_DIR", "PLAINPOST_NODE_FIXED_ATTACHMENT_DIR", "PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES", "PLAINPOST_NODE_CLIENT_ADDR", "PLAINPOST_NODE_ADMIN_ADDR", "PLAINPOST_NODE_METRICS_ADDR", "PLAINPOST_NODE_METRICS_PRIVATE_NETWORK", "PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS", "PLAINPOST_TAILSCALE_HOSTNAME", "PLAINPOST_NODE_CLIENT_PUBLIC_URL", "PLAINPOST_NODE_CLIENT_TLS_CERT_FILE", "PLAINPOST_NODE_CLIENT_TLS_KEY_FILE", "PLAINPOST_NODE_CENTRAL_API_URL", "PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE", "PLAINPOST_NODE_ACCOUNT_BOOTSTRAP_MANIFEST_FILE", "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID", "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE", "PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", "PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE"}
EXAMPLE_ENV = {"PLAINPOST_BUNDLE_ROOT", "PLAINPOST_NODE_CENTRAL_API_URL", "PLAINPOST_NODE_FALLBACK_DNS", "PLAINPOST_SECRET_ROOT", "PLAINPOST_PUBLIC_ROOT", "PLAINPOST_POSTGRES_DATA_ROOT", "PLAINPOST_NODE_DATA_ROOT", "PLAINPOST_NODE_ATTACHMENTS_ROOT", "PLAINPOST_BACKUP_ROOT", "PLAINPOST_RECEIPTS_ROOT", "PLAINPOST_TAILSCALE_IPV4", "PLAINPOST_TAILSCALE_HOSTNAME", "PLAINPOST_CENTRAL_IMAGE", "PLAINPOST_NODE_IMAGE", "PLAINPOST_NODE_MASTER_KEY_VERSION", "PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES", "PLAINPOST_ACCOUNT_OFFLINE_ROOT_KEY_ID", "PLAINPOST_ACCOUNT_APPLE_MACOS_AUDIENCE", "PLAINPOST_ACCOUNT_APPLE_IOS_AUDIENCE", "PLAINPOST_ACCOUNT_APPLE_IPADOS_AUDIENCE", "PLAINPOST_NOTIFICATION_APNS_TEAM_ID", "PLAINPOST_NOTIFICATION_APNS_KEY_ID", "PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID"}


def fail(message: str) -> None:
    print("Unraid bundle validation failed: " + message, file=sys.stderr)
    raise SystemExit(1)


def require(condition: bool, message: str) -> None:
    if not condition:
        fail(message)


CENTRAL_ORIGIN = re.compile(r"https://([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+)(?::([1-9][0-9]{0,4}))?")


def central_origin_host(value: object) -> "str | None":
    """The host of a canonical https Central origin (lowercase host, optional
    port other than 443, no trailing slash, path, query, fragment or userinfo),
    or None. Which origin is the deployment's choice; it must equal the one the
    apps are built with."""
    if not isinstance(value, str):
        return None
    match = CENTRAL_ORIGIN.fullmatch(value)
    if match is None or (match.group(2) is not None and (int(match.group(2)) == 443 or int(match.group(2)) > 65535)):
        return None
    return match.group(1)


def fallback_resolver(value: object) -> bool:
    """The Sync Node's resolver after MagicDNS: one plain unicast address, not MagicDNS or
    another tailnet address, loopback, link-local, multicast or unspecified."""
    if not isinstance(value, str):
        return False
    try:
        address = ipaddress.ip_address(value)
    except ValueError:
        return False
    if address.version == 4 and address in ipaddress.ip_network("100.64.0.0/10"):
        return False
    return not (address.is_loopback or address.is_link_local or address.is_multicast or address.is_unspecified)


def magic_dns(value: object) -> bool:
    if not isinstance(value, str) or len(value) > 253 or value.lower() != value:
        return False
    labels = value.split(".")
    return len(labels) >= 3 and labels[-2:] == ["ts", "net"] and all(
        re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", label) for label in labels
    )


def target_root(volumes: list[dict], target: str) -> str:
    matches = [volume.get("source") for volume in volumes if volume.get("type") == "bind" and volume.get("target") == target]
    require(len(matches) == 1 and isinstance(matches[0], str), "required bind target is missing or duplicated")
    return matches[0]


def leaf_root(volumes: list[dict], prefix: str) -> str:
    sources = [volume.get("source") for volume in volumes if volume.get("type") == "bind" and volume.get("target", "").startswith(prefix)]
    roots = {posixpath.dirname(source) for source in sources if isinstance(source, str)}
    require(bool(sources) and len(roots) == 1, "mounted leaf set has inconsistent host roots")
    return roots.pop()


def validate_service(name: str, service: dict, user: str, tmpfs: list[str], healthcheck: list[str]) -> None:
    require(service.get("platform") == "linux/amd64", name + " must declare linux/amd64")
    require(service.get("user") == user and service.get("read_only") is True, name + " runtime identity or root filesystem is invalid")
    require(service.get("restart") == "unless-stopped", name + " restart policy is invalid")
    require(not service.get("privileged") and not service.get("network_mode") and not service.get("pid") and not service.get("ipc") and not service.get("uts") and not service.get("cap_add"), name + " has forbidden host privileges")
    require(not service.get("labels"), name + " labels are forbidden")
    require(service.get("tmpfs") == tmpfs, name + " tmpfs mounts are not hardened exact entries")
    require("no-new-privileges:true" in service.get("security_opt", []) and service.get("cap_drop") == ["ALL"], name + " security controls are invalid")
    require(isinstance(service.get("pids_limit"), int) and service["pids_limit"] > 0 and service.get("mem_limit") and service.get("cpus"), name + " resource limits are invalid")
    logging = service.get("logging", {})
    require(logging.get("driver") == "local" and logging.get("options", {}).get("max-size") == "10m" and logging.get("options", {}).get("max-file") == "3", name + " logging limits are invalid")
    require(service.get("healthcheck", {}).get("test") == healthcheck, name + " healthcheck is invalid")
    for volume in service.get("volumes", []):
        if volume.get("type") == "bind":
            # Compose renders create_host_path: false as an empty bind block
            # on releases whose model omits a false default (2.40 and later)
            # and as an explicit false before them; true, and short-syntax
            # binds, always render as an explicit true. The source text check
            # below pins the explicit declaration either way.
            bind = volume.get("bind")
            require(isinstance(bind, dict) and bind.get("create_host_path", False) is False, name + " bind may not create a host path")
            if volume.get("target", "").startswith("/run/") or volume.get("target") == "/docker-entrypoint-initdb.d":
                require(volume.get("read_only") is True, name + " secret, public, or init bind must be read-only")


def validate_source_binds(source: str, document: dict) -> None:
    # This immutable artifact uses block-style volume lists. Validate that
    # small source grammar per service, rather than counting tokens anywhere
    # in YAML (comments and extension fields cannot certify a real mount).
    sections = re.findall(r"^services:\n((?:^(?: +[^\n]*| *)\n)*)", source, re.MULTILINE)
    require(len(sections) == 1, "source must declare a block services mapping")
    services = re.findall(r"^  (postgres|central|sync-node):\n((?:^(?: {3,}[^\n]*| *)\n)*)", sections[0], re.MULTILINE)
    require(len(services) == 3 and len({name for name, _ in services}) == 3, "source services must use block mappings")
    for name, body in services:
        volumes = re.findall(r"^    volumes:(?: &[A-Za-z0-9_-]+)?\n((?:^(?: {5,}[^\n]*| *)\n)*)", body, re.MULTILINE)
        require(len(volumes) == 1, name + " source must declare a block volume list")
        entries = []
        for line in volumes[0].splitlines():
            if not line.strip() or line.lstrip().startswith("#"):
                continue
            if line == "      - type: bind":
                entries.append({})
                continue
            field = re.fullmatch(r"        (source|target|read_only|bind): (.+)", line)
            require(bool(entries) and field is not None, name + " source volume must use explicit long bind syntax")
            key, value = field.groups()
            require(key not in entries[-1], name + " source volume has a duplicate field")
            entries[-1][key] = value
        require(len(entries) == len(document["services"][name].get("volumes", [])), name + " source and rendered volume counts differ")
        for entry in entries:
            require(entry.get("bind") == "{create_host_path: false}", name + " every source bind must declare create_host_path: false")


def validate_environment(name: str, service: dict, expected: set[str]) -> None:
    require(set(service.get("environment", {})) == expected, name + " environment key set is invalid")


def validate_bind_targets(name: str, volumes: list[dict], expected: set[str], writable: set[str]) -> None:
    binds = [volume for volume in volumes if volume.get("type") == "bind"]
    require(len(binds) == len(volumes) and {volume.get("target") for volume in binds} == expected, name + " bind target set is invalid")
    for volume in binds:
        require(volume.get("read_only") is not True if volume.get("target") in writable else volume.get("read_only") is True, name + " bind read-only policy is invalid")


def validate_leaf_sources(volumes: list[dict], target_prefix: str, root: str) -> None:
    for volume in volumes:
        target = volume.get("target", "")
        if target.startswith(target_prefix):
            require(volume.get("source") == root + "/" + posixpath.basename(target), "mounted leaf source does not match its host root")


def tagless_application_image(value: object) -> bool:
    if not isinstance(value, str) or not APPLICATION_IMAGE.fullmatch(value):
        return False
    return ":" not in value.split("@", 1)[0].rsplit("/", 1)[-1]


def validate_file_inputs(name: str, service: dict, expected: dict[str, str]) -> None:
    environment = service.get("environment", {})
    targets = {volume.get("target") for volume in service.get("volumes", []) if volume.get("type") == "bind"}
    require({key for key in environment if key.endswith("_FILE")} == set(expected), name + " file-backed input key set is invalid")
    for key, target in expected.items():
        require(environment.get(key) == target and target in targets, name + " file-backed input does not match a mounted target")


def published_tcp_port(port: object, host_ip: str, published: str) -> bool:
    return isinstance(port, dict) and port.get("host_ip") == host_ip and port.get("published") == published and port.get("target") == 8080 and port.get("protocol") == "tcp" and port.get("mode") == "ingress"


def exact_published_ports(ports: object, expected: list[tuple[str, str]]) -> bool:
    return isinstance(ports, list) and len(ports) == len(expected) and all(
        sum(1 for port in ports if published_tcp_port(port, host_ip, published)) == 1
        for host_ip, published in expected
    )


def validate(document: dict, native_tls_fixture: bool) -> None:
    services = document.get("services", {})
    require(set(services) == {"postgres", "central", "sync-node"}, "exactly postgres, central, and sync-node services are required")
    networks = document.get("networks", {})
    require(set(networks) == {"postgres-internal", "app-egress"}, "network set is invalid")
    require(networks.get("postgres-internal", {}).get("internal") is True, "PostgreSQL network must be internal")
    require("app-egress" in networks and not networks["app-egress"].get("internal", False), "application egress network is required")
    postgres, central, node = (services[name] for name in ("postgres", "central", "sync-node"))
    for name, service in services.items():
        require(not service.get("build"), name + " must not build on the server")
    require(postgres.get("image") == POSTGRES_IMAGE, "PostgreSQL image digest is not fixed")
    postgres_command = postgres.get("command", [])
    require(postgres.get("entrypoint") == ["/docker-entrypoint-initdb.d/plainpost-postgresql-18-guard"], "PostgreSQL fresh-major guard entrypoint is invalid")
    require(postgres_command == ["postgres", "-c", "ssl=on", "-c", "ssl_cert_file=/run/plainpost-public/postgres-server.crt", "-c", "ssl_key_file=/run/secrets/postgres-server.key", "-c", "ssl_ca_file=/run/plainpost-public/postgres-ca.pem"], "PostgreSQL native TLS command is invalid")
    require(tagless_application_image(central.get("image")) and tagless_application_image(node.get("image")), "application images must be tagless immutable digests")
    validate_service("postgres", postgres, "70:70", [TMPFS, POSTGRES_TMPFS], ["CMD-SHELL", "pg_isready --host=127.0.0.1 --username=postgres --dbname=postgres"])
    validate_service("central", central, "65532:65532", [TMPFS], ["CMD", "/plainpost-api", "healthcheck"])
    validate_service("sync-node", node, "65532:65532", [TMPFS], ["CMD", "/plainpost-sync-node", "healthcheck"])
    require(central.get("command") is None and central.get("entrypoint") is None and node.get("command") is None and node.get("entrypoint") is None, "application command or entrypoint is forbidden")
    validate_environment("postgres", postgres, POSTGRES_ENV)
    validate_environment("central", central, CENTRAL_ENV)
    validate_environment("sync-node", node, NODE_ENV)
    validate_file_inputs("postgres", postgres, {"POSTGRES_PASSWORD_FILE": "/run/secrets/postgres-superuser-password", "PLAINPOST_CENTRAL_DB_PASSWORD_FILE": "/run/secrets/central-db-password", "PLAINPOST_NODE_DB_PASSWORD_FILE": "/run/secrets/node-db-password", "PLAINPOST_BACKUP_DB_PASSWORD_FILE": "/run/secrets/backup-db-password", "PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE": "/run/secrets/restore-admin-db-password", "PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE": "/run/secrets/restore-stage-db-password"})
    validate_file_inputs("central", central, {"PLAINPOST_DATABASE_URL_FILE": "/run/secrets/central-database-url", "PLAINPOST_RATE_LIMIT_PEPPER_FILE": "/run/secrets/central-rate-limit-pepper", "PLAINPOST_NOTIFICATION_APNS_KEY_FILE": "/run/secrets/central-apns-signing-key.p8", "PLAINPOST_NOTIFICATION_TOKEN_KEY_FILE": "/run/secrets/central-notification-token-keyring", "PLAINPOST_TLS_CERT_FILE": "/run/plainpost-public/central-tls.crt", "PLAINPOST_TLS_KEY_FILE": "/run/secrets/central-tls.key", "PLAINPOST_ACCOUNT_IDENTITY_PEPPER_FILE": "/run/secrets/account-identity-pepper", "PLAINPOST_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE": "/run/plainpost-public/account-offline-root.pub", "PLAINPOST_ACCOUNT_MANIFEST_FILE": "/run/plainpost-public/account-manifest.json", "PLAINPOST_ACCOUNT_PAGINATION_KEYS_FILE": "/run/secrets/account-pagination-keys.json"})
    validate_file_inputs("sync-node", node, {"PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE": "/run/secrets/node-google-calendar-oauth-client-secret", "PLAINPOST_NODE_DATABASE_URL_FILE": "/run/secrets/node-database-url", "PLAINPOST_NODE_RESTORE_ADMIN_DATABASE_URL_FILE": "/run/secrets/node-restore-admin-database-url", "PLAINPOST_NODE_RESTORE_STAGE_DATABASE_URL_FILE": "/run/secrets/node-restore-stage-database-url", "PLAINPOST_NODE_MASTER_KEY_FILE": "/run/secrets/node-master-key", "PLAINPOST_NODE_BACKUP_KEY_FILE": "/run/secrets/node-backup-key", "PLAINPOST_NODE_CLIENT_TLS_CERT_FILE": "/run/plainpost-public/node-tls.crt", "PLAINPOST_NODE_CLIENT_TLS_KEY_FILE": "/run/secrets/node-tls.key", "PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE": "/run/secrets/node-bootstrap-verifier.json", "PLAINPOST_NODE_ACCOUNT_BOOTSTRAP_MANIFEST_FILE": "/run/plainpost-public/account-manifest.json", "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE": "/run/plainpost-public/account-offline-root.pub"})
    central_env, node_env = central["environment"], node["environment"]
    require(postgres["environment"]["POSTGRES_USER"] == "postgres" and postgres["environment"]["POSTGRES_INITDB_ARGS"] == "--auth-host=scram-sha-256", "PostgreSQL bootstrap authentication is invalid")
    require(central_env["PLAINPOST_ENV"] == "production", "Central environment is invalid")
    require(central_env["PLAINPOST_CENTRAL_LINKS"] == "enabled" and central_env["PLAINPOST_NOTIFICATION_APNS"] == "enabled", "Central feature flags are invalid")
    require(node_env["PLAINPOST_NODE_ENV"] == "production" and node_env["PLAINPOST_NODE_DEBUG"] == "disabled" and node_env["PLAINPOST_NODE_ATTACHMENT_STORAGE"] == "filesystem" and node_env["PLAINPOST_NODE_METRICS_PRIVATE_NETWORK"] == "disabled", "Node production flags are invalid")
    require(node_env["PLAINPOST_NODE_DATA_DIR"] == "/var/lib/plainpost" and node_env["PLAINPOST_NODE_ATTACHMENT_DIR"] == "/var/lib/plainpost/attachments" and node_env["PLAINPOST_NODE_FIXED_ATTACHMENT_DIR"] == "/var/lib/plainpost/attachments", "Node storage paths are invalid")
    require(bool(re.fullmatch(r"[1-9][0-9]*", node_env["PLAINPOST_NODE_MASTER_KEY_VERSION"])) and bool(re.fullmatch(r"[1-9][0-9]*", node_env["PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES"])), "Node key version or attachment quota is invalid")
    require(bool(re.fullmatch(r"[2-7]", node_env["PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS"])), "Node finished-record retention is invalid")
    require(central_env["PLAINPOST_ACCOUNT_OFFLINE_ROOT_KEY_ID"] == node_env["PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID"], "Central and Node authority metadata is incoherent")
    require(postgres.get("networks") == {"postgres-internal": None} and not postgres.get("ports"), "PostgreSQL network or port exposure is invalid")
    require(central.get("depends_on") == {"postgres": {"condition": "service_healthy", "required": True}} and node.get("depends_on") == {"postgres": {"condition": "service_healthy", "required": True}}, "dependency health conditions are invalid")
    require(set(central.get("networks", {})) == {"postgres-internal", "app-egress"} and set(node.get("networks", {})) == {"postgres-internal", "app-egress"}, "application network membership is invalid")
    node_dns = node.get("dns")
    require(isinstance(node_dns, list) and len(node_dns) == 2 and node_dns[0] == "100.100.100.100" and fallback_resolver(node_dns[1]), "Sync Node DNS must be MagicDNS, then one fallback resolver address")
    require(not postgres.get("dns") and not central.get("dns"), "MagicDNS resolver override must be exact and Sync Node-only")
    hostname = central.get("environment", {}).get("PLAINPOST_TAILSCALE_HOSTNAME")
    require(magic_dns(hostname), "MagicDNS hostname is invalid")
    central_ports = central.get("ports", [])
    try:
        published_ips = [ipaddress.ip_address(port.get("host_ip")) for port in central_ports if isinstance(port, dict)]
    except (TypeError, ValueError):
        fail("published host IP is invalid")
    tailscale_ips = [address for address in published_ips if address.version == 4 and address in ipaddress.ip_network("100.64.0.0/10")]
    require(len(tailscale_ips) == 1, "published Tailscale host IP is missing or duplicated")
    host_ip = tailscale_ips[0]
    require(exact_published_ports(central_ports, [(str(host_ip), "18081"), ("127.0.0.1", "18081")]), "published Central TLS port mappings are invalid")
    require(central_env.get("PLAINPOST_API_PUBLIC_URL") == "https://" + hostname + ":18081", "external HTTPS metadata does not match publication")
    require(central_env.get("PLAINPOST_API_TAILSCALE_ADDR") == str(host_ip) + ":18081", "Central Tailscale listener metadata does not match publication")
    node_ports = node.get("ports", [])
    require(exact_published_ports(node_ports, [(str(host_ip), "18443")]), "published TLS port mapping is invalid")
    require(node_env.get("PLAINPOST_NODE_CLIENT_PUBLIC_URL") == "https://" + hostname + ":18443", "external HTTPS metadata does not match publication")
    require(node.get("environment", {}).get("PLAINPOST_NODE_ENROLLMENT_ENDPOINT") == "https://" + hostname + ":18443", "Node enrollment metadata does not match publication")
    require(central.get("environment", {}).get("PLAINPOST_API_ADDR") == "0.0.0.0:8080", "Central bridge listener is invalid")
    node_environment = node.get("environment", {})
    require(node_environment.get("PLAINPOST_NODE_CLIENT_ADDR") == "0.0.0.0:8080" and node_environment.get("PLAINPOST_NODE_ADMIN_ADDR") == "127.0.0.1:8081" and node_environment.get("PLAINPOST_NODE_METRICS_ADDR") == "127.0.0.1:9090", "Node listener contract is invalid")
    require(node_environment.get("PLAINPOST_TAILSCALE_HOSTNAME") == hostname, "Node MagicDNS authority is invalid")
    require(bool(re.fullmatch(r"[A-Za-z0-9._-]{1,512}", node_environment.get("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", ""))), "Node Google Calendar OAuth client ID is invalid")
    central_host = central_origin_host(node_environment.get("PLAINPOST_NODE_CENTRAL_API_URL"))
    require(central_host is not None, "Node Central authority is not a canonical https origin")
    require(central_host != hostname, "Node Central authority must be the public Central origin the apps are built with, not the bundle's tailnet address")
    for service in services.values():
        for key, value in service.get("environment", {}).items():
            if re.search(r"(PASSWORD|DATABASE_URL|PEPPER|MASTER_KEY|TLS_KEY|PRIVATE.*KEY|SIGNING|REPLAY|SECRET)", key) and not (key.endswith("_FILE") or key.endswith("_VERSION") or key.endswith("_KEY_ID")):
                fail("raw secret-shaped environment input is forbidden")
    pg_volumes, central_volumes, node_volumes = postgres.get("volumes", []), central.get("volumes", []), node.get("volumes", [])
    validate_bind_targets("postgres", pg_volumes, {"/var/lib/postgresql", "/docker-entrypoint-initdb.d", "/run/secrets/postgres-superuser-password", "/run/secrets/postgres-server.key", "/run/plainpost-public/postgres-ca.pem", "/run/plainpost-public/postgres-server.crt", "/run/secrets/central-db-password", "/run/secrets/node-db-password", "/run/secrets/backup-db-password", "/run/secrets/restore-admin-db-password", "/run/secrets/restore-stage-db-password"}, {"/var/lib/postgresql"})
    validate_bind_targets("central", central_volumes, {"/run/secrets/central-database-url", "/run/secrets/central-rate-limit-pepper", "/run/secrets/central-apns-signing-key.p8", "/run/secrets/central-notification-token-keyring", "/run/secrets/central-tls.key", "/run/plainpost-public/central-tls.crt", "/run/plainpost-public/postgres-ca.pem", "/run/secrets/account-identity-pepper", "/run/secrets/account-pagination-keys.json", "/run/plainpost-public/account-offline-root.pub", "/run/plainpost-public/account-manifest.json"}, set())
    validate_bind_targets("sync-node", node_volumes, {"/run/secrets/node-google-calendar-oauth-client-secret", "/var/lib/plainpost", "/var/lib/plainpost/attachments", "/var/lib/plainpost/backups", "/var/lib/plainpost/receipts", "/run/secrets/node-database-url", "/run/secrets/node-restore-admin-database-url", "/run/secrets/node-restore-stage-database-url", "/run/secrets/node-master-key", "/run/secrets/node-backup-key", "/run/secrets/node-tls.key", "/run/secrets/node-bootstrap-verifier.json", "/run/plainpost-public/node-tls.crt", "/run/plainpost-public/postgres-ca.pem", "/run/plainpost-public/account-manifest.json", "/run/plainpost-public/account-offline-root.pub"}, {"/var/lib/plainpost", "/var/lib/plainpost/attachments", "/var/lib/plainpost/backups", "/var/lib/plainpost/receipts"})
    roots = [target_root(pg_volumes, "/var/lib/postgresql"), posixpath.dirname(posixpath.dirname(target_root(pg_volumes, "/docker-entrypoint-initdb.d"))), leaf_root(pg_volumes + central_volumes + node_volumes, "/run/secrets/"), leaf_root(pg_volumes + central_volumes + node_volumes, "/run/plainpost-public/"), target_root(node_volumes, "/var/lib/plainpost"), target_root(node_volumes, "/var/lib/plainpost/attachments"), target_root(node_volumes, "/var/lib/plainpost/backups"), target_root(node_volumes, "/var/lib/plainpost/receipts")]
    secret_root, public_root = roots[2], roots[3]
    validate_leaf_sources(pg_volumes + central_volumes + node_volumes, "/run/secrets/", secret_root)
    validate_leaf_sources(pg_volumes + central_volumes + node_volumes, "/run/plainpost-public/", public_root)
    for root in roots:
        if native_tls_fixture:
            require(isinstance(root, str) and root.startswith("/private/tmp/plainpost-native-tls-fixture-") and posixpath.normpath(root) == root, "native TLS fixture root must be a normalized disposable private tmp path")
        else:
            require(isinstance(root, str) and root.startswith("/mnt/cache/") and posixpath.normpath(root) == root, "host root must be an absolute normalized physical-cache path")
    for index, first in enumerate(roots):
        for second in roots[index + 1:]:
            require(posixpath.commonpath((first, second)) not in (first, second), "host roots must be distinct and non-overlapping")


if len(sys.argv) == 4:
    native_tls_fixture = False
elif len(sys.argv) == 5 and sys.argv[4] in {"0", "1"}:
    native_tls_fixture = sys.argv[4] == "1"
else:
    fail("validator invocation is invalid")
with open(sys.argv[1], encoding="utf-8") as stream:
    document = json.load(stream)
    validate(document, native_tls_fixture)
with open(sys.argv[2], encoding="utf-8") as stream:
    compose_source = stream.read()
    require(not re.search(r"\$\{PLAINPOST_[A-Z0-9_]+(?::-|-)", compose_source), "required Compose interpolation may not have a default")
    validate_source_binds(compose_source, document)

with open(sys.argv[3], encoding="utf-8") as stream:
    keys = []
    for line in stream:
        line = line.strip()
        if line and not line.startswith("#"):
            key, separator, _ = line.partition("=")
            require(bool(separator) and re.fullmatch(r"PLAINPOST_[A-Z0-9_]+", key), "environment example contains an invalid entry")
            keys.append(key)
    require(len(keys) == len(set(keys)) and set(keys) == EXAMPLE_ENV, "environment example key set is invalid")
