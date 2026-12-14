// Package reminderdate turns what's typed in Remind Me's field into a time: English only, local and deterministic.
// It is the core's port of Swift's ReminderDateParser (Sources/PlainpostCore/ReminderDateParser.swift), pinned by
// Protocol/reminder-date-v1 (TestVectorReminderDate).
//
// Every word must be understood: no partial parse, and anything open to two readings ("at 3", "3/4/5", "9:30" on a
// 12-hour clock) is unparseable, so the picker says "Pick a date" instead of guessing. A result is at least a minute
// ahead and at most two years.
//
// Days are always Gregorian and weeks start on Monday, whatever the locale's first weekday. The host passes the two
// locale facts the grammar reads, as Foundation reports them: MonthFirst (the locale's region is US: "3/4" is March
// 4) and TwentyFourHourClock (the hour cycle is 0–23 or 1–24, including the user's 24-hour setting: "9:30" says
// when). Inputs are explicit: the package never reads the wall clock, the zone or the locale.
package reminderdate

import (
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rivo/uniseg"

	"github.com/allhappy-labs/plainpost/services/core/policy/internal/gregorian"
)

// DefaultHour is the time of a day named without one.
const DefaultHour = 8

const (
	minimumAhead = time.Minute
	maximumAhead = 24 // months
	// "tonight 3pm" contradicts itself; from this hour on it doesn't.
	tonightEarliestHour = 17
	// Past these an offset can't be in bounds; stops absurd counts reaching the calendar.
	maximumDaysAhead   = 800
	maximumMonthsAhead = 25
	monday             = 2
	saturday           = 7
)

// Options are the zone and the locale facts the text is read with.
type Options struct {
	Location            *time.Location
	MonthFirst          bool
	TwentyFourHourClock bool
}

// Kind is a parse's outcome.
type Kind string

const (
	Empty       Kind = "empty"
	Date        Kind = "date"
	Unparseable Kind = "unparseable"
)

// Result is a parse: a date, nothing typed, or text that isn't understood.
type Result struct {
	Kind Kind
	Date time.Time // KindDate only
}

// Parse reads text at now.
func Parse(text string, now time.Time, options Options) Result {
	loc := options.Location
	if loc == nil {
		loc = time.UTC
	}
	chunks := split(lowercased(text))
	if len(chunks) == 0 {
		return Result{Kind: Empty}
	}
	tokens, ok := tokenize(chunks, options.TwentyFourHourClock)
	if !ok {
		return Result{Kind: Unparseable}
	}
	g := grammar{tokens: tokens}
	phrase, ok := g.phrase()
	if !ok {
		return Result{Kind: Unparseable}
	}
	r := resolver{now: now, loc: loc, monthFirst: options.MonthFirst}
	date, ok := r.resolve(phrase)
	if !ok || date.Sub(now) < minimumAhead || date.After(gregorian.AddMonths(now, maximumAhead, loc)) {
		return Result{Kind: Unparseable}
	}
	return Result{Kind: Date, Date: date}
}

// lowercased is Swift's String.lowercased(): the full lowercase mapping, whose one unconditional multi-scalar case
// is İ (U+0130) to i̇. strings.ToLower would make it a plain i, and "İn 3 days" would parse.
func lowercased(text string) string {
	return strings.ToLower(strings.ReplaceAll(text, "İ", "i̇"))
}

// split breaks text into chunks on whitespace and commas, by grapheme cluster as Swift's split over Characters does:
// a cluster is whitespace when its first scalar is.
func split(text string) [][]string {
	var chunks [][]string
	var chunk []string
	state := -1
	for rest := text; rest != ""; {
		var cluster string
		cluster, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		if cluster == "," || firstIsWhitespace(cluster) {
			if len(chunk) > 0 {
				chunks = append(chunks, chunk)
				chunk = nil
			}
			continue
		}
		chunk = append(chunk, cluster)
	}
	if len(chunk) > 0 {
		chunks = append(chunks, chunk)
	}
	return chunks
}

func firstIsWhitespace(cluster string) bool {
	for _, r := range cluster {
		return unicode.Is(unicode.White_Space, r)
	}
	return false
}

// MARK: tokens

type tokenKind int

const (
	tokenWord tokenKind = iota
	tokenNumber
	tokenClock
	tokenFraction
)

type token struct {
	kind   tokenKind
	word   string
	number int64
	// clock: unambiguous is false for "3:30" on a 12-hour clock, which could be morning or afternoon.
	hour, minute  int64
	unambiguous   bool
	first, second int64 // fraction
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func tokenize(chunks [][]string, twentyFourHourClock bool) ([]token, bool) {
	var tokens []token
	for _, clusters := range chunks {
		var b strings.Builder
		for _, cluster := range clusters {
			// One ASCII scalar: a letter, a digit, ':' or '/'.
			if len(cluster) != 1 {
				return nil, false
			}
			c := cluster[0]
			if !isLetter(c) && !(c >= '0' && c <= '9') && c != ':' && c != '/' {
				return nil, false
			}
			b.WriteByte(c)
		}
		rest := b.String()
		for rest != "" {
			end := 0
			if isLetter(rest[0]) {
				for end < len(rest) && isLetter(rest[end]) {
					end++
				}
				tokens = append(tokens, token{kind: tokenWord, word: rest[:end]})
			} else {
				for end < len(rest) && !isLetter(rest[end]) {
					end++
				}
				t, ok := numeric(rest[:end], twentyFourHourClock)
				if !ok {
					return nil, false
				}
				tokens = append(tokens, t)
			}
			rest = rest[end:]
		}
	}
	return tokens, true
}

// parseInt is Swift's Int(_:) over the characters a chunk may hold: ASCII digits, within Int64.
func parseInt(text string) (int64, bool) {
	value, err := strconv.ParseInt(text, 10, 64)
	return value, err == nil && text != "" && text[0] != '+' && text[0] != '-'
}

func numeric(run string, twentyFourHourClock bool) (token, bool) {
	if strings.Contains(run, ":") {
		parts := strings.Split(run, ":")
		if len(parts) != 2 || len(parts[0]) < 1 || len(parts[0]) > 2 || len(parts[1]) != 2 {
			return token{}, false
		}
		hour, ok1 := parseInt(parts[0])
		minute, ok2 := parseInt(parts[1])
		if !ok1 || !ok2 {
			return token{}, false
		}
		unambiguous := twentyFourHourClock || strings.HasPrefix(parts[0], "0") || hour >= 13
		return token{kind: tokenClock, hour: hour, minute: minute, unambiguous: unambiguous}, true
	}
	if strings.Contains(run, "/") {
		parts := strings.Split(run, "/")
		if len(parts) != 2 {
			return token{}, false
		}
		first, ok1 := parseInt(parts[0])
		second, ok2 := parseInt(parts[1])
		if !ok1 || !ok2 {
			return token{}, false
		}
		return token{kind: tokenFraction, first: first, second: second}, true
	}
	number, ok := parseInt(run)
	return token{kind: tokenNumber, number: number}, ok
}
