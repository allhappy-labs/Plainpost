package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
)

// nodeAttachmentBackend is retained only by the private lifecycle coordinator.
// Its BlobStore remains opaque to main and all HTTP callers.
type nodeAttachmentBackend struct {
	store attachment.BlobStore
	close io.Closer
}

func (backend nodeAttachmentBackend) Ready(ctx context.Context) error {
	if ctx == nil || backend.store == nil {
		return errors.New("attachment backend is unavailable")
	}
	// Repository maintenance owns the bounded backend probe. HTTP readiness
	// only reads its cached lifecycle state and must not issue network I/O.
	return nil
}

var errMountedS3Credential = errors.New("mounted S3 credential is unavailable")

// openNodeAttachmentBackend opens the configured backend inside ns: single
// mode passes attachment.InstallationNamespace (today's layout), multi mode
// the tenant's attachment.TenantNamespace, so tenants sharing one root or
// bucket never list or delete each other's objects.
func openNodeAttachmentBackend(ctx context.Context, cfg config.Config, ns attachment.Namespace) (nodeAttachmentBackend, error) {
	switch cfg.AttachmentStorage {
	case "filesystem":
		var store attachment.BlobStore
		var err error
		if cfg.AttachmentDirectoryRelative != "" {
			store, err = attachment.NewFilesystemBlobStoreRelative(cfg.DataDir, cfg.AttachmentDirectoryRelative, ns)
		} else if relative, beneath := attachmentDirectoryBeneathDataDir(cfg.DataDir, cfg.AttachmentDirectory); beneath {
			store, err = attachment.NewFilesystemBlobStoreBeneathDataRoot(cfg.DataDir, relative, ns)
		} else {
			store, err = attachment.NewFilesystemBlobStore(cfg.AttachmentDirectory, ns)
		}
		if err != nil {
			logFilesystemAttachmentFailure(cfg.AttachmentDirectory, err)
			return nodeAttachmentBackend{}, errors.New("attachment filesystem backend is unavailable")
		}
		closer, ok := store.(io.Closer)
		if !ok {
			logFilesystemAttachmentFailure(cfg.AttachmentDirectory, errors.New("filesystem adapter is not closable"))
			return nodeAttachmentBackend{}, errors.New("attachment filesystem backend is unavailable")
		}
		return nodeAttachmentBackend{store: store, close: closer}, nil
	case "s3":
		stageRoot, err := nodeS3StageRoot(cfg.DataDir, cfg.S3StageDirectory)
		if err != nil {
			slog.Error("sync node S3 dependency failed", "component", "stage_root")
			return nodeAttachmentBackend{}, err
		}
		storeConfig, err := newNodeS3BlobStoreConfig(cfg, stageRoot)
		if err != nil {
			slog.Error("sync node S3 dependency failed", "component", "configuration")
			return nodeAttachmentBackend{}, err
		}
		storeConfig.Namespace = ns
		defer wipeNodeCredential(storeConfig.Credentials.AccessKeyID)
		defer wipeNodeCredential(storeConfig.Credentials.SecretAccessKey)
		store, err := attachment.NewS3BlobStore(storeConfig)
		if err != nil {
			component := "adapter_other"
			if errors.Is(err, attachment.ErrInvalid) {
				component = "adapter_invalid"
			} else if errors.Is(err, attachment.ErrUnavailable) {
				component = "adapter_unavailable"
			} else if errors.Is(err, attachment.ErrCorrupt) {
				component = "adapter_corrupt"
			}
			slog.Error("sync node S3 dependency failed", "component", component)
			return nodeAttachmentBackend{}, errors.New("attachment S3 backend is unavailable")
		}
		closer, ok := store.(io.Closer)
		if !ok {
			return nodeAttachmentBackend{}, errors.New("attachment S3 backend is unavailable")
		}
		return nodeAttachmentBackend{store: store, close: closer}, nil
	default:
		return nodeAttachmentBackend{}, errors.New("attachment backend is unavailable")
	}
}

