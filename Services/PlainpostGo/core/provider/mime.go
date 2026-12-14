package provider

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
	"golang.org/x/text/unicode/norm"
)

const (
	maxMIMEHeaderBytes     = 2 << 20
	maxMIMEParts           = 2000
	maxMIMEDepth           = 64
	maxMIMEAttachments     = 256
	maxMIMEAggregateBytes  = 100 << 20
	maxMIMEAttachmentBytes = 50 << 20
	maxMIMEMetadataBytes   = 64 << 10
)

// newMIMEPartDescriptor is the sole translation from a MIME leaf's wire
// metadata to the provider projection. Both raw RFC 5322 parsing and IMAP
// BODYSTRUCTURE synchronization use it, so a filename is canonicalized once
// regardless of which production boundary encountered the message first.
func newMIMEPartDescriptor(path, mediaType, disposition, filename, contentID string, declaredSize uint64) (PartDescriptor, bool) {
	mediaType = strings.ToLower(mediaType)
	descriptor := PartDescriptor{
		Path:         path,
		MIMEType:     mediaType,
		Disposition:  DispositionNone,
		ContentID:    contentID,
		DeclaredSize: declaredSize,
	}
	isAttachment := strings.EqualFold(disposition, "attachment") || filename != "" || contentID != "" || mediaType == "message/rfc822"
	if isAttachment {
		descriptor.Filename = sanitizeFilename(norm.NFC.String(filename))
		descriptor.Disposition = attachmentDisposition(disposition)
	}
	return descriptor, isAttachment
}

// reserveMIMEAttachmentMetadata enforces the frozen attachment count and
// descriptor aggregate at every metadata-producing path. It is deliberately
// arithmetic-only so callers can map a failed reservation to their own
// transport error taxonomy without recreating the accounting rules.
func reserveMIMEAttachmentMetadata(count int, descriptor PartDescriptor, metadata *int) bool {
	if count >= maxMIMEAttachments || *metadata < 0 || *metadata > maxMIMEMetadataBytes {
		return false
	}
	for _, value := range []string{descriptor.Path, descriptor.Filename, descriptor.MIMEType, string(descriptor.Disposition), descriptor.ContentID} {
		if len(value) > maxMIMEMetadataBytes-*metadata {
			return false
		}
		*metadata += len(value)
	}
	return true
}

// mimeLeafMetadata is the one internal representation shared by the RFC 5322
// and BODYSTRUCTURE adapters.  The adapters decode their distinct wire grammar
// first; classification, descriptor construction, transfer normalization, and
// filename selection happen exactly once behind this seam.
type mimeLeafMetadata struct {
	descriptor       PartDescriptor
	contentType      string
	parameters       map[string]string
	transferEncoding string
	isAttachment     bool
}

type mimeEntityLeaf struct {
	mimeLeafMetadata
	unknownTransferEncoding bool
}

func describeMIMELeaf(
	path, mediaType string,
	parameters map[string]string,
	disposition string,
	dispositionParameters map[string]string,
	contentID string,
	declaredSize uint64,
	transferEncoding string,
) mimeLeafMetadata {
	filename := mimeLeafFilename(parameters, dispositionParameters)
	descriptor, isAttachment := newMIMEPartDescriptor(path, mediaType, disposition, filename, contentID, declaredSize)
	return mimeLeafMetadata{
		descriptor:       descriptor,
		contentType:      strings.ToLower(mediaType),
		parameters:       parameters,
		transferEncoding: normalizedTransferEncoding(transferEncoding),
		isAttachment:     isAttachment,
	}
}

// mimeLeafFilename is a leaf's filename parameter (Content-Disposition, else
// Content-Type `name`) with RFC 2047 encoded words decoded. The parameters
// have already been through RFC 2231 (decodeMIMEParameters).
func mimeLeafFilename(parameters, dispositionParameters map[string]string) string {
	filename, ok := dispositionParameters["filename"]
	if !ok {
		filename = parameters["name"]
	}
	return decodeMIMEFilename(strings.TrimSpace(filename))
}

// isBareMessageRFC822 reports a message/rfc822 part that is an inline
// forward: no attachment or inline disposition, no filename, no Content-ID.
// Its body is shown, joined to the outer text, and its leaves are walked as
// the message's own (mime-corpus `bare-message-rfc822-shows-inline`; the
// apps' MIMEEntity.isAttachment).
func isBareMessageRFC822(mediaType, disposition, filename, contentID string) bool {
	return strings.EqualFold(mediaType, "message/rfc822") &&
		!strings.EqualFold(disposition, "attachment") &&
		!strings.EqualFold(disposition, "inline") &&
		filename == "" && contentID == ""
}

func isBareMessageRFC822Header(header message.Header) bool {
	contentType, parameters := parseMIMEStructuredHeader(header.Get("Content-Type"))
	disposition, dispositionParameters := parseMIMEStructuredHeader(header.Get("Content-Disposition"))
	return isBareMessageRFC822(contentType, disposition, mimeLeafFilename(parameters, dispositionParameters), mimeContentID(header.Get("Content-ID")))
}

