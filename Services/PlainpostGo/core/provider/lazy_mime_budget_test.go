package provider

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// TestLazyMIMEBudgetCountsDecodedBytesAcrossReaders is deliberately smaller
// than the live 100 MiB fixture boundary. It pins the exact +1 accounting
// invariant: independently opened attachment streams share one decoded-byte
// budget and the sixth byte cannot be accepted after five bytes were read.
func TestLazyMIMEBudgetCountsDecodedBytesAcrossReaders(t *testing.T) {
	budget := newLazyMIMEBudget(5)
	first := newDecodedFetchedPartWithBudget(io.NopCloser(strings.NewReader("YWJj")), PartDescriptor{Path: "1", MIMEType: "application/octet-stream", Disposition: DispositionAttachment}, 10, nil, "base64", budget)
	if got, err := io.ReadAll(first); err != nil || string(got) != "abc" {
		t.Fatalf("first reader = %q, %v", got, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := newDecodedFetchedPartWithBudget(io.NopCloser(strings.NewReader("ZGVm")), PartDescriptor{Path: "2", MIMEType: "application/octet-stream", Disposition: DispositionAttachment}, 10, nil, "base64", budget)
	got, err := io.ReadAll(second)
	if !errors.Is(err, ErrResourceLimit) || string(got) != "def" {
		t.Fatalf("second reader = %q, %v; want exact +1 resource-limit", got, err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestAggregateLimitAutoClosesUnderlyingAndReleasesOnce covers the synthetic
// error path the literal reader cannot observe itself. The visible aggregate
// error must close through releaseOnceReader exactly once even if a caller
// defensively closes the returned part afterward.
func TestAggregateLimitAutoClosesUnderlyingAndReleasesOnce(t *testing.T) {
	budget := newLazyMIMEBudget(0)
	underlying := &aggregateCloseCountingReader{Reader: strings.NewReader("YQ==")}
	releases := 0
	owned := newReleaseOnceReader(underlying, func() { releases++ })
	part := newDecodedFetchedPartWithBudget(
		owned,
		PartDescriptor{Path: "1", MIMEType: "application/octet-stream", Disposition: DispositionAttachment},
		10,
		nil,
		"base64",
		budget,
	)
	got, err := io.ReadAll(part)
	if !errors.Is(err, ErrResourceLimit) || string(got) != "a" {
		t.Fatalf("aggregate reader = %q, %v; want exact overflow resource limit", got, err)
	}
	if underlying.closes != 1 || releases != 1 {
		t.Fatalf("overflow close/release = %d/%d, want 1/1", underlying.closes, releases)
	}
	if err := part.Close(); err != nil {
		t.Fatal(err)
	}
	if underlying.closes != 1 || releases != 1 {
		t.Fatalf("caller Close repeated overflow release = %d/%d, want 1/1", underlying.closes, releases)
	}
}

type aggregateCloseCountingReader struct {
	*strings.Reader
	closes int
}

func (reader *aggregateCloseCountingReader) Close() error {
	reader.closes++
	return nil
}
