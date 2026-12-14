// Package sendrequest is SendRequestPolicy (Sources/PlainpostCore/SendPolicy.swift): the pending send request a
// draft's send request starts as, with its risk flags and score. Pure; pinned with Swift by Protocol/send-request-v1
// (phase 4 plan, P4-d3). The store writes the request (core/store/sqlite, device_send_request.go).
package sendrequest

import (
	"errors"
	"strings"
	"time"
	"unicode"
)

// ApprovalLifetime is SendRequestPolicy.approvalLifetime: how long a request waits for review before it expires.
const ApprovalLifetime = 24 * time.Hour

// Actor kinds (ActorKind).
const (
	ActorUser     = "user"
	ActorCLI      = "cli"
	ActorMCPAgent = "mcpAgent"
	ActorSystem   = "system"
)

// Risk flags (RiskFlag), in the order the policy adds them.
const (
	FlagAgentRequestedSend = "agent_requested_send"
	FlagAIGeneratedBody    = "ai_generated_body"
	FlagBCCPresent         = "bcc_present"
	FlagEmptySubject       = "empty_subject"
	FlagManyRecipients     = "many_recipients"
	FlagAttachmentPresent  = "attachment_present"
	FlagSuspiciousLink     = "suspicious_link"
)

// ErrPermissionDenied is PlainpostError.permissionDenied("Actor is not allowed to request sends.").
var ErrPermissionDenied = errors.New("Actor is not allowed to request sends.")

// Actor is who asks: its id, kind and whether it may request sends (AgentPermissions.requestSend).
type Actor struct {
	ID          string
	Kind        string
	RequestSend bool
}

// Draft is what the policy reads of a draft.
type Draft struct {
	ID          string
	ContentHash string
	AIGenerated bool
	Subject     string
	BodyPlain   string
	To, Cc, Bcc int
	Attachments int
}

// Request is the new request: always pending, never approved.
type Request struct {
	ID                 string
	DraftID            string
	RequestedBy        string
	RequestedDraftHash string
	RiskScore          int
	RiskFlags          []string
	Reason             *string
	ExpiresAt          time.Time
}

// RequestID is a draft's one send request ID ("srq_" + the draft ID).
func RequestID(draftID string) string { return "srq_" + draftID }

// RequestSend is SendRequestPolicy.requestSend.
func RequestSend(draft Draft, actor Actor, reason *string, now time.Time) (Request, error) {
	if !actor.RequestSend {
		return Request{}, ErrPermissionDenied
	}
	flags := []string{}
	if actor.Kind != ActorUser {
		flags = append(flags, FlagAgentRequestedSend)
	}
	if draft.AIGenerated {
		flags = append(flags, FlagAIGeneratedBody)
	}
	if draft.Bcc > 0 {
		flags = append(flags, FlagBCCPresent)
	}
	if strings.TrimFunc(draft.Subject, isWhitespaceOrNewline) == "" {
		flags = append(flags, FlagEmptySubject)
	}
	if draft.To+draft.Cc+draft.Bcc > 5 {
		flags = append(flags, FlagManyRecipients)
	}
	if draft.Attachments > 0 {
		flags = append(flags, FlagAttachmentPresent)
	}
	if containsSuspiciousLink(draft.BodyPlain) {
		flags = append(flags, FlagSuspiciousLink)
	}
	return Request{
		ID: RequestID(draft.ID), DraftID: draft.ID, RequestedBy: actor.ID, RequestedDraftHash: draft.ContentHash,
		RiskScore: min(len(flags)*15, 100), RiskFlags: flags, Reason: reason, ExpiresAt: now.Add(ApprovalLifetime),
	}, nil
}

// containsSuspiciousLink is SendRequestPolicy.containsSuspiciousLink on Swift's lowercased() body.
func containsSuspiciousLink(body string) bool {
	lower := strings.ToLower(body)
	return strings.Contains(lower, "http://") || strings.Contains(lower, "https://") || strings.Contains(lower, "xn--") ||
		strings.Contains(lower, "@http")
}

// isWhitespaceOrNewline is CharacterSet.whitespacesAndNewlines: Unicode General Category Z*, U+0009–U+000D,
// U+0085 and (Foundation's set, pinned by send-request-v1) U+200B.
func isWhitespaceOrNewline(r rune) bool {
	if r >= 0x09 && r <= 0x0D || r == 0x85 || r == 0x200B {
		return true
	}
	return unicode.In(r, unicode.Zs, unicode.Zl, unicode.Zp)
}
