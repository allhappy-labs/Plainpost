package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRenderedComposeClientIsTLSAndContainerReachable(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	composePath := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Deploy/sync-node/compose.yml"))
	output, err := renderCompose(composePath)
	if err != nil {
		t.Fatalf("render Compose contract: %v: %s", err, output)
	}
	rendered := string(output)
	for _, required := range []string{
		"PLAINPOST_NODE_CLIENT_ADDR: 0.0.0.0:8080",
		"PLAINPOST_NODE_CLIENT_PUBLIC_URL: https://localhost:8080",
		"PLAINPOST_NODE_CLIENT_TLS_CERT_FILE: /run/secrets/client_tls_cert",
		"PLAINPOST_NODE_CLIENT_TLS_KEY_FILE: /run/secrets/client_tls_key",
		"host_ip: 127.0.0.1",
		"target: 8080",
		"target: /run/secrets/client_tls_cert",
		"target: /run/secrets/client_tls_key",
		"PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES: \"104857600\"",
	} {
		if !strings.Contains(rendered, required) {
			t.Fatalf("rendered Compose contract lacks %q", required)
		}
	}
	if strings.Contains(rendered, "PLAINPOST_NODE_CLIENT_ADDR: 127.0.0.1:8080") {
		t.Fatal("rendered Compose publishes a container-loopback client listener")
	}
}

// The local development Node restarts after a crash or host reboot, like the
// Unraid artifact, but stays down once an operator stops it.
func TestRenderedComposeRestartsSyncNodeUnlessStopped(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	composePath := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Deploy/sync-node/compose.yml"))
	output, err := renderCompose(composePath)
	if err != nil {
		t.Fatalf("render Compose contract: %v: %s", err, output)
	}
	if !strings.Contains(string(output), "restart: unless-stopped") {
		t.Fatal("rendered Compose sync-node service lacks restart: unless-stopped")
	}
}

func TestRenderedComposeMountsNoMasterKeyValue(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	composePath := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Deploy/sync-node/compose.yml"))
	output, err := renderCompose(composePath)
	if err != nil {
		t.Fatalf("render Compose contract: %v: %s", err, output)
	}
	rendered := string(output)
	for _, required := range []string{
		"PLAINPOST_NODE_MASTER_KEY_FILE: /run/secrets/master_key",
		"PLAINPOST_NODE_MASTER_KEY_VERSION: \"1\"",
		"target: /run/secrets/master_key",
		"read_only: true",
	} {
		if !strings.Contains(rendered, required) {
			t.Fatalf("rendered Compose contract lacks %q", required)
		}
	}
	for _, forbidden := range []string{"PLAINPOST_NODE_MASTER_KEY: ", "PLAINPOST_NODE_DATABASE_URL: ", "PLAINPOST_NODE_S3_SECRET_KEY: "} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("rendered Compose exposes a secret value variable %q", forbidden)
		}
	}
}

func TestRenderedComposeRotationMountsStagedPair(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	base := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Deploy/sync-node/compose.yml"))
	rotation := filepath.Join(filepath.Dir(base), "compose.rotation.yml")
	output, err := renderCompose(base, rotation)
	if err != nil {
		t.Fatalf("render rotation Compose contract: %v: %s", err, output)
	}
	for _, required := range []string{
		"PLAINPOST_NODE_MASTER_KEY_VERSION: \"2\"",
		"PLAINPOST_NODE_PREVIOUS_MASTER_KEY_FILE: /run/secrets/master_key_previous",
		"PLAINPOST_NODE_PREVIOUS_MASTER_KEY_VERSION: \"1\"",
		"target: /run/secrets/master_key_previous",
		"read_only: true",
	} {
		if !strings.Contains(string(output), required) {
			t.Fatalf("rendered rotation Compose contract lacks %q", required)
		}
	}
}

func TestRenderedComposeS3MountsCredentialsByFile(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	t.Setenv("PLAINPOST_NODE_S3_ENDPOINT", "https://object-store.example.test")
	t.Setenv("PLAINPOST_NODE_S3_BUCKET", "plainpost-test-attachments")
	t.Setenv("PLAINPOST_NODE_S3_REGION", "us-east-1")
	t.Setenv("PLAINPOST_NODE_S3_ADDRESSING", "virtual")
	base := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Deploy/sync-node/compose.yml"))
	s3 := filepath.Join(filepath.Dir(base), "compose.s3.yml")
	output, err := renderCompose(base, s3)
	if err != nil {
		t.Fatalf("render S3 Compose contract: %v: %s", err, output)
	}
	rendered := string(output)
	for _, required := range []string{
		"PLAINPOST_NODE_ATTACHMENT_STORAGE: s3",
		"PLAINPOST_NODE_S3_REGION: us-east-1",
		"PLAINPOST_NODE_S3_ADDRESSING: virtual",
		"PLAINPOST_NODE_S3_ACCESS_KEY_FILE: /run/secrets/s3_access_key",
		"PLAINPOST_NODE_S3_SECRET_KEY_FILE: /run/secrets/s3_secret_key",
		"target: /run/secrets/s3_access_key",
		"target: /run/secrets/s3_secret_key",
		"read_only: true",
	} {
		if !strings.Contains(rendered, required) {
			t.Fatalf("rendered S3 Compose contract lacks %q", required)
		}
	}
	for _, forbidden := range []string{"PLAINPOST_NODE_S3_ACCESS_KEY: ", "PLAINPOST_NODE_S3_SECRET_KEY: ", "PLAINPOST_NODE_MASTER_KEY: ", "PLAINPOST_NODE_DATABASE_URL: "} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("rendered S3 Compose exposes a secret value variable %q", forbidden)
		}
	}
}

func renderCompose(paths ...string) ([]byte, error) {
	args := []string{"compose"}
	for _, path := range paths {
		args = append(args, "-f", path)
	}
	args = append(args, "config")
	command := exec.Command("docker", args...)
	command.Env = append(os.Environ(), "PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES=104857600")
	for _, path := range paths {
		if filepath.Base(path) == "compose.rotation.yml" {
			command.Env = append(command.Env, "PLAINPOST_NODE_MASTER_KEY_VERSION=2", "PLAINPOST_NODE_PREVIOUS_MASTER_KEY_VERSION=1")
			break
		}
	}
	return command.CombinedOutput()
}
