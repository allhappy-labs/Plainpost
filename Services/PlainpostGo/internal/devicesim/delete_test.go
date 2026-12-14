package devicesim

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// FindMessages returns every message with exactly the subject (the Sent copy
// and the delivered copy), never a message whose subject only contains it, and
// DeleteMessages signs a delete operation naming exactly those IDs.
func TestFindMessagesMatchesTheExactSubjectAndDeleteMessagesDeletesThem(t *testing.T) {
	logical := identity.LogicalMailboxID{7}
	empty := ""
	messageOf := func(id, subject string) clientapi.Message {
		return clientapi.Message{
			Attachments: []clientapi.Attachment{}, BCC: []clientapi.Address{}, CC: []clientapi.Address{}, ConversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", Flags: []string{},
			From: []clientapi.Address{}, ID: id, InReplyTo: []string{}, Labels: []string{}, References: []string{}, ReplyTo: []clientapi.Address{}, To: []clientapi.Address{},
			ReceivedAt: "2026-10-29T10:00:00Z", Subject: subject, ThreadID: "t-" + id,
			TextBody: clientapi.Body{State: clientapi.BodyComplete, Value: &empty}, HTMLBody: clientapi.Body{State: clientapi.BodyAbsent},
		}
	}
	var deleted []string
	var kind string
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/mail/snapshot":
			answer, err := clientapi.EncodeSnapshotPageV1(clientapi.SnapshotPage{Messages: []clientapi.Message{
				messageOf("m-inbox", "Plainpost canary eu-1 T1"), messageOf("m-other", "Plainpost canary eu-1 T10"),
				messageOf("m-person", "lunch"), messageOf("m-sent", "Plainpost canary eu-1 T1"),
			}, Revision: "1"})
			if err != nil {
				t.Error(err)
			}
			_, _ = writer.Write(answer)
		case "/v1/mail/mirror/coordinates":
			raw, _ := io.ReadAll(request.Body)
			decoded, err := clientapi.DecodeMirrorCoordinatesRequestV1(raw)
			if err != nil {
				t.Error(err)
			}
			result := clientapi.MirrorCoordinatesResult{}
			for _, id := range decoded.MessageIDs {
				result.Records = append(result.Records, clientapi.MirrorCoordinate{MessageID: id, Memberships: []clientapi.MirrorMembership{{Flags: []string{}, LogicalMailboxID: logical, MailboxPath: "INBOX", UID: 1, UIDValidity: 1}}})
			}
			answer, err := clientapi.EncodeMirrorCoordinatesResultV1(result)
			if err != nil {
				t.Error(err)
			}
			_, _ = writer.Write(answer)
		case "/v1/mail/accounts":
			assigned := logical
			answer, _ := clientapi.EncodeMailAccountsResultV1(clientapi.MailAccountsResult{PrimaryState: clientapi.MailPrimaryAvailable, Accounts: []clientapi.MailAccount{{
				LogicalMailboxID: logical, ProviderIdentity: "u@example.test", Primary: true, ProviderKind: "generic", State: clientapi.MailAccountReady,
				Assignments: []clientapi.DiscoveredMailbox{{DisplayName: "Drafts", LogicalMailboxID: &assigned, MailboxHandle: "drafts-handle-0000000000000000000000000000", Role: "drafts", AuthorityEpoch: "1"}},
			}}})
			_, _ = writer.Write(answer)
		case "/v1/mutations":
			raw, _ := io.ReadAll(request.Body)
			decoded, err := clientapi.DecodeMutationRequestV1(raw)
			if err != nil {
				t.Error(err)
			}
			operation, err := clientapi.DecodeOperationV2(decoded.CanonicalOperation)
			if err != nil {
				t.Error(err)
			}
			kind, deleted = operation.Unsigned.Variant.Kind, operation.Unsigned.Variant.MessageIDs
			answer, _ := clientapi.EncodeMutationResultV1(clientapi.MutationResult{IdempotencyKey: operation.Unsigned.IdempotencyKey, State: "applied"})
			_, _ = writer.Write(answer)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	device, _ := memberDevice(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	found, err := device.FindMessages(ctx, logical, "Plainpost canary eu-1 T1")
	if err != nil || len(found) != 2 || found[0].MessageID != "m-inbox" || found[1].MessageID != "m-sent" {
		t.Fatalf("FindMessages = %+v, %v; want m-inbox and m-sent only", found, err)
	}
	state, err := device.DeleteMessages(ctx, logical, []string{found[0].MessageID, found[1].MessageID})
	if err != nil || state != "applied" || kind != "delete" || len(deleted) != 2 || deleted[0] != "m-inbox" || deleted[1] != "m-sent" {
		t.Fatalf("DeleteMessages = %q, %v; sent %s %v", state, err, kind, deleted)
	}
}
