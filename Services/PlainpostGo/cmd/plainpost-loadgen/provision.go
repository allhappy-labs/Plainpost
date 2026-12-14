package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// provisionConfig is how tenants are made: CreateCommand creates (or finds)
// a tenant and writes its genesis bootstrap (Sync Control's
// canary-tenant-create, the same entry point Central uses, without Central's
// sign-in, invites and rate limits).
type provisionConfig struct {
	connection
	Tenants, Devices, Concurrency int
	Prefix                        string
	// CreateCommand is run through sh with {name} and {out} replaced; it
	// prints "canary <name> origin <origin>" and writes the bootstrap to
	// {out}, which is BootstrapPrefix+name+".json" and appears on this host
	// as BootstrapDir/<name>.json.
	CreateCommand, BootstrapDir, BootstrapPrefix string
	IMAPHost, SMTPHost, MailDomain               string
	FakeControl                                  string // the fake's control API, for each user's unread INBOX count
	IMAPPort, SMTPPort                           uint16
	Password                                     string
	SyncTimeout, SyncPoll                        time.Duration
}

var originLine = regexp.MustCompile(`(?m)^canary [a-z0-9-]+ origin (https://\S+)$`)

// provision brings the population to Tenants tenants, each with Devices
// devices and one imported IMAP account synced, resuming whatever an
// earlier run left undone. It reports the time-to-synced of the tenants it
// saw synced.
func provision(ctx context.Context, p *population, cfg provisionConfig) error {
	p.mu.Lock()
	for len(p.Tenants) < cfg.Tenants {
		name := fmt.Sprintf("%s-%05d", cfg.Prefix, len(p.Tenants)+1)
		p.Tenants = append(p.Tenants, &tenant{Name: name, IMAPUser: name + "@" + cfg.MailDomain})
	}
	todo := append([]*tenant(nil), p.Tenants[:cfg.Tenants]...)
	p.mu.Unlock()
	if err := p.save(); err != nil {
		return err
	}
	work := make(chan *tenant)
	var workers, waiters sync.WaitGroup
	var failures sync.Map
	started := time.Now()
	for range cfg.Concurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for t := range work {
				if err := enroll(ctx, p, cfg, t); err != nil {
					failures.Store(t.Name, err)
					log.Printf("provision %s: %v", t.Name, err)
					continue
				}
				// The first sync is waited out beside the next enrollments.
				waiters.Add(1)
				go func() {
					defer waiters.Done()
					if err := waitSynced(ctx, p, cfg, t); err != nil {
						failures.Store(t.Name, err)
						log.Printf("sync %s: %v", t.Name, err)
					}
				}()
			}
		}()
	}
	for _, t := range todo {
		if t.SyncedAt == nil || t.Devices < cfg.Devices {
			work <- t
		}
	}
	close(work)
	workers.Wait()
	waiters.Wait()
	failed := 0
	failures.Range(func(any, any) bool { failed++; return true })
	ready := p.ready()
	var synced []float64
	for _, t := range ready {
		if t.SyncSeconds > 0 {
			synced = append(synced, t.SyncSeconds)
		}
	}
	log.Printf("provision: %d tenants ready, %d failed, in %s; time-to-synced %s", len(ready), failed, time.Since(started).Round(time.Second), describeSeconds(synced))
	if failed > 0 {
		return fmt.Errorf("%d tenants failed; run provision again to resume", failed)
	}
	return nil
}