// describeMIMEEntityLeaf is the RFC 5322 adapter for mimeLeafMetadata.  It
// owns only MIME header grammar; every provider-visible descriptor rule lives
// in describeMIMELeaf so BODYSTRUCTURE cannot drift from raw MIME.
func describeMIMEEntityLeaf(partPath []int, header message.Header, walkErr error) (mimeEntityLeaf, error) {
	unknownTransferEncoding := walkErr != nil && message.IsUnknownEncoding(walkErr)
	// An unknown charset leaves the body as its raw bytes; the text path
	// reads them with the apps' fallback (fallbackMIMEText).
	if walkErr != nil && !unknownTransferEncoding && !message.IsUnknownCharset(walkErr) {
		return mimeEntityLeaf{}, NewError(TagProtocol, RetryNever, 0, nil)
	}
	contentType, parameters := parseMIMEStructuredHeader(header.Get("Content-Type"))
	if contentType == "" {
		contentType, parameters = "text/plain", map[string]string{"charset": "us-ascii"}
	}
	disposition, dispositionParameters := parseMIMEStructuredHeader(header.Get("Content-Disposition"))
	return mimeEntityLeaf{
		mimeLeafMetadata: describeMIMELeaf(
			partPathString(partPath),
			contentType,
			parameters,
			disposition,
			dispositionParameters,
			mimeContentID(header.Get("Content-ID")),
			declaredPartSize(header.Get("Content-Length")),
			header.Get("Content-Transfer-Encoding"),
		),
		unknownTransferEncoding: unknownTransferEncoding,
	}, nil
}

// openMIMELeaf describes a raw leaf and returns its body transfer-decoded.
// A text/* body is also charset-decoded to UTF-8, except a text/* attachment
// when keepAttachmentBytes is set: an attachment is its bytes as sent
// (mime-corpus `text-attachment-keeps-charset-bytes`), as the lazy FetchPart
// serves them.
func openMIMELeaf(entity rawMIMEEntity, keepAttachmentBytes bool) (mimeEntityLeaf, io.Reader, error) {
	probe, err := describeMIMEEntityLeaf(entity.path, entity.header, nil)
	if err != nil {
		return mimeEntityLeaf{}, nil, err
	}
	decodeHeader := entity.header
	if keepAttachmentBytes && probe.isAttachment && strings.HasPrefix(probe.contentType, "text/") {
		// Without a Content-Type the parser applies no charset; the
		// transfer encoding still comes off.
		decodeHeader = entity.header.Copy()
		decodeHeader.Del("Content-Type")
	}
	decoded, walkErr := message.New(decodeHeader, entity.body)
	if walkErr == nil {
		return probe, decoded.Body, nil
	}
	leaf, err := describeMIMEEntityLeaf(entity.path, entity.header, walkErr)
	if err != nil {
		return mimeEntityLeaf{}, nil, err
	}
	return leaf, decoded.Body, nil
}

// rawMIMEEntity is one entity of a message as walkRawMIME visits it: a
// multipart container, or a leaf whose body is still transfer-encoded.
type rawMIMEEntity struct {
	path      []int
	header    message.Header
	body      io.Reader
	multipart bool
	// forwarded marks an entity inside a bare message/rfc822 (an inline
	// forward). Its text joins the body and its attachments are listed, but
	// its calendar parts are not the message's own invitations.
	forwarded bool
}

// walkRawMIME visits every entity of a message in IMAP part order without
// decoding any body, so each caller chooses whether a leaf's charset applies.
// A bare message/rfc822 (isBareMessageRFC822) is descended into, numbered as
// IMAP numbers it: the encapsulated message's parts are P.1, P.2, … when it is
// multipart, and its single body is P.1 otherwise.
func walkRawMIME(header message.Header, body io.Reader, visit func(rawMIMEEntity) error) error {
	return walkRawMIMEEntity(rawMIMEEntity{header: header, body: body}, 0, visit)
}

func walkRawMIMEEntity(entity rawMIMEEntity, depth int, visit func(rawMIMEEntity) error) error {
	if depth > maxMIMEDepth || len(entity.path) > maxMIMEDepth {
		return NewError(TagResourceLimit, RetryNever, 0, nil)
	}
	mediaType, parameters, _ := entity.header.ContentType()
	if strings.HasPrefix(mediaType, "multipart/") {
		entity.multipart = true
		if err := visit(entity); err != nil {
			return err
		}
		reader := textproto.NewMultipartReader(entity.body, parameters["boundary"])
		for index := 0; ; index++ {
			part, err := reader.NextPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			child := rawMIMEEntity{
				path:      append(slices.Clip(entity.path), index),
				header:    message.Header{Header: part.Header},
				body:      part,
				forwarded: entity.forwarded,
			}
			if strings.EqualFold(mediaType, "multipart/digest") && child.header.Get("Content-Type") == "" {
				// RFC 2046 5.1.5: a digest part's default type is message/rfc822
				// (mime-corpus `digest-child-without-content-type-is-rfc822`).
				child.header = child.header.Copy()
				child.header.Set("Content-Type", "message/rfc822")
			}
			if err := walkRawMIMEEntity(child, depth+1, visit); err != nil {
				return err
			}
		}
	}
	if isBareMessageRFC822Header(entity.header) {
		inner, ok, err := readForwardedMIMEMessage(entity)
		if err != nil {
			return err
		}
		if ok {
			return walkRawMIMEEntity(inner, depth+1, visit)
		}
	}
	return visit(entity)
}

