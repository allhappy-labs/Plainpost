// Package bodytext turns message bodies into the text Plainpost stores and searches: the list preview import stores
// (Preview), the text a person reads in an HTML body (HTMLText), the display text of a plain-text body (PlainText) and
// the body text search indexes (SearchableBodyText).
//
// It is a hand-written port of Swift's MailPreviewNormalizer and EmailBodyRenderer (Sources/PlainpostCore), pinned
// on both sides by Protocol/body-text-v1. The Swift passes are ICU regular expressions; RE2 has no lookaround,
// backreferences or possessive quantifiers, so those passes are scanners here that keep ICU's semantics: \s is
// Unicode White_Space, \w and \b are Unicode-aware, `.` stops at every line terminator, (?i) folds case fully
// ("meßage" matches "message"), and Swift's String.prefix counts grapheme clusters. Every pass is linear in the
// input except where noted, since it runs for every synced message.
package bodytext
