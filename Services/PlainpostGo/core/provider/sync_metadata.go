package provider

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// syncEnvelope is the bounded provider-owned portion of a FETCH response.
// Header bytes remain the RFC 5322 source of user-visible header semantics;
// BODYSTRUCTURE supplies only metadata and paths, never attachment payloads.
type syncEnvelope struct {
	receivedAt        time.Time
	flags             []MessageFlag
	labels            []ProviderLabel
	providerStableID  string
	providerThreadID  string
	parts             []PartDescriptor
	calendarParts     []CalendarPart
	descriptors       []PartDescriptor
	transferEncodings map[string]string
	displayLeaves     []syncMIMELeaf
}

type syncMIMELeaf struct {
	descriptor       PartDescriptor
	transferEncoding string
	parameters       map[string]string
	display          bool
	alternatives     []mimeAlternativeStep
	superseded       bool
	// forwarded marks a leaf inside a bare message/rfc822 (an inline
	// forward), as rawMIMEEntity.forwarded does.
	forwarded bool
	// bareRFC822 marks a message/rfc822 leaf that isBareMessageRFC822.
	bareRFC822 bool
}

type imapBodyValue struct {
	scalar string
	list   []imapBodyValue
	isList bool
	isNil  bool
}

var (
	errSyncMIMEResource = errors.New("synchronized MIME resource limit")
)

// parseSyncEnvelope accepts only a single complete, nonliteral FETCH
// observation. It makes missing provider envelope data a protocol error rather
// than returning a partial message that callers could mistake for canonical.
func parseSyncEnvelope(lines []string, provider ProviderKind, expectedRawID string) (syncEnvelope, error) {
	return parseSyncEnvelopeFields(lines, provider, expectedRawID, true)
}

// parseSyncMinimalEnvelope parses the answer to syncMinimalMetadataCommand:
// the same identity and metadata, with no BODYSTRUCTURE and so no parts.
func parseSyncMinimalEnvelope(lines []string, provider ProviderKind, expectedRawID string) (syncEnvelope, error) {
	return parseSyncEnvelopeFields(lines, provider, expectedRawID, false)
}

func parseSyncEnvelopeFields(lines []string, provider ProviderKind, expectedRawID string, withStructure bool) (syncEnvelope, error) {
	attributes, err := syncFetchAttributes(lines, expectedRawID)
	if err != nil {
		return syncEnvelope{}, err
	}
	return syncEnvelopeFromAttributes(attributes, provider, withStructure)
}

// syncEnvelopeFromAttributes builds the envelope from one message's merged
// FETCH attributes, as read for that message alone or out of a page's batch.
func syncEnvelopeFromAttributes(attributes map[string]imapBodyValue, provider ProviderKind, withStructure bool) (syncEnvelope, error) {
	dateValue, ok := attributes["INTERNALDATE"]
	if !ok || dateValue.isList || dateValue.isNil {
		return syncEnvelope{}, fmt.Errorf("missing internal date")
	}
	receivedAt, err := parseIMAPInternalDate(dateValue.scalar)
	if err != nil {
		return syncEnvelope{}, err
	}
	flagsValue, ok := attributes["FLAGS"]
	if !ok {
		return syncEnvelope{}, fmt.Errorf("missing flags")
	}
	flags, err := parseIMAPFlags(flagsValue)
	if err != nil {
		return syncEnvelope{}, err
	}
	result := syncEnvelope{receivedAt: receivedAt, flags: flags}
	if withStructure {
		structure, ok := attributes["BODYSTRUCTURE"]
		if !ok {
			return syncEnvelope{}, fmt.Errorf("missing body structure")
		}
		leaves, parts, descriptors, transferEncodings, err := parseIMAPBodyStructure(structure)
		if err != nil {
			return syncEnvelope{}, err
		}
		result.parts = parts
		result.descriptors = descriptors
		result.transferEncodings = transferEncodings
		result.displayLeaves = leaves
	}
	for _, leaf := range result.displayLeaves {
		if leaf.descriptor.MIMEType == "text/calendar" && !leaf.forwarded {
			result.calendarParts = append(result.calendarParts, calendarDescriptor(leaf.descriptor.Path, leaf.descriptor.MIMEType, leaf.parameters))
		}
	}
	if len(result.calendarParts) > 256 {
		return syncEnvelope{}, errSyncMIMEResource
	}
	if provider == ProviderGmail {
		labelsValue, present := attributes["X-GM-LABELS"]
		if !present {
			return syncEnvelope{}, fmt.Errorf("missing gmail labels")
		}
		result.labels, err = parseIMAPLabels(labelsValue)
		if err != nil {
			return syncEnvelope{}, err
		}
		stable, stableOK := attributes["X-GM-MSGID"]
		thread, threadOK := attributes["X-GM-THRID"]
		if !stableOK || !threadOK || stable.isList || thread.isList || !canonicalProviderDecimal(stable.scalar) || !canonicalProviderDecimal(thread.scalar) {
			return syncEnvelope{}, fmt.Errorf("missing gmail provider ids")
		}
		result.providerStableID = stable.scalar
		result.providerThreadID = thread.scalar
	}
	return result, nil
}

