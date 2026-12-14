package searchquery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorSearchQuery reads Protocol/search-query-v1/fixtures/parse-v1.json, captured from Swift's
// MailSearchQueryParser (deleted in P5-f). Its Swift reader is Tests/PlainpostDBTests/CoreSearchQueryVectorTests.swift
// (this package through the bridge); the neutral JSON here is the one the capture reader built.
func TestVectorSearchQuery(t *testing.T) {
	result := contracttest.Run(t, "search-query-v1", "parse-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Query    string `json:"query"`
			Now      string `json:"now"`
			TimeZone string `json:"timeZone"`
		}
		c.DecodeInput(t, &in)
		now, err := time.Parse(time.RFC3339, in.Now)
		if err != nil {
			t.Fatalf("[%s] now: %v", c.ID, err)
		}
		loc, err := time.LoadLocation(in.TimeZone)
		if err != nil {
			t.Fatalf("[%s] time zone: %v", c.ID, err)
		}
		var actual map[string]any
		parsed, err := Parse(in.Query, now, loc)
		if err != nil {
			var searchErr *Error
			if !errors.As(err, &searchErr) {
				t.Fatalf("[%s] error %v is not a search error", c.ID, err)
			}
			actual = map[string]any{"error": errorJSON(searchErr)}
		} else {
			tokens := make([]any, len(parsed.Tokens))
			for i, token := range parsed.Tokens {
				tokens[i] = map[string]any{"kind": string(token.Kind), "text": token.Text, "range": rangeJSON(token.Range)}
			}
			expression, err := expressionJSON(parsed.Expression)
			if err != nil {
				t.Fatalf("[%s] %v", c.ID, err)
			}
			actual = map[string]any{"expression": expression, "canonicalQuery": parsed.CanonicalQuery, "tokens": tokens}
		}
		compareJSON(t, c, actual)
	})
	if result.Ran != 133 || result.Skipped != 0 {
		t.Fatalf("search-query-v1 ran %d, skipped %d; want 133 and none pending", result.Ran, result.Skipped)
	}
}

func expressionJSON(e Expression) (map[string]any, error) {
	switch e.Kind {
	case KindMatchAll:
		return map[string]any{"matchAll": true}, nil
	case KindTerm:
		return map[string]any{"term": e.Text, "prefix": e.Prefix}, nil
	case KindPhrase:
		return map[string]any{"phrase": e.Text}, nil
	case KindField:
		child, err := expressionJSON(e.Children[0])
		return map[string]any{"field": string(e.Field), "expression": child}, err
	case KindContent:
		return map[string]any{"content": string(e.Content)}, nil
	case KindState:
		return map[string]any{"state": string(e.State)}, nil
	case KindLocation:
		return map[string]any{"location": string(e.Location)}, nil
	case KindDate:
		start, err := wholeSecond(e.Interval.Lower)
		if err != nil {
			return nil, err
		}
		end, err := wholeSecond(e.Interval.Upper)
		return map[string]any{"date": map[string]any{"start": start, "end": end}}, err
	case KindAll, KindAny, KindNot:
		children := make([]any, len(e.Children))
		for i, child := range e.Children {
			value, err := expressionJSON(child)
			if err != nil {
				return nil, err
			}
			children[i] = value
		}
		switch e.Kind {
		case KindAll:
			return map[string]any{"all": children}, nil
		case KindAny:
			return map[string]any{"any": children}, nil
		default:
			return map[string]any{"not": children[0]}, nil
		}
	}
	return nil, fmt.Errorf("unknown expression kind %d", e.Kind)
}

// wholeSecond is a bound as the Swift reader writes it: UTC, whole seconds (bounds come from whole-second nows and
// calendar days), nil as null.
func wholeSecond(t *time.Time) (any, error) {
	if t == nil {
		return nil, nil
	}
	if t.Nanosecond() != 0 {
		return nil, fmt.Errorf("date bound %v has a fraction of a second", *t)
	}
	u := t.UTC()
	return fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02dZ", u.Year(), int(u.Month()), u.Day(), u.Hour(), u.Minute(), u.Second()), nil
}

func rangeJSON(r TextRange) map[string]any {
	return map[string]any{"start": r.Location, "length": r.Length}
}

func errorJSON(e *Error) map[string]any {
	fields := map[string]any{"code": string(e.Code)}
	switch e.Code {
	case CodeInvalidQuery:
		fields["reason"] = e.Reason
		if e.Range != nil {
			fields["range"] = rangeJSON(*e.Range)
		} else {
			fields["range"] = nil
		}
	case CodeUnsupportedField:
		fields["name"] = e.Name
		fields["range"] = rangeJSON(*e.Range)
	case CodeUnsupportedValue:
		fields["field"] = e.Field
		fields["range"] = rangeJSON(*e.Range)
	case CodeRequestTooLarge:
		fields["maximum"] = e.Maximum
	}
	return fields
}

// compareJSON compares actual with the case's expect as JSON values.
func compareJSON(t *testing.T, c contracttest.Case, actual map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(actual)
	if err != nil {
		t.Fatalf("[%s] %v", c.ID, err)
	}
	var got, want any
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(c.Expect, &want); err != nil {
		t.Fatal(err)
	}
	gotText, _ := json.Marshal(got)
	wantText, _ := json.Marshal(want)
	if !bytes.Equal(gotText, wantText) {
		t.Fatalf("[%s] got\n%s\nwant\n%s", c.ID, gotText, wantText)
	}
}
