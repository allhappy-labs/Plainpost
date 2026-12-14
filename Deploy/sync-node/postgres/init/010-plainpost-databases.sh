#!/usr/bin/env bash
set -euo pipefail
IFS=$'\n\t'
umask 077

init_failure() {
	printf '%s\n' 'plainpost PostgreSQL initialization failed' >&2
	exit 1
}

read_credential() {
	local environment_name=$1
	local destination_name=$2
	local path=${!environment_name:-}
	local descriptor_path fd descriptor_metadata pathname_metadata
	local file_type mode owner links device inode bytes value

	[[ -n "$path" && ! -L "$path" && -f "$path" ]] || init_failure
	exec {fd}<"$path" || init_failure
	descriptor_path="/proc/$$/fd/$fd"
	descriptor_metadata=$(stat -L -c '%F:%a:%u:%h:%d:%i:%s' "$descriptor_path") || init_failure
	pathname_metadata=$(stat -c '%F:%a:%u:%h:%d:%i:%s' "$path") || init_failure
	IFS=: read -r file_type mode owner links device inode bytes <<<"$descriptor_metadata" || init_failure
	[[ "$file_type" == 'regular file' && "$mode" == 600 && "$owner" == "$EUID" && "$links" == 1 ]] || init_failure
	[[ "$device" =~ ^[0-9]+$ && "$inode" =~ ^[0-9]+$ && "$bytes" =~ ^[0-9]+$ ]] || init_failure
	[[ "$descriptor_metadata" == "$pathname_metadata" && ! -L "$path" && -f "$path" ]] || init_failure
	((bytes >= 32 && bytes <= 128)) || init_failure
	IFS= read -r -N "$bytes" value <&"$fd" || [[ ${#value} -eq "$bytes" ]] || init_failure
	exec {fd}<&- || init_failure
	[[ ${#value} -eq $bytes ]] || init_failure
	[[ "$value" =~ ^[A-Za-z0-9._~%+=,:@-]{32,128}$ ]] || init_failure
	printf -v "$destination_name" '%s' "$value"
	unset value
}

read_credential PLAINPOST_CENTRAL_DB_PASSWORD_FILE central_password
read_credential PLAINPOST_NODE_DB_PASSWORD_FILE node_password
read_credential PLAINPOST_BACKUP_DB_PASSWORD_FILE backup_password
read_credential PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE restore_admin_password
read_credential PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE restore_stage_password

{
	printf "\\set central_password '%s'\n" "$central_password"
	printf "\\set node_password '%s'\n" "$node_password"
	printf "\\set backup_password '%s'\n" "$backup_password"
	printf "\\set restore_admin_password '%s'\n" "$restore_admin_password"
	printf "\\set restore_stage_password '%s'\n" "$restore_stage_password"
	cat <<'SQL'
CREATE ROLE plainpost_central
  LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS
  PASSWORD :'central_password';
CREATE ROLE plainpost_sync_node
  LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS
  PASSWORD :'node_password';
CREATE ROLE plainpost_backup
  LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS
  PASSWORD :'backup_password';
CREATE ROLE plainpost_restore_admin
  LOGIN NOSUPERUSER CREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS
  PASSWORD :'restore_admin_password';
CREATE ROLE plainpost_restore_stage
  LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS
  PASSWORD :'restore_stage_password';

CREATE DATABASE plainpost_central TEMPLATE template0 ENCODING 'UTF8';
CREATE DATABASE plainpost_sync_node TEMPLATE template0 ENCODING 'UTF8';
SQL
} | psql -X -q --username="${POSTGRES_USER:-postgres}" --dbname=postgres -v ON_ERROR_STOP=1 || init_failure

unset central_password node_password backup_password restore_admin_password restore_stage_password
