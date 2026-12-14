package searchrank

import (
	"path"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
)

// The Sync Node's index keeps a message's text in four weight classes (PostgreSQL's tsvector weights), as the device's
// FTS5 index keeps it in weighted columns. A class is the device's columns that share a weight:
//   - A, the subject (the device's weight 10);
//   - B, the sender: sender, From, Sender and Reply-To (8);
//   - C, the recipients and attachment names: recipients, To, Cc, Bcc (4) and filenames (6);
//   - D, the body and attachment metadata (1).
const (
	ClassSubject    = 'A'
	ClassSender     = 'B'
	ClassRecipients = 'C'
	ClassBody       = 'D'
)

// ClassWeights are the classes' weights in PostgreSQL's order {D, C, B, A}: the device's column weights over ten, the
// recipients' class at the mean of recipients and filenames.
var ClassWeights = [4]float64{0.1, 0.5, 0.8, 1.0}

// FieldClasses are the classes a fielded term searches: from: the sender's, to:, cc: and bcc: the recipients', their
// union for participants:, subject: the subject's and filename: the recipients' (where the names are). "" is a field
// the Node doesn't index (mailbox:); "ABCD" is an unfielded term.
func FieldClasses(field searchquery.TextField) string {
	switch field {
	case "":
		return "ABCD"
	case searchquery.FieldFrom:
		return "B"
	case searchquery.FieldTo, searchquery.FieldCc, searchquery.FieldBcc, searchquery.FieldFilename:
		return "C"
	case searchquery.FieldParticipants:
		return "BC"
	case searchquery.FieldSubject:
		return "A"
	}
	return ""
}

// Fold is text as both indexes compare it: a letter whose base is an ASCII letter loses its diacritics (café is cafe,
// Straße and æ stay), as the device's unicode61 tokenizer folds them (remove_diacritics 2). Other scripts keep their
// marks: й and ї are letters of their own. Applied to the Node's documents and to every query word before PostgreSQL sees them.
func Fold(text string) string {
	if isASCII(text) {
		return text
	}
	decomposed := norm.NFD.String(text)
	var out strings.Builder
	out.Grow(len(decomposed))
	var base rune
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) && base < 0x80 && unicode.IsLetter(base) {
			continue
		}
		if !unicode.Is(unicode.Mn, r) {
			base = r
		}
		out.WriteRune(r)
	}
	return norm.NFC.String(out.String())
}

func isASCII(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= 0x80 {
			return false
		}
	}
	return true
}

// DocumentExtensions and DocumentMIMETypes are what has:document means (MailSearchDocumentClassifier): a document's
// file extension, or its MIME type when that names one.
var (
	ambiguousMIMETypes = []string{"application/octet-stream", "binary/octet-stream"}
	DocumentExtensions = []string{"csv", "doc", "docx", "key", "md", "numbers", "odp", "ods", "odt",
		"pages", "pdf", "ppt", "pptx", "rtf", "tsv", "txt", "xls", "xlsx"}
	DocumentMIMETypes = []string{
		"application/msword", "application/pdf", "application/rtf", "application/vnd.apple.keynote",
		"application/vnd.apple.numbers", "application/vnd.apple.pages", "application/vnd.ms-excel",
		"application/vnd.ms-powerpoint", "application/vnd.oasis.opendocument.presentation",
		"application/vnd.oasis.opendocument.spreadsheet", "application/vnd.oasis.opendocument.text",
		"application/vnd.openxmlformats-officedocument.presentationml.presentation",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"text/csv", "text/markdown", "text/plain", "text/rtf", "text/tab-separated-values",
	}
)

// IsDocument is MailSearchDocumentClassifier.isDocument: a MIME type that isn't empty or ambiguous decides; else the
// filename's extension.
func IsDocument(filename string, mimeType *string) bool {
	if mimeType != nil {
		if canonical := CanonicalMIMEType(*mimeType); canonical != "\x00" && !slices.Contains(ambiguousMIMETypes, canonical) {
			return slices.Contains(DocumentMIMETypes, canonical)
		}
	}
	extension := strings.ToLower(strings.TrimPrefix(path.Ext(filename), "."))
	return slices.Contains(DocumentExtensions, extension)
}

// CanonicalMIMEType is MailSearchDocumentClassifier.canonicalMIMEType: the type before any parameter, trimmed and
// lowercased; "\x00" (Swift's nil) when nothing is left.
func CanonicalMIMEType(mimeType string) string {
	trimmed := strings.TrimFunc(mimeType, unicode.IsSpace)
	if trimmed == "" {
		return "\x00"
	}
	// Swift's `split(separator: ";", maxSplits: 1).first` drops an empty first piece.
	first, rest, found := strings.Cut(trimmed, ";")
	if found && first == "" {
		first = rest
	}
	canonical := cases.Lower(language.Und).String(strings.TrimFunc(first, unicode.IsSpace))
	if canonical == "" {
		return "\x00"
	}
	return canonical
}
