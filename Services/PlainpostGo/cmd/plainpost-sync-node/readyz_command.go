package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

const readyzCommand = "readyz"

// runNodeReadyzCommand prints the admin listener's /readyz detail. The admin
// listener is loopback-only inside the container and the image has no HTTP
// client, so operators run this through docker compose exec. It exits
// non-zero when the Node is not ready, after printing the detail.
func runNodeReadyzCommand(ctx context.Context, stdout io.Writer) error {
	host, port, err := net.SplitHostPort(os.Getenv("PLAINPOST_NODE_ADMIN_ADDR"))
	if err != nil || port == "" || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("node admin listener is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/readyz", nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return errors.New("node admin listener did not answer")
	}
	defer response.Body.Close()
	if _, err := io.Copy(stdout, io.LimitReader(response.Body, 64*1024)); err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("node is not ready: status %d", response.StatusCode)
	}
	return nil
}
