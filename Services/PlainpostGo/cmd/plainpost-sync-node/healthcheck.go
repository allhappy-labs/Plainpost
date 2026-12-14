package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
)

// nodeHealthcheckConfig is intentionally narrower than config.Config. The
// recurring container liveness probe must not validate writable state, start a
// runtime, or read a mounted secret just to reach the already-running TLS
// listener.
type nodeHealthcheckConfig struct {
	listenerPort    string
	publicURL       string
	certificateFile string
}

// runNodeHealthcheck is the container healthcheck. /healthz reports 503 once
// the Node's startup has stayed failed past startupLivenessThreshold; by then
// the in-process watchdog is also exiting so Docker restarts the container.
func runNodeHealthcheck(ctx context.Context, client *http.Client) error {
	cfg, err := nodeHealthcheckConfigFromEnvironment()
	if err != nil {
		return err
	}
	if client == nil {
		client, err = nodeProductionHealthcheckClient(cfg)
		if err != nil {
			return err
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://127.0.0.1:"+cfg.listenerPort+"/healthz", nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint status %d", response.StatusCode)
	}
	return nil
}

func nodeHealthcheckConfigFromEnvironment() (nodeHealthcheckConfig, error) {
	if os.Getenv("PLAINPOST_NODE_ENV") != "production" {
		return nodeHealthcheckConfig{}, errors.New("production node healthcheck is unavailable")
	}
	host, port, err := net.SplitHostPort(os.Getenv("PLAINPOST_NODE_CLIENT_ADDR"))
	if err != nil || host != "0.0.0.0" || port == "" {
		return nodeHealthcheckConfig{}, errors.New("node health listener is unavailable")
	}
	publicURL := os.Getenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL")
	parsed, err := url.Parse(publicURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return nodeHealthcheckConfig{}, errors.New("node health public URL is unavailable")
	}
	certificateFile := os.Getenv("PLAINPOST_NODE_CLIENT_TLS_CERT_FILE")
	return nodeHealthcheckConfig{listenerPort: port, publicURL: publicURL, certificateFile: certificateFile}, nil
}

func nodeProductionHealthcheckClient(cfg nodeHealthcheckConfig) (*http.Client, error) {
	publicURL, err := url.Parse(cfg.publicURL)
	if err != nil || publicURL.Scheme != "https" || publicURL.Hostname() == "" {
		return nil, errors.New("node health client is unavailable")
	}
	certificateBytes, err := os.ReadFile(cfg.certificateFile)
	if err != nil || len(certificateBytes) == 0 || len(certificateBytes) > 64*1024 {
		return nil, errors.New("node health client is unavailable")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certificateBytes) {
		return nil, errors.New("node health client is unavailable")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{ServerName: publicURL.Hostname(), RootCAs: roots, MinVersion: tls.VersionTLS13}
	return &http.Client{Timeout: 2 * time.Second, Transport: transport}, nil
}
