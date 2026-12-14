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
)

// This catches a policy split where one runner validates or redacts a URL
// differently from the other. In particular, removing the child-only
// PGPASSWORD assignment must make this test fail.
func TestPostgresDumpAndRestoreShareAcceptedURLPolicyAndChildEnvironment(t *testing.T) {
	t.Setenv("PGPASSWORD", "inherited-secret")
	sslModes := []string{"", "disable", "allow", "prefer", "require", "verify-ca", "verify-full"}
	for _, password := range []string{"", ":url-secret"} {
		for _, sslMode := range sslModes {
			t.Run(fmt.Sprintf("password=%t/sslmode=%q", password != "", sslMode), func(t *testing.T) {
				url := "postgres://node" + password + "@db.example.test:5432/plainpost"
				if sslMode != "" {
					url += "?sslmode=" + sslMode
				}

				for _, runner := range []struct {
					name string
					run  func(func(context.Context, string, ...string) *exec.Cmd) error
				}{
					{"dump", func(factory func(context.Context, string, ...string) *exec.Cmd) error {
						return (PostgresDump{URL: url, commandFactory: factory}).Dump(context.Background(), io.Discard)
					}},
					{"restore", func(factory func(context.Context, string, ...string) *exec.Cmd) error {
						return (PostgresRestore{URL: url, commandFactory: factory}).Restore(context.Background(), bytes.NewBufferString("PGDMP"))
					}},
				} {
					t.Run(runner.name, func(t *testing.T) {
						var calls [][]string
						var commands []*exec.Cmd
						err := runner.run(func(_ context.Context, binary string, args ...string) *exec.Cmd {
							calls = append(calls, append([]string{binary}, args...))
							mode := "run"
							if len(args) == 1 && args[0] == "--version" {
								mode = "version-" + binary
							}
							command := exec.Command(os.Args[0], "-test.run=TestPostgresAuthorityHelperProcess", "--", mode)
							commands = append(commands, command)
							return command
						})
						if err != nil {
							t.Fatal("accepted URL rejected")
						}
						if len(calls) != 2 || len(commands) != 2 {
							t.Fatalf("expected two commands, calls=%d commands=%d", len(calls), len(commands))
						}
						argv := strings.Join(calls[1], " ")
						if strings.Contains(argv, "url-secret") || !strings.Contains(argv, "postgres://node@db.example.test:5432/plainpost") {
							t.Fatalf("child argv = %q", argv)
						}
						if sslMode != "" && !strings.Contains(argv, "sslmode="+sslMode) {
							t.Fatalf("child argv = %q, missing sslmode %q", argv, sslMode)
						}
						if containsPGPassword(commands[0].Env) {
							t.Fatal("version probe inherited PGPASSWORD")
						}
						if password == "" && containsPGPassword(commands[1].Env) {
							t.Fatal("passwordless child has PGPASSWORD")
						}
						if password != "" && !containsEnv(commands[1].Env, "PGPASSWORD=url-secret") {
							t.Fatal("password was not confined to the child environment")
						}
					})
				}
			})
		}
	}

}

// url.URL decodes escaped userinfo and paths. These controls must be rejected
// before a direct child or stage administration connection is constructed.
func TestPostgresDumpAndRestoreRejectDecodedControlAuthorityMutations(t *testing.T) {
	for _, control := range []string{"%0A", "%0D", "%00"} {
		for _, mutation := range []struct {
			name string
			url  string
		}{
			{"username", "postgres://node" + control + "@db.example.test/plainpost"},
			{"password", "postgres://node:secret" + control + "@db.example.test/plainpost"},
			{"database", "postgres://node@db.example.test/plain" + control + "post"},
			{"host", "postgres://node@db" + control + ".example.test/plainpost"},
			{"sslmode", "postgres://node@db.example.test/plainpost?sslmode=require" + control},
		} {
			t.Run(mutation.name+"-"+control, func(t *testing.T) {
				assertNoPostgresRunnerExecution(t, PostgresDump{URL: mutation.url}, PostgresRestore{URL: mutation.url})
			})
		}
	}
}

