package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func TestPostgresDumpRedactsPasswordFromArgumentsAndErrors(t *testing.T) {
	var calls [][]string
	var commands []*exec.Cmd
	dump := PostgresDump{URL: "postgres://alice:secret-password@example.test:5432/plainpost", commandFactory: func(_ context.Context, binary string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{binary}, args...))
		mode := "fail"
		if len(args) == 1 && args[0] == "--version" {
			mode = "version"
		}
		command := exec.Command(os.Args[0], "-test.run=TestPostgresDumpHelperProcess", "--", mode)
		commands = append(commands, command)
		return command
	}}
	err := dump.Dump(context.Background(), io.Discard)
	if err == nil {
		t.Fatal("dump unexpectedly succeeded")
	}
	if strings.Contains(err.Error(), "secret-password") {
		t.Fatalf("password leaked in error: %v", err)
	}
	for _, call := range calls {
		if strings.Contains(strings.Join(call, " "), "secret-password") {
			t.Fatalf("password leaked in argv: %v", call)
		}
	}
	if len(commands) != 2 || !containsEnv(commands[1].Env, "PGPASSWORD=secret-password") {
		t.Fatal("password was not confined to dump child environment")
	}
}

func TestPostgresDumpPreservesAllowlistedSSLModeWithoutPassword(t *testing.T) {
	var calls [][]string
	dump := PostgresDump{URL: "postgres://alice:secret-password@example.test/plainpost?sslmode=require", commandFactory: func(_ context.Context, binary string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{binary}, args...))
		mode := "fail"
		if len(args) == 1 && args[0] == "--version" {
			mode = "version"
		}
		return exec.Command(os.Args[0], "-test.run=TestPostgresDumpHelperProcess", "--", mode)
	}}
	_ = dump.Dump(context.Background(), io.Discard)
	if len(calls) != 2 || !strings.Contains(strings.Join(calls[1], " "), "sslmode=require") || strings.Contains(strings.Join(calls[1], " "), "secret-password") {
		t.Fatalf("dump argv = %v", calls)
	}
}

func TestPostgresDumpRejectsNonAllowlistedQueries(t *testing.T) {
	for _, raw := range []string{"sslmode=bogus", "sslmode=require&sslmode=disable", "sslmode=require&password=secret", "application_name=plainpost"} {
		if err := (PostgresDump{URL: "postgres://alice@example.test/plainpost?" + raw}).Dump(context.Background(), io.Discard); err == nil {
			t.Fatalf("accepted query %q", raw)
		}
	}
}

func TestPostgresDumpRejectsOversizedOrMalformedVersionOutput(t *testing.T) {
	for _, mode := range []string{"oversized", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			dump := PostgresDump{URL: "postgres://alice@example.test/plainpost", commandFactory: func(_ context.Context, _ string, _ ...string) *exec.Cmd {
				command := exec.Command(os.Args[0], "-test.run=TestPostgresDumpHelperProcess", "--", mode)
				return command
			}}
			if err := dump.Dump(context.Background(), io.Discard); err == nil || strings.Contains(err.Error(), "stdout") {
				t.Fatalf("version error = %v", err)
			}
		})
	}
}

func TestPostgresDumpVersionAcceptsOnlyPostgreSQL18Client(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		wantErr bool
	}{
		{name: "supported-major", mode: "policy-supported", wantErr: false},
		{name: "previous-major", mode: "policy-previous", wantErr: true},
		{name: "future-major", mode: "policy-future", wantErr: true},
		{name: "malformed", mode: "policy-malformed", wantErr: true},
		{name: "empty", mode: "policy-empty", wantErr: true},
		{name: "command-failure", mode: "policy-failure", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dump := PostgresDump{URL: "postgres://alice@example.test/plainpost", commandFactory: func(_ context.Context, _ string, args ...string) *exec.Cmd {
				phase := "run"
				if len(args) == 1 && args[0] == "--version" {
					phase = "version"
				}
				return exec.Command(os.Args[0], "-test.run=TestPostgresDumpHelperProcess", "--", test.mode, phase)
			}}
			err := dump.Dump(context.Background(), io.Discard)
			if (err != nil) != test.wantErr {
				t.Fatalf("Dump() error = %v, wantErr %t", err, test.wantErr)
			}
		})
	}
}

