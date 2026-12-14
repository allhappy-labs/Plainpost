// Command plainpost-node-canary is a synthetic Plainpost device that checks
// a Sync Node's Send Later and Remind Me end to end and exports how late
// each fired as Prometheus metrics.
//
//	enroll      --bootstrap <file> --state <dir> --label <text> [--dial host:port --ca-file f]
//	import-imap --state <dir> --host --port --security --user --address --password-file <f> [--smtp-host --smtp-port --smtp-security] [--dial --ca-file]
//	run         --state <dir> --name <slug> [--interval 15m] [--metrics-addr 127.0.0.1:9464] [--once [--metrics-file f]] [--dial --ca-file]
//
// A state directory has a single writer: run one process per directory.
package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const canaryFileName = "canary.json"

var namePattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// device is what the commands use of an opened device.
type device interface {
	canaryDevice
	ImportIMAP(context.Context, devicesim.IMAPAccount) (identity.LogicalMailboxID, error)
}

// Seams for tests.
var (
	openDevice = func(config devicesim.Config) (device, error) { return devicesim.Open(config) }
	nowFunc    = time.Now
	sleepFunc  = sleepContext
)

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `usage: plainpost-node-canary enroll|import-imap|run [flags]
  enroll      --bootstrap <file> --state <dir> --label <text> [--dial host:port --ca-file f]
  import-imap --state <dir> --host h --port p --security implicit_tls|starttls --user u --address a --password-file f
              [--smtp-host h (default --host) --smtp-port p (587) --smtp-security s (starttls)]
  run         --state <dir> --name <slug> [--interval 15m] [--metrics-addr 127.0.0.1:9464] [--once [--metrics-file f]]`

func run(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(errOut, usage)
		return 2
	}
	switch args[0] {
	case "enroll":
		return enroll(args[1:], errOut)
	case "import-imap":
		return importIMAP(args[1:], out, errOut)
	case "run":
		return runCommand(args[1:], out, errOut)
	}
	fmt.Fprintln(errOut, usage)
	return 2
}

// connection is the flags every command shares for reaching the Node.
type connection struct{ state, dial, caFile string }

func (c *connection) register(flags *flag.FlagSet) {
	flags.StringVar(&c.state, "state", "", "device state directory (mode 0700)")
	flags.StringVar(&c.dial, "dial", "", "host:port every request is sent to (Host stays the origin's)")
	flags.StringVar(&c.caFile, "ca-file", "", "PEM roots to verify the Node with (default: system roots)")
}

func (c connection) config() (devicesim.Config, error) {
	config := devicesim.Config{StateDir: c.state, Dial: c.dial}
	if c.caFile != "" {
		pem, err := os.ReadFile(c.caFile)
		if err != nil {
			return config, fmt.Errorf("read --ca-file: %w", err)
		}
		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(pem) {
			return config, errors.New("--ca-file holds no certificate")
		}
	}
	return config, nil
}

func newFlags(name string, errOut io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet("plainpost-node-canary "+name, flag.ContinueOnError)
	flags.SetOutput(errOut)
	return flags
}

// ensureStateDirectory creates dir with mode 0700 when it is missing and
// refuses an existing one that is not exactly 0700.
func ensureStateDirectory(dir string) error {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create --state: %w", err)
		}
		return os.Chmod(dir, 0o700) // MkdirAll applies the umask
	}
	if err != nil {
		return fmt.Errorf("--state: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errors.New("--state must be a directory of mode 0700")
	}
	return nil
}

func enroll(args []string, errOut io.Writer) int {
	var conn connection
	flags := newFlags("enroll", errOut)
	conn.register(flags)
	bootstrap := flags.String("bootstrap", "", "the tenant's bootstrap file")
	label := flags.String("label", "", "the device's label")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if conn.state == "" || *bootstrap == "" || *label == "" || flags.NArg() != 0 {
		fmt.Fprintln(errOut, usage)
		return 2
	}
	profile, err := os.ReadFile(*bootstrap)
	if err != nil {
		fmt.Fprintln(errOut, "read --bootstrap:", err)
		return 2
	}
	config, err := conn.config()
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	if err := ensureStateDirectory(conn.state); err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d, err := devicesim.Genesis(ctx, config, profile, *label)
	if err != nil {
		fmt.Fprintln(errOut, "enroll:", err)
		return 1
	}
	waited, err := waitServing(ctx, d, nowFunc, sleepFunc, enrollServeWait)
	if err != nil {
		fmt.Fprintln(errOut, "enroll: the account was created, but", err)
		return 1
	}
	fmt.Fprintf(errOut, "enrolled (the Node served the account after %s)\n", waited.Round(time.Millisecond))
	return 0
}