func filesystemAttachmentErrorCategory(err error) string {
	switch {
	case errors.Is(err, attachment.ErrInvalid):
		return "invalid"
	case errors.Is(err, attachment.ErrCorrupt):
		return "corrupt"
	case errors.Is(err, attachment.ErrUnavailable):
		return "unavailable"
	default:
		return "other"
	}
}

func logFilesystemAttachmentFailure(root string, err error) {
	if !startupDiagnosticsEnabled() {
		return
	}
	exists, directory, mode := false, false, "unknown"
	if info, statErr := os.Stat(root); statErr == nil {
		exists = true
		directory = info.IsDir()
		mode = fmt.Sprintf("%#o", info.Mode().Perm())
	}
	stage, errnoClass := attachment.FilesystemFailureDiagnostics(err)
	slog.Info("[DEBUG-sync-node-startup] filesystem attachment backend failed", "component", filesystemAttachmentErrorCategory(err), "stage", stage, "errno_class", errnoClass, "absolute", filepath.IsAbs(root), "exists", exists, "directory", directory, "mode", mode)
}

// newNodeS3BlobStoreConfig is the runtime credential boundary. Config retains
// mounted filenames only; this function reads them once, copies their bounded
// bytes into the Plainpost-owned adapter value, then wipes its temporary
// buffers. The attachment adapter owns SDK construction and does not consult
// ambient AWS credentials.
func newNodeS3BlobStoreConfig(cfg config.Config, stageRoot string) (attachment.S3BlobStoreConfig, error) {
	if cfg.AttachmentStorage != "s3" || cfg.S3Endpoint == "" || cfg.S3Bucket == "" || cfg.S3Region == "" || (cfg.S3Addressing != "path" && cfg.S3Addressing != "virtual") {
		return attachment.S3BlobStoreConfig{}, errors.New("S3 runtime configuration is unavailable")
	}
	if stageRoot == "" {
		return attachment.S3BlobStoreConfig{}, errors.New("attachment staging root is unavailable")
	}
	accessKey, err := readMountedS3Credential(cfg.S3AccessKeyFile)
	if err != nil {
		return attachment.S3BlobStoreConfig{}, errors.New("S3 access credential is unavailable")
	}
	defer wipeNodeCredential(accessKey)
	secretKey, err := readMountedS3Credential(cfg.S3SecretKeyFile)
	if err != nil {
		return attachment.S3BlobStoreConfig{}, errors.New("S3 secret credential is unavailable")
	}
	defer wipeNodeCredential(secretKey)
	addressing := attachment.S3AddressingPath
	if cfg.S3Addressing == "virtual" {
		addressing = attachment.S3AddressingVirtual
	}
	return attachment.S3BlobStoreConfig{
		Endpoint: cfg.S3Endpoint, Region: cfg.S3Region, Bucket: cfg.S3Bucket,
		Addressing: addressing, StageRoot: stageRoot,
		Credentials: attachment.S3StaticCredentials{
			AccessKeyID:     append([]byte(nil), accessKey...),
			SecretAccessKey: append([]byte(nil), secretKey...),
		},
	}, nil
}

func nodeS3StageRoot(dataDir string, configured ...string) (string, error) {
	root := ""
	if len(configured) > 0 {
		root = configured[0]
	}
	if root == "" {
		if dataDir == "" {
			return "", errors.New("attachment staging root is unavailable")
		}
		root = filepath.Join(dataDir, "attachment-staging")
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return "", errors.New("attachment staging root is unavailable")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("attachment staging root is unavailable")
	}
	return root, nil
}

// attachmentDirectoryBeneathDataDir reports the attachment directory's path
// relative to the data directory when it lies strictly below it. Deployments
// mount the data directory, so such a root is opened beneath it instead of
// crossing the data mount as an intermediate path component.
func attachmentDirectoryBeneathDataDir(dataDir, attachmentDirectory string) (string, bool) {
	if !filepath.IsAbs(dataDir) || filepath.Clean(dataDir) != dataDir || filepath.Clean(attachmentDirectory) != attachmentDirectory {
		return "", false
	}
	relative, err := filepath.Rel(dataDir, attachmentDirectory)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, "../") {
		return "", false
	}
	return relative, true
}
