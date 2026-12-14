// Command plainpost-device-sim is a scripted Plainpost device over stdio
// (devicesim.v1): one JSON request per stdin line, one answer per stdout
// line. Its state lives in --state (mode 0700), which has a single writer:
// run one process per state directory at a time.
package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

const usage = `usage: plainpost-device-sim --state <dir> [--dial host:port] [--ca-file path]
                            [--central-manifest path --central-root-key-id id --central-root-public-key-file path]
One process per state directory: the directory has a single writer.`

func run(args []string, in io.Reader, out, errOut io.Writer) int {
	flags := flag.NewFlagSet("plainpost-device-sim", flag.ContinueOnError)
	flags.SetOutput(errOut)
	state := flags.String("state", "", "state directory (mode 0700)")
	dial := flags.String("dial", "", "host:port every request is sent to (Host stays the origin's)")
	caFile := flags.String("ca-file", "", "PEM roots to verify the Node with (default: system roots)")
	manifestFile := flags.String("central-manifest", "", "Central's key manifest response, for link-install (the Node's PLAINPOST_NODE_ACCOUNT_BOOTSTRAP_MANIFEST_FILE)")
	rootKeyID := flags.String("central-root-key-id", "", "the offline root key ID the manifest is signed by (PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID)")
	rootKeyFile := flags.String("central-root-public-key-file", "", "the offline root public key file (PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *state == "" || flags.NArg() != 0 {
		fmt.Fprintln(errOut, usage)
		return 2
	}
	info, err := os.Stat(*state)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		fmt.Fprintln(errOut, "state directory must be mode 0700")
		return 2
	}
	config := devicesim.Config{StateDir: *state, Dial: *dial}
	if *caFile != "" {
		pem, err := os.ReadFile(*caFile)
		if err != nil {
			fmt.Fprintln(errOut, "read --ca-file:", err)
			return 2
		}
		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(pem) {
			fmt.Fprintln(errOut, "--ca-file holds no certificate")
			return 2
		}
	}
	if *manifestFile != "" || *rootKeyID != "" || *rootKeyFile != "" {
		if *manifestFile == "" || *rootKeyID == "" || *rootKeyFile == "" {
			fmt.Fprintln(errOut, "--central-manifest, --central-root-key-id and --central-root-public-key-file go together")
			return 2
		}
		if config.CentralManifest, err = os.ReadFile(*manifestFile); err != nil {
			fmt.Fprintln(errOut, "read --central-manifest:", err)
			return 2
		}
		raw, err := os.ReadFile(*rootKeyFile)
		if err != nil {
			fmt.Fprintln(errOut, "read --central-root-public-key-file:", err)
			return 2
		}
		if config.CentralRootPublicKey, err = account.ParseOfflineRootPublicKey(raw); err != nil {
			fmt.Fprintln(errOut, "--central-root-public-key-file:", err)
			return 2
		}
		config.CentralRootKeyID = *rootKeyID
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, in, out, newLiveAPI(config)); err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	return 0
}

// liveAPI is deviceAPI over the library: the device in the state directory
// (opened on first use) and a genesis or join in progress.
type liveAPI struct {
	config   devicesim.Config
	device   *devicesim.Device
	prepared *devicesim.PreparedGenesis
	pending  *devicesim.PendingJoin
}

func newLiveAPI(config devicesim.Config) *liveAPI { return &liveAPI{config: config} }

func (a *liveAPI) open() (*devicesim.Device, error) {
	if a.device == nil {
		device, err := devicesim.Open(a.config)
		if err != nil {
			return nil, err
		}
		a.device = device
	}
	return a.device, nil
}

func (a *liveAPI) Genesis(ctx context.Context, bootstrap []byte, label string) (devicesim.Membership, error) {
	device, err := devicesim.Genesis(ctx, a.config, bootstrap, label)
	if err != nil {
		return devicesim.Membership{}, err
	}
	a.device = device
	return device.Membership(), nil
}

func (a *liveAPI) PrepareGenesis(ctx context.Context, bootstrap []byte, label string) ([]byte, error) {
	prepared, err := devicesim.PrepareGenesis(ctx, a.config, bootstrap, label)
	if err != nil {
		return nil, err
	}
	a.prepared = prepared
	return prepared.Body, nil
}

func (a *liveAPI) SendGenesis(ctx context.Context, body []byte) (devicesim.Response, error) {
	if a.prepared == nil {
		return devicesim.Response{}, errors.New("no prepared genesis")
	}
	return a.prepared.Send(ctx, body)
}