// A Node answers genesis before the new account's runtime admits client
// requests: until its activation finishes, client routes answer 503
// unavailable ("node activation is pending"), the retryable class.
// enroll waits that out, so the next step (import-imap) is served.
const (
	enrollServeWait = 60 * time.Second
	enrollServePoll = 250 * time.Millisecond
)

// statusAsker is what waitServing needs of a device.
type statusAsker interface {
	Do(ctx context.Context, method, path string, body []byte) (devicesim.Response, error)
}

// waitServing asks GET /v1/status until the Node answers 200, retrying a
// 503 or a transport failure every enrollServePoll for up to bound, and
// answers how long it waited. Any other answer is an error at once.
func waitServing(ctx context.Context, d statusAsker, now func() time.Time, sleep func(context.Context, time.Duration) error, bound time.Duration) (time.Duration, error) {
	start := now()
	for {
		response, err := d.Do(ctx, http.MethodGet, "/v1/status", nil)
		switch {
		case err == nil && response.Status == http.StatusOK:
			return now().Sub(start), nil
		case err == nil && response.Status != http.StatusServiceUnavailable:
			return now().Sub(start), fmt.Errorf("the Node answered GET /v1/status %d", response.Status)
		}
		if now().Sub(start) >= bound {
			if err != nil {
				return now().Sub(start), fmt.Errorf("the Node was unreachable for %s: %w", bound, err)
			}
			return now().Sub(start), fmt.Errorf("the Node still answered GET /v1/status after %s: %w", bound, &devicesim.ProblemError{Response: response})
		}
		if err := sleep(ctx, enrollServePoll); err != nil {
			return now().Sub(start), err
		}
	}
}

// canaryFile is <state>/canary.json: the mailbox the canary watches.
type canaryFile struct {
	LogicalMailboxID string `json:"logicalMailboxID"`
	Address          string `json:"address"`
}

func writeCanaryFile(dir string, c canaryFile) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".canary-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, canaryFileName))
}

func readCanaryFile(dir string) (canaryFile, error) {
	raw, err := os.ReadFile(filepath.Join(dir, canaryFileName))
	if err != nil {
		return canaryFile{}, err
	}
	var c canaryFile
	if err := json.Unmarshal(raw, &c); err != nil {
		return canaryFile{}, fmt.Errorf("%s: %w", canaryFileName, err)
	}
	if _, err := identity.ParseLogicalMailboxID(c.LogicalMailboxID); err != nil || c.Address == "" {
		return canaryFile{}, fmt.Errorf("%s does not name a mailbox", canaryFileName)
	}
	return c, nil
}

