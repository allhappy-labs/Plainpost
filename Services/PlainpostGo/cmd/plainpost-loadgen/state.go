package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const stateKind = "plainpost-loadgen.state.v1"

// population is the state file: every tenant provisioning has reached, so a
// later provision resumes where it stopped and a run reuses the population.
// Each device's own state (keys, request sequence) is a devicesim state
// directory under the devices directory beside it.
type population struct {
	Kind    string    `json:"kind"`
	Tenants []*tenant `json:"tenants"`

	mu   sync.Mutex
	path string
}

// tenant is one Plainpost account on the Node with its devices and one IMAP
// account on the fake. Empty fields are steps still to do.
type tenant struct {
	Name     string `json:"name"`
	Origin   string `json:"origin,omitempty"`
	Devices  int    `json:"devices"`  // devices enrolled (dev-0 is the owner)
	IMAPUser string `json:"imapUser"` // the fake's user name
	// Unread is how many unread INBOX messages the fake held at import:
	// the first sync is done when the Node holds them all.
	Unread  int    `json:"unread,omitempty"`
	Logical string `json:"logical,omitempty"`
	// ImportedAt and SyncedAt bound the first sync: from the import request
	// to the Node holding every seeded unread INBOX message.
	ImportedAt  *time.Time `json:"importedAt,omitempty"`
	SyncedAt    *time.Time `json:"syncedAt,omitempty"`
	SyncSeconds float64    `json:"syncSeconds,omitempty"`
	// Cursors are each device's mail delta cursor, so a run starts where
	// the last one stopped.
	Cursors map[string]string `json:"cursors,omitempty"`
}

func loadPopulation(path string) (*population, error) {
	p := &population{Kind: stateKind, path: path}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, p); err != nil || p.Kind != stateKind {
		return nil, fmt.Errorf("%s is not a loadgen state file", path)
	}
	return p, nil
}

// save writes the state file atomically.
func (p *population) save() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	temporary := p.path + ".tmp"
	if err := os.WriteFile(temporary, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, p.path)
}

// update changes a tenant under the state lock and saves.
func (p *population) update(change func()) error {
	p.mu.Lock()
	change()
	p.mu.Unlock()
	return p.save()
}

// devicesDir is where the devices' state directories live.
func (p *population) devicesDir() string { return filepath.Join(filepath.Dir(p.path), "devices") }

func (p *population) deviceDir(t *tenant, index int) string {
	return filepath.Join(p.devicesDir(), t.Name, fmt.Sprintf("dev-%d", index))
}

// ready are the tenants a run can drive: enrolled, imported and synced.
func (p *population) ready() []*tenant {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*tenant
	for _, t := range p.Tenants {
		if t.SyncedAt != nil && t.Devices > 0 && t.Logical != "" {
			out = append(out, t)
		}
	}
	return out
}