func TestPostgresDumpVersionAcceptsProductionAbsoluteBinaryPath(t *testing.T) {
	dump := PostgresDump{
		URL:    "postgres://alice@example.test/plainpost",
		Binary: "/usr/bin/pg_dump",
		commandFactory: func(_ context.Context, _ string, args ...string) *exec.Cmd {
			phase := "run"
			if len(args) == 1 && args[0] == "--version" {
				phase = "version"
			}
			return exec.Command(os.Args[0], "-test.run=TestPostgresDumpHelperProcess", "--", "policy-supported", phase)
		},
	}
	if err := dump.Dump(context.Background(), io.Discard); err != nil {
		t.Fatalf("Dump() with production binary path = %v", err)
	}
}

func TestPostgresDumpVersionRejectsMismatchedToolBanner(t *testing.T) {
	dump := PostgresDump{
		URL:    "postgres://alice@example.test/plainpost",
		Binary: "/usr/bin/pg_restore",
		commandFactory: func(_ context.Context, _ string, args ...string) *exec.Cmd {
			phase := "run"
			if len(args) == 1 && args[0] == "--version" {
				phase = "version"
			}
			return exec.Command(os.Args[0], "-test.run=TestPostgresDumpHelperProcess", "--", "policy-spoof", phase)
		},
	}
	if err := dump.Dump(context.Background(), io.Discard); err == nil {
		t.Fatal("Dump() accepted a pg_restore banner for a pg_dump operation")
	}
}

func TestPostgresDumpRejectsMalformedURLAndPrefix(t *testing.T) {
	for _, dump := range []PostgresDump{{URL: "postgres://alice@example.test"}, {URL: "postgres://alice@example.test/db#fragment"}, {URL: "postgres://alice@example.test/db", CommandPrefix: []string{""}}} {
		if err := dump.Dump(context.Background(), io.Discard); err == nil {
			t.Fatalf("accepted %#v", dump)
		}
	}
}

func TestPostgresDumpHelperProcess(t *testing.T) {
	separator := -1
	for index := len(os.Args) - 1; index >= 0; index-- {
		if os.Args[index] == "--" {
			separator = index
			break
		}
	}
	if separator < 0 || len(os.Args) <= separator+1 {
		return
	}
	mode := os.Args[separator+1]
	phase := ""
	if len(os.Args) > separator+2 {
		phase = os.Args[separator+2]
	}
	if mode == "policy-supported" || mode == "policy-previous" || mode == "policy-future" || mode == "policy-malformed" || mode == "policy-empty" || mode == "policy-failure" || mode == "policy-spoof" {
		if phase != "version" {
			if mode == "policy-supported" || mode == "policy-spoof" {
				fmt.Fprint(os.Stdout, "PGDMP")
				os.Exit(0)
			}
			os.Exit(1)
		}
		switch mode {
		case "policy-supported":
			fmt.Fprint(os.Stdout, "pg_dump (PostgreSQL) 18.6\n")
		case "policy-previous":
			fmt.Fprint(os.Stdout, "pg_dump (PostgreSQL) 17.11\n")
		case "policy-future":
			fmt.Fprint(os.Stdout, "pg_dump (PostgreSQL) 19.0\n")
		case "policy-malformed":
			fmt.Fprint(os.Stdout, "not a pg_dump\n")
		case "policy-empty":
		case "policy-failure":
			fmt.Fprint(os.Stdout, "pg_dump (PostgreSQL) 18.6\n")
			os.Exit(1)
		case "policy-spoof":
			fmt.Fprint(os.Stdout, "pg_restore (PostgreSQL) 18.6\n")
		}
		os.Exit(0)
	}
	switch os.Args[len(os.Args)-1] {
	case "version":
		fmt.Fprint(os.Stdout, "pg_dump (PostgreSQL) 18.6\n")
		os.Exit(0)
	case "fail":
		fmt.Fprint(os.Stdout, "pg_dump (PostgreSQL) 18.6\n")
		os.Exit(1)
	case "oversized":
		fmt.Fprint(os.Stdout, strings.Repeat("x", postgresVersionOutputLimit+1))
		os.Exit(0)
	case "malformed":
		fmt.Fprint(os.Stdout, "not a pg_dump\n")
		os.Exit(0)
	default:
		_, _ = io.Copy(os.Stdout, bytes.NewReader(nil))
		os.Exit(1)
	}
}

