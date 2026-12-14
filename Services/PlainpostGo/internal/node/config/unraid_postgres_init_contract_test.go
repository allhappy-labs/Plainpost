package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// This test protects the init entrypoint from the regression where an invalid
// mounted credential reaches psql, which can leak it through a command error.
func TestUnraidPostgresInitContractRejectsInvalidCredentialWithoutLeakingIt(t *testing.T) {
	repository := repositoryRoot(t)
	init := filepath.Join(repository, "Deploy", "sync-node", "postgres", "init", "010-plainpost-databases.sh")
	privileges := filepath.Join(repository, "Deploy", "sync-node", "postgres", "init", "020-plainpost-privileges.sql")
	for _, path := range []string{init, privileges} {
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			t.Fatalf("required PostgreSQL init asset is unavailable: %s", filepath.Base(path))
		}
	}

	secrets := t.TempDir()
	invalid := "synthetic invalid credential"
	paths := map[string]string{
		"PLAINPOST_CENTRAL_DB_PASSWORD_FILE":       filepath.Join(secrets, "central-password"),
		"PLAINPOST_NODE_DB_PASSWORD_FILE":          filepath.Join(secrets, "node-password"),
		"PLAINPOST_BACKUP_DB_PASSWORD_FILE":        filepath.Join(secrets, "backup-password"),
		"PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE": filepath.Join(secrets, "restore-admin-password"),
		"PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE": filepath.Join(secrets, "restore-stage-password"),
	}
	for name, path := range paths {
		value := strings.Repeat("a", 32)
		if name == "PLAINPOST_CENTRAL_DB_PASSWORD_FILE" {
			value = invalid
		}
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	command := exec.Command("bash", init)
	command.Env = append(os.Environ(),
		"PLAINPOST_CENTRAL_DB_PASSWORD_FILE="+paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"],
		"PLAINPOST_NODE_DB_PASSWORD_FILE="+paths["PLAINPOST_NODE_DB_PASSWORD_FILE"],
		"PLAINPOST_BACKUP_DB_PASSWORD_FILE="+paths["PLAINPOST_BACKUP_DB_PASSWORD_FILE"],
		"PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE="+paths["PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE"],
		"PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE="+paths["PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE"],
	)
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatal("init accepted an invalid mounted credential")
	}
	if strings.Contains(string(output), invalid) {
		t.Fatal("init leaked a mounted credential in its failure output")
	}
}

func TestUnraidPostgresPrivilegesGiveRestoreAdminNodeActivationAuthority(t *testing.T) {
	privileges := filepath.Join(repositoryRoot(t), "Deploy", "sync-node", "postgres", "init", "020-plainpost-privileges.sql")
	value, err := os.ReadFile(privileges)
	if err != nil {
		t.Fatal(err)
	}
	text := string(value)
	if !strings.Contains(text, "GRANT plainpost_sync_node TO plainpost_restore_admin WITH INHERIT TRUE, SET TRUE;") {
		t.Fatal("restore admin must inherit and assume runtime Node role during activation")
	}
	if strings.Contains(text, "GRANT plainpost_sync_node TO plainpost_restore_stage;") {
		t.Fatal("restore stage must not inherit node privileges after handoff")
	}
	if !strings.Contains(text, "GRANT plainpost_restore_stage TO plainpost_restore_admin WITH INHERIT TRUE, SET TRUE;") {
		t.Fatal("restore admin must inherit and assume restore stage role during cleanup")
	}
	if !strings.Contains(text, "GRANT CONNECT ON DATABASE plainpost_sync_node TO plainpost_restore_admin;") {
		t.Fatal("restore admin cannot purge the exact fixed database")
	}
	if !strings.Contains(text, "ALTER DATABASE plainpost_sync_node OWNER TO plainpost_restore_admin;") {
		t.Fatal("restore admin must own the fixed database for bounded maintenance")
	}
	if strings.Contains(text, "ALTER DATABASE plainpost_sync_node OWNER TO plainpost_sync_node;") {
		t.Fatal("runtime Node role must not own the database")
	}
}