// readForwardedMIMEMessage reads the message a bare message/rfc822 part
// carries. ok is false when it has no readable header, and the part is then
// visited as the attachment it was before (its body replayed unchanged).
func readForwardedMIMEMessage(entity rawMIMEEntity) (rawMIMEEntity, bool, error) {
	transferEncoding := entity.header.Get("Content-Transfer-Encoding")
	switch normalizedTransferEncoding(transferEncoding) {
	case "7bit", "8bit", "binary", "base64", "quoted-printable":
	default:
		// An unknown transfer encoding can't be read as a message; the part
		// stays the attachment it declares, its body untouched.
		return entity, false, nil
	}
	raw, exceeded, err := readMIMEPart(newMIMETransferReader(entity.body, transferEncoding), maxMIMEAggregateBytes+1)
	if exceeded {
		return rawMIMEEntity{}, false, NewError(TagResourceLimit, RetryNever, 0, nil)
	}
	// A part cut off with its multipart (io.ErrUnexpectedEOF) keeps what it
	// holds; the enclosing walk then ends at the missing delimiter.
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return rawMIMEEntity{}, false, NewError(TagProtocol, RetryNever, 0, nil)
	}
	bounded, err := limitRootMIMEHeader(bytes.NewReader(raw))
	if err != nil {
		if err == errMIMEHeaderLimit {
			return rawMIMEEntity{}, false, NewError(TagResourceLimit, RetryNever, 0, nil)
		}
		entity.body = bytes.NewReader(raw)
		return entity, false, nil
	}
	reader := bufio.NewReader(bounded)
	header, err := textproto.ReadHeader(reader)
	if err != nil {
		entity.body = bytes.NewReader(raw)
		return entity, false, nil
	}
	inner := rawMIMEEntity{header: message.Header{Header: header}, body: reader, forwarded: true}
	inner.path = slices.Clip(entity.path)
	if len(inner.path) == 0 {
		inner.path = []int{0}
	}
	if mediaType, _, _ := inner.header.ContentType(); !strings.HasPrefix(mediaType, "multipart/") {
		inner.path = append(inner.path, 0)
	}
	return inner, true, nil
}

