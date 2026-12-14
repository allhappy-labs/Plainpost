package clientapi

import (
	"context"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// MailDeltasWaitCapability is the /v1/capabilities feature a Node lists when
// POST /v1/mail/deltas honors waitMilliseconds.
const MailDeltasWaitCapability = "mail_deltas_wait.v1"

// maxDeltaWaitersPerDevice bounds the requests one device may hold at once.
// A request over the bound answers its empty page at once.
const maxDeltaWaitersPerDevice = 2

// deltaWaiterSlots counts the held mail delta requests of each device.
type deltaWaiterSlots struct {
	mu      sync.Mutex
	holding map[identity.DeviceID]int
}

func (slots *deltaWaiterSlots) acquire(device identity.DeviceID) bool {
	slots.mu.Lock()
	defer slots.mu.Unlock()
	if slots.holding[device] >= maxDeltaWaitersPerDevice {
		return false
	}
	if slots.holding == nil {
		slots.holding = map[identity.DeviceID]int{}
	}
	slots.holding[device]++
	return true
}

func (slots *deltaWaiterSlots) release(device identity.DeviceID) {
	slots.mu.Lock()
	defer slots.mu.Unlock()
	if slots.holding[device] <= 1 {
		delete(slots.holding, device)
		return
	}
	slots.holding[device]--
}

func (slots *deltaWaiterSlots) count(device identity.DeviceID) int {
	slots.mu.Lock()
	defer slots.mu.Unlock()
	return slots.holding[device]
}

type holdOutcome int

const (
	// holdEnded: the wait elapsed, the request was cancelled, the Node is
	// shutting down, or the device was removed. Answer the empty page.
	holdEnded holdOutcome = iota
	// holdChanged: a projection change committed; read again.
	holdChanged
	// holdTrustHeadChanged: the trust head moved; answer at once so the
	// client syncs its chain.
	holdTrustHeadChanged
)

// holdForProjectionChange blocks until changed fires, the trust head moves
// (when the Node orders its trust), or the wait elapses, the request is
// cancelled or the Node shuts down. It returns holdEnded at once when the
// device already holds its cap.
func (service *Service) holdForProjectionChange(ctx context.Context, device identity.DeviceID, changed, trust <-chan struct{}, wait time.Duration) holdOutcome {
	if !service.deltaWaiters.acquire(device) {
		return holdEnded
	}
	defer service.deltaWaiters.release(device)
	closed := service.deviceWaits.channel(device)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-changed:
		return holdChanged
	case <-trust:
		return holdTrustHeadChanged
	case <-timer.C:
	case <-ctx.Done():
	case <-service.changes.Done():
	case <-closed:
	}
	return holdEnded
}

// trustHeadSignal wakes held delta requests when the trust head moves. It
// is off (never fires) until a Node that orders its trust enables it.
type trustHeadSignal struct {
	mu      sync.Mutex
	enabled bool
	waiting chan struct{}
}

func (signal *trustHeadSignal) channel() <-chan struct{} {
	signal.mu.Lock()
	defer signal.mu.Unlock()
	if !signal.enabled {
		return nil
	}
	if signal.waiting == nil {
		signal.waiting = make(chan struct{})
	}
	return signal.waiting
}

func (signal *trustHeadSignal) notify() {
	signal.mu.Lock()
	waiting := signal.waiting
	signal.waiting = nil
	signal.mu.Unlock()
	if waiting != nil {
		close(waiting)
	}
}

// EnableTrustHeadSignal makes held mail delta requests answer early, with
// trustHeadChanged, when NotifyTrustHeadChanged is called. Only a Node that
// orders its account's trust enables it.
func (service *Service) EnableTrustHeadSignal() {
	if service == nil {
		return
	}
	service.trustHead.mu.Lock()
	service.trustHead.enabled = true
	service.trustHead.mu.Unlock()
}

// NotifyTrustHeadChanged wakes every held mail delta request.
func (service *Service) NotifyTrustHeadChanged() {
	if service == nil {
		return
	}
	service.trustHead.notify()
}

// deviceWaitClosers ends the held requests of one device at once, when the
// trust chain removes it.
type deviceWaitClosers struct {
	mu      sync.Mutex
	waiting map[identity.DeviceID]chan struct{}
}

func (closers *deviceWaitClosers) channel(device identity.DeviceID) <-chan struct{} {
	closers.mu.Lock()
	defer closers.mu.Unlock()
	if closers.waiting == nil {
		closers.waiting = map[identity.DeviceID]chan struct{}{}
	}
	channel, ok := closers.waiting[device]
	if !ok {
		channel = make(chan struct{})
		closers.waiting[device] = channel
	}
	return channel
}

func (closers *deviceWaitClosers) close(device identity.DeviceID) {
	closers.mu.Lock()
	channel, ok := closers.waiting[device]
	delete(closers.waiting, device)
	closers.mu.Unlock()
	if ok {
		close(channel)
	}
}

// CloseDeviceWaits answers every mail delta request device holds now, with
// its empty page. The Node calls it once a removal of device is stored; the
// device's next request is refused.
func (service *Service) CloseDeviceWaits(device identity.DeviceID) {
	if service == nil || device.IsZero() {
		return
	}
	service.deviceWaits.close(device)
}
