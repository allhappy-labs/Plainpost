// Package systemdns is the MX and SRV lookups of provider detection, through
// the platform's own resolver.
//
// Go answers MX and SRV with its own DNS client, which reads the name servers
// from /etc/resolv.conf. An iPhone app has no such file, so Go falls back to
// 127.0.0.1:53, every lookup fails, and detection loses its MX stage (a
// Purelymail or custom-domain Workspace, Microsoft 365 or Fastmail address)
// and its SRV stage. On Apple platforms the lookups go through DNS-SD to
// mDNSResponder instead, the system resolver both apps' other connections
// already use: the core's C archive (core/cmd/libplainpostcore, the core's one
// cgo package) sets it as the Platform. Elsewhere (the Sync Node on Linux) they
// stay net.DefaultResolver's.
package systemdns

import (
	"context"
	"net"
	"sync/atomic"
)

// Platform answers the lookups in place of net.DefaultResolver. LookupSRV
// takes the whole name (_imaps._tcp.<domain>).
type Platform interface {
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupSRV(ctx context.Context, name string) (string, []*net.SRV, error)
}

var platform atomic.Pointer[Platform]

// SetPlatform makes p answer every later lookup; nil goes back to
// net.DefaultResolver.
func SetPlatform(p Platform) {
	if p == nil {
		platform.Store(nil)
		return
	}
	platform.Store(&p)
}

func lookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	if p := platform.Load(); p != nil {
		return (*p).LookupMX(ctx, name)
	}
	return net.DefaultResolver.LookupMX(ctx, name)
}

func lookupSRV(ctx context.Context, name string) (string, []*net.SRV, error) {
	if p := platform.Load(); p != nil {
		return (*p).LookupSRV(ctx, name)
	}
	return net.DefaultResolver.LookupSRV(ctx, "", "", name)
}

// Resolver is autoconfig.Resolver over the platform's resolver.
type Resolver struct{}

// LookupMX is net.Resolver.LookupMX's: hosts end in ".", best preference first.
func (Resolver) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	return lookupMX(ctx, name)
}

// LookupSRV is net.Resolver.LookupSRV's. With empty service and proto it looks
// name up as given (detection passes _imaps._tcp.<domain>).
func (Resolver) LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error) {
	if service != "" || proto != "" {
		name = "_" + service + "._" + proto + "." + name
	}
	return lookupSRV(ctx, name)
}