// NormalizeMIMEMessage turns an RFC 5322 message into the bounded, transport-
// free projection consumed by the Sync Node. Raw source is never retained:
// malformed content is represented only by a closed BodyState or error tag.
func NormalizeMIMEMessage(source io.Reader) (NormalizedMessage, error) {
	header, body, finish, err := readRawMIMEMessage(source)
	if err != nil {
		return NormalizedMessage{}, err
	}
	result, err := normalizeMIMEHeadersFromEntity(header)
	if err != nil {
		return NormalizedMessage{}, err
	}

	var aggregate uint64
	var metadata int
	var leaves int
	alternativeParents := make(map[string]struct{})
	var bodies []mimeBodyLeaf
	var truncated mimeTruncation
	err = walkRawMIME(header, body, func(entity rawMIMEEntity) error {
		partPath := entity.path
		if entity.multipart {
			if mediaType, _, err := entity.header.ContentType(); err == nil && strings.EqualFold(mediaType, "multipart/alternative") {
				alternativeParents[mimePathKey(partPath)] = struct{}{}
			}
			return nil
		}
		leaves++
		if leaves > maxMIMEParts {
			return NewError(TagResourceLimit, RetryNever, 0, nil)
		}
		leaf, partBody, err := openMIMELeaf(entity, true)
		if err != nil {
			return err
		}
		if leaf.unknownTransferEncoding && !leaf.isAttachment {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		result.partTransferEncodings[leaf.descriptor.Path] = leaf.transferEncoding
		if leaf.contentType == "text/calendar" && !entity.forwarded {
			if len(result.CalendarParts) >= 256 {
				return ErrResourceLimit
			}
			result.CalendarParts = append(result.CalendarParts, calendarDescriptor(leaf.descriptor.Path, leaf.contentType, leaf.parameters))
		}
		if leaf.isAttachment {
			if !reserveMIMEAttachmentMetadata(len(result.Parts), leaf.descriptor, &metadata) {
				return NewError(TagResourceLimit, RetryNever, 0, nil)
			}
			result.Parts = append(result.Parts, leaf.descriptor)
			result.partDescriptors = append(result.partDescriptors, leaf.descriptor)
			return nil
		}
		result.partDescriptors = append(result.partDescriptors, leaf.descriptor)
		payload, _, err := readMIMEPart(partBody, maxTextBytes+1)
		if err != nil && !truncated.leaf(err) {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		aggregate += uint64(len(payload))
		if aggregate > maxMIMEAggregateBytes {
			return NewError(TagResourceLimit, RetryNever, 0, nil)
		}
		if len(payload) <= maxTextBytes {
			payload = []byte(fallbackMIMEText(payload, leaf.parameters["charset"]))
		}
		switch leaf.contentType {
		case "text/plain":
			if strings.EqualFold(leaf.parameters["format"], "flowed") {
				payload = []byte(decodeFlowedText(string(payload), strings.EqualFold(leaf.parameters["delsp"], "yes")))
			}
			bodies = append(bodies, mimeBodyLeaf{mediaType: leaf.contentType, alternatives: mimeAlternativeSteps(partPath, alternativeParents), body: normalizedBody(payload)})
		case "text/html":
			bodies = append(bodies, mimeBodyLeaf{mediaType: leaf.contentType, alternatives: mimeAlternativeSteps(partPath, alternativeParents), body: normalizedBody(payload)})
		}
		return nil
	})
	err = finish(truncated.result(err))
	if err != nil {
		return NormalizedMessage{}, err
	}
	superseded := supersededMIMEBodyLeaves(bodies)
	for index, leaf := range bodies {
		if superseded[index] {
			continue
		}
		if leaf.mediaType == "text/plain" {
			result.TextBody = mergedBody(result.TextBody, leaf.body, leaf.mediaType)
		} else {
			result.HTMLBody = mergedBody(result.HTMLBody, leaf.body, leaf.mediaType)
		}
	}
	sort.Slice(result.Parts, func(i, j int) bool { return result.Parts[i].Path < result.Parts[j].Path })
	sort.Slice(result.partDescriptors, func(i, j int) bool { return result.partDescriptors[i].Path < result.partDescriptors[j].Path })
	return result, nil
}

// normalizeMIMEHeaders parses only RFC 5322 headers. Synchronization receives
// BODY.PEEK[HEADER], so it must not attempt a multipart walk before the
// runtime has explicitly fetched the selected display leaves.
func normalizeMIMEHeaders(source io.Reader) (NormalizedMessage, error) {
	header, _, _, err := readRawMIMEMessage(source)
	if err != nil {
		return NormalizedMessage{}, err
	}
	return normalizeMIMEHeadersFromEntity(header)
}

// readRawMIMEMessage reads a message's header within the 2 MiB bound and
// returns its body undecoded: transfer encoding and charset are each leaf's
// to apply (walkRawMIME, openMIMELeaf), so an unknown one never costs the
// header. finish turns the walk's result into the call's, reporting a body
// past the aggregate bound as a resource limit.
func readRawMIMEMessage(source io.Reader) (message.Header, io.Reader, func(error) error, error) {
	boundedSource, err := limitRootMIMEHeader(source)
	if err != nil {
		if err == errMIMEHeaderLimit {
			return message.Header{}, nil, nil, NewError(TagResourceLimit, RetryNever, 0, nil)
		}
		return message.Header{}, nil, nil, NewError(TagProtocol, RetryNever, 0, nil)
	}
	limited := &io.LimitedReader{R: boundedSource, N: int64(maxMIMEAggregateBytes + maxMIMEHeaderBytes + 1)}
	reader := bufio.NewReader(limited)
	header, err := textproto.ReadHeader(reader)
	if err != nil {
		return message.Header{}, nil, nil, NewError(TagProtocol, RetryNever, 0, nil)
	}
	finish := func(err error) error {
		if limited.N == 0 {
			return NewError(TagResourceLimit, RetryNever, 0, nil)
		}
		return err
	}
	return message.Header{Header: header}, reader, finish, nil
}

func normalizeMIMEHeadersFromEntity(entityHeader message.Header) (NormalizedMessage, error) {
	result := NormalizedMessage{TextBody: BodyValue{State: BodyAbsent}, HTMLBody: BodyValue{State: BodyAbsent}, partTransferEncodings: make(map[string]string)}
	header := gomail.Header{Header: entityHeader}
	if value, err := header.Subject(); err == nil {
		result.Subject = normalizedHeader(value)
	}
	result.RFCMessageID = firstCanonicalMessageID(header.Get("Message-ID"))
	var headerErr error
	if result.InReplyTo, headerErr = canonicalMessageIDList(header.Get("In-Reply-To")); headerErr != nil {
		return NormalizedMessage{}, headerErr
	}
	if result.References, headerErr = canonicalMessageIDList(header.Get("References")); headerErr != nil {
		return NormalizedMessage{}, headerErr
	}
	if result.From, headerErr = normalizedAddressHeader(header, "From"); headerErr != nil {
		return NormalizedMessage{}, headerErr
	}
	if result.ReplyTo, headerErr = normalizedAddressHeader(header, "Reply-To"); headerErr != nil {
		return NormalizedMessage{}, headerErr
	}
	if result.To, headerErr = normalizedAddressHeader(header, "To"); headerErr != nil {
		return NormalizedMessage{}, headerErr
	}
	if result.CC, headerErr = normalizedAddressHeader(header, "Cc"); headerErr != nil {
		return NormalizedMessage{}, headerErr
	}
	if result.BCC, headerErr = normalizedAddressHeader(header, "Bcc"); headerErr != nil {
		return NormalizedMessage{}, headerErr
	}
	sender, headerErr := normalizedAddressHeader(header, "Sender")
	if headerErr != nil {
		return NormalizedMessage{}, headerErr
	}
	if len(sender) == 1 {
		result.Sender = &sender[0]
	}
	if sent, err := header.Date(); err == nil && !sent.IsZero() {
		result.SentAt = &sent
	}
	result.ListUnsubscribe = listUnsubscribeHeader(header.Get("List-Unsubscribe"))
	result.ListUnsubscribePost = listUnsubscribeHeader(header.Get("List-Unsubscribe-Post"))
	return result, nil
}

// maxListUnsubscribeHeaderBytes is mail.MaxListUnsubscribeBytes.
const maxListUnsubscribeHeaderBytes = 4096

// listUnsubscribeHeader is a List-Unsubscribe or List-Unsubscribe-Post value
// as stored: trimmed, or "" when it is past the bound, not UTF-8 or holds a
// control character other than a tab. A value that can't be stored is dropped, never cut, so a
// link is never stored half.
func listUnsubscribeHeader(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > maxListUnsubscribeHeaderBytes || !utf8.ValidString(value) {
		return ""
	}
	for _, r := range value {
		if r != '\t' && unicode.IsControl(r) {
			return ""
		}
	}
	return value
}

// DecodedMIMEPart is the bounded, decoded payload corresponding to the same
// frozen descriptor published by NormalizeMIMEMessage.  It is used by callers
// that explicitly hydrate attachment bytes; normalization itself remains
// metadata-only and never retains those bytes.
type DecodedMIMEPart struct {
	Descriptor PartDescriptor
	Bytes      []byte
}

// DecodeMIMEAttachments parses and transfer-decodes attachment payloads from
// a fresh RFC 5322 source.  It shares the Sync Node's MIME bounds and maps bad
// MIME bytes to ErrProtocol, never returning encoded fallbacks as payload.
func DecodeMIMEAttachments(source io.Reader) ([]DecodedMIMEPart, error) {
	header, body, finish, err := readRawMIMEMessage(source)
	if err != nil {
		return nil, err
	}

	var aggregate uint64
	var leaves int
	var metadata int
	parts := make([]DecodedMIMEPart, 0)
	var truncated mimeTruncation
	err = walkRawMIME(header, body, func(entity rawMIMEEntity) error {
		if entity.multipart {
			return nil
		}
		leaves++
		if leaves > maxMIMEParts {
			return NewError(TagResourceLimit, RetryNever, 0, nil)
		}
		leaf, partBody, err := openMIMELeaf(entity, true)
		if err != nil {
			return err
		}
		// As in NormalizeMIMEMessage: a body nobody can decode is a broken
		// message, not a skipped leaf.
		if leaf.unknownTransferEncoding && !leaf.isAttachment {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		if !leaf.isAttachment {
			return nil
		}
		if !reserveMIMEAttachmentMetadata(len(parts), leaf.descriptor, &metadata) {
			return NewError(TagResourceLimit, RetryNever, 0, nil)
		}
		switch leaf.transferEncoding {
		case "", "7bit", "8bit", "binary", "base64", "quoted-printable":
		default:
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		payload, exceeded, err := readMIMEPart(partBody, maxMIMEAttachmentBytes+1)
		if err != nil && !truncated.leaf(err) {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		if exceeded || len(payload) > maxMIMEAttachmentBytes {
			return NewError(TagResourceLimit, RetryNever, 0, nil)
		}
		aggregate += uint64(len(payload))
		if aggregate > maxMIMEAggregateBytes {
			return NewError(TagResourceLimit, RetryNever, 0, nil)
		}
		parts = append(parts, DecodedMIMEPart{Descriptor: leaf.descriptor, Bytes: payload})
		return nil
	})
	err = finish(truncated.result(err))
	if err != nil {
		return nil, err
	}
	return parts, nil
}

var errMIMEHeaderLimit = fmt.Errorf("mime header limit")

// limitRootMIMEHeader establishes the inclusive 2 MiB boundary before the
// third-party MIME parser can buffer a larger header according to its own
// convention. The returned reader replays the exact header then streams body.
func limitRootMIMEHeader(source io.Reader) (io.Reader, error) {
	reader := bufio.NewReader(source)
	var header bytes.Buffer
	for {
		value, err := reader.ReadByte()
		if err != nil {
			return nil, err
		}
		header.WriteByte(value)
		if header.Len() > maxMIMEHeaderBytes {
			return nil, errMIMEHeaderLimit
		}
		contents := header.Bytes()
		if bytes.HasSuffix(contents, []byte("\r\n\r\n")) || bytes.HasSuffix(contents, []byte("\n\n")) {
			return io.MultiReader(bytes.NewReader(contents), reader), nil
		}
	}
}

// mimeTruncation lets a multipart that ends without its closing delimiter
// keep what it holds, as the apps' decoder does: its last part runs to the
// end of the message. A leaf cut short (io.ErrUnexpectedEOF) is accepted only
// when the walk then ends at that missing delimiter; otherwise it stays a
// protocol error (a truncated base64 quantum, say).
type mimeTruncation struct{ leaves int }

func (t *mimeTruncation) leaf(err error) bool {
	if errors.Is(err, io.ErrUnexpectedEOF) {
		t.leaves++
		return true
	}
	return false
}

func (t *mimeTruncation) result(err error) error {
	if err != nil {
		if message := err.Error(); strings.HasPrefix(message, "multipart: NextPart: ") && strings.HasSuffix(message, "EOF") {
			return nil
		}
		return err
	}
	if t.leaves > 0 {
		return NewError(TagProtocol, RetryNever, 0, nil)
	}
	return nil
}

func readMIMEPart(r io.Reader, limit int) ([]byte, bool, error) {
	limited := &io.LimitedReader{R: r, N: int64(limit)}
	value, err := io.ReadAll(limited)
	return value, limited.N == 0, err
}

func normalizedBody(value []byte) BodyValue {
	if len(value) > maxTextBytes {
		return BodyValue{State: BodyOmittedOversized}
	}
	if !utf8.Valid(value) || bytes.IndexByte(value, 0) >= 0 {
		return BodyValue{State: BodyMalformed}
	}
	return BodyValue{State: BodyComplete, Value: normalizedHeader(string(value))}
}

var (
	htmlInvisiblePattern = regexp.MustCompile(`(?is)<!--.*?-->|<head\b.*?</head\s*>|<style\b.*?</style\s*>|<script\b.*?</script\s*>`)
	htmlMediaPattern     = regexp.MustCompile(`(?i)<(?:img|svg|video|audio|picture|object|embed|iframe)\b`)
	htmlTagPattern       = regexp.MustCompile(`<[^>]*>`)
)

// mimeAlternativeStep places a leaf under one multipart/alternative ancestor:
// the ancestor's path and which of its children holds the leaf.
type mimeAlternativeStep struct {
	parent string
	child  int
}

// mimeBodyLeaf is a text leaf of a message, in message order.
type mimeBodyLeaf struct {
	mediaType    string
	alternatives []mimeAlternativeStep
	body         BodyValue
}

func mimePathKey(path []int) string {
	var key strings.Builder
	for _, index := range path {
		key.WriteString(strconv.Itoa(index))
		key.WriteByte('.')
	}
	return key.String()
}

func mimeAlternativeSteps(path []int, parents map[string]struct{}) []mimeAlternativeStep {
	var steps []mimeAlternativeStep
	for depth, child := range path {
		key := mimePathKey(path[:depth])
		if _, ok := parents[key]; ok {
			steps = append(steps, mimeAlternativeStep{parent: key, child: child})
		}
	}
	return steps
}

// supersededMIMEBodyLeaves marks each leaf that a later child of a
// multipart/alternative ancestor replaces with a leaf of its media type. Those
// children are versions of one body, not pieces of it: the last version wins,
// as in the app's parser (MIMEMessageDecoder), and mergedBody joins only what
// is left.
func supersededMIMEBodyLeaves(leaves []mimeBodyLeaf) []bool {
	superseded := make([]bool, len(leaves))
	for index, leaf := range leaves {
		for _, step := range leaf.alternatives {
			for _, later := range leaves[index+1:] {
				if later.mediaType == leaf.mediaType && slices.ContainsFunc(later.alternatives, func(other mimeAlternativeStep) bool {
					return other.parent == step.parent && other.child > step.child
				}) {
					superseded[index] = true
				}
			}
		}
	}
	return superseded
}

// mergedBody adds the next leaf of one media type to the body so far. A sender
// may cut a body into several leaves around its attachments, as Apple Mail does
// for a forward, so each leaf holds only a piece of it and the last is often
// empty. Pieces join in message order; a blank piece adds nothing, and a piece
// that cannot be read or would pass the bound never costs the readable ones.
func mergedBody(current, next BodyValue, mediaType string) BodyValue {
	if current.State != BodyComplete {
		if next.State == BodyAbsent {
			return current
		}
		return next
	}
	if next.State != BodyComplete || blankBody(next.Value, mediaType) {
		return current
	}
	if blankBody(current.Value, mediaType) {
		return next
	}
	separator := "\n"
	if mediaType == "text/plain" {
		separator = "\n\n"
	}
	if len(current.Value)+len(separator)+len(next.Value) > maxTextBytes {
		return current
	}
	return BodyValue{State: BodyComplete, Value: current.Value + separator + next.Value}
}

func blankBody(value, mediaType string) bool {
	if mediaType == "text/html" {
		value = htmlInvisiblePattern.ReplaceAllString(value, "")
		if htmlMediaPattern.MatchString(value) {
			return false
		}
		value = strings.NewReplacer("&nbsp;", " ", "&#160;", " ", "&#xa0;", " ").Replace(htmlTagPattern.ReplaceAllString(value, ""))
	}
	return strings.TrimSpace(value) == ""
}

// decodeFlowedText applies the RFC 3676 space-stuffing and flowed-line join
// rule before the bounded display-body projection is normalized.  The MIME
// parser has already converted the declared charset to UTF-8 at this point.
func decodeFlowedText(value string, deleteSpace bool) string {
	lines := strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n")
	var result strings.Builder
	for _, raw := range lines {
		line := raw
		if strings.HasPrefix(line, " ") {
			line = line[1:]
		}
		current := result.String()
		if strings.HasSuffix(current, " ") && current != "-- " && !strings.HasSuffix(current, "\n-- ") {
			if deleteSpace {
				result.Reset()
				result.WriteString(strings.TrimSuffix(current, " "))
			}
			result.WriteString(line)
			continue
		}
		if result.Len() > 0 {
			result.WriteByte('\n')
		}
		result.WriteString(line)
	}
	return result.String()
}

func normalizedHeader(value string) string {
	return norm.NFC.String(strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == 0 {
			return -1
		}
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return ' '
		}
		return r
	}, value)))
}

func normalizedTransferEncoding(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "8bit"
	}
	return strings.Fields(value)[0]
}

