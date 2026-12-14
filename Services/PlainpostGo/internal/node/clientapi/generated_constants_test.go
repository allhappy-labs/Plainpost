package clientapi

import (
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
)

// TestGeneratedBoundsAgree pins the places where one hand constant stands for several schema bounds, or where a
// constant outside the codecs repeats one, against the generated constants (Scripts/protocol-codegen).
func TestGeneratedBoundsAgree(t *testing.T) {
	for _, check := range []struct {
		name      string
		got, want int
	}{
		// mutationChildCount checks every message-ID operation against set_read's bounds.
		{"set_labels messageIDs max", nodesyncv1.SyncSetLabelsOperationMessageIDsMaxItems, nodesyncv1.SyncSetReadOperationMessageIDsMaxItems},
		{"archive/delete messageIDs max", nodesyncv1.SyncMessageIDsOperationMessageIDsMaxItems, nodesyncv1.SyncSetReadOperationMessageIDsMaxItems},
		{"set_flagged messageIDs max", nodesyncv1.SyncSetFlaggedOperationMessageIDsMaxItems, nodesyncv1.SyncSetReadOperationMessageIDsMaxItems},
		{"move messageIDs max", nodesyncv1.SyncMoveOperationMessageIDsMaxItems, nodesyncv1.SyncSetReadOperationMessageIDsMaxItems},
		{"set_labels messageIDs min", nodesyncv1.SyncSetLabelsOperationMessageIDsMinItems, nodesyncv1.SyncSetReadOperationMessageIDsMinItems},
		{"archive/delete messageIDs min", nodesyncv1.SyncMessageIDsOperationMessageIDsMinItems, nodesyncv1.SyncSetReadOperationMessageIDsMinItems},
		{"set_flagged messageIDs min", nodesyncv1.SyncSetFlaggedOperationMessageIDsMinItems, nodesyncv1.SyncSetReadOperationMessageIDsMinItems},
		{"move messageIDs min", nodesyncv1.SyncMoveOperationMessageIDsMinItems, nodesyncv1.SyncSetReadOperationMessageIDsMinItems},
		// maxSearchSettingsAccounts bounds both the settings and the update.
		{"search settings update accounts", nodesyncv1.PlatformSearchSettingsUpdateAccountsMaxItems, nodesyncv1.PlatformSearchSettingsAccountsMaxItems},
		// calendarIDsValid bounds operationIDs and messageIDs alike.
		{"calendar invitation messageIDs", nodecalendarv1.InvitationReadRequestMessageIDsMaxItems, nodecalendarv1.OperationReadRequestOperationIDsMaxItems},
		// A draft upload chunk starts at a multiple of the chunk size.
		{"draft offset multiple", nodesyncv1.PlatformDraftOffsetMultipleOf, nodesyncv1.PlatformDraftChunkBytesMaximum},
		// A held draft reads back what a save_draft carried.
		{"held draft bcc", nodesyncv1.PlatformHeldDraftBccMaxItems, nodesyncv1.SyncSaveDraftOperationBccMaxItems},
		{"held draft inline rfc5322", nodesyncv1.PlatformHeldDraftOption0Rfc5322BytesMaximum, nodesyncv1.SyncSaveDraftOperationOption0Rfc5322BytesMaximum},
		{"held draft referenced markdown", nodesyncv1.PlatformHeldDraftOption1BodyMarkdownBytesMaximum, nodesyncv1.SyncSaveDraftOperationOption1BodyMarkdownBytesMaximum},
		{"draft upload total", nodesyncv1.PlatformDraftBytesMaximum, nodesyncv1.SyncSaveDraftOperationRfc5322BytesMaximum},
		// The mail domain's draft cap is the wire's whole-draft cap.
		{"mail.MaxDraftRFC5322Bytes", mail.MaxDraftRFC5322Bytes, nodesyncv1.SyncSaveDraftOperationRfc5322BytesMaximum},
		// The mail-mode and core schemas carry the same shared definitions.
		{"mail-mode identifier", nodesyncv1.MailModeIdentifierMaxUTF8Bytes, nodesyncv1.SyncIdentifierMaxUTF8Bytes},
		{"mail-mode cursor", nodesyncv1.MailModeCursorMaxUTF8Bytes, nodesyncv1.SyncCursorMaxUTF8Bytes},
		{"mail-mode page limit", nodesyncv1.MailModePageLimitMaximum, nodesyncv1.SyncPageLimitMaximum},
		{"mail-mode pkce verifier min", nodesyncv1.MailModePkceCodeVerifierMinLength, nodesyncv1.SyncGoogleProvisionRequestCodeVerifierMinLength},
		{"mail-mode pkce verifier max", nodesyncv1.MailModePkceCodeVerifierMaxLength, nodesyncv1.SyncGoogleProvisionRequestCodeVerifierMaxLength},
	} {
		if check.got != check.want {
			t.Errorf("%s: %d, want %d", check.name, check.got, check.want)
		}
	}
	for _, check := range []struct {
		name      string
		got, want []string
	}{
		{"mail-mode discovered mailbox roles", nodesyncv1.MailModeDiscoveredMailboxRoleValues(), nodesyncv1.SyncDiscoveredMailboxRoleValues()},
		{"mail-mode problem reasons ⊂ node-sync", intersect(nodesyncv1.MailModeMailAccountReasonValues(), nodesyncv1.SyncProblemReasonValues()), nodesyncv1.MailModeMailAccountReasonValues()},
		{"status states", nodesyncv1.SyncStatusResultOption0StateValues(), nodesyncv1.SyncStatusResultOption1StateValues()},
	} {
		if !slices.Equal(check.got, check.want) {
			t.Errorf("%s: %v, want %v", check.name, check.got, check.want)
		}
	}
}

