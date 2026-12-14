package mailmode

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
)

// Forward-compatible reading of the Node's read-only answers (Protocol/node-sync-v1/errors.md, "Forward-compatible
// reading"; Swift's NodeSyncReaderDecoding).
//
// The Decode…V1 functions are the strict codec: they reject any member, value or vocabulary entry the schema doesn't
// name. That is right for what the device stores or signs (pages, messages, requests) and wrong for the few answers a
// newer Sync Node grows on purpose: rejecting them turns a Node update into a device that can't read its Node. The
// Read…V1 functions here are the device's readers of those answers, and the one place the core decodes them:
//
//   - ReadProblemV1                     node-sync.problem.v1 (any non-2xx answer's body)
//   - ReadNodeCapabilitiesV1            node-sync.capabilities.v1 (GET /v1/capabilities)
//   - ReadMailCapabilitiesV1            node-sync.mail-capabilities.v1 (GET /v1/mail/capabilities)
//   - ReadMailAccountsResultV1          node-sync.mail-accounts-result.v1 (GET /v1/mail/accounts)
//   - ReadGoogleProviderCapabilitiesV1  node-sync.google-provider-capabilities.v1
//   - ReadProviderImportResultV1        node-sync.provider-import-result.v1
//
// "Set aside" is narrow. The bytes must still be canonical (sorted keys, no duplicates, no insignificant whitespace,
// every string and key valid text), every member the reader knows must be present and valid exactly as the strict
// codec requires (an explicit null for a member the strict form omits is still rejected), and only members whose
// names the family uses nowhere, at any depth, are ignored. The kind, with its version, is never relaxed. Numbers in a
// set-aside member must be plain decimals (no exponent, no trailing fractional zero), the forms a canonical writer
// emits.
//
// Open vocabularies read as an explicit unknown value instead of failing: a problem category (ProblemUnknown) or
// reason (ReasonUnknown), and an account state (MailAccountUnknown) or reason (ReasonUnknown). The encoders never
// write an unknown value.

// ProblemUnknown is a problem category this reader doesn't know: by errors.md it is mapped by the answer's status code
// (401/403 unauthorized, 409 conflict, 5xx unavailable, otherwise an unknown problem that is never retried).
const ProblemUnknown NodeSyncProblem = "unknown"

// ReasonUnknown is a problem or account reason this reader doesn't know (empty included).
const ReasonUnknown ProblemReason = "unknown"

// MailAccountUnknown is an account state this reader doesn't know: a problem with that account, never ready, and it
// never hides the other accounts.
const MailAccountUnknown MailAccountState = "unknown"

// Known member names, at any depth, of each relaxed family's wire form.
var (
	problemKnownNames            = nameSet("category", "kind", "minimumProtocol", "reason")
	nodeCapabilitiesKnownNames   = nameSet("features", "kind", "protocol", "level", "minimum")
	mailCapabilitiesKnownNames   = nameSet("googleImport", "imapImport", "kind", "mailboxLimit", "mirrorCoordinates", "multiAccount", "version")
	discoveredMailboxKnownNames  = []string{"authorityEpoch", "displayName", "logicalMailboxID", "mailboxHandle", "role"}
	mailAccountsResultKnownNames = nameSet(append([]string{"accounts", "kind", "primaryState", "removed", "unavailable", "assignments", "logicalMailboxID", "primary", "providerIdentity", "providerKind", "reason", "state"}, discoveredMailboxKnownNames...)...)
	googleCapabilitiesKnownNames = nameSet("googleAuthorize", "kind")
	providerImportKnownNames     = nameSet(append([]string{"assignments", "kind", "logicalMailboxID", "providerIdentity", "state"}, discoveredMailboxKnownNames...)...)
)

func nameSet(names ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	return set
}

// ReadProblemV1 reads a Node's problem forward-compatibly: unknown members are set aside, a category this reader
// doesn't know (any nonempty identifier) reads as ProblemUnknown and a reason it doesn't know (empty included) as
// ReasonUnknown. A known category keeps its reason's reading either way.
func ReadProblemV1(raw []byte) (Problem, error) {
	tree, err := readRelaxed(raw, problemKnownNames)
	if err != nil {
		return Problem{}, invalid("problem")
	}
	category, reason := ProblemUnknown, ProblemReason("")
	if text, ok := tree["category"].(string); ok {
		if !validIdentifier(text) {
			return Problem{}, invalid("problem category")
		}
		if slices.Contains(nodesyncv1.SyncProblemCategoryValues(), text) {
			category = NodeSyncProblem(text)
		} else {
			tree["category"] = string(ProblemUnavailable) // any known category, so the strict decode checks the rest
		}
	}
	if text, ok := tree["reason"].(string); ok {
		if reason = ProblemReason(text); !reason.valid() {
			reason = ReasonUnknown
			delete(tree, "reason")
		}
	}
	// A minimum level beside any other reason is a member this reader has no use for: set aside.
	if reason != ReasonClientUpdateRequired {
		delete(tree, "minimumProtocol")
	}
	strict, err := canonicalJSON(tree)
	if err != nil {
		return Problem{}, invalid("problem")
	}
	value, err := DecodeProblemV1(strict)
	if err != nil {
		return Problem{}, err
	}
	value.Category, value.Reason = category, reason
	return value, nil
}

