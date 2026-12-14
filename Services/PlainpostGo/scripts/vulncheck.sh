#!/usr/bin/env bash
# Fails on any reachable Go vulnerability in the services module.
set -euo pipefail
cd "$(dirname "$0")/.."
test -n "$(go list ./...)"
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