func declaredPartSize(value string) uint64 {
	size, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0
	}
	return size
}

const (
	maxMIMEAddressEntries = 256
	maxMIMEAddressBytes   = 64 << 10
	maxMIMEMessageIDs     = 256
	maxMIMEMessageIDBytes = 64 << 10
	maxMIMEMessageIDSize  = 998
)

var canonicalMessageIDPattern = regexp.MustCompile(`<[^<>\s]+>`)

// canonicalMessageIDList is deliberately based on the raw header field: the
// mail parser's convenience methods discard the angle brackets, which are part
// of the frozen provider representation.  Invalid tokens are ignored, and a
// list that crosses its count/aggregate bound keeps the leading identifiers.
func canonicalMessageIDList(value string) ([]string, error) {
	matches := canonicalMessageIDPattern.FindAllString(value, -1)
	result := make([]string, 0, len(matches))
	seen := make(map[string]struct{}, len(matches))
	used := 0
	for _, candidate := range matches {
		if !validCanonicalMessageID(candidate) {
			continue
		}
		if _, duplicate := seen[candidate]; duplicate {
			continue
		}
		if len(result) == maxMIMEMessageIDs || len(candidate) > maxMIMEMessageIDBytes-used {
			// A list past its bound keeps the identifiers that fit: a long
			// References chain must not cost the message.
			break
		}
		used += len(candidate)
		seen[candidate] = struct{}{}
		result = append(result, candidate)
	}
	return result, nil
}

