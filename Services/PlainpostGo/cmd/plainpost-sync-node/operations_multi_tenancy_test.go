package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// With PLAINPOST_NODE_TENANCY=multi every operations command but migrate is
// refused with a fixed message before it opens the database: they would
// open it in single mode.
func TestOperationsCommandsRefuseMultiTenancy(t *testing.T) {
	t.Setenv("PLAINPOST_NODE_TENANCY", "multi")
	called := ""
	fail := func(name string) { called = name }
	runners := operationsCommandRunners{
		erase:                func(context.Context, io.Reader, io.Writer) error { fail("erase"); return nil },
		attestExternalCopies: func(context.Context, io.Reader, io.Writer) error { fail("attest"); return nil },
		status:               func(context.Context, io.Writer) error { fail("status"); return nil },
		unblock:              func(context.Context, operationsUnblockTarget, io.Writer) error { fail("unblock"); return nil },
		admitDevice:          func(context.Context, *account.PersonID, io.Writer) error { fail("admit"); return nil },
		removeDevice:         func(context.Context, identity.DeviceID, io.Writer) error { fail("remove"); return nil },
		migrate:              func(context.Context, io.Writer) error { fail("migrate"); return nil },
	}
	run := func(args ...string) error {
		return runOperationsCommandWithTerminalInputAndRunners(context.Background(), args, strings.NewReader(""), &strings.Builder{}, func(io.Reader) bool { return true }, func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("")), nil
		}, runners)
	}
	for _, args := range [][]string{
		{"status"},
		{"backup"},
		{"unblock-mailbox", "--account", "80000000-0000-4000-8000-000000000001"},
		{"remove-device", "80000000-0000-4000-8000-000000000003"},
		{"admit-device"},
		{"erase"},
		{"attest-external-copies"},
		{"restore"},
	} {
		called = ""
		err := run(args...)
		if !errors.Is(err, errOperationsMultiTenancy) || err.Error() != operationsMultiTenancyMessage {
			t.Fatalf("operations %v in multi mode = %v; want the fixed refusal", args, err)
		}
		if called != "" {
			t.Fatalf("operations %v in multi mode reached the %s runner", args, called)
		}
		diagnostic, ok := operationsFailureDiagnostic(args, err)
		if want := "ERROR operations-" + args[0] + " " + operationsMultiTenancyMessage; !ok || diagnostic != want {
			t.Fatalf("diagnostic for %v = %q, %t; want %q", args, diagnostic, ok, want)
		}
	}
	called = ""
	if err := run("migrate"); err != nil || called != "migrate" {
		t.Fatalf("operations migrate in multi mode = %v (runner %q); want it run", err, called)
	}
}

// An unknown command stays unknown in multi mode, so its name is never echoed.
func TestOperationsUnknownCommandInMultiTenancy(t *testing.T) {
	t.Setenv("PLAINPOST_NODE_TENANCY", "multi")
	err := runOperationsCommandWithTerminalInputAndRunners(context.Background(), []string{"no-such-command"}, strings.NewReader(""), &strings.Builder{}, func(io.Reader) bool { return true }, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("")), nil
	}, operationsCommandRunners{})
	if err == nil || err.Error() != "unknown operations command" {
		t.Fatalf("unknown command in multi mode = %v", err)
	}
}

