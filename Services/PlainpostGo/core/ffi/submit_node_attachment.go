package ffi

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

// NodeAttachmentFetch (P6-t): an attachment streamed from the Node to a file the host names, on the
// core's Node lane. The sequence is committed when the head arrives, before the body is read
// (NodeSessionTransport.swift:611–619); up to 50 MiB (the transport's stream cap). The body goes to a
// temporary file beside the destination (0600) and is renamed into place only when complete.

const nodeAttachmentPrefix = "/v1/mail/attachments/"

func (c *core) nodeAttachmentFetch(ctx context.Context, request api.NodeAttachmentFetch) api.ResponseEnvelope {
	if !strings.HasPrefix(request.Path, nodeAttachmentPrefix) || len(request.Path) == len(nodeAttachmentPrefix) {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "path must be a "+nodeAttachmentPrefix+" route")
	}
	if !filepath.IsAbs(request.Destination) || filepath.Clean(request.Destination) != request.Destination {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "destination must be a clean absolute file path")
	}
	sess, err := c.nodeSession(ctx, request.NodeAccountID)
	if err != nil {
		return nodeLaneErrorResponse(err)
	}
	file, err := os.CreateTemp(filepath.Dir(request.Destination), ".pp-attachment-*")
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, "creating the attachment file: "+err.Error())
	}
	temp := file.Name()
	keep := false
	defer func() {
		if !keep {
			_ = file.Close()
			_ = os.Remove(temp)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return errorResponse(api.CoreErrorCodeInternal, "creating the attachment file: "+err.Error())
	}
	head, err := sess.Stream(ctx, nodeclient.Request{Method: http.MethodGet, Path: request.Path, Caller: nodeclient.CallerService}, file)
	if err != nil {
		return nodeLaneErrorResponse(err)
	}
	if head.Status < 200 || head.Status > 299 {
		return okResponse(api.Result{NodeAttachmentFetchResult: &api.NodeAttachmentFetchResult{Status: int64(head.Status)}})
	}
	if err := file.Sync(); err != nil {
		return errorResponse(api.CoreErrorCodeInternal, "writing the attachment file: "+err.Error())
	}
	if err := file.Close(); err != nil {
		return errorResponse(api.CoreErrorCodeInternal, "writing the attachment file: "+err.Error())
	}
	if err := os.Rename(temp, request.Destination); err != nil {
		_ = os.Remove(temp)
		keep = true
		return errorResponse(api.CoreErrorCodeInternal, "placing the attachment file: "+err.Error())
	}
	keep = true
	return okResponse(api.Result{NodeAttachmentFetchResult: &api.NodeAttachmentFetchResult{Status: int64(head.Status), Bytes: head.Bytes}})
}

func init() {
	registerSubmit(submitSpec{Kind: api.NodeAttachmentFetchKind, Has: func(r api.Request) bool { return r.NodeAttachmentFetch != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeLaneGate(submitted); refused != nil {
				return *refused
			}
			return c.nodeAttachmentFetch(ctx, *request.NodeAttachmentFetch)
		},
	})
}