func firstCanonicalMessageID(value string) string {
	values, err := canonicalMessageIDList(value)
	if err != nil || len(values) == 0 {
		return ""
	}
	return values[0]
}

func validCanonicalMessageID(value string) bool {
	if len(value) < 3 || len(value) > maxMIMEMessageIDSize || value[0] != '<' || value[len(value)-1] != '>' {
		return false
	}
	inside := value[1 : len(value)-1]
	if strings.Count(inside, "@") != 1 {
		return false
	}
	for _, character := range inside {
		if character < 0x21 || character > 0x7e || character == '<' || character == '>' {
			return false
		}
	}
	return true
}

// normalizedAddressHeader treats malformed inbound address syntax as an empty
// header and keeps the leading addresses of a list past its bound.  It retains the
// local-part spelling and only canonicalizes the DNS domain's case.
func normalizedAddressHeader(header gomail.Header, name string) ([]Address, error) {
	values, err := header.AddressList(name)
	if err != nil {
		return nil, nil
	}
	return normalizedAddresses(values)
}

func normalizedAddresses(values []*mail.Address) ([]Address, error) {
	result := make([]Address, 0, len(values))
	used := 0
	for _, value := range values {
		if value == nil {
			continue
		}
		mailbox, ok := canonicalInboundMailbox(value.Address)
		if !ok {
			return nil, nil
		}
		address := Address{DisplayName: normalizedHeader(value.Name), Mailbox: mailbox}
		if len(result) == maxMIMEAddressEntries || len(address.DisplayName) > maxMIMEAddressBytes-used || len(address.Mailbox) > maxMIMEAddressBytes-used-len(address.DisplayName) {
			// A list past its bound keeps the addresses that fit.
			break
		}
		used += len(address.DisplayName) + len(address.Mailbox)
		result = append(result, address)
	}
	return result, nil
}

