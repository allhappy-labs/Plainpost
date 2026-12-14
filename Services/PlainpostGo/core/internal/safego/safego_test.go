package safego

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunTurnsAPanicIntoAnError(t *testing.T) {
	err := Run("unit", func() error { panic("boom") })
	panicErr, ok := As(err)
	if !ok {
		t.Fatalf("Run error = %v, want a *PanicError", err)
	}
	if panicErr.Site != "unit" || panicErr.Value != "boom" || !strings.Contains(string(panicErr.Stack), "safego_test.go") {
		t.Fatalf("PanicError = %+v, want site, value and the panicking stack", panicErr)
	}
	want := errors.New("plain")
	if err := Run("unit", func() error { return want }); err != want {
		t.Fatalf("Run error = %v, want the function's own error", err)
	}
}

func TestGuardReportsThePanic(t *testing.T) {
	var heard []*PanicError
	err := Guard("unit", func(p *PanicError) { heard = append(heard, p) }, func() error {
		var m map[string]int
		m["x"]++ // a nil map write: a runtime panic
		return nil
	})
	if _, ok := As(err); !ok || len(heard) != 1 || heard[0] != err {
		t.Fatalf("Guard = %v, heard %v; want the panic returned and reported once", err, heard)
	}
	if err := Guard("unit", func(*PanicError) { t.Fatal("reported without a panic") }, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestGoContainsAPanicOnItsGoroutine(t *testing.T) {
	heard := make(chan *PanicError, 1)
	Go("loop", func(p *PanicError) { heard <- p }, func() { panic(errors.New("poison")) })
	select {
	case p := <-heard:
		if p.Site != "loop" {
			t.Fatalf("site = %q", p.Site)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the goroutine's panic was not reported")
	}
}

func TestAFaultThatPanicsIsDropped(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	Go("loop", func(*PanicError) { defer wg.Done(); panic("the reporter too") }, func() { panic("boom") })
	wg.Wait() // reaching here, with the process alive, is the test
	Deliver(nil, nil)
	Deliver(nil, Recovered("default report", "boom")) // the default report is a log line
}

func TestTheContextCarriesTheFault(t *testing.T) {
	if FaultFrom(context.Background()) != nil {
		t.Fatal("a bare context carries a fault")
	}
	if ctx := WithFault(context.Background(), nil); FaultFrom(ctx) != nil {
		t.Fatal("WithFault(nil) set a fault")
	}
	var heard *PanicError
	ctx := WithFault(context.Background(), func(p *PanicError) { heard = p })
	derived, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	Report(derived, Recovered("deep", "boom"))
	if heard == nil || heard.Site != "deep" {
		t.Fatalf("Report heard %v, want the derived context's fault to hear it", heard)
	}
}

func TestBackoffDoublesToFiveMinutes(t *testing.T) {
	for n, want := range map[int]time.Duration{0: time.Second, 1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 9: 256 * time.Second, 10: 5 * time.Minute, 1000: 5 * time.Minute} {
		if got := Backoff(n); got != want {
			t.Errorf("Backoff(%d) = %v, want %v", n, got, want)
		}
	}
}
