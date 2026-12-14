package provider

import "encoding/binary"

// EncodeOperationOutcomeV1 stores one validated provider result in the
// bounded, deterministic receipt form shared by direct mutation completion
// and repository-owned no-provider conflict admission. The format contains no
// provider transcript; callers still choose which result fields may cross a
// public boundary.
func EncodeOperationOutcomeV1(outcome OperationOutcome) ([]byte, error) {
	if err := outcome.Validate(); err != nil {
		return nil, err
	}
	result := make([]byte, 0, 8+len(outcome.ProviderReference)+len(outcome.DestinationRawID))
	result = append(result, 1)
	result = appendOutcomeString(result, string(outcome.State))
	result = appendOutcomeString(result, string(outcome.Code))
	result = appendOutcomeString(result, outcome.ProviderReference)
	result = appendOutcomeString(result, outcome.DestinationRawID)
	result = appendOutcomeString(result, string(outcome.SentCopy))
	return result, nil
}

// DecodeOperationOutcomeV1 accepts only the exact receipt encoding emitted by
// EncodeOperationOutcomeV1 and revalidates the closed outcome union.
func DecodeOperationOutcomeV1(value []byte) (OperationOutcome, error) {
	var outcome OperationOutcome
	if len(value) < 1 || value[0] != 1 {
		return outcome, ErrInvalid
	}
	offset := 1
	parts := make([]string, 0, 5)
	for range 5 {
		part, next, ok := readOutcomeString(value, offset)
		if !ok {
			return outcome, ErrInvalid
		}
		parts = append(parts, part)
		offset = next
	}
	if offset != len(value) {
		return outcome, ErrInvalid
	}
	outcome = OperationOutcome{
		State:             OperationState(parts[0]),
		Code:              OutcomeCode(parts[1]),
		ProviderReference: parts[2],
		DestinationRawID:  parts[3],
		SentCopy:          SentCopyState(parts[4]),
	}
	if err := outcome.Validate(); err != nil {
		return OperationOutcome{}, err
	}
	return outcome, nil
}

func appendOutcomeString(dst []byte, value string) []byte {
	// OperationOutcome.Validate bounds every encoded field far below this
	// format's uint16 framing limit. Keep the local guard so a future outcome
	// field expansion cannot silently truncate a durable receipt.
	if len(value) > 0xffff {
		panic("validated operation outcome exceeds v1 string framing")
	}
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(value)))
	dst = append(dst, length[:]...)
	return append(dst, value...)
}

func readOutcomeString(value []byte, offset int) (string, int, bool) {
	if offset < 0 || offset+2 > len(value) {
		return "", offset, false
	}
	length := int(binary.BigEndian.Uint16(value[offset : offset+2]))
	offset += 2
	if length > len(value)-offset {
		return "", offset, false
	}
	return string(value[offset : offset+length]), offset + length, true
}