func importIMAP(args []string, out, errOut io.Writer) int {
	var conn connection
	flags := newFlags("import-imap", errOut)
	conn.register(flags)
	host := flags.String("host", "", "IMAP host")
	port := flags.Uint("port", 0, "IMAP port")
	security := flags.String("security", "", "IMAP security: implicit_tls | starttls")
	smtpHost := flags.String("smtp-host", "", "SMTP host (default --host)")
	smtpPort := flags.Uint("smtp-port", 587, "SMTP port")
	smtpSecurity := flags.String("smtp-security", "starttls", "SMTP security: implicit_tls | starttls")
	user := flags.String("user", "", "mailbox user name")
	address := flags.String("address", "", "mailbox address")
	passwordFile := flags.String("password-file", "", "file holding the mailbox password")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if conn.state == "" || *host == "" || *port == 0 || *port > 65535 || *smtpPort == 0 || *smtpPort > 65535 || *security == "" || *user == "" || *address == "" || *passwordFile == "" || flags.NArg() != 0 {
		fmt.Fprintln(errOut, usage)
		return 2
	}
	if *smtpHost == "" {
		*smtpHost = *host
	}
	raw, err := os.ReadFile(*passwordFile)
	if err != nil {
		fmt.Fprintln(errOut, "read --password-file:", err)
		return 2
	}
	password := strings.TrimRight(string(raw), "\r\n")
	config, err := conn.config()
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	d, err := openDevice(config)
	if err != nil {
		fmt.Fprintln(errOut, "open device:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logical, err := d.ImportIMAP(ctx, devicesim.IMAPAccount{
		IMAP: devicesim.Endpoint{Host: *host, Port: uint16(*port), Security: *security},
		SMTP: devicesim.Endpoint{Host: *smtpHost, Port: uint16(*smtpPort), Security: *smtpSecurity},
		User: *user, Password: password, Address: *address,
	})
	if err != nil {
		fmt.Fprintln(errOut, "import-imap:", err)
		return 1
	}
	encoded := identity.EncodeLogicalMailboxID(logical)
	if err := writeCanaryFile(conn.state, canaryFile{LogicalMailboxID: encoded, Address: *address}); err != nil {
		fmt.Fprintln(errOut, "write", canaryFileName+":", err)
		return 1
	}
	fmt.Fprintln(out, encoded)
	return 0
}

func runCommand(args []string, out, errOut io.Writer) int {
	var conn connection
	flags := newFlags("run", errOut)
	conn.register(flags)
	name := flags.String("name", "", "canary name, a slug: ^[a-z0-9-]{1,32}$")
	interval := flags.Duration("interval", 15*time.Minute, "time between cycle starts")
	metricsAddr := flags.String("metrics-addr", "127.0.0.1:9464", "address of the /metrics listener")
	once := flags.Bool("once", false, "run one cycle, print the metrics and exit (1 unless it was ok)")
	metricsFile := flags.String("metrics-file", "", "with --once: write the final metrics here instead of stdout")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if !namePattern.MatchString(*name) {
		fmt.Fprintln(errOut, "--name must match ^[a-z0-9-]{1,32}$")
		return 2
	}
	if conn.state == "" || *interval <= 0 || flags.NArg() != 0 || (*metricsFile != "" && !*once) {
		fmt.Fprintln(errOut, usage)
		return 2
	}
	mailbox, err := readCanaryFile(conn.state)
	if err != nil {
		fmt.Fprintln(errOut, "no canary mailbox in --state (run import-imap first):", err)
		return 2
	}
	logical, _ := identity.ParseLogicalMailboxID(mailbox.LogicalMailboxID)
	config, err := conn.config()
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	d, err := openDevice(config)
	if err != nil {
		fmt.Fprintln(errOut, "open device:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	registry := newMetrics(*name)
	cycleOnce := func() cycleResult {
		result := runNamedCycle(ctx, *name, d, logical, mailbox.Address, nowFunc, sleepFunc)
		if ctx.Err() != nil {
			return cycleResult{} // cut short by SIGTERM: not a measurement
		}
		registry.record(result, nowFunc())
		fmt.Fprintf(errOut, "canary=%s %s\n", *name, result)
		return result
	}

	if *once {
		result := cycleOnce()
		exposition := registry.exposition()
		if *metricsFile != "" {
			if err := os.WriteFile(*metricsFile, exposition, 0o644); err != nil {
				fmt.Fprintln(errOut, "write --metrics-file:", err)
				return 1
			}
		} else {
			_, _ = out.Write(exposition)
		}
		if result.Outcome != outcomeOK {
			return 1
		}
		return 0
	}

	listener, err := net.Listen("tcp", *metricsAddr)
	if err != nil {
		fmt.Fprintln(errOut, "listen --metrics-addr:", err)
		return 1
	}
	server := &http.Server{Handler: registry.handler(), ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	go func() { _ = server.Serve(listener) }()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	for ctx.Err() == nil {
		started := nowFunc()
		cycleOnce()
		if wait := *interval - nowFunc().Sub(started); wait > 0 {
			_ = sleepFunc(ctx, wait)
		}
	}
	return 0
}