func (a *liveAPI) CommitGenesis() (devicesim.Membership, error) {
	if a.prepared == nil {
		return devicesim.Membership{}, errors.New("no prepared genesis")
	}
	device, err := a.prepared.Commit()
	if err != nil {
		return devicesim.Membership{}, err
	}
	a.device, a.prepared = device, nil
	return device.Membership(), nil
}

func (a *liveAPI) Request(ctx context.Context, method, path string, body []byte, host string) (devicesim.Response, error) {
	device, err := a.open()
	if err != nil {
		return devicesim.Response{}, err
	}
	if host != "" {
		return device.DoAtHost(ctx, host, method, path, body)
	}
	return device.Do(ctx, method, path, body)
}

func (a *liveAPI) ImportIMAP(ctx context.Context, account devicesim.IMAPAccount) (identity.LogicalMailboxID, error) {
	device, err := a.open()
	if err != nil {
		return identity.LogicalMailboxID{}, err
	}
	return device.ImportIMAP(ctx, account)
}

func (a *liveAPI) ImportGmailAppPassword(ctx context.Context, address, password string) (identity.LogicalMailboxID, error) {
	device, err := a.open()
	if err != nil {
		return identity.LogicalMailboxID{}, err
	}
	return device.ImportGmailAppPassword(ctx, address, password)
}

func (a *liveAPI) SaveDraft(ctx context.Context, draft devicesim.Draft) (string, error) {
	device, err := a.open()
	if err != nil {
		return "", err
	}
	return device.SaveDraft(ctx, draft)
}

func (a *liveAPI) ScheduleJob(ctx context.Context, job devicesim.Job) (string, error) {
	device, err := a.open()
	if err != nil {
		return "", err
	}
	return device.ScheduleJob(ctx, job)
}

func (a *liveAPI) Jobs(ctx context.Context, logical identity.LogicalMailboxID, kind string) ([]devicesim.JobState, error) {
	device, err := a.open()
	if err != nil {
		return nil, err
	}
	return device.Jobs(ctx, logical, kind)
}

func (a *liveAPI) FindMessage(ctx context.Context, logical identity.LogicalMailboxID, subject string) (devicesim.MessageLocation, bool, error) {
	device, err := a.open()
	if err != nil {
		return devicesim.MessageLocation{}, false, err
	}
	return device.FindMessage(ctx, logical, subject)
}

func (a *liveAPI) ProviderSync(ctx context.Context, logical identity.LogicalMailboxID) error {
	device, err := a.open()
	if err != nil {
		return err
	}
	return device.ProviderSync(ctx, logical)
}

func (a *liveAPI) CreateJoinOffer(ctx context.Context) (devicesim.JoinCode, error) {
	device, err := a.open()
	if err != nil {
		return devicesim.JoinCode{}, err
	}
	return device.CreateJoinOffer(ctx)
}

func (a *liveAPI) SubmitJoin(ctx context.Context, code devicesim.JoinCode, label string, platform string) error {
	pending, err := devicesim.SubmitJoin(ctx, a.config, code, label, platform)
	if err != nil {
		return err
	}
	a.pending = pending
	return nil
}

func (a *liveAPI) WaitJoin(ctx context.Context) (devicesim.Membership, error) {
	if a.pending == nil {
		return devicesim.Membership{}, errors.New("no join submitted")
	}
	device, err := a.pending.Wait(ctx)
	if err != nil {
		return devicesim.Membership{}, err
	}
	a.device, a.pending = device, nil
	return device.Membership(), nil
}

func (a *liveAPI) ApproveJoin(ctx context.Context, offerID string) error {
	device, err := a.open()
	if err != nil {
		return err
	}
	return device.ApproveJoin(ctx, offerID)
}

func (a *liveAPI) LinkChallenge(ctx context.Context) (json.RawMessage, error) {
	device, err := a.open()
	if err != nil {
		return nil, err
	}
	return device.LinkChallenge(ctx)
}

func (a *liveAPI) InstallLink(ctx context.Context, link json.RawMessage) error {
	device, err := a.open()
	if err != nil {
		return err
	}
	return device.InstallLink(ctx, link)
}

func (a *liveAPI) DeletionOrder(ctx context.Context) (json.RawMessage, error) {
	device, err := a.open()
	if err != nil {
		return nil, err
	}
	return device.DeletionOrder(ctx)
}

func (a *liveAPI) EraseAuthorization(ctx context.Context) (json.RawMessage, error) {
	device, err := a.open()
	if err != nil {
		return nil, err
	}
	return device.EraseAuthorization(ctx)
}

func (a *liveAPI) Membership() (devicesim.Membership, error) {
	device, err := a.open()
	if err != nil {
		return devicesim.Membership{}, err
	}
	return device.Membership(), nil
}
