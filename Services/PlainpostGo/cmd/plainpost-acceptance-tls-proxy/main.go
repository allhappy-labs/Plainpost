// plainpost-acceptance-tls-proxy gives the disposable Central process a real
// HTTPS edge. It is acceptance-only and cannot alter shipping trust policy.
package main

import (
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"time"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if err := checkUpstream(os.Getenv("PLAINPOST_ACCEPTANCE_UPSTREAM")); err != nil {
			os.Exit(1)
		}
		return
	}
	handler, err := newProxy(os.Getenv("PLAINPOST_ACCEPTANCE_UPSTREAM"))
	if err != nil {
		os.Exit(1)
	}
	address, err := listenAddress(os.Getenv("PLAINPOST_ACCEPTANCE_LISTEN_ADDR"))
	if err != nil {
		os.Exit(1)
	}
	server := &http.Server{Addr: address, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 * 1024}
	if server.ListenAndServeTLS("/run/tls/server.crt", "/run/tls/server.key") != nil {
		os.Exit(1)
	}
}

func checkUpstream(raw string) error {
	upstream, err := url.Parse(raw)
	if err != nil || upstream.Scheme != "http" || upstream.Host == "" || upstream.User != nil || upstream.Path != "" || upstream.RawQuery != "" || upstream.Fragment != "" {
		return errors.New("acceptance upstream is invalid")
	}
	request, err := http.NewRequest(http.MethodGet, upstream.String()+"/readyz", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 2 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("acceptance upstream is not ready")
	}
	return nil
}

func listenAddress(value string) (string, error) {
	if value == "" {
		return ":443", nil
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil || host != "" || !validPort(port) {
		return "", errors.New("acceptance listen address is invalid")
	}
	return value, nil
}

func validPort(value string) bool {
	port, err := strconv.Atoi(value)
	return err == nil && port > 0 && port <= 65535 && strconv.Itoa(port) == value
}

func newProxy(raw string) (http.Handler, error) {
	upstream, err := url.Parse(raw)
	if err != nil || upstream.Scheme != "http" || upstream.Host == "" || upstream.User != nil || upstream.Path != "" || upstream.RawQuery != "" || upstream.Fragment != "" {
		return nil, errors.New("acceptance upstream is invalid")
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	proxy.ErrorHandler = func(writer http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(writer, "acceptance upstream unavailable", http.StatusBadGateway)
	}
	return proxy, nil
}
