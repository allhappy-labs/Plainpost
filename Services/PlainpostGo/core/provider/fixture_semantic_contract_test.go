package provider

import (
	"encoding/json"
	"testing"
)

// TestTypedIMAPInputRejectsCrossActionProperties catches a shared fixture
// property bag accepting a mutation-only destination on a discover call. The
// production change that must make this fail is replacing the typed action
// variants with an all-action input bag or decoding an action payload before
// its discriminator has selected the closed variant.
func TestTypedIMAPInputRejectsCrossActionProperties(t *testing.T) {
	var input fixtureSemanticOperationInput
	err := json.Unmarshal([]byte(`{
		"action":"discover",
		"provider":"gmail",
		"transport":"loopback_fixture",
		"authentication":"oauth_bearer",
		"destination":"Archive",
		"peer":{
			"capabilities":["IMAP4REV1","X-GM-EXT-1"],
			"mailboxes":[{"id":"INBOX","displayName":"Inbox","selectable":true,"specialUse":"inbox"}],
			"uidValidity":1,
			"idleBehavior":"disabled",
			"appendResponses":["append_uid"],
			"disconnect":"none",
			"catalogBehavior":"normal",
			"metadataBehavior":"normal",
			"security":"verified",
			"oauthBehavior":"none"
		}
	}`), &input)
	if err == nil {
		t.Fatal("discover input accepted a move/append destination during decoding")
	}
}

// TestTypedIMAPInputRejectsProgrammaticPlaceholder makes the closed union
// reject its Go zero value before any caller can observe fabricated common
// fields. Programmatic test stimuli must select a concrete action variant.
func TestTypedIMAPInputRejectsProgrammaticPlaceholder(t *testing.T) {
	operation := fixtureSemanticOperation{ID: "programmatic-placeholder"}
	if err := operation.validate(); err == nil || err.Error() != "missing action input" {
		t.Fatalf("zero-value action union validation = %v, want missing action input", err)
	}
}

// TestTypedIMAPOutcomeVocabularyMatchesTheFrozenPublicContract catches a
// fixture-only enum drifting from the ProviderSession's public result union.
// The production change that must make this fail is dropping a frozen state,
// code, or Sent-copy state from the strict fixture decoder.
func TestTypedIMAPOutcomeVocabularyMatchesTheFrozenPublicContract(t *testing.T) {
	cases := []fixtureSemanticOperationOutcome{
		{State: "applied", Code: "applied", SentCopy: "not_applicable"},
		{State: "applied", Code: "accepted", SentCopy: "provider_managed"},
		{State: "applied", Code: "accepted", SentCopy: "appended"},
		{State: "applied", Code: "accepted", SentCopy: "observed"},
		{State: "applied", Code: "accepted", SentCopy: "missing"},
		{State: "applied", Code: "accepted", SentCopy: "unknown"},
		{State: "rejected", Code: "unsupported", SentCopy: "not_applicable"},
		{State: "rejected", Code: "not_found", SentCopy: "not_applicable"},
		{State: "rejected", Code: "permission_denied", SentCopy: "not_applicable"},
		{State: "rejected", Code: "recipient_rejected", SentCopy: "not_applicable"},
		{State: "rejected", Code: "provider_rejected", SentCopy: "not_applicable"},
		{State: "conflicted", Code: "precondition_failed", SentCopy: "not_applicable"},
		{State: "delivery_uncertain", Code: "acceptance_unknown", SentCopy: "unknown"},
	}
	for _, outcome := range cases {
		if err := outcome.validate(); err != nil {
			t.Fatalf("frozen outcome %#v rejected: %v", outcome, err)
		}
	}
	for _, outcome := range []fixtureSemanticOperationOutcome{
		{State: "unavailable", Code: "unsupported", SentCopy: "not_applicable"},
		{State: "rejected", Code: "unavailable", SentCopy: "not_applicable"},
	} {
		if err := outcome.validate(); err == nil {
			t.Fatalf("non-contract outcome %#v accepted", outcome)
		}
	}
}

// TestTypedIMAPMutationRejectsSubmitOnlySentCopy catches a non-submit IMAP
// action accepting Sent state that is only meaningful after SMTP acceptance.
func TestTypedIMAPMutationRejectsSubmitOnlySentCopy(t *testing.T) {
	result := fixtureSemanticResult{
		Kind: "mutation",
		Mutation: &fixtureSemanticMutation{Outcomes: []fixtureSemanticOperationOutcome{{
			State: "applied", Code: "accepted", SentCopy: "provider_managed",
		}}},
	}
	if err := result.validateForAction("append", 1); err == nil {
		t.Fatal("IMAP append accepted a submit-only Sent-copy state")
	}
}

// TestTypedIMAPCursorAllowsScanBeforeLastUID catches the fixture validator
// rejecting an in-progress sweep whose durable high-water UID is ahead of its
// current scan position.
func TestTypedIMAPCursorAllowsScanBeforeLastUID(t *testing.T) {
	cursor := fixtureSemanticCursor{
		Provider: "generic", MailboxID: "INBOX", Epoch: 1, UIDValidity: 7,
		LastUID: 4, ScanUID: 2,
	}
	if err := cursor.validate(); err != nil {
		t.Fatalf("valid reconciliation checkpoint rejected: %v", err)
	}
}
