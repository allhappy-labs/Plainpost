package attachment

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestTask6UpstreamContractGate compiles the exact Task 3/4/5 seams Task 6
// consumes and verifies the checked-in fixture/schema amendments. It is a
// source contract gate, not a substitute for the independent review artifacts
// recorded in the Task 6 report.
func TestTask6UpstreamContractGate(t *testing.T) {
	if string(secrets.SecretKindAttachmentBlobLocatorKey) != "attachment_blob_locator_key" || string(secrets.SecretKindAttachmentBlobWrapRoot) != "attachment_blob_wrap_root" {
		t.Fatal("attachment key kinds changed")
	}
	var source PartSource = upstreamPartSourceStub{}
	var _ provider.PartRequest
	var _ provider.FetchedPart = upstreamFetchedPartStub{}
	if source == nil {
		t.Fatal("Task 4 PartSource contract is unavailable")
	}

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate upstream contract test")
	}
	repositoryRoot := filepath.Clean(filepath.Join(filepath.Dir(file), "../../../../.."))
	for _, check := range []struct {
		path  string
		facts []string
	}{
		{path: filepath.Join(repositoryRoot, "Protocol/provider-fixtures/mime-corpus.schema.json"), facts: []string{"attachment_boundaries", "65536", "65537"}},
		{path: filepath.Join(repositoryRoot, "Services/PlainpostGo/internal/node/sync/part_source.go"), facts: []string{"AttachmentPartSource", "WithSession", "FetchPart"}},
		{path: filepath.Join(repositoryRoot, "Services/PlainpostGo/internal/node/postgres/migrations/0010_attachment_blobs.sql"), facts: []string{"node_attachment_bindings", "descriptor_generation"}},
	} {
		contents, err := os.ReadFile(check.path)
		if err != nil {
			t.Fatal("read required upstream contract source")
		}
		for _, fact := range check.facts {
			if !strings.Contains(string(contents), fact) {
				t.Fatal("required upstream contract fact is absent")
			}
		}
	}
}

type upstreamPartSourceStub struct{}

func (upstreamPartSourceStub) FetchPart(context.Context, identity.LogicalMailboxID, provider.PartRequest) (provider.FetchedPart, error) {
	return upstreamFetchedPartStub{}, nil
}

type upstreamFetchedPartStub struct{ io.Reader }

func (upstreamFetchedPartStub) Read([]byte) (int, error)            { return 0, io.EOF }
func (upstreamFetchedPartStub) Close() error                        { return nil }
func (upstreamFetchedPartStub) Descriptor() provider.PartDescriptor { return provider.PartDescriptor{} }
func (upstreamFetchedPartStub) BytesRead() uint64                   { return 0 }
func (upstreamFetchedPartStub) SHA256() ([32]byte, bool)            { return [32]byte{}, true }