func containsEnv(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

var _ = errors.Is

// TestPostgresDumpTenantRunsUnderRowSecurity proves the one session-level
// tenant setting: with Tenant the dump runs with --enable-row-security and
// exactly one PGOPTIONS carrying the tenant; an inherited PGOPTIONS never
// reaches a child; without Tenant the flags stay as before.
func TestPostgresDumpTenantRunsUnderRowSecurity(t *testing.T) {
	t.Setenv("PGOPTIONS", "-c row_security=off")
	id, err := tenant.ParseID("6f1c1d2e-3a4b-4c5d-8e6f-7a8b9c0d1e2f")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		tenant tenant.ID
		want   []string
		env    string
	}{
		{name: "tenant", tenant: id, want: []string{"--format=custom", "--no-owner", "--no-privileges", "--enable-row-security", "--dbname=postgres://alice@example.test/plainpost"}, env: "PGOPTIONS=-c plainpost.tenant_id=" + id.String()},
		{name: "no tenant", want: []string{"--format=custom", "--no-owner", "--no-privileges", "--dbname=postgres://alice@example.test/plainpost"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls [][]string
			var commands []*exec.Cmd
			var preflightOptions []string
			preflight := func(_ context.Context, config *pgx.ConnConfig, id tenant.ID) error {
				if id != test.tenant {
					t.Fatalf("preflight tenant = %s, want %s", id, test.tenant)
				}
				preflightOptions = append(preflightOptions, config.RuntimeParams["options"])
				return nil
			}
			dump := PostgresDump{URL: "postgres://alice@example.test/plainpost", Tenant: test.tenant, preflight: preflight, commandFactory: func(_ context.Context, _ string, args ...string) *exec.Cmd {
				calls = append(calls, args)
				mode := "fail"
				if len(args) == 1 && args[0] == "--version" {
					mode = "version"
				}
				command := exec.Command(os.Args[0], "-test.run=TestPostgresDumpHelperProcess", "--", mode)
				commands = append(commands, command)
				return command
			}}
			_ = dump.Dump(context.Background(), io.Discard)
			if test.env != "" && (len(preflightOptions) != 1 || "PGOPTIONS="+preflightOptions[0] != test.env) {
				t.Fatalf("preflight options = %v, want the dump's %q", preflightOptions, test.env)
			}
			if test.env == "" && len(preflightOptions) != 0 {
				t.Fatalf("dump without Tenant ran a preflight: %v", preflightOptions)
			}
			if len(calls) != 2 || strings.Join(calls[1], " ") != strings.Join(test.want, " ") {
				t.Fatalf("dump argv = %v, want %v", calls, test.want)
			}
			for index, command := range commands {
				var options []string
				for _, value := range command.Env {
					if strings.HasPrefix(value, "PGOPTIONS=") {
						options = append(options, value)
					}
				}
				want := 0
				if index == 1 && test.env != "" {
					want = 1
				}
				if len(options) != want || (want == 1 && options[0] != test.env) {
					t.Fatalf("command %d PGOPTIONS = %v, want %q", index, options, test.env)
				}
			}
		})
	}
}

// TestPostgresDumpRefusesWhenTenantPreflightFails proves a failed tenant
// preflight stops the dump before pg_dump runs, so an unverified dump never
// writes an archive.
func TestPostgresDumpRefusesWhenTenantPreflightFails(t *testing.T) {
	id, err := tenant.ParseID("6f1c1d2e-3a4b-4c5d-8e6f-7a8b9c0d1e2f")
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	dump := PostgresDump{URL: "postgres://alice@example.test/plainpost", Tenant: id,
		preflight: func(context.Context, *pgx.ConnConfig, tenant.ID) error {
			return fmt.Errorf("%w: the server did not apply the startup option", ErrPostgresDumpTenantUnverified)
		},
		commandFactory: func(_ context.Context, _ string, args ...string) *exec.Cmd {
			calls = append(calls, args)
			mode := "fail"
			if len(args) == 1 && args[0] == "--version" {
				mode = "version"
			}
			return exec.Command(os.Args[0], "-test.run=TestPostgresDumpHelperProcess", "--", mode)
		}}
	var archive bytes.Buffer
	err = dump.Dump(context.Background(), &archive)
	if !errors.Is(err, ErrPostgresDumpTenantUnverified) {
		t.Fatalf("Dump() = %v, want ErrPostgresDumpTenantUnverified", err)
	}
	if len(calls) != 1 || archive.Len() != 0 {
		t.Fatalf("pg_dump ran after a failed preflight: calls=%v archive=%d bytes", calls, archive.Len())
	}
	if strings.Contains(err.Error(), id.String()) {
		t.Fatalf("refusal names the tenant: %v", err)
	}
}
