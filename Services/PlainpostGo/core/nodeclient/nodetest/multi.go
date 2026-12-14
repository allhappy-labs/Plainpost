package nodetest

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

// Nodes is several Nodes behind one client transport (#76: a device with a membership per Node): the dialer and
// the wrapper route each connection and request to the Node whose host it names, and the roots trust every Node's
// certificate. Each Node needs its own Config.Host.
type Nodes []*Node

// RootCAs trusts every Node's certificate.
func (ns Nodes) RootCAs() *x509.CertPool {
	pool := x509.NewCertPool()
	for _, n := range ns {
		chain := n.server.TLS.Certificates[0].Certificate
		ca, err := x509.ParseCertificate(chain[len(chain)-1])
		if err != nil {
			n.t.Fatalf("nodetest: the Node's CA: %v", err)
		}
		pool.AddCert(ca)
	}
	return pool
}

// Dialer reaches the listener of the Node whose host the address names (the first Node for any other).
func (ns Nodes) Dialer() nodeclient.Dialer { return nodesDialer{ns} }

type nodesDialer struct{ nodes Nodes }

func (d nodesDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d.nodes.byHost(address).Dialer().DialContext(ctx, network, address)
}

// WrapTransport is each Node's WrapTransport for the requests to its host.
func (ns Nodes) WrapTransport(base http.RoundTripper) http.RoundTripper {
	return nodesRoundTripper{nodes: ns, base: base}
}

type nodesRoundTripper struct {
	nodes Nodes
	base  http.RoundTripper
}

func (rt nodesRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return rt.nodes.byHost(request.URL.Host).WrapTransport(rt.base).RoundTrip(request)
}

// byHost is the Node whose host:port (or host) address is.
func (ns Nodes) byHost(address string) *Node {
	host := address
	if h, _, err := net.SplitHostPort(address); err == nil {
		host = h
	}
	for _, n := range ns {
		nodeHost, _, _ := net.SplitHostPort(n.host)
		if strings.EqualFold(nodeHost, host) {
			return n
		}
	}
	return ns[0]
}
