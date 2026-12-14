package contentseal

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// benchSizes are typical sealed field sizes: a notification preview or
// List-Unsubscribe header, an operation's canonical bytes, a text body and
// an HTML body.
var benchSizes = []int{64, 1 << 10, 8 << 10, 64 << 10}

func benchSealer(b *testing.B) *Sealer {
	b.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(b.TempDir(), "master.key")
	if err := os.WriteFile(path, key, 0o600); err != nil {
		b.Fatal(err)
	}
	provider, err := tenantkeys.NewFileProvider(secrets.FileMasterKeySource{CurrentPath: path, CurrentVersion: 1})
	if err != nil {
		b.Fatal(err)
	}
	return New(provider, fixedTenant(tenant.ID{1, 2, 3}))
}

func BenchmarkSeal(b *testing.B) {
	s := benchSealer(b)
	ctx := context.Background()
	row := Row("01J9Z3", "42")
	for _, size := range benchSizes {
		plaintext := make([]byte, size)
		b.Run(fmt.Sprintf("bytes=%d", size), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := s.Seal(ctx, BodyText, row, plaintext); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkOpen(b *testing.B) {
	s := benchSealer(b)
	ctx := context.Background()
	row := Row("01J9Z3", "42")
	for _, size := range benchSizes {
		sealed, err := s.Seal(ctx, BodyText, row, make([]byte, size))
		if err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("bytes=%d", size), func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := s.Open(ctx, BodyText, row, sealed); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkOpenParallel is many requests opening small fields of one tenant
// at once, as a mailbox listing does.
func BenchmarkOpenParallel(b *testing.B) {
	s := benchSealer(b)
	ctx := context.Background()
	row := Row("01J9Z3", "42")
	sealed, err := s.Seal(ctx, NotificationPreview, row, make([]byte, 256))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := s.Open(ctx, NotificationPreview, row, sealed); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