func canonicalInboundMailbox(value string) (string, bool) {
	if value == "" || len(value) > maxIdentifierBytes || !utf8.ValidString(value) {
		return "", false
	}
	at := strings.LastIndexByte(value, '@')
	if at <= 0 || at == len(value)-1 {
		return "", false
	}
	local, domain := value[:at], value[at+1:]
	for _, character := range value {
		if character == 0 || unicode.IsControl(character) || unicode.IsSpace(character) {
			return "", false
		}
	}
	return local + "@" + strings.ToLower(domain), true
}
func attachmentDisposition(value string) PartDisposition {
	if strings.EqualFold(value, "inline") {
		return DispositionInline
	}
	return DispositionAttachment
}
func partPathString(values []int) string {
	if len(values) == 0 {
		return "1"
	}
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.Itoa(value + 1)
	}
	return strings.Join(parts, ".")
}
func bodyPartCount(message NormalizedMessage) int {
	count := 0
	if message.TextBody.State != BodyAbsent {
		count++
	}
	if message.HTMLBody.State != BodyAbsent {
		count++
	}
	return count
}

// fetchedPart is the module-owned, bounded replacement for a provider literal
// reader. It never reports a digest until a clean EOF has crossed every limit.
type fetchedPart struct {
	mu          sync.Mutex
	reader      io.Reader
	descriptor  PartDescriptor
	maximum     uint64
	expected    uint64
	hasExpected bool
	bytesRead   uint64
	digest      hash.Hash
	complete    bool
	closed      bool
	terminal    error
}

func newFetchedPart(reader io.Reader, descriptor PartDescriptor, maximum uint64, expected uint64) *fetchedPart {
	return newFetchedPartWithExpected(reader, descriptor, maximum, &expected)
}

// newDecodedFetchedPart is the lazy hydration path: synchronization retains
// only the transfer encoding and descriptor, and byte decoding happens while
// the caller reads the fetched literal.
func newDecodedFetchedPart(reader io.Reader, descriptor PartDescriptor, maximum uint64, expected *uint64, transferEncoding string) *fetchedPart {
	return newFetchedPartWithExpected(newMIMETransferReader(reader, transferEncoding), descriptor, maximum, expected)
}