// enroll creates the tenant, its owner (genesis) and joined devices, and
// imports its IMAP account, skipping every step already done.
func enroll(ctx context.Context, p *population, cfg provisionConfig, t *tenant) error {
	if t.Origin == "" {
		origin, err := genesis(ctx, p, cfg, t)
		if err != nil {
			return err
		}
		if err := p.update(func() { t.Origin, t.Devices = origin, 1 }); err != nil {
			return err
		}
	}
	owner, err := cfg.open(p.deviceDir(t, 0))
	if err != nil {
		return err
	}
	for t.Devices < cfg.Devices {
		if err := join(ctx, p, cfg, t, owner, t.Devices); err != nil {
			return fmt.Errorf("join device %d: %w", t.Devices, err)
		}
		if err := p.update(func() { t.Devices++ }); err != nil {
			return err
		}
	}
	if t.Logical != "" {
		return nil
	}
	// An import whose answer was lost (a 503 while the Node settled it, a
	// crash before the state was saved) left the account behind: adopt it.
	if logical, found, err := importedAccount(ctx, owner, t.IMAPUser); err != nil {
		return err
	} else if found {
		return p.update(func() { t.Logical = identity.EncodeLogicalMailboxID(logical) })
	}
	unread, err := fakeUnread(ctx, cfg.FakeControl, t.IMAPUser)
	if err != nil {
		return err
	}
	imported := time.Now().UTC()
	var logical identity.LogicalMailboxID
	err = whileUnavailable(ctx, func() (err error) {
		logical, err = owner.ImportIMAP(ctx, devicesim.IMAPAccount{
			IMAP: devicesim.Endpoint{Host: cfg.IMAPHost, Port: cfg.IMAPPort, Security: "implicit_tls"},
			SMTP: devicesim.Endpoint{Host: cfg.SMTPHost, Port: cfg.SMTPPort, Security: "starttls"},
			User: t.IMAPUser, Password: cfg.Password, Address: t.IMAPUser,
			Roles: devicesim.MailboxRoles{Inbox: "INBOX", Sent: "Sent", Drafts: "Drafts", Trash: "Trash", Archive: "Archive"},
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("import: %w", err)
	}
	return p.update(func() {
		t.Logical, t.ImportedAt, t.Unread = identity.EncodeLogicalMailboxID(logical), &imported, unread
	})
}

// genesis creates the tenant through CreateCommand (unless an earlier
// attempt left its bootstrap behind) and enrolls the owner device.
func genesis(ctx context.Context, p *population, cfg provisionConfig, t *tenant) (string, error) {
	dir := p.deviceDir(t, 0)
	if device, err := cfg.open(dir); err == nil {
		// Enrolled before the state file recorded it.
		return device.Membership().Origin, nil
	}
	bootstrap := filepath.Join(cfg.BootstrapDir, t.Name+".json")
	if _, err := os.Stat(bootstrap); errors.Is(err, fs.ErrNotExist) {
		command := strings.NewReplacer("{name}", t.Name, "{out}", cfg.BootstrapPrefix+t.Name+".json").Replace(cfg.CreateCommand)
		var stdout, stderr bytes.Buffer
		// Concurrent creations can lose a serializable transaction in Sync
		// Control (SQLSTATE 40001): ask again a few times.
		for attempt := 1; ; attempt++ {
			stdout.Reset()
			stderr.Reset()
			cmd := exec.CommandContext(ctx, "sh", "-c", command)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if err == nil {
				break
			}
			if attempt == 5 || !strings.Contains(stderr.String(), "SQLSTATE 40001") {
				return "", fmt.Errorf("create tenant: %w: %s", err, strings.TrimSpace(stderr.String()))
			}
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		if strings.Contains(stdout.String(), "already enrolled") {
			return "", errors.New("the tenant exists and is enrolled, but this state has no device for it")
		}
		if originLine.FindStringSubmatch(stdout.String()) == nil {
			return "", fmt.Errorf("create tenant printed no origin: %q", stdout.String())
		}
	}
	profile, err := os.ReadFile(bootstrap)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	var device *devicesim.Device
	// A tenant just created answers 404 until the Node holds its lease,
	// and 503 while its runtime starts.
	err = whileAnswering(ctx, []int{404, 503}, func() (err error) {
		device, err = devicesim.Genesis(ctx, cfg.deviceConfig(dir), profile, "Load owner")
		return err
	})
	if err != nil {
		return "", fmt.Errorf("genesis: %w", err)
	}
	// The bootstrap is single-use: gone once enrolled.
	_ = os.Remove(bootstrap)
	return device.Membership().Origin, nil
}

// whileUnavailable runs step again while the Node answers 503 (a tenant it
// has just created or enrolled starts its runtime a moment later), for up
// to three minutes.
func whileUnavailable(ctx context.Context, step func() error) error {
	return whileAnswering(ctx, []int{503}, step)
}

// whileAnswering runs step again while it fails with one of statuses, for
// up to three minutes.
func whileAnswering(ctx context.Context, statuses []int, step func() error) error {
	deadline := time.Now().Add(3 * time.Minute)
	for {
		err := step()
		var problem *devicesim.ProblemError
		if err == nil || !errors.As(err, &problem) || !slices.Contains(statuses, problem.Response.Status) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// join adds device index to the account: the owner offers, the new device
// asks, the owner approves.
func join(ctx context.Context, p *population, cfg provisionConfig, t *tenant, owner *devicesim.Device, index int) error {
	dir := p.deviceDir(t, index)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	code, err := owner.CreateJoinOffer(ctx)
	if err != nil {
		return err
	}
	pending, err := devicesim.SubmitJoin(ctx, cfg.deviceConfig(dir), code, fmt.Sprintf("Load device %d", index), devicesim.PlatformIOS)
	if err != nil {
		return err
	}
	if err := owner.ApproveJoin(ctx, code.OfferID); err != nil {
		return err
	}
	_, err = pending.Wait(ctx)
	return err
}

// waitSynced polls the owner's unread counts until INBOX holds every
// unread message the fake had at import (the first sync reads in UID
// order, and the newest seeded INBOX message is unread, so this is the end
// of the first sync).
func waitSynced(ctx context.Context, p *population, cfg provisionConfig, t *tenant) error {
	if t.SyncedAt != nil {
		return nil
	}
	owner, err := cfg.open(p.deviceDir(t, 0))
	if err != nil {
		return err
	}
	logical, err := identity.ParseLogicalMailboxID(t.Logical)
	if err != nil {
		return err
	}
	want := t.Unread
	if want == 0 {
		// An adopted import recorded no count: read it now.
		if want, err = fakeUnread(ctx, cfg.FakeControl, t.IMAPUser); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(cfg.SyncTimeout)
	for {
		if unread, err := inboxUnread(ctx, owner, logical); err == nil && unread >= uint64(want) {
			now := time.Now().UTC()
			return p.update(func() {
				t.SyncedAt = &now
				if t.ImportedAt != nil {
					t.SyncSeconds = now.Sub(*t.ImportedAt).Seconds()
				}
			})
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not synced within %s", cfg.SyncTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cfg.SyncPoll):
		}
	}
}

// fakeUnread counts user's unread INBOX messages on the fake (its first
// sign-in there seeds the mail).
func fakeUnread(ctx context.Context, control, user string) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, control+"/v1/users/"+url.PathEscape(user)+"/mailboxes/INBOX/messages", nil)
	if err != nil {
		return 0, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, fmt.Errorf("fake control: %w", err)
	}
	defer response.Body.Close()
	var listing struct {
		Messages []struct {
			Flags []string `json:"flags"`
		} `json:"messages"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&listing) != nil {
		return 0, fmt.Errorf("fake control: INBOX of %s: %s", user, response.Status)
	}
	unread := 0
	for _, message := range listing.Messages {
		if !slices.Contains(message.Flags, `\Seen`) {
			unread++
		}
	}
	return unread, nil
}

func importedAccount(ctx context.Context, d *devicesim.Device, user string) (identity.LogicalMailboxID, bool, error) {
	var logical identity.LogicalMailboxID
	found := false
	err := whileUnavailable(ctx, func() error {
		response, err := d.Do(ctx, "GET", "/v1/mail/accounts", nil)
		if err != nil {
			return err
		}
		if response.Status != 200 {
			return &devicesim.ProblemError{Response: response}
		}
		accounts, err := clientapi.DecodeMailAccountsResultV1(response.Body)
		if err != nil {
			return err
		}
		for _, a := range accounts.Accounts {
			if a.ProviderIdentity == user {
				logical, found = a.LogicalMailboxID, true
			}
		}
		return nil
	})
	return logical, found, err
}

func inboxUnread(ctx context.Context, d *devicesim.Device, logical identity.LogicalMailboxID) (uint64, error) {
	response, err := d.Do(ctx, "GET", "/v1/mail/unread-counts", nil)
	if err != nil {
		return 0, err
	}
	if response.Status != 200 {
		return 0, fmt.Errorf("unread counts: %d", response.Status)
	}
	counts, err := clientapi.DecodeMailUnreadCountsV1(response.Body)
	if err != nil {
		return 0, err
	}
	for _, a := range counts.Accounts {
		if a.LogicalMailboxID != logical {
			continue
		}
		for _, box := range a.Mailboxes {
			if box.Inbox {
				return box.Unread, nil
			}
		}
	}
	return 0, nil
}