// With PLAINPOST_NODE_TENANCY=multi, tenant-export, tenant-import and
// tenant-remove-moved run (they are multi-mode commands); erase is still
// refused, with the message naming the four multi-mode commands. Their
// arguments are exact.
func TestOperationsTenantExportRunsInMultiMode(t *testing.T) {
	if operationsMultiTenancyMessage != "this operations command is unavailable when PLAINPOST_NODE_TENANCY=multi; only migrate, tenant-export, tenant-import and tenant-remove-moved run in multi mode" {
		t.Fatalf("multi-mode refusal = %q", operationsMultiTenancyMessage)
	}
	t.Setenv("PLAINPOST_NODE_TENANCY", "multi")
	const id = "80000000-0000-4000-8000-000000000001"
	var exported, imported, removed []string
	runners := operationsCommandRunners{
		tenantRemoveMoved: func(_ context.Context, tenantID tenant.ID, origin string, confirmation tenantRemoveConfirmation, _ io.Writer) error {
			removed = append(removed, tenantID.String(), origin, confirmation.importReceipt, confirmation.restoreArchive)
			return nil
		},
		erase: func(context.Context, io.Reader, io.Writer) error { t.Fatal("erase ran in multi mode"); return nil },
		tenantExport: func(_ context.Context, tenantID tenant.ID, out string, _ io.Writer) error {
			exported = append(exported, tenantID.String(), out)
			return nil
		},
		tenantImport: func(_ context.Context, in string, _ io.Writer) error {
			imported = append(imported, in)
			return nil
		},
	}
	run := func(args ...string) error {
		return runOperationsCommandWithTerminalInputAndRunners(context.Background(), args, strings.NewReader(""), &strings.Builder{}, func(io.Reader) bool { return true }, func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("")), nil
		}, runners)
	}
	if err := run("tenant-export", "--tenant", id, "--out", "/tmp/a.tar"); err != nil || len(exported) != 2 || exported[0] != id || exported[1] != "/tmp/a.tar" {
		t.Fatalf("tenant-export in multi mode = %v (%v)", err, exported)
	}
	if err := run("tenant-import", "--in", "/tmp/a.tar"); err != nil || len(imported) != 1 || imported[0] != "/tmp/a.tar" {
		t.Fatalf("tenant-import in multi mode = %v (%v)", err, imported)
	}
	if err := run("tenant-remove-moved", "--tenant", id, "--origin", "https://a-host.tail0000.ts.net", "--import-receipt", "abc"); err != nil || len(removed) != 4 || removed[0] != id || removed[1] != "https://a-host.tail0000.ts.net" || removed[2] != "abc" || removed[3] != "" {
		t.Fatalf("tenant-remove-moved in multi mode = %v (%v)", err, removed)
	}
	removed = nil
	if err := run("tenant-remove-moved", "--tenant", id, "--origin", "https://a-host.tail0000.ts.net", "--restore-archive", "/a/file"); err != nil || len(removed) != 4 || removed[2] != "" || removed[3] != "/a/file" {
		t.Fatalf("tenant-remove-moved with a restore archive = %v (%v)", err, removed)
	}
	if err := run("erase"); !errors.Is(err, errOperationsMultiTenancy) || err.Error() != operationsMultiTenancyMessage {
		t.Fatalf("erase in multi mode = %v", err)
	}
	for _, args := range [][]string{
		{"tenant-export"},
		{"tenant-export", "--tenant", id},
		{"tenant-export", "--tenant", "not-a-uuid", "--out", "/tmp/a.tar"},
		{"tenant-export", "--tenant", id, "--out", ""},
		{"tenant-export", "--out", "/tmp/a.tar", "--tenant", id, "--extra"},
		{"tenant-import"},
		{"tenant-import", "--in", ""},
		{"tenant-import", "--out", "/tmp/a.tar"},
		{"tenant-remove-moved"},
		{"tenant-remove-moved", "--tenant"},
		{"tenant-remove-moved", "--tenant", id},
		{"tenant-remove-moved", "--tenant", id, "--origin"},
		{"tenant-remove-moved", "--tenant", id, "--origin", ""},
		{"tenant-remove-moved", "--tenant", "not-a-uuid", "--origin", "https://a-host.tail0000.ts.net"},
		{"tenant-remove-moved", "--tenant", "8000000A-0000-4000-8000-00000000000A", "--origin", "https://a-host.tail0000.ts.net"},
		{"tenant-remove-moved", "--tenant", id, "--origin", "https://a-host.tail0000.ts.net"},
		{"tenant-remove-moved", "--tenant", id, "--origin", "https://a-host.tail0000.ts.net", "--force"},
		{"tenant-remove-moved", "--tenant", id, "--origin", "https://a-host.tail0000.ts.net", "--force", "x"},
		{"tenant-remove-moved", "--tenant", id, "--origin", "https://a-host.tail0000.ts.net", "--import-receipt"},
		{"tenant-remove-moved", "--tenant", id, "--origin", "https://a-host.tail0000.ts.net", "--import-receipt", ""},
		{"tenant-remove-moved", "--tenant", id, "--origin", "https://a-host.tail0000.ts.net", "--restore-archive", ""},
		{"tenant-remove-moved", "--tenant", id, "--origin", "https://a-host.tail0000.ts.net", "--import-receipt", "a", "--restore-archive", "b"},
		{"tenant-remove-moved", "--id", id, "--origin", "https://a-host.tail0000.ts.net"},
	} {
		exported, imported, removed = nil, nil, nil
		if err := run(args...); err == nil || len(exported) != 0 || len(imported) != 0 || len(removed) != 0 {
			t.Errorf("operations %v = %v (ran: %v %v %v); want a usage error", args, err, exported, imported, removed)
		}
	}
}