// ReadNodeCapabilitiesV1 reads GET /v1/capabilities forward-compatibly: unknown members are set aside.
func ReadNodeCapabilitiesV1(raw []byte) (NodeCapabilities, error) {
	strict, err := relaxedBytes(raw, nodeCapabilitiesKnownNames)
	if err != nil {
		return NodeCapabilities{}, invalid("capabilities")
	}
	return DecodeNodeCapabilitiesV1(strict)
}

// ReadMailCapabilitiesV1 reads GET /v1/mail/capabilities forward-compatibly: unknown members are set aside.
func ReadMailCapabilitiesV1(raw []byte) (MailCapabilities, error) {
	strict, err := relaxedBytes(raw, mailCapabilitiesKnownNames)
	if err != nil {
		return MailCapabilities{}, invalid("mail capabilities")
	}
	return DecodeMailCapabilitiesV1(strict)
}

// ReadGoogleProviderCapabilitiesV1 reads the Google provider capabilities forward-compatibly: unknown members are
// set aside.
func ReadGoogleProviderCapabilitiesV1(raw []byte) (GoogleProviderCapabilities, error) {
	strict, err := relaxedBytes(raw, googleCapabilitiesKnownNames)
	if err != nil {
		return GoogleProviderCapabilities{}, invalid("google provider capabilities")
	}
	return DecodeGoogleProviderCapabilitiesV1(strict)
}

// ReadProviderImportResultV1 reads a provider import's answer forward-compatibly: unknown members are set aside.
func ReadProviderImportResultV1(raw []byte) (ProviderImportResult, error) {
	strict, err := relaxedBytes(raw, providerImportKnownNames)
	if err != nil {
		return ProviderImportResult{}, invalid("provider import result")
	}
	return DecodeProviderImportResultV1(strict)
}

// ReadMailAccountsResultV1 reads GET /v1/mail/accounts forward-compatibly: unknown members are set aside, an account
// state this reader doesn't know (any string) reads as MailAccountUnknown for that account only, and an account
// reason it doesn't know (any string) as ReasonUnknown. Everything else (the logical mailboxes and identities, their
// uniqueness, the primary state and its rule, the assignments) is checked exactly as the strict codec checks it.
func ReadMailAccountsResultV1(raw []byte) (MailAccountsResult, error) {
	tree, err := readRelaxed(raw, mailAccountsResultKnownNames)
	if err != nil {
		return MailAccountsResult{}, invalid("mail accounts result")
	}
	type open struct {
		state  MailAccountState
		reason ProblemReason
	}
	var opened []open
	if accounts, ok := tree["accounts"].([]any); ok {
		opened = make([]open, len(accounts))
		for index, item := range accounts {
			account, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := account["state"].(string); ok && !slices.Contains(nodesyncv1.MailModeMailAccountStateValues(), text) {
				opened[index].state = MailAccountUnknown
				account["state"] = string(MailAccountDegraded) // any known state, so the strict decode checks the rest
			}
			if text, ok := account["reason"].(string); ok && !ProblemReason(text).validForAccount() {
				opened[index].reason = ReasonUnknown
				delete(account, "reason")
			}
		}
	}
	strict, err := canonicalJSON(tree)
	if err != nil {
		return MailAccountsResult{}, invalid("mail accounts result")
	}
	value, err := DecodeMailAccountsResultV1(strict)
	if err != nil {
		return MailAccountsResult{}, err
	}
	for index := range value.Accounts {
		if opened[index].state != "" {
			value.Accounts[index].State = opened[index].state
		}
		if opened[index].reason != "" {
			value.Accounts[index].Reason = opened[index].reason
		}
	}
	return value, nil
}

// relaxedBytes is raw with the members unknown to known set aside, as the strict codec's canonical bytes.
func relaxedBytes(raw []byte, known map[string]struct{}) ([]byte, error) {
	tree, err := readRelaxed(raw, known)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(tree)
}

var errRelaxed = errors.New("relaxed read")

