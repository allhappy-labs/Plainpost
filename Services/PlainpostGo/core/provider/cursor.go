package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
)

// cursorV1 intentionally stores only a digest of the raw mailbox command ID.
// The caller receives an opaque, canonical base64url-without-padding token.
type cursorV1 struct {
	Version     uint8  `json:"v"`
	Provider    string `json:"p"`
	MailboxHash string `json:"m"`
	Epoch       uint64 `json:"e"`
	UIDValidity uint32 `json:"u"`
	LastUID     uint32 `json:"l"`
	// ScanUID is optional only when decoding a pre-checkpoint v1 cursor. New
	// cursors always carry it; accepting the absent form as scan zero lets a
	// caller resume a committed older cursor without inventing progress.
	ScanUID *uint32 `json:"s,omitempty"`
	// The steady-state fields below are absent (zero) in every cursor written
	// before incremental syncs stopped re-reading the mailbox, and in every
	// cursor that does not need them; such a cursor keeps its exact encoding.
	TopUID     uint32 `json:"t,omitempty"`
	ModSeq     uint64 `json:"q,omitempty"`
	FlagPass   uint8  `json:"k,omitempty"`
	FlagUID    uint32 `json:"f,omitempty"`
	FlagModSeq uint64 `json:"g,omitempty"`
	VerifiedAt int64  `json:"w,omitempty"`
	// SeenUIDNext and SeenExists are cursorCheckpoint's verified observation.
	SeenUIDNext uint32 `json:"n,omitempty"`
	SeenExists  uint32 `json:"x,omitempty"`
	// MemberModSeq is cursorCheckpoint's.
	MemberModSeq uint64 `json:"d,omitempty"`
}

func NewCursor(kind ProviderKind, mailbox MailboxRef, uidValidity, lastUID uint32) (ProviderCursor, error) {
	return newCursorWithCheckpoint(kind, mailbox, uidValidity, cursorCheckpoint{LastUID: lastUID})
}

func newCursorWithCheckpoint(kind ProviderKind, mailbox MailboxRef, uidValidity uint32, checkpoint cursorCheckpoint) (ProviderCursor, error) {
	if !kind.valid() || uidValidity == 0 || mailbox.Validate() != nil {
		return "", NewError(TagInvalid, RetryNever, 0, nil)
	}
	hash := sha256.Sum256([]byte(mailbox.Provider.ID))
	scanUID := checkpoint.ScanUID
	if checkpoint.FlagPass > flagPassVanished || checkpoint.VerifiedAt < 0 || checkpoint.SeenUIDNext == 0 && checkpoint.SeenExists != 0 || checkpoint.TopUID != 0 && (checkpoint.ScanUID == 0 || checkpoint.ScanUID > checkpoint.TopUID || checkpoint.ScanUID <= checkpoint.LastUID) {
		return "", NewError(TagInvalid, RetryNever, 0, nil)
	}
	encoded, err := json.Marshal(cursorV1{
		Version: 1, Provider: string(kind), MailboxHash: base64.RawURLEncoding.EncodeToString(hash[:]), Epoch: mailbox.Provider.Epoch,
		UIDValidity: uidValidity, LastUID: checkpoint.LastUID, ScanUID: &scanUID,
		TopUID: checkpoint.TopUID, ModSeq: checkpoint.ModSeq, FlagPass: checkpoint.FlagPass, FlagUID: checkpoint.FlagUID,
		FlagModSeq: checkpoint.FlagModSeq, VerifiedAt: checkpoint.VerifiedAt,
		SeenUIDNext: checkpoint.SeenUIDNext, SeenExists: checkpoint.SeenExists, MemberModSeq: checkpoint.MemberModSeq,
	})
	if err != nil {
		return "", NewError(TagInvalid, RetryNever, 0, nil)
	}
	result := ProviderCursor(base64.RawURLEncoding.EncodeToString(encoded))
	if len(result) > maxCursorBytes {
		return "", NewError(TagResourceLimit, RetryNever, 0, nil)
	}
	return result, nil
}

// ParseCursor returns the cursor's UIDVALIDITY and the highest UID its
// mailbox has been read to, including a sweep of new mail still in progress.
func ParseCursor(value ProviderCursor, kind ProviderKind, mailbox MailboxRef) (uint32, uint32, error) {
	checkpoint, validity, err := parseCursorCheckpoint(value, kind, mailbox)
	if err != nil {
		return 0, 0, err
	}
	return validity, checkpoint.highestRead(), nil
}

func parseCursorCheckpoint(value ProviderCursor, kind ProviderKind, mailbox MailboxRef) (cursorCheckpoint, uint32, error) {
	if !kind.valid() || mailbox.Validate() != nil || value == "" || len(value) > maxCursorBytes {
		return cursorCheckpoint{}, 0, NewError(TagInvalid, RetryNever, 0, nil)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(string(value))
	if err != nil {
		return cursorCheckpoint{}, 0, NewError(TagInvalid, RetryNever, 0, nil)
	}
	var cursor cursorV1
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cursor) != nil || cursor.Version != 1 || cursor.Provider != string(kind) || cursor.Epoch != mailbox.Provider.Epoch || cursor.UIDValidity == 0 {
		return cursorCheckpoint{}, 0, NewError(TagInvalid, RetryNever, 0, nil)
	}
	hash := sha256.Sum256([]byte(mailbox.Provider.ID))
	if cursor.MailboxHash != base64.RawURLEncoding.EncodeToString(hash[:]) {
		return cursorCheckpoint{}, 0, NewError(TagInvalid, RetryNever, 0, nil)
	}
	checkpoint := cursorCheckpoint{
		LastUID: cursor.LastUID, TopUID: cursor.TopUID, ModSeq: cursor.ModSeq, FlagPass: cursor.FlagPass,
		FlagUID: cursor.FlagUID, FlagModSeq: cursor.FlagModSeq, VerifiedAt: cursor.VerifiedAt,
		SeenUIDNext: cursor.SeenUIDNext, SeenExists: cursor.SeenExists, MemberModSeq: cursor.MemberModSeq,
	}
	if cursor.ScanUID != nil {
		checkpoint.ScanUID = *cursor.ScanUID
	}
	canonical, err := newCursorWithCheckpoint(kind, mailbox, cursor.UIDValidity, checkpoint)
	// Pre-checkpoint v1 values are valid at scan zero but get upgraded by the
	// first returned page. New values must retain one canonical encoding.
	if err != nil || (cursor.ScanUID != nil && canonical != value) {
		return cursorCheckpoint{}, 0, NewError(TagInvalid, RetryNever, 0, nil)
	}
	return checkpoint, cursor.UIDValidity, nil
}
