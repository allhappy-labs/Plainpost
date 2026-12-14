// Command plainpost-loadgen provisions a population of tenants on a
// multi-tenant Sync Node and drives it like their apps would, reporting
// per-endpoint latency. Deploy/bench/README.md describes the bench it
// belongs to.
//
//	plainpost-loadgen provision -state <file> -tenants N -devices D -fake-control URL ...
//	plainpost-loadgen run -state <file> -scenario idle|active -duration 5m ...
//
// provision is resumable: the state file records every step a tenant has
// reached, so running it again finishes what failed and grows the
// population to -tenants. run reuses the population as it stands.
package main

import (
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
)

func main() {
	log.SetFlags(log.Ltime)
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "plainpost-loadgen:", err)
		os.Exit(1)
	}
}

// connection is how devices reach the Node: through Dial (the edge), the
// Host header being each tenant's origin, verified against RootCAs.
type connection struct {
	Dial    string
	RootCAs *x509.CertPool
}

func (c connection) deviceConfig(dir string) devicesim.Config {
	return devicesim.Config{StateDir: dir, Dial: c.Dial, RootCAs: c.RootCAs, LazyState: true}
}

func (c connection) open(dir string) (*devicesim.Device, error) {
	return devicesim.Open(c.deviceConfig(dir))
}

func run(args []string) error {
	if len(args) == 0 || args[0] != "provision" && args[0] != "run" {
		return errors.New("usage: plainpost-loadgen provision|run [flags] (-h for flags)")
	}
	command := args[0]
	flags := flag.NewFlagSet("plainpost-loadgen "+command, flag.ContinueOnError)
	statePath := flags.String("state", "loadgen-state.json", "population state file (devices live in devices/ beside it)")
	dial := flags.String("dial", "", "host:port every device request goes to (the edge); required")
	caFile := flags.String("ca-file", "", "PEM CA the Node's (edge's) certificate chains to; required")
	timeout := flags.Duration("timeout", 0, "give up after this long (0: no limit)")

	var p provisionConfig
	var r runConfig
	var passwordFile, mix string
	var imapPort, smtpPort uint
	if command == "provision" {
		flags.IntVar(&p.Tenants, "tenants", 10, "tenants the population should have")
		flags.IntVar(&p.Devices, "devices", 1, "devices per tenant")
		flags.IntVar(&p.Concurrency, "concurrency", 8, "tenants enrolled at once")
		flags.StringVar(&p.Prefix, "prefix", "bench", "tenant name prefix (names are <prefix>-00001 …)")
		flags.StringVar(&p.CreateCommand, "create-command", "", "shell command creating tenant {name} and writing its bootstrap to {out}; required")
		flags.StringVar(&p.BootstrapDir, "bootstrap-dir", "", "host directory where {out} files appear; required")
		flags.StringVar(&p.BootstrapPrefix, "bootstrap-prefix", "/run/canary/", "{out} is this prefix + <name>.json")
		flags.StringVar(&p.IMAPHost, "imap-host", "mail.bench.plainpost.test", "the fake's IMAP host as the Node resolves it")
		flags.UintVar(&imapPort, "imap-port", 993, "IMAP port (implicit TLS)")
		flags.StringVar(&p.SMTPHost, "smtp-host", "mail.bench.plainpost.test", "the fake's SMTP host")
		flags.UintVar(&smtpPort, "smtp-port", 587, "SMTP port (STARTTLS)")
		flags.StringVar(&p.MailDomain, "mail-domain", "bench.plainpost.test", "IMAP users are <tenant>@<domain>")
		flags.StringVar(&p.FakeControl, "fake-control", "", "the provider fake's control API base URL; required")
		flags.StringVar(&passwordFile, "password-file", "", "the fake's password; required")
		flags.DurationVar(&p.SyncTimeout, "sync-timeout", 30*time.Minute, "how long a tenant's first sync may take")
		flags.DurationVar(&p.SyncPoll, "sync-poll", 5*time.Second, "how often a syncing tenant's unread counts are read")
	} else {
		flags.StringVar(&r.Scenario, "scenario", "idle", "idle (long-polls only) or active (long-polls and the action mix)")
		flags.IntVar(&r.Tenants, "tenants", 0, "drive only the first N ready tenants (0: all)")
		flags.DurationVar(&r.Duration, "duration", 5*time.Minute, "measured window")
		flags.DurationVar(&r.Ramp, "ramp", 30*time.Second, "devices start spread over this long before the window")
		flags.DurationVar(&r.ActionInterval, "action-interval", 20*time.Second, "active: mean gap between one device's actions")
		flags.StringVar(&mix, "mix", "", "active: action weights, e.g. open=4,unread=3 (default "+formatMix(defaultMix)+")")
		flags.Float64Var(&r.InjectRate, "inject-rate", 0, "new mails per second across all users during the window (needs -fake-control)")
		flags.StringVar(&r.FakeControl, "fake-control", "", "the provider fake's control API base URL")
		flags.StringVar(&r.Out, "out", "", "write the JSON report here")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *dial == "" || *caFile == "" {
		return errors.New("-dial and -ca-file are required")
	}
	pem, err := os.ReadFile(*caFile)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return fmt.Errorf("%s holds no certificate", *caFile)
	}
	conn := connection{Dial: *dial, RootCAs: roots}
	population, err := loadPopulation(*statePath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(population.devicesDir(), 0o700); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	if command == "provision" {
		if p.CreateCommand == "" || p.BootstrapDir == "" || passwordFile == "" || p.FakeControl == "" {
			return errors.New("-create-command, -bootstrap-dir, -password-file and -fake-control are required")
		}
		raw, err := os.ReadFile(passwordFile)
		if err != nil {
			return err
		}
		p.Password = strings.TrimRight(string(raw), "\r\n")
		p.IMAPPort, p.SMTPPort, p.connection = uint16(imapPort), uint16(smtpPort), conn
		return provision(ctx, population, p)
	}
	r.connection, r.Mix = conn, defaultMix
	if mix != "" {
		if r.Mix, err = parseMix(mix); err != nil {
			return err
		}
	}
	return runScenario(ctx, population, r)
}

func parseMix(value string) (map[string]float64, error) {
	mix := map[string]float64{}
	for _, part := range strings.Split(value, ",") {
		name, weight, found := strings.Cut(part, "=")
		number, err := strconv.ParseFloat(weight, 64)
		if _, known := defaultMix[name]; !found || !known || err != nil || number < 0 {
			return nil, fmt.Errorf("-mix: %q is not <action>=<weight> with an action of %s", part, formatMix(defaultMix))
		}
		mix[name] = number
	}
	return mix, nil
}

func formatMix(mix map[string]float64) string {
	parts := make([]string, 0, len(mix))
	for name, weight := range mix {
		parts = append(parts, name+"="+strconv.FormatFloat(weight, 'g', -1, 64))
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// describeSeconds summarizes a distribution of durations in seconds.
func describeSeconds(values []float64) string {
	if len(values) == 0 {
		return "n=0"
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	at := func(q float64) float64 {
		return sorted[min(len(sorted)-1, int(math.Ceil(q*float64(len(sorted))))-1)]
	}
	return fmt.Sprintf("n=%d p50=%.1fs p95=%.1fs max=%.1fs", len(sorted), at(0.5), at(0.95), sorted[len(sorted)-1])
}
