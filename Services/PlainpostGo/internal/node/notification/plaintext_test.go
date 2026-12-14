package notification

import "testing"

// A line break in the message reads as a space in the preview, never as
// two words run together.
func TestPlainTextKeepsLineBreaksAsSpaces(t *testing.T) {
	if got := PlainText("hello\r\n\r\nBest regards,\nOleh"); got != "hello Best regards, Oleh" {
		t.Fatalf("PlainText = %q", got)
	}
	if got := PlainText("<p>hello</p><p>there</p>\tend"); got != "hello there end" {
		t.Fatalf("PlainText html = %q", got)
	}
}

// Invisible format characters (a left-to-right mark, a soft hyphen) never
// reach the preview, which the envelope would refuse.
func TestPlainTextDropsFormatCharacters(t *testing.T) {
	if got := PlainText("hel­lo‎ world⁠"); got != "hello world" {
		t.Fatalf("PlainText = %q", got)
	}
}