func TestPostgresStageFactoryRejectsDecodedControlsBeforeOpeningAdmin(t *testing.T) {
	for _, control := range []string{"%0A", "%0D", "%00"} {
		for _, test := range []struct {
			name     string
			adminURL string
			stageURL string
		}{
			{"admin-username", "postgres://admin" + control + "@db.example.test/postgres", "postgres://node@db.example.test/plainpost"},
			{"stage-password", "postgres://admin@db.example.test/postgres", "postgres://node:secret" + control + "@db.example.test/plainpost"},
			{"stage-database", "postgres://admin@db.example.test/postgres", "postgres://node@db.example.test/plain" + control + "post"},
		} {
			t.Run(test.name+"-"+control, func(t *testing.T) {
				opened := false
				factory := PostgresStageFactory{AdminURL: test.adminURL, StageURL: test.stageURL, adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
					opened = true
					return nil, nil
				}}
				if _, err := factory.Create(context.Background(), "restore_0123456789abcdef0123456789abcdef"); err == nil {
					t.Fatal("Create accepted decoded control input")
				}
				if opened {
					t.Fatal("Create opened administration for decoded control input")
				}
			})
		}
	}
}

func TestPostgresRunnersRedactCredentialFromVersionAndRunFailures(t *testing.T) {
	const canary = "password-canary"
	for _, phase := range []string{"version", "run"} {
		for _, runner := range []struct {
			name string
			run  func(func(context.Context, string, ...string) *exec.Cmd) error
		}{
			{"dump", func(factory func(context.Context, string, ...string) *exec.Cmd) error {
				return (PostgresDump{URL: "postgres://node:" + canary + "@db.example.test/plainpost", commandFactory: factory}).Dump(context.Background(), io.Discard)
			}},
			{"restore", func(factory func(context.Context, string, ...string) *exec.Cmd) error {
				return (PostgresRestore{URL: "postgres://node:" + canary + "@db.example.test/plainpost", commandFactory: factory}).Restore(context.Background(), bytes.NewBufferString("PGDMP"))
			}},
		} {
			t.Run(runner.name+"-"+phase, func(t *testing.T) {
				err := runner.run(func(_ context.Context, binary string, arguments ...string) *exec.Cmd {
					mode := "redaction-run-fail"
					if len(arguments) == 1 && arguments[0] == "--version" {
						if phase == "version" {
							mode = "redaction-version-fail"
						} else {
							mode = "version-" + binary
						}
					}
					return exec.Command(os.Args[0], "-test.run=TestPostgresAuthorityHelperProcess", "--", mode)
				})
				if err == nil {
					t.Fatal("runner accepted injected child failure")
				}
				if strings.Contains(err.Error(), canary) {
					t.Fatal("runner error exposed URL credential")
				}
			})
		}
	}
}

func TestPostgresStageFactoryRedactsCredentialFromConfigurationAndOpenFailures(t *testing.T) {
	const canary = "password-canary"
	for _, test := range []struct {
		name    string
		factory PostgresStageFactory
	}{
		{"configuration", PostgresStageFactory{AdminURL: "postgres://admin:" + canary + "@db.example.test/postgres?sslmode=bogus", StageURL: "postgres://node@db.example.test/plainpost"}},
		{"open", PostgresStageFactory{AdminURL: "postgres://admin:" + canary + "@db.example.test/postgres", StageURL: "postgres://node@db.example.test/plainpost", adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
			return nil, errors.New(canary)
		}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := test.factory.Create(context.Background(), "restore_0123456789abcdef0123456789abcdef")
			if err == nil {
				t.Fatal("Create accepted injected stage failure")
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatal("Create error exposed URL credential")
			}
		})
	}
}

