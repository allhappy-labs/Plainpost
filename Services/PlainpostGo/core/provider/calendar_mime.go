package provider

import (
	"context"
	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
	"io"
	"mime"
	"strings"
)

// CalendarPart is a private ingress descriptor. Bytes are optional until fetched.
type CalendarPart struct {
	Path, Method, ContentType string
	Bytes                     []byte
}

const MaxCalendarBytes = 2 << 20

func calendarDescriptor(path, contentType string, parameters map[string]string) CalendarPart {
	return CalendarPart{Path: path, Method: strings.ToUpper(parameters["method"]), ContentType: mime.FormatMediaType(contentType, parameters)}
}

// DecodeCalendarParts shares MIME grammar and bounds with mail normalization.
func DecodeCalendarParts(source io.Reader) ([]CalendarPart, error) {
	header, body, finish, err := readRawMIMEMessage(source)
	if err != nil {
		return nil, err
	}
	parts := []CalendarPart{}
	var truncated mimeTruncation
	leaves := 0
	total := 0
	err = walkRawMIME(header, body, func(entity rawMIMEEntity) error {
		if entity.multipart {
			return nil
		}
		leaves++
		if leaves > maxMIMEParts {
			return ErrResourceLimit
		}
		// A calendar is read as text: its charset applies even when it is
		// an attachment.
		leaf, partBody, err := openMIMELeaf(entity, false)
		if err != nil {
			return err
		}
		// An invitation inside an inline forward is not the message's own.
		if leaf.contentType != "text/calendar" || entity.forwarded {
			return nil
		}
		if leaf.unknownTransferEncoding {
			return ErrProtocol
		}
		payload, _, err := readMIMEPart(partBody, MaxCalendarBytes+1)
		if err != nil && !truncated.leaf(err) {
			return ErrProtocol
		}
		total += len(payload)
		if len(payload) > MaxCalendarBytes || total > MaxCalendarBytes || len(parts) >= 256 {
			return ErrResourceLimit
		}
		descriptor := calendarDescriptor(leaf.descriptor.Path, leaf.contentType, leaf.parameters)
		descriptor.Bytes = payload
		parts = append(parts, descriptor)
		return nil
	})
	if err = finish(truncated.result(err)); err != nil {
		return nil, err
	}
	return parts, nil
}

// DiscoverCalendarParts backfills only BODYSTRUCTURE on the existing command
// lane, using the same MIME leaf classifier as DecodeCalendarParts.
func DiscoverCalendarParts(ctx context.Context, s ProviderSession, ref ProviderMessageRef) ([]CalendarPart, error) {
	results, err := DiscoverCalendarPartsBatch(ctx, s, []ProviderMessageRef{ref})
	if err != nil {
		return nil, err
	}
	return results[0], nil
}

// DiscoverCalendarPartsBatch discovers the calendar leaves of up to 256
// messages of one mailbox with a single IMAP connection and UID FETCH. Results
// align with refs; a message the provider no longer returns fails the batch.
func DiscoverCalendarPartsBatch(ctx context.Context, s ProviderSession, refs []ProviderMessageRef) ([][]CalendarPart, error) {
	concrete, ok := s.(*session)
	if !ok {
		return nil, ErrUnsupported
	}
	if len(refs) == 0 || len(refs) > 256 {
		return nil, ErrInvalid
	}
	uids := make([]string, len(refs))
	for i, ref := range refs {
		if err := concrete.validatePartRequest(PartRequest{Ref: ref, Path: "1"}); err != nil {
			return nil, err
		}
		if ref.Mailbox != refs[0].Mailbox {
			return nil, ErrInvalid
		}
		uids[i] = ref.RawID
	}
	return withSessionRuntime(concrete, ctx, func(runtime sessionRuntime) ([][]CalendarPart, error) {
		live, ok := runtime.(*liveRuntime)
		if !ok {
			return nil, ErrUnsupported
		}
		credential, err := live.credential(ctx)
		if err != nil {
			return nil, err
		}
		c, err := live.openIMAP(ctx, credential)
		if err != nil {
			return nil, err
		}
		defer c.Close()
		if _, err = c.Command(ctx, "SELECT "+imapwire.Quote(refs[0].Mailbox.Provider.ID)); err != nil {
			return nil, imapError(err)
		}
		lines, err := c.Command(ctx, "UID FETCH "+strings.Join(uids, ",")+" (UID BODYSTRUCTURE)")
		if err != nil {
			return nil, imapError(err)
		}
		found := map[string][]CalendarPart{}
		for _, line := range lines {
			v, present, err := imapFetchValue(line, "BODYSTRUCTURE")
			if err != nil {
				return nil, ErrProtocol
			}
			if !present {
				continue
			}
			uid, ok, err := imapFetchValue(line, "UID")
			if err != nil || !ok || uid.isList || uid.isNil || !validRawID(uid.scalar) {
				return nil, ErrProtocol
			}
			leaves, _, _, _, err := parseIMAPBodyStructure(v)
			if err != nil {
				return nil, ErrProtocol
			}
			out := []CalendarPart{}
			for _, leaf := range leaves {
				// An invitation inside an inline forward is not the message's own.
				if leaf.descriptor.MIMEType == "text/calendar" && !leaf.forwarded {
					out = append(out, calendarDescriptor(leaf.descriptor.Path, leaf.descriptor.MIMEType, leaf.parameters))
				}
			}
			if len(out) > 256 {
				return nil, ErrResourceLimit
			}
			found[uid.scalar] = out
		}
		results := make([][]CalendarPart, len(refs))
		for i, ref := range refs {
			parts, ok := found[ref.RawID]
			if !ok {
				return nil, ErrNotFound
			}
			results[i] = parts
		}
		return results, nil
	})
}