// errSyncMessageMissing is a metadata FETCH that returned nothing for the
// requested UID: the message was expunged after UID SEARCH listed it.
var errSyncMessageMissing = errors.New("synchronized message is missing")

// syncFetchAttributes tokenizes every "* n FETCH (name value ...)" response and
// returns the attributes of the one whose UID is expectedRawID. Fields are
// read as tokens, never by substring, so a label or filename containing
// "UID " cannot be mistaken for a field. Responses for other messages
// (unsolicited flag updates) are ignored; several responses for the requested
// UID are merged, first value wins. No response for the UID is an expunge; a
// FETCH response that cannot be parsed while none matched is a protocol error
// of this one message.
func syncFetchAttributes(lines []string, expectedRawID string) (map[string]imapBodyValue, error) {
	var matched map[string]imapBodyValue
	var parseErr error
	for _, line := range lines {
		attributes, isFetch, err := parseIMAPFetchResponse(line)
		if !isFetch {
			continue
		}
		if err != nil {
			if parseErr == nil {
				parseErr = err
			}
			continue
		}
		uid, ok := attributes["UID"]
		if !ok || uid.isList || uid.isNil || uid.scalar != expectedRawID {
			continue
		}
		if matched == nil {
			matched = attributes
			continue
		}
		for name, value := range attributes {
			if _, present := matched[name]; !present {
				matched[name] = value
			}
		}
	}
	if matched != nil {
		if !canonicalSyncUID(expectedRawID) {
			return nil, fmt.Errorf("mismatched fetch uid")
		}
		return matched, nil
	}
	if parseErr != nil {
		return nil, parseErr
	}
	return nil, errSyncMessageMissing
}

// parseIMAPFetchResponse reads one untagged FETCH response into its
// attribute map. isFetch reports whether the line is a FETCH response at all.
func parseIMAPFetchResponse(line string) (map[string]imapBodyValue, bool, error) {
	if !strings.HasPrefix(line, "* ") {
		return nil, false, nil
	}
	rest := line[2:]
	space := strings.IndexByte(rest, ' ')
	if space <= 0 {
		return nil, false, nil
	}
	if _, err := strconv.ParseUint(rest[:space], 10, 32); err != nil {
		return nil, false, nil
	}
	rest = rest[space+1:]
	if len(rest) < 6 || !strings.EqualFold(rest[:6], "FETCH ") {
		return nil, false, nil
	}
	offset := len(line) - len(rest) + 6
	value, next, err := parseIMAPBodyValue(line, offset)
	if err != nil {
		return nil, true, err
	}
	if !value.isList || len(value.list)%2 != 0 || strings.TrimSpace(line[next:]) != "" {
		return nil, true, fmt.Errorf("malformed fetch response")
	}
	attributes := make(map[string]imapBodyValue, len(value.list)/2)
	for index := 0; index < len(value.list); index += 2 {
		name := value.list[index]
		if name.isList || name.isNil || name.scalar == "" {
			return nil, true, fmt.Errorf("malformed fetch attribute")
		}
		key := strings.ToUpper(name.scalar)
		if _, present := attributes[key]; !present {
			attributes[key] = value.list[index+1]
		}
	}
	return attributes, true, nil
}

