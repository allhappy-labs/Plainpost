package tenantkeys

import (
	"bytes"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestArenaLocked(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("key arena is locked only on linux and darwin")
	}
	if !arenaLocked() {
		t.Skipf("key arena is not locked: %s", memlockLimitReason())
	}
}

func TestArenaGrows(t *testing.T) {
	var slots []*slot
	defer func() {
		for _, s := range slots {
			keyArena.release(s)
		}
	}()
	for range slotsPerArena + 1 {
		s, err := keyArena.allocate()
		if err != nil {
			t.Fatal(err)
		}
		slots = append(slots, s)
	}
	seen := map[*[32]byte]bool{}
	for _, s := range slots {
		if seen[s.key] {
			t.Fatal("two live slots share key memory")
		}
		seen[s.key] = true
	}
	if slotsPerArena != 1024 || arenaSize != 64<<10 {
		t.Fatal("arena geometry differs from 64 KiB / 1,024 slots")
	}
	for _, s := range slots {
		if seen[s.derived] {
			t.Fatal("a derived key shares key memory")
		}
		seen[s.derived] = true
	}
}

// captureLog sends slog's default logger to a buffer for the test.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buffer := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buffer, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// secondArenaUnlocked is a pool whose first arena locks and every later one does
// not (a finite RLIMIT_MEMLOCK used up by the first).
func secondArenaUnlocked() (*arenas, *int) {
	mapped, unmapped := 0, 0
	pool := &arenas{allLocked: true, mapArena: func() ([]byte, bool) {
		mapped++
		return make([]byte, arenaSize), mapped == 1
	}, unmapArena: func([]byte) { unmapped++ }}
	return pool, &unmapped
}

// SEC-4: a later arena that cannot be locked is logged once with a fixed code and
// counted, and with RequireLockedKeyMemory (production) its slots are refused
// instead of silently holding keys in swappable memory.
func TestUnlockedLaterArenaIsLoggedCountedAndRefusedInProduction(t *testing.T) {
	logs := captureLog(t)
	pool, unmapped := secondArenaUnlocked()
	pool.requireLocked = true
	for range slotsPerArena {
		if _, err := pool.allocate(); err != nil {
			t.Fatalf("a slot of the locked first arena: %v", err)
		}
	}
	for range 2 {
		if _, err := pool.allocate(); !errors.Is(err, ErrKeyMemoryUnlocked) {
			t.Fatalf("slot 1,025 from an unlocked arena = %v, want ErrKeyMemoryUnlocked", err)
		}
	}
	if pool.count != 1 || pool.refused != 2 || pool.unlocked != 0 || !pool.allLocked || *unmapped != 2 {
		t.Fatalf("count=%d refused=%d unlocked=%d allLocked=%t unmapped=%d", pool.count, pool.refused, pool.unlocked, pool.allLocked, *unmapped)
	}
	if got := strings.Count(logs.String(), "code=key_memory_unlocked"); got != 1 {
		t.Fatalf("key_memory_unlocked logged %d times, want once:\n%s", got, logs.String())
	}
}

// Outside production the unlocked arena is used, still logged once and counted.
func TestUnlockedLaterArenaIsUsedButReportedOutsideProduction(t *testing.T) {
	logs := captureLog(t)
	pool, _ := secondArenaUnlocked()
	for range 2*slotsPerArena + 1 {
		if _, err := pool.allocate(); err != nil {
			t.Fatal(err)
		}
	}
	if pool.count != 3 || pool.unlocked != 2 || pool.allLocked {
		t.Fatalf("count=%d unlocked=%d allLocked=%t", pool.count, pool.unlocked, pool.allLocked)
	}
	if got := strings.Count(logs.String(), "code=key_memory_unlocked"); got != 1 {
		t.Fatalf("key_memory_unlocked logged %d times, want once", got)
	}
}

// storeKey's refusal releases the current slot it already took when the
// previous key's slot is refused, and the gauge lines carry no tenant.
func TestStoreKeyRefusesAnUnlockedSlotAndKeyMemoryMetricsAreTenantFree(t *testing.T) {
	saved := keyArena
	pool, _ := secondArenaUnlocked()
	pool.requireLocked = true
	keyArena = pool
	t.Cleanup(func() { keyArena = saved })
	for range slotsPerArena - 1 {
		if _, err := pool.allocate(); err != nil {
			t.Fatal(err)
		}
	}
	current, previous := [32]byte{1}, [32]byte{2}
	if _, err := storeKey(&current, 2, &previous, 1); !errors.Is(err, ErrKeyMemoryUnlocked) {
		t.Fatalf("storeKey with no locked slot for the previous key = %v", err)
	}
	if len(pool.free) != 1 {
		t.Fatalf("free slots = %d, want the current key's slot given back", len(pool.free))
	}
	metrics := string(KeyMemoryMetrics())
	for _, want := range []string{"plainpost_node_key_arenas 1\n", "plainpost_node_key_arenas_unlocked 0\n", "plainpost_node_key_arenas_refused_total 1\n"} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metrics)
		}
	}
	if strings.Contains(metrics, "tenant") {
		t.Fatal("key memory metrics name a tenant")
	}
}
