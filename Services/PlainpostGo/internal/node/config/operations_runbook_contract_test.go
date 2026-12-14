package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOperationsRunbooksAreExecutableAndFailClosed(t *testing.T) {
	repository := repositoryRoot(t)
	for _, name := range []string{"backup-restore.md", "erase.md"} {
		path := filepath.Join(repository, "Deploy", "sync-node", "runbooks", name)
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		text := string(contents)
		if !strings.Contains(text, "set -euo pipefail") || !strings.Contains(text, "--no-deps") || !strings.Contains(text, "--project-name plainpost-sync-node") {
			t.Fatalf("%s lacks executable bounded Compose procedure", name)
		}
		if strings.Contains(text, "____") || strings.Contains(text, "TODO") || strings.Contains(text, "not executable") {
			t.Fatalf("%s retains a placeholder or non-executable claim", name)
		}
		blocks := shellBlocks(text)
		if len(blocks) == 0 {
			t.Fatalf("%s has no shell blocks", name)
		}
		for _, block := range blocks {
			command := exec.Command("bash", "-n")
			command.Stdin = strings.NewReader(block)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("%s shell syntax: %v: %s", name, err, output)
			}
		}
	}
	erase, _ := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "runbooks", "erase.md"))
	if !strings.Contains(string(erase), "ERASE SYNC NODE") || !strings.Contains(string(erase), "/v1/operations/erase") {
		t.Fatal("erase runbook lacks exact confirmation and authenticated route")
	}
}

// The contract above checks the documented shell vocabulary. The individual
// command blocks contain operator variables and are intentionally not run by
// repository tests against a host.
func shellBlocks(text string) []string {
	var blocks []string
	for _, marker := range []string{"```bash\n", "```sh\n"} {
		remaining := text
		for {
			start := strings.Index(remaining, marker)
			if start < 0 {
				break
			}
			remaining = remaining[start+len(marker):]
			end := strings.Index(remaining, "\n```")
			if end < 0 {
				break
			}
			blocks = append(blocks, remaining[:end])
			remaining = remaining[end+len("\n```"):]
		}
	}
	return blocks
}