// TestHandVocabularyMatchesSchema pins the typed constants the codecs name against the schema's closed enums.
func TestHandVocabularyMatchesSchema(t *testing.T) {
	strings := func(values ...string) []string { return values }
	for _, check := range []struct {
		name      string
		hand      []string
		generated []string
	}{
		{"problem categories", strings(string(ProblemInvalidRequest), string(ProblemUnauthorized), string(ProblemConflict), string(ProblemStaleCursor), string(ProblemUnavailable)), nodesyncv1.SyncProblemCategoryValues()},
		{"account problem reasons", strings(string(ReasonProviderDNS), string(ReasonProviderUnreachable), string(ReasonProviderTimeout), string(ReasonProviderTLS), string(ReasonProviderProtocol), string(ReasonProviderAuthentication), string(ReasonProviderRateLimited), string(ReasonProviderUnavailable), string(ReasonNodeMisconfigured), string(ReasonCredentialSubjectLeft)), nodesyncv1.MailModeMailAccountReasonValues()},
		{"other problem reasons", strings(string(ReasonDraftUploadQuota), string(ReasonDraftUploadDigestMismatch), string(ReasonDraftUploadChunkConflict), string(ReasonProviderMethodUnavailable), string(ReasonHostedPaused), string(ReasonHostedSuspended), string(ReasonProviderSignInMismatch), string(ReasonSendingLimitReached), string(ReasonDataExportTooLarge), string(ReasonEraseUnderway), string(ReasonMailboxLimitReached), string(ReasonClientUpdateRequired)), difference(nodesyncv1.SyncProblemReasonValues(), nodesyncv1.MailModeMailAccountReasonValues())},
		{"mail account states", strings(string(MailAccountReady), string(MailAccountDegraded), string(MailAccountAuthenticationRequired)), nodesyncv1.MailModeMailAccountStateValues()},
		{"mail primary states", strings(string(MailPrimaryAvailable), string(MailPrimaryUnavailable), string(MailPrimaryNone)), nodesyncv1.MailModeMailPrimaryStateValues()},
		{"provider import states", strings(string(ProviderImportCreated), string(ProviderImportUnchanged), string(ProviderImportReplaced)), nodesyncv1.MailModeProviderImportResultStateValues()},
		{"body states", strings(string(BodyAbsent), string(BodyMalformed), string(BodyOmittedOversized)), nodesyncv1.SyncBodyOption1StateValues()},
	} {
		hand, generated := slices.Clone(check.hand), slices.Clone(check.generated)
		slices.Sort(hand)
		slices.Sort(generated)
		if !slices.Equal(hand, generated) {
			t.Errorf("%s: hand %v, schema %v", check.name, hand, generated)
		}
	}
}

func intersect(values, with []string) []string {
	var out []string
	for _, value := range values {
		if slices.Contains(with, value) {
			out = append(out, value)
		}
	}
	return out
}

func difference(values, without []string) []string {
	var out []string
	for _, value := range values {
		if !slices.Contains(without, value) {
			out = append(out, value)
		}
	}
	return out
}
