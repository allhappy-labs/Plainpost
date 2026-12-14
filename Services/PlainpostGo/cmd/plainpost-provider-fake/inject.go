package main

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// InjectSubjectPrefix starts the subject of every injected message; the
// rest is the injection time in Unix nanoseconds, so a load generator that
// sees the message can tell how long it took to arrive.
const InjectSubjectPrefix = "plainpost-load-inject "

// injector delivers generated mail to the INBOX of random users at a set
// rate, for load runs: the users it was given, else any known user (one
// that signed in or was delivered to).
type injector struct {
	server *providertest.Server

	mu        sync.Mutex
	perSecond float64
	users     []string
	injected  uint64
	wake      chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
}

func newInjector(server *providertest.Server) *injector {
	in := &injector{server: server, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go in.run()
	return in
}

// set changes the rate and the users (nil: every known user); a zero rate
// stops injecting.
func (in *injector) set(perSecond float64, users []string) {
	in.mu.Lock()
	in.perSecond, in.users = perSecond, users
	in.mu.Unlock()
	select {
	case in.wake <- struct{}{}:
	default:
	}
}

func (in *injector) state() (perSecond float64, injected uint64) {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.perSecond, in.injected
}

func (in *injector) stop() { in.stopOnce.Do(func() { close(in.done) }) }

func (in *injector) run() {
	for {
		in.mu.Lock()
		rate := in.perSecond
		in.mu.Unlock()
		var tick <-chan time.Time
		if rate > 0 {
			// Exponential gaps: arrivals are a Poisson process at the rate.
			tick = time.After(time.Duration(rand.ExpFloat64() / rate * float64(time.Second)))
		}
		select {
		case <-in.done:
			return
		case <-in.wake:
		case <-tick:
			in.injectOne()
		}
	}
}

func (in *injector) injectOne() {
	in.mu.Lock()
	users := in.users
	in.mu.Unlock()
	if len(users) == 0 {
		users = in.server.Users()
	}
	if len(users) == 0 {
		return
	}
	user := users[rand.IntN(len(users))]
	in.mu.Lock()
	in.injected++
	index := 1_000_000 + int(in.injected)
	in.mu.Unlock()
	raw := providertest.LoadMessage(user, index, fmt.Sprintf("%s%d", InjectSubjectPrefix, time.Now().UnixNano()))
	in.server.DeliverTo(user, "INBOX", raw)
}