// newDecodedFetchedPartWithBudget applies the message-wide attachment budget
// to decoded transfer bytes. The server literal must remain unmetered until
// after base64 or quoted-printable decoding: wire representation is not the
// attachment value whose aggregate limit the provider promises.
func newDecodedFetchedPartWithBudget(reader io.ReadCloser, descriptor PartDescriptor, maximum uint64, expected *uint64, transferEncoding string, budget *lazyMIMEBudget) *fetchedPart {
	decoded := newMIMETransferReader(reader, transferEncoding)
	if budget != nil {
		decoded = newBudgetedMIMEReader(decoded, budget)
	}
	return newFetchedPartWithExpected(decoded, descriptor, maximum, expected)
}

func newFetchedPartWithExpected(reader io.Reader, descriptor PartDescriptor, maximum uint64, expected *uint64) *fetchedPart {
	part := &fetchedPart{reader: reader, descriptor: descriptor, maximum: maximum, digest: sha256.New()}
	if expected != nil {
		part.expected = *expected
		part.hasExpected = true
	}
	return part
}

func (p *fetchedPart) Read(buffer []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.terminal != nil {
		return 0, p.terminal
	}
	if p.closed {
		return 0, NewError(TagClosed, RetryNever, 0, nil)
	}
	n, err := p.reader.Read(buffer)
	if n > 0 {
		p.bytesRead += uint64(n)
		_, _ = p.digest.Write(buffer[:n])
		if p.bytesRead > p.maximum {
			return n, p.terminateLocked(NewError(TagResourceLimit, RetryNever, 0, nil))
		}
		if p.hasExpected && p.bytesRead > p.expected {
			return n, p.terminateLocked(NewError(TagProtocol, RetryNever, 0, nil))
		}
	}
	if err == io.EOF {
		if p.hasExpected && p.bytesRead != p.expected {
			return n, p.terminateLocked(NewError(TagProtocol, RetryNever, 0, nil))
		}
		p.complete = true
		return n, io.EOF
	}
	if err != nil {
		var aggregateErr *mimeAggregateLimitError
		if errors.As(err, &aggregateErr) {
			return n, p.terminateLocked(NewError(TagResourceLimit, RetryNever, 0, aggregateErr))
		}
		var transferErr *mimeTransferError
		if errors.As(err, &transferErr) {
			return n, p.terminateLocked(NewError(TagProtocol, RetryNever, 0, transferErr))
		}
		return n, p.terminateLocked(NewError(TagUnavailable, RetryNever, 0, nil))
	}
	return n, err
}

// terminateLocked closes the reader chain at every terminal stream failure.
// In particular, a decoded aggregate budget error is synthesized above the
// literal reader, so it must actively traverse the release-once boundary to
// close the IMAP transport and release its lifecycle ownership.
func (p *fetchedPart) terminateLocked(err error) error {
	p.terminal = err
	p.closed = true
	if reader, ok := p.reader.(io.Closer); ok {
		_ = reader.Close()
	}
	return err
}

func (p *fetchedPart) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	reader, ok := p.reader.(io.Closer)
	p.mu.Unlock()
	if ok {
		_ = reader.Close()
	}
	return nil
}
func (p *fetchedPart) Descriptor() PartDescriptor { return p.descriptor }
func (p *fetchedPart) BytesRead() uint64          { p.mu.Lock(); defer p.mu.Unlock(); return p.bytesRead }
func (p *fetchedPart) SHA256() ([sha256.Size]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var result [sha256.Size]byte
	if !p.complete {
		return result, false
	}
	copy(result[:], p.digest.Sum(nil))
	return result, true
}

// mimeTransferError keeps malformed or unsupported content-transfer-encoding
// bytes on the protocol boundary rather than misclassifying them as a network
// outage. It intentionally wraps the decoder error without retaining source.
type mimeTransferError struct{ err error }

func (e *mimeTransferError) Error() string { return e.err.Error() }
func (e *mimeTransferError) Unwrap() error { return e.err }

type mimeTransferReader struct {
	reader io.Reader
	closer io.Closer
	err    error
}

func newMIMETransferReader(reader io.Reader, transferEncoding string) io.ReadCloser {
	transfer := &mimeTransferReader{}
	if closer, ok := reader.(io.Closer); ok {
		transfer.closer = closer
	}
	switch normalizedTransferEncoding(transferEncoding) {
	case "", "7bit", "8bit", "binary":
		transfer.reader = reader
	case "base64":
		transfer.reader = base64.NewDecoder(base64.StdEncoding, reader)
	case "quoted-printable":
		transfer.reader = quotedprintable.NewReader(reader)
	default:
		transfer.err = fmt.Errorf("unsupported content-transfer-encoding")
	}
	return transfer
}

func (r *mimeTransferReader) Read(buffer []byte) (int, error) {
	if r.err != nil {
		return 0, &mimeTransferError{err: r.err}
	}
	n, err := r.reader.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, &mimeTransferError{err: err}
	}
	return n, err
}

func (r *mimeTransferReader) Close() error {
	if r.closer == nil {
		return nil
	}
	return r.closer.Close()
}

func sanitizeFilename(value string) string {
	value = strings.TrimSpace(value)
	var builder strings.Builder
	for _, r := range value {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			builder.WriteByte('_')
			continue
		}
		if builder.Len()+len(string(r)) > 255 {
			break
		}
		builder.WriteRune(r)
	}
	result := builder.String()
	if result == "" || result == "." || result == ".." {
		return "Attachment"
	}
	return result
}
