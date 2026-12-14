package wire

import "github.com/allhappy-labs/plainpost/services/core/calendar"

// FamilyTarget names a node-calendar-v1 fixture family's kind ("" for the
// untagged receipt) and a fresh value to decode it into; a nil value means the
// family has no codec. The family names are protocol-v1.json's `family`
// members. The Go readers (wiretest.Target) and the core's
// DebugCalendarWireCheck (the Swift reader's path through the bridge, P7-b1)
// share this one table.
func FamilyTarget(name string) (string, any) {
	switch name {
	case "receipt":
		return "", &CalendarReceipt{}
	case "capabilities":
		return "capabilities", &CalendarCapabilities{}
	case "connectionsRequest":
		return "connections-request", &CalendarConnectionsRequest{}
	case "connectionsResult":
		return "connections-result", &CalendarConnectionsResult{}
	case "connectionRequest", "caldavConnectionRequest":
		return "connection-command", &CalendarConnectionRequest{}
	case "disconnectRequest":
		return "disconnect-command", &CalendarDisconnectCommand{}
	case "connectionResult":
		return "connection-result", &CalendarConnectionResult{}
	case "eventRequest":
		return "event-request", &CalendarEventRequest{}
	case "eventResult":
		return "event-result", &CalendarEventResult{}
	case "windowRequest":
		return "window-request", &CalendarWindowRequest{}
	case "windowResult":
		return "window-result", &CalendarWindowResult{}
	case "commandRequest", "createCommandRequest":
		return "command-request", &CalendarCommandRequest{}
	case "commandResult":
		return "command-result", &CalendarCommandResult{}
	case "operationReadRequest":
		return "operation-read-request", &CalendarOperationReadRequest{}
	case "operationReadResult":
		return "operation-read-result", &CalendarOperationReadResult{}
	case "invitationReadRequest":
		return "invitation-read-request", &CalendarInvitationReadRequest{}
	case "invitationReadResult":
		return "invitation-read-result", &CalendarInvitationReadResult{}
	case "receiptRequest":
		return "receipt-request", &struct {
			OperationID string `json:"operationID"`
		}{}
	case "receiptResult":
		return "receipt-result", &CalendarCommandResult{}
	case "invitationRequest":
		return "invitation-request", &struct {
			ID string `json:"id"`
		}{}
	case "invitationResult":
		return "invitation-result", &struct {
			Invitation calendar.Invitation `json:"invitation"`
		}{}
	}
	return "", nil
}

// ErrUnknownFamily is CheckFamily's answer for a family name with no codec.
var ErrUnknownFamily = errUnknownFamily{}

type errUnknownFamily struct{}

func (errUnknownFamily) Error() string { return "node-calendar-v1 family has no codec" }

// CheckFamily decodes raw as the fixture family's message through the closed
// codec and answers its canonical encoding; an error is a refusal
// (ErrUnknownFamily for a family without a codec).
func CheckFamily(family string, raw []byte) ([]byte, error) {
	kind, value := FamilyTarget(family)
	if value == nil {
		return nil, ErrUnknownFamily
	}
	if kind == "" {
		if err := DecodeDefinition(raw, "receipt", value); err != nil {
			return nil, err
		}
		return EncodeDefinition("receipt", value)
	}
	if err := DecodeFamily(raw, kind, value); err != nil {
		return nil, err
	}
	return EncodeFamily(kind, value)
}
