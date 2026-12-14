package httpserver

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
)

type cellClientKey struct{}

// WithCellClientAddress records addr as the request's client address. Only
// the cell listener sets it, from the Plainpost-Cell-Client header of a
// request another process of the cell proxied (the device's own IP); no
// header on any other listener reaches it.
func WithCellClientAddress(ctx context.Context, addr netip.Addr) context.Context {
	if !addr.IsValid() {
		return ctx
	}
	return context.WithValue(ctx, cellClientKey{}, addr.Unmap().WithZone(""))
}

// CellClientAddress returns the address WithCellClientAddress recorded.
func CellClientAddress(ctx context.Context) (netip.Addr, bool) {
	addr, ok := ctx.Value(cellClientKey{}).(netip.Addr)
	return addr, ok && addr.IsValid()
}

// EdgeClientHeader is the header a trusted edge (a TLS-terminating proxy in
// front of the Node) sets to the device's IP address.
const EdgeClientHeader = "Plainpost-Edge-Client"

type edgeClientKey struct{}

// WithTrustedEdge serves next behind the edge rule: Plainpost-Edge-Client is
// deleted (in any case) from every request, and its value becomes the
// request's edge client address only when the TCP peer is inside trusted and
// the value is exactly one IP address (no port, list or zone). A trusted peer
// with a missing or invalid header keeps its own address, so the request is
// served and limited, only less finely. An empty trusted list only strips.
func WithTrustedEdge(trusted []netip.Prefix, next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var values []string
		for key, v := range request.Header {
			if strings.EqualFold(key, EdgeClientHeader) {
				values = append(values, v...)
				delete(request.Header, key)
			}
		}
		if len(values) == 1 && len(trusted) > 0 {
			if peer, ok := peerAddress(request.RemoteAddr); ok && prefixesContain(trusted, peer) {
				if client, err := netip.ParseAddr(values[0]); err == nil && client.Zone() == "" {
					request = request.WithContext(context.WithValue(request.Context(), edgeClientKey{}, client.Unmap()))
				}
			}
		}
		next.ServeHTTP(writer, request)
	})
}

func prefixesContain(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func peerAddress(remoteAddr string) (netip.Addr, bool) {
	if addrPort, err := netip.ParseAddrPort(remoteAddr); err == nil {
		return addrPort.Addr().Unmap().WithZone(""), true
	}
	if addr, err := netip.ParseAddr(remoteAddr); err == nil {
		return addr.Unmap().WithZone(""), true
	}
	return netip.Addr{}, false
}

// ClientAddress is the request's client: the cell client (cell listener),
// else the trusted edge client, else RemoteAddr's IP.
func ClientAddress(request *http.Request) (netip.Addr, bool) {
	if addr, ok := CellClientAddress(request.Context()); ok {
		return addr, true
	}
	if addr, ok := request.Context().Value(edgeClientKey{}).(netip.Addr); ok && addr.IsValid() {
		return addr, true
	}
	return peerAddress(request.RemoteAddr)
}
