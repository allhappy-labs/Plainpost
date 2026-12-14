package vocabulary

import "testing"

func TestClosedOperationErrorAndSentVocabulary(t *testing.T) {
	for _, kind := range []OperationKind{OperationSetFlags, OperationSetLabels, OperationMove, OperationDelete, OperationAppend, OperationSubmit} {
		if !kind.Valid() {
			t.Fatalf("OperationKind(%q).Valid() = false", kind)
		}
	}
	if OperationKind("invented").Valid() {
		t.Fatal("unknown operation kind is valid")
	}

	for _, tag := range []ErrorTag{ErrorInvalid, ErrorUnsupported, ErrorAuthentication, ErrorPermission, ErrorNotFound, ErrorConflict, ErrorRateLimited, ErrorUnavailable, ErrorProtocol, ErrorTLS, ErrorResourceLimit, ErrorClosed} {
		if !tag.Valid() {
			t.Fatalf("ErrorTag(%q).Valid() = false", tag)
		}
	}
	if ErrorTag("invented").Valid() {
		t.Fatal("unknown error tag is valid")
	}

	for _, state := range []SentCopyState{SentCopyNotApplicable, SentCopyProviderManaged, SentCopyAppended, SentCopyObserved, SentCopyMissing, SentCopyUnknown} {
		if !state.Valid() {
			t.Fatalf("SentCopyState(%q).Valid() = false", state)
		}
	}
	if SentCopyState("invented").Valid() {
		t.Fatal("unknown Sent-copy state is valid")
	}
}