// These are mutations of each shared input boundary. Each must be rejected
// before either runner tries to execute an external program.
func TestPostgresDumpAndRestoreRejectSharedAuthorityMutations(t *testing.T) {
	invalidURLs := []string{
		"mysql://node@db.example.test/plainpost",
		"postgres://node@/plainpost",
		"postgres://@db.example.test/plainpost",
		"postgres://node@db.example.test",
		"postgres://node@db.example.test/",
		"postgres://node@db.example.test/plainpost#fragment",
		"postgres://node@db.example.test/plainpost?sslmode=bogus",
		"postgres://node@db.example.test/plainpost?sslmode=require&sslmode=disable",
		"postgres://node@db.example.test/plainpost?sslmode=require&application_name=plainpost",
		"postgres://node@db.example.test/plainpost\n",
		"postgres://node@db.example.test/plainpost\x00",
	}
	for _, value := range invalidURLs {
		t.Run(fmt.Sprintf("url=%q", value), func(t *testing.T) {
			assertNoPostgresRunnerExecution(t,
				PostgresDump{URL: value},
				PostgresRestore{URL: value},
			)
		})
	}
	for _, mutation := range []struct {
		name   string
		binary string
		prefix []string
	}{
		{"binary-nul", "pg_dump\x00", nil},
		{"empty-prefix-element", "", []string{""}},
		{"nul-prefix-element", "", []string{"direct-wrapper", "\x00"}},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			assertNoPostgresRunnerExecution(t,
				PostgresDump{URL: "postgres://node@db.example.test/plainpost", Binary: mutation.binary, CommandPrefix: mutation.prefix},
				PostgresRestore{URL: "postgres://node@db.example.test/plainpost", Binary: mutation.binary, CommandPrefix: mutation.prefix},
			)
		})
	}
}

func TestPostgresStageFactoryRejectsSharedAuthorityMutationsBeforeOpeningAdmin(t *testing.T) {
	for _, test := range []struct {
		name     string
		adminURL string
		stageURL string
		prefix   []string
	}{
		{"admin-url", "postgres://admin@db.example.test/postgres?sslmode=bogus", "postgres://node@db.example.test/plainpost", nil},
		{"stage-url", "postgres://admin@db.example.test/postgres", "postgres://node@db.example.test/plainpost#fragment", nil},
		{"prefix", "postgres://admin@db.example.test/postgres", "postgres://node@db.example.test/plainpost", []string{""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			opened := false
			factory := PostgresStageFactory{AdminURL: test.adminURL, StageURL: test.stageURL, CommandPrefix: test.prefix, adminOpen: func(context.Context, string) (postgresAdminExecutor, error) {
				opened = true
				return nil, nil
			}}
			if _, err := factory.Create(context.Background(), "restore_0123456789abcdef0123456789abcdef"); err == nil {
				t.Fatal("Create accepted invalid shared authority input")
			}
			if opened {
				t.Fatal("Create opened PostgreSQL administration for invalid shared authority input")
			}
		})
	}
}

func assertNoPostgresRunnerExecution(t *testing.T, dump PostgresDump, restore PostgresRestore) {
	t.Helper()
	dump.commandFactory = func(context.Context, string, ...string) *exec.Cmd {
		t.Fatal("dump attempted execution for invalid authority input")
		return nil
	}
	restore.commandFactory = func(context.Context, string, ...string) *exec.Cmd {
		t.Fatal("restore attempted execution for invalid authority input")
		return nil
	}
	if err := dump.Dump(context.Background(), io.Discard); err == nil {
		t.Fatal("Dump accepted invalid shared authority input")
	}
	if err := restore.Restore(context.Background(), bytes.NewBufferString("PGDMP")); err == nil {
		t.Fatal("Restore accepted invalid shared authority input")
	}
}

func containsPGPassword(values []string) bool {
	for _, value := range values {
		if strings.HasPrefix(value, "PGPASSWORD=") {
			return true
		}
	}
	return false
}

func TestPostgresAuthorityHelperProcess(t *testing.T) {
	if len(os.Args) < 2 || os.Args[len(os.Args)-2] != "--" {
		return
	}
	switch mode := os.Args[len(os.Args)-1]; {
	case strings.HasPrefix(mode, "version-"):
		if os.Getenv("PGPASSWORD") != "" {
			os.Exit(20)
		}
		if strings.TrimPrefix(mode, "version-") == "pg_restore" {
			_, _ = os.Stdout.WriteString("pg_restore (PostgreSQL) 18.6\n")
		} else {
			_, _ = os.Stdout.WriteString("pg_dump (PostgreSQL) 18.6\n")
		}
	case mode == "run":
		if os.Getenv("PGPASSWORD") == "inherited-secret" {
			os.Exit(21)
		}
	case mode == "redaction-version-fail", mode == "redaction-run-fail":
		os.Exit(22)
	}
	os.Exit(0)
}