func canonicalSyncUID(value string) bool {
	if value == "" || strings.HasPrefix(value, "0") {
		return false
	}
	parsed, err := strconv.ParseUint(value, 10, 32)
	return err == nil && parsed > 0 && strconv.FormatUint(parsed, 10) == value
}

func parseIMAPInternalDate(value string) (time.Time, error) {
	parsed, err := time.Parse("_2-Jan-2006 15:04:05 -0700", value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC().Truncate(time.Second), nil
}

func canonicalProviderDecimal(value string) bool {
	if value == "" || strings.HasPrefix(value, "0") || len(value) > 20 {
		return false
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	return err == nil && parsed > 0 && strconv.FormatUint(parsed, 10) == value
}

func imapFetchValue(line, name string) (imapBodyValue, bool, error) {
	needle := strings.ToUpper(name) + " "
	start := indexASCIIFold(line, needle)
	if start < 0 {
		return imapBodyValue{}, false, nil
	}
	value, _, err := parseIMAPBodyValue(line, start+len(needle))
	return value, err == nil, err
}

// indexASCIIFold is the byte offset in s of upper, an upper-case ASCII marker ("FLAGS ", "[UIDNEXT "), matched with
// ASCII case folding, or -1. strings.Index(strings.ToUpper(s), …) is no substitute on a server's line: ToUpper turns
// each invalid UTF-8 byte into a three-byte U+FFFD, so its offset sliced s out of range (a panic on "\xa0FLAGS ").
func indexASCIIFold(s, upper string) int {
	for i := 0; i+len(upper) <= len(s); i++ {
		matched := true
		for j := 0; j < len(upper); j++ {
			c := s[i+j]
			if 'a' <= c && c <= 'z' {
				c -= 'a' - 'A'
			}
			if c != upper[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

// maxIMAPValueDepth bounds how deep parseIMAPBodyValue nests lists (PRV-1). A BODYSTRUCTURE takes up to about three
// list levels per MIME level (a multipart, a message/rfc822 part and its envelope), plus the FETCH list and a
// disposition's parameters; deeper than maxMIMEDepth MIME levels fails later anyway (collectIMAPBodyLeaves). Without
// the bound a server's line of a few MiB of "(" recursed millions of frames deep, and Go's stack overflow is a fatal
// error no recover catches.
const maxIMAPValueDepth = maxMIMEDepth*3 + 8

// parseIMAPBodyValue reads one IMAP value (an atom, a quoted string, NIL, a literal's text or a parenthesised list)
// at index; a list nested deeper than maxIMAPValueDepth fails with errSyncMIMEResource.
func parseIMAPBodyValue(source string, index int) (imapBodyValue, int, error) {
	return parseIMAPBodyValueAt(source, index, 0)
}

func parseIMAPBodyValueAt(source string, index, depth int) (imapBodyValue, int, error) {
	for index < len(source) && source[index] == ' ' {
		index++
	}
	if index >= len(source) {
		return imapBodyValue{}, index, fmt.Errorf("missing value")
	}
	switch source[index] {
	case '(':
		if depth >= maxIMAPValueDepth {
			return imapBodyValue{}, index, errSyncMIMEResource
		}
		index++
		result := imapBodyValue{isList: true}
		for {
			for index < len(source) && source[index] == ' ' {
				index++
			}
			if index >= len(source) {
				return imapBodyValue{}, index, fmt.Errorf("unterminated list")
			}
			if source[index] == ')' {
				return result, index + 1, nil
			}
			value, next, err := parseIMAPBodyValueAt(source, index, depth+1)
			if err != nil {
				return imapBodyValue{}, index, err
			}
			result.list = append(result.list, value)
			index = next
			if len(result.list) > maxMIMEParts+maxMIMEAttachments {
				return imapBodyValue{}, index, errSyncMIMEResource
			}
		}
	case '"':
		index++
		var value strings.Builder
		for index < len(source) {
			current := source[index]
			index++
			if current == '"' {
				return imapBodyValue{scalar: value.String()}, index, nil
			}
			if current == '\\' {
				if index >= len(source) {
					return imapBodyValue{}, index, fmt.Errorf("unterminated quote escape")
				}
				current = source[index]
				index++
			}
			if current < 0x20 || current == 0x7f {
				return imapBodyValue{}, index, fmt.Errorf("control in quoted value")
			}
			value.WriteByte(current)
			if value.Len() > maxIdentifierBytes {
				return imapBodyValue{}, index, fmt.Errorf("quoted value exceeds bound")
			}
		}
		return imapBodyValue{}, index, fmt.Errorf("unterminated quoted value")
	default:
		start := index
		for index < len(source) && source[index] != ' ' && source[index] != '(' && source[index] != ')' {
			if source[index] < 0x21 || source[index] > 0x7e {
				return imapBodyValue{}, index, fmt.Errorf("invalid atom")
			}
			index++
		}
		if start == index {
			return imapBodyValue{}, index, fmt.Errorf("missing atom")
		}
		value := source[start:index]
		if strings.EqualFold(value, "NIL") {
			return imapBodyValue{isNil: true}, index, nil
		}
		return imapBodyValue{scalar: value}, index, nil
	}
}

func parseIMAPFlags(value imapBodyValue) ([]MessageFlag, error) {
	if !value.isList {
		return nil, fmt.Errorf("flags are not a list")
	}
	seen := make(map[MessageFlag]struct{}, len(value.list))
	for _, item := range value.list {
		if item.isList || item.isNil {
			return nil, fmt.Errorf("invalid flag")
		}
		var flag MessageFlag
		switch strings.ToUpper(item.scalar) {
		case "\\SEEN":
			flag = FlagSeen
		case "\\ANSWERED":
			flag = FlagAnswered
		case "\\FLAGGED":
			flag = FlagFlagged
		case "\\DRAFT":
			flag = FlagDraft
		case "\\DELETED":
			flag = FlagDeleted
		default:
			continue
		}
		seen[flag] = struct{}{}
	}
	result := make([]MessageFlag, 0, len(seen))
	for flag := range seen {
		result = append(result, flag)
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result, nil
}

func parseIMAPLabels(value imapBodyValue) ([]ProviderLabel, error) {
	if !value.isList {
		return nil, fmt.Errorf("labels are not a list")
	}
	seen := make(map[string]struct{}, len(value.list))
	result := make([]ProviderLabel, 0, len(value.list))
	for _, item := range value.list {
		if item.isList || item.isNil || !bounded(item.scalar, maxIdentifierBytes, true) {
			return nil, fmt.Errorf("invalid label")
		}
		if _, duplicate := seen[item.scalar]; duplicate {
			continue
		}
		if len(result) == maxFlagsOrLabels {
			return nil, fmt.Errorf("too many labels")
		}
		seen[item.scalar] = struct{}{}
		result = append(result, ProviderLabel{ID: item.scalar, DisplayName: normalizedHeader(item.scalar)})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result, nil
}

func parseIMAPBodyStructure(value imapBodyValue) ([]syncMIMELeaf, []PartDescriptor, []PartDescriptor, map[string]string, error) {
	if !value.isList {
		return nil, nil, nil, nil, fmt.Errorf("body structure is not a list")
	}
	leaves := make([]syncMIMELeaf, 0)
	if err := collectIMAPBodyLeaves(value, nil, nil, 0, false, &leaves); err != nil {
		return nil, nil, nil, nil, err
	}
	bodies := make([]mimeBodyLeaf, 0, len(leaves))
	indexes := make([]int, 0, len(leaves))
	for index, leaf := range leaves {
		if leaf.display {
			bodies = append(bodies, mimeBodyLeaf{mediaType: leaf.descriptor.MIMEType, alternatives: leaf.alternatives})
			indexes = append(indexes, index)
		}
	}
	for position, superseded := range supersededMIMEBodyLeaves(bodies) {
		leaves[indexes[position]].superseded = superseded
	}
	parts := make([]PartDescriptor, 0)
	descriptors := make([]PartDescriptor, 0, len(leaves))
	transferEncodings := make(map[string]string, len(leaves))
	metadata := 0
	for _, leaf := range leaves {
		descriptors = append(descriptors, leaf.descriptor)
		transferEncodings[leaf.descriptor.Path] = leaf.transferEncoding
		if !isAttachmentDescriptor(leaf.descriptor) {
			continue
		}
		if !reserveMIMEAttachmentMetadata(len(parts), leaf.descriptor, &metadata) {
			return nil, nil, nil, nil, errSyncMIMEResource
		}
		parts = append(parts, leaf.descriptor)
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Path < parts[j].Path })
	sort.Slice(descriptors, func(i, j int) bool { return descriptors[i].Path < descriptors[j].Path })
	return leaves, parts, descriptors, transferEncodings, nil
}

func collectIMAPBodyLeaves(value imapBodyValue, path []int, alternatives []mimeAlternativeStep, depth int, forwarded bool, leaves *[]syncMIMELeaf) error {
	if depth > maxMIMEDepth {
		return errSyncMIMEResource
	}
	if !value.isList || len(value.list) < 2 {
		return fmt.Errorf("invalid body structure depth")
	}
	if value.list[0].isList {
		alternative := false
		for _, item := range value.list {
			if !item.isList {
				alternative = !item.isNil && strings.EqualFold(item.scalar, "alternative")
				break
			}
		}
		child := 0
		for _, item := range value.list {
			if !item.isList {
				break
			}
			childAlternatives := alternatives
			if alternative {
				childAlternatives = append(slices.Clip(alternatives), mimeAlternativeStep{parent: mimePathKey(path), child: child})
			}
			if err := collectIMAPBodyLeaves(item, append(append([]int(nil), path...), child), childAlternatives, depth+1, forwarded, leaves); err != nil {
				return err
			}
			child++
		}
		if child == 0 {
			return fmt.Errorf("empty multipart")
		}
		return nil
	}
	if len(*leaves) == maxMIMEParts {
		return errSyncMIMEResource
	}
	leaf, err := imapBodyLeaf(value, path)
	if err != nil {
		return err
	}
	if inner, ok := bareMessageRFC822Body(value, leaf); ok {
		// An inline forward: its leaves are the message's own, numbered as
		// IMAP numbers an encapsulated message (walkRawMIME).
		innerPath := slices.Clip(path)
		if len(innerPath) == 0 {
			innerPath = []int{0}
		}
		if !inner.list[0].isList {
			innerPath = append(innerPath, 0)
		}
		return collectIMAPBodyLeaves(inner, innerPath, alternatives, depth+1, true, leaves)
	}
	leaf.alternatives = alternatives
	leaf.forwarded = forwarded
	*leaves = append(*leaves, leaf)
	return nil
}

// bareMessageRFC822Body returns the encapsulated body of a message/rfc822
// leaf that isBareMessageRFC822 (RFC 3501: type, subtype, parameters, id,
// description, encoding, size, envelope, body, lines). A structure without
// the body keeps the part an attachment.
func bareMessageRFC822Body(value imapBodyValue, leaf syncMIMELeaf) (imapBodyValue, bool) {
	if !leaf.bareRFC822 || len(value.list) < 10 {
		return imapBodyValue{}, false
	}
	inner := value.list[8]
	if !inner.isList || len(inner.list) < 2 {
		return imapBodyValue{}, false
	}
	return inner, true
}

func imapBodyLeaf(value imapBodyValue, path []int) (syncMIMELeaf, error) {
	if len(value.list) < 7 || value.list[0].isList || value.list[1].isList || value.list[0].isNil || value.list[1].isNil {
		return syncMIMELeaf{}, fmt.Errorf("invalid MIME leaf")
	}
	mediaType := strings.ToLower(value.list[0].scalar) + "/" + strings.ToLower(value.list[1].scalar)
	if !strings.Contains(mediaType, "/") || !bounded(mediaType, 255, true) {
		return syncMIMELeaf{}, fmt.Errorf("invalid MIME type")
	}
	parameters, err := imapBodyParameters(value.list[2])
	if err != nil {
		return syncMIMELeaf{}, err
	}
	contentID := ""
	if !value.list[3].isNil {
		contentID = mimeContentID(value.list[3].scalar)
	}
	transferEncoding := normalizedTransferEncoding(value.list[5].scalar)
	if transferEncoding == "" {
		return syncMIMELeaf{}, fmt.Errorf("missing transfer encoding")
	}
	// Some servers answer NIL for a size they do not know; it is a size of
	// zero, not a broken message.
	var declaredSize uint64
	if !value.list[6].isNil {
		declaredSize, err = strconv.ParseUint(value.list[6].scalar, 10, 64)
		if err != nil {
			return syncMIMELeaf{}, fmt.Errorf("invalid declared size")
		}
	}
	disposition, dispositionParams := imapBodyDisposition(value.list[7:])
	metadata := describeMIMELeaf(
		partPathString(path),
		mediaType,
		parameters,
		disposition,
		dispositionParams,
		contentID,
		declaredSize,
		transferEncoding,
	)
	return syncMIMELeaf{
		descriptor:       metadata.descriptor,
		transferEncoding: metadata.transferEncoding,
		parameters:       metadata.parameters,
		display:          !metadata.isAttachment && (metadata.contentType == "text/plain" || metadata.contentType == "text/html"),
		bareRFC822:       isBareMessageRFC822(mediaType, disposition, mimeLeafFilename(parameters, dispositionParams), contentID),
	}, nil
}

func imapBodyParameters(value imapBodyValue) (map[string]string, error) {
	result := make(map[string]string)
	if value.isNil {
		return result, nil
	}
	if !value.isList || len(value.list)%2 != 0 {
		return nil, fmt.Errorf("invalid body parameters")
	}
	for index := 0; index < len(value.list); index += 2 {
		key, data := value.list[index], value.list[index+1]
		if key.isList || data.isList || key.isNil || data.isNil || key.scalar == "" {
			return nil, fmt.Errorf("invalid body parameter")
		}
		result[strings.ToLower(key.scalar)] = data.scalar
	}
	// A server that answers the parameters as the header wrote them (Dovecot)
	// leaves RFC 2231 continuations and charsets to the client; decode them
	// as the MIME path does (parseMIMEStructuredHeader). Gmail's already
	// decoded values pass through unchanged.
	return decodeMIMEParameters(result), nil
}

func imapBodyDisposition(values []imapBodyValue) (string, map[string]string) {
	for _, value := range values {
		if !value.isList || len(value.list) < 1 || value.list[0].isList || value.list[0].isNil {
			continue
		}
		if !strings.EqualFold(value.list[0].scalar, "attachment") && !strings.EqualFold(value.list[0].scalar, "inline") {
			continue
		}
		if len(value.list) < 2 {
			return value.list[0].scalar, map[string]string{}
		}
		parameters, err := imapBodyParameters(value.list[1])
		if err != nil {
			return "", map[string]string{}
		}
		return value.list[0].scalar, parameters
	}
	return "", map[string]string{}
}

func isAttachmentDescriptor(value PartDescriptor) bool {
	return value.Disposition == DispositionAttachment || value.Disposition == DispositionInline && (value.Filename != "" || value.ContentID != "") || value.MIMEType == "message/rfc822"
}

// fetchedForDisplay reports whether the leaf's text is part of the message's
// body: a displayable leaf that a later multipart/alternative version does not
// replace.
func (leaf syncMIMELeaf) fetchedForDisplay() bool { return leaf.display && !leaf.superseded }