// Mounted secret leaves are part of the bootstrap trust boundary. In
// particular, a permissive file or a second hard link must not be accepted
// just because the byte content is otherwise a valid password.
func TestUnraidPostgresInitContractRejectsUnsafeCredentialLeaves(t *testing.T) {
	repository := repositoryRoot(t)
	init := filepath.Join(repository, "Deploy", "sync-node", "postgres", "init", "010-plainpost-databases.sh")

	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, paths map[string]string)
	}{
		{
			name: "symbolic link",
			prepare: func(t *testing.T, paths map[string]string) {
				t.Helper()
				target := paths["PLAINPOST_NODE_DB_PASSWORD_FILE"]
				if err := os.Remove(paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"]); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"]); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "permissive mode",
			prepare: func(t *testing.T, paths map[string]string) {
				t.Helper()
				if err := os.Chmod(paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"], 0o640); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "hard link",
			prepare: func(t *testing.T, paths map[string]string) {
				t.Helper()
				if err := os.Link(paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"], paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"]+".extra-link"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "foreign owner",
			prepare: func(t *testing.T, paths map[string]string) {
				t.Helper()
				if os.Geteuid() != 0 {
					t.Skip("changing credential ownership requires an effective root test process")
				}
				if err := os.Chown(paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"], 1, -1); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths, sentinel := validCredentialFiles(t)
			tc.prepare(t, paths)
			output, err := runInitWithFakePSQL(t, init, paths, "")
			if err == nil {
				t.Fatal("init accepted an unsafe mounted credential leaf")
			}
			if strings.Contains(output, sentinel) {
				t.Fatal("init leaked a mounted credential in its failure output")
			}
		})
	}
}

// On Linux, replace the pathname precisely when the init script compares its
// already-open descriptor to the pathname. The checked-in entrypoint must
// reject that replacement instead of passing the replacement through to psql.
func TestUnraidPostgresInitContractRejectsCredentialReplacementAfterOpen(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("descriptor race contract requires Linux /proc")
	}
	repository := repositoryRoot(t)
	init := filepath.Join(repository, "Deploy", "sync-node", "postgres", "init", "010-plainpost-databases.sh")
	paths, sentinel := validCredentialFiles(t)
	replacement := paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"] + ".replacement"
	if err := os.WriteFile(replacement, []byte(strings.Repeat("b", 32)), 0o600); err != nil {
		t.Fatal(err)
	}

	statDirectory := t.TempDir()
	stat := filepath.Join(statDirectory, "stat")
	// The script checks /proc/<pid>/fd/<fd> first, then the pathname. Returning
	// distinct device/inode metadata after atomically replacing the pathname
	// makes the contract deterministic without exposing a real credential.
	statScript := "#!/bin/sh\n" +
		"for argument in \"$@\"; do last=$argument; done\n" +
		"if [ \"$last\" = \"$RACE_CREDENTIAL_PATH\" ]; then\n" +
		"  mv \"$RACE_CREDENTIAL_REPLACEMENT\" \"$RACE_CREDENTIAL_PATH\"\n" +
		"  printf \"regular file:600:%s:1:1:2:32\\n\" \"$RACE_CREDENTIAL_UID\"\n" +
		"else\n" +
		"  printf \"regular file:600:%s:1:1:1:32\\n\" \"$RACE_CREDENTIAL_UID\"\n" +
		"fi\n"
	if err := os.WriteFile(stat, []byte(statScript), 0o700); err != nil {
		t.Fatal(err)
	}
	output, err := runInitWithFakePSQL(t, init, paths, statDirectory,
		"RACE_CREDENTIAL_PATH="+paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"],
		"RACE_CREDENTIAL_REPLACEMENT="+replacement,
		"RACE_CREDENTIAL_UID="+strconv.Itoa(os.Geteuid()),
	)
	if err == nil {
		t.Fatal("init accepted a credential pathname replaced after descriptor open")
	}
	if strings.Contains(output, sentinel) {
		t.Fatal("init leaked a mounted credential in its failure output")
	}
}

func validCredentialFiles(t *testing.T) (map[string]string, string) {
	t.Helper()
	secrets := t.TempDir()
	sentinel := strings.Repeat("a", 32)
	paths := map[string]string{
		"PLAINPOST_CENTRAL_DB_PASSWORD_FILE":       filepath.Join(secrets, "central-password"),
		"PLAINPOST_NODE_DB_PASSWORD_FILE":          filepath.Join(secrets, "node-password"),
		"PLAINPOST_BACKUP_DB_PASSWORD_FILE":        filepath.Join(secrets, "backup-password"),
		"PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE": filepath.Join(secrets, "restore-admin-password"),
		"PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE": filepath.Join(secrets, "restore-stage-password"),
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return paths, sentinel
}

func runInitWithFakePSQL(t *testing.T, init string, paths map[string]string, extraPath string, extraEnvironment ...string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	fakePSQL := filepath.Join(bin, "psql")
	if err := os.WriteFile(fakePSQL, []byte("#!/bin/sh\ncat >/dev/null\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
	if extraPath != "" {
		path = extraPath + string(os.PathListSeparator) + path
	}
	command := exec.Command("bash", init)
	command.Env = append(os.Environ(),
		"PATH="+path,
		"PLAINPOST_CENTRAL_DB_PASSWORD_FILE="+paths["PLAINPOST_CENTRAL_DB_PASSWORD_FILE"],
		"PLAINPOST_NODE_DB_PASSWORD_FILE="+paths["PLAINPOST_NODE_DB_PASSWORD_FILE"],
		"PLAINPOST_BACKUP_DB_PASSWORD_FILE="+paths["PLAINPOST_BACKUP_DB_PASSWORD_FILE"],
		"PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE="+paths["PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE"],
		"PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE="+paths["PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE"],
	)
	command.Env = append(command.Env, extraEnvironment...)
	output, err := command.CombinedOutput()
	return string(output), err
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(workingDirectory, "..", "..", "..", "..", ".."))
}
