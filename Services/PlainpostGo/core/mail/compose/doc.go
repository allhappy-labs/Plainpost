// Package compose builds the outgoing message Plainpost sends, saves to the Sync Node and holds: Render is Swift's
// DraftRenderer.render, MarkdownHTML / MarkdownPlainText / Canonicalize are MarkdownEmailRenderer, and the mailbox
// forms (HeaderMailbox, DisplayForm, AddressListLines, Parts, CleanedName) are MailboxHeaderFormat
// (Sources/PlainpostCore). Spec A phase 4, decision 13.
//
// It is a byte-exact port, pinned on both sides by Protocol/draft-render-v1: the same draft and Date give the same
// RFC 5322 bytes. Nothing in it is random: boundaries and the Message-ID derive from the draft ID, and the Date is
// an input (DateHeader formats a time; StableSaveDateHeader is the Node save_draft's fixed value).
//
// Every line of the message ends in CRLF and the whole message is 7-bit (encoding.go): text parts are 7bit or
// quoted-printable, attachments wrapped base64, and a non-ASCII attachment name RFC 2231 filename* plus RFC 2047 name=.
//
// Swift's String works on extended grapheme clusters and Foundation's character sets, and the Markdown passes are
// ICU regular expressions; those are spelled out here: Character operations go through uniseg's clusters, \s is
// Unicode White_Space, \d is Nd, and the lookbehind in the emphasis pass is a scanner.
package compose