// readRelaxed parses raw, which must be one canonical JSON object, and returns it with every object member whose
// name isn't in known set aside, recursively.
func readRelaxed(raw []byte, known map[string]struct{}) (map[string]any, error) {
	if len(raw) == 0 || len(raw) > maxCanonicalFamilyBytes || !utf8.Valid(raw) {
		return nil, errRelaxed
	}
	inspect := json.NewDecoder(bytes.NewReader(raw))
	inspect.UseNumber()
	if err := inspectJSON(inspect); err != nil {
		return nil, errRelaxed // duplicate keys, invalid text
	}
	if _, err := inspect.Token(); !errors.Is(err, io.EOF) {
		return nil, errRelaxed
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var parsed any
	if err := decoder.Decode(&parsed); err != nil {
		return nil, errRelaxed
	}
	object, ok := parsed.(map[string]any)
	if !ok || !plainNumbers(object) {
		return nil, errRelaxed
	}
	if canonical, err := canonicalJSON(object); err != nil || !bytes.Equal(canonical, raw) {
		return nil, errRelaxed // key order, whitespace, escapes
	}
	return setAside(object, known).(map[string]any), nil
}

func setAside(value any, known map[string]struct{}) any {
	switch typed := value.(type) {
	case map[string]any:
		kept := make(map[string]any, len(typed))
		for name, member := range typed {
			if _, ok := known[name]; ok {
				kept[name] = setAside(member, known)
			}
		}
		return kept
	case []any:
		items := make([]any, len(typed))
		for index, item := range typed {
			items[index] = setAside(item, known)
		}
		return items
	}
	return value
}

var plainNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]*[1-9])?$`)

func plainNumbers(value any) bool {
	switch typed := value.(type) {
	case json.Number:
		return plainNumber.MatchString(string(typed))
	case map[string]any:
		for _, member := range typed {
			if !plainNumbers(member) {
				return false
			}
		}
	case []any:
		for _, item := range typed {
			if !plainNumbers(item) {
				return false
			}
		}
	}
	return true
}

// mailDeltaChangeKinds are the delta change kinds this reader knows.
var mailDeltaChangeKinds = nameSet("upsert", "membership_removed", "tombstoned", "epoch_reset", "baseline_complete")

var changeKindPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// ReadMailDeltaPageV1 reads POST /v1/mail/deltas as a device does: strictly, except that a change whose kind this
// reader does not know is left out, and the count of those is returned (issue #22, errors.md "Unknown change
// kinds"). The page's cursor is the Node's, so the device moves past a change it cannot apply instead of failing
// on the same page for ever. A newer Node sends such a kind beside what an older reader needs, never in place of
// it. Everything else about the page is read as DecodeMailDeltaPageV1 reads it: an unknown member, or a known kind
// with a member out of place, is still refused.
func ReadMailDeltaPageV1(raw []byte) (MailDeltaPage, int, error) {
	page, err := DecodeMailDeltaPageV1(raw)
	if err == nil {
		return page, 0, nil
	}
	// The whole tree, nothing set aside: only unknown kinds are dropped.
	if len(raw) == 0 || len(raw) > maxCanonicalFamilyBytes || !utf8.Valid(raw) {
		return MailDeltaPage{}, 0, err
	}
	inspect := json.NewDecoder(bytes.NewReader(raw))
	inspect.UseNumber()
	if inspectJSON(inspect) != nil {
		return MailDeltaPage{}, 0, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var parsed any
	if decoder.Decode(&parsed) != nil {
		return MailDeltaPage{}, 0, err
	}
	object, ok := parsed.(map[string]any)
	if !ok || !plainNumbers(object) {
		return MailDeltaPage{}, 0, err
	}
	if canonical, canonicalErr := canonicalJSON(object); canonicalErr != nil || !bytes.Equal(canonical, raw) {
		return MailDeltaPage{}, 0, err
	}
	changes, ok := object["changes"].([]any)
	if !ok {
		return MailDeltaPage{}, 0, err
	}
	kept, skipped := make([]any, 0, len(changes)), 0
	for _, item := range changes {
		change, isObject := item.(map[string]any)
		kind, isText := change["kind"].(string)
		if !isObject || !isText || !changeKindPattern.MatchString(kind) {
			return MailDeltaPage{}, 0, err
		}
		if _, known := mailDeltaChangeKinds[kind]; known {
			kept = append(kept, item)
			continue
		}
		skipped++
	}
	if skipped == 0 {
		return MailDeltaPage{}, 0, err
	}
	object["changes"] = kept
	strict, canonicalErr := canonicalJSON(object)
	if canonicalErr != nil {
		return MailDeltaPage{}, 0, err
	}
	if page, err = DecodeMailDeltaPageV1(strict); err != nil {
		return MailDeltaPage{}, 0, err
	}
	return page, skipped, nil
}
