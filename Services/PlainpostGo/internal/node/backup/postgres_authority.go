package backup

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

// postgresAuthority owns the connection policy shared by pg_dump,
// pg_restore, and the disposable restore-stage factory. CommandURL never
// contains a password; ConnectionURL remains private to pgx.
type postgresAuthority struct {
	commandURL    *url.URL
	connectionURL *url.URL
	password      string
	hasPassword   bool
	commandPrefix []string
}

func newPostgresAuthority(value string, commandPrefix []string) (postgresAuthority, error) {
	if err := validatePostgresCommandPrefix(commandPrefix); err != nil {
		return postgresAuthority{}, err
	}
	if value == "" || strings.ContainsAny(value, "\r\n\x00") || strings.Contains(value, "#") {
		return postgresAuthority{}, errors.New("invalid PostgreSQL authority")
	}
	parsed, err := url.ParseRequestURI(value)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.Host == "" || parsed.Hostname() == "" || parsed.User == nil || parsed.User.Username() == "" || parsed.Path == "" || parsed.Path == "/" || parsed.Fragment != "" {
		return postgresAuthority{}, errors.New("invalid PostgreSQL authority")
	}
	password, hasPassword := parsed.User.Password()
	if containsPostgresControl(parsed.User.Username()) || containsPostgresControl(password) || containsPostgresControl(parsed.Path) || containsPostgresControl(parsed.Host) || containsPostgresControl(parsed.Hostname()) || containsPostgresControl(parsed.Port()) {
		return postgresAuthority{}, errors.New("invalid PostgreSQL authority")
	}
	if parsed.RawQuery != "" {
		query, err := url.ParseQuery(parsed.RawQuery)
		if err != nil || !validPostgresQuery(query) || len(query) > 2 || len(query["sslmode"]) != 1 || !validPostgresSSLMode(query.Get("sslmode")) {
			return postgresAuthority{}, errors.New("invalid PostgreSQL authority")
		}
		parsed.RawQuery = "sslmode=" + url.QueryEscape(query.Get("sslmode"))
		if rootCert := query.Get("sslrootcert"); rootCert != "" {
			if rootCert != "/run/plainpost-public/postgres-ca.pem" {
				return postgresAuthority{}, errors.New("invalid PostgreSQL authority")
			}
			parsed.RawQuery += "&sslrootcert=" + url.QueryEscape(rootCert)
		}
	}
	connectionURL := *parsed
	parsed.User = url.User(parsed.User.Username())
	return postgresAuthority{
		commandURL:    parsed,
		connectionURL: &connectionURL,
		password:      password,
		hasPassword:   hasPassword,
		commandPrefix: append([]string(nil), commandPrefix...),
	}, nil
}

func containsPostgresControl(value string) bool {
	return strings.ContainsAny(value, "\r\n\x00")
}

func validPostgresQuery(query url.Values) bool {
	for key, values := range query {
		if key != "sslmode" && key != "sslrootcert" {
			return false
		}
		if containsPostgresControl(key) {
			return false
		}
		for _, value := range values {
			if containsPostgresControl(value) {
				return false
			}
		}
	}
	return true
}

func validPostgresSSLMode(value string) bool {
	switch value {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
		return true
	}
	return false
}

func validatePostgresCommandPrefix(prefix []string) error {
	for _, value := range prefix {
		if value == "" || strings.ContainsRune(value, 0) {
			return errors.New("invalid PostgreSQL command prefix")
		}
	}
	return nil
}

func (authority postgresAuthority) command(ctx context.Context, factory func(context.Context, string, ...string) *exec.Cmd, binary string, arguments ...string) (*exec.Cmd, error) {
	if strings.ContainsRune(binary, 0) {
		return nil, errors.New("invalid PostgreSQL binary")
	}
	if factory != nil {
		return factory(ctx, binary, arguments...), nil
	}
	if len(authority.commandPrefix) == 0 {
		return exec.CommandContext(ctx, binary, arguments...), nil
	}
	args := append(append([]string(nil), authority.commandPrefix[1:]...), binary)
	args = append(args, arguments...)
	return exec.CommandContext(ctx, authority.commandPrefix[0], args...), nil
}

func (authority postgresAuthority) childEnv(includePassword bool) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, value := range os.Environ() {
		// An inherited PGOPTIONS could change a child's session settings
		// (row_security, the tenant); only Dump sets it, explicitly.
		if !strings.HasPrefix(value, "PGPASSWORD=") && !strings.HasPrefix(value, "PGOPTIONS=") {
			env = append(env, value)
		}
	}
	if includePassword && authority.hasPassword {
		env = append(env, "PGPASSWORD="+authority.password)
	}
	return env
}

func (authority postgresAuthority) sameCluster(other postgresAuthority) bool {
	return authority.commandURL != nil && other.commandURL != nil && authority.commandURL.Scheme == other.commandURL.Scheme && authority.commandURL.Hostname() == other.commandURL.Hostname() && authority.commandURL.Port() == other.commandURL.Port() && authority.commandURL.Query().Get("sslmode") == other.commandURL.Query().Get("sslmode")
}

func (authority postgresAuthority) stageURL(database string) (string, error) {
	if authority.connectionURL == nil || !validPostgresStageID(database) {
		return "", errors.New("invalid PostgreSQL stage URL")
	}
	stage := *authority.connectionURL
	stage.Path, stage.RawPath = "/"+database, ""
	return stage.String(), nil
}

func (authority postgresAuthority) databaseURL(database string) (string, error) {
	if authority.connectionURL == nil || !validPostgresRole(database) {
		return "", errors.New("invalid PostgreSQL database URL")
	}
	selected := *authority.connectionURL
	selected.Path, selected.RawPath = "/"+database, ""
	return selected.String(), nil
}
