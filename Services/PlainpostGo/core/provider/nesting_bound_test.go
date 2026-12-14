package provider

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

// hostileNesting is a FETCH value nested depth lists deep, spread over empty literals ({0}) the way a hostile server
// splices one logical response out of many short physical lines (PRV-1).
func hostileNesting(depth int) string {
	const perLine = 25_000
	var b strings.Builder
	for depth > 0 {
		n := min(depth, perLine)
		b.WriteString(strings.Repeat("(", n))
		b.WriteString("{0}\r\n")
		depth -= n
	}
	return b.String()
}

// TestIMAPValueDepthIsBounded: a list nested past maxIMAPValueDepth fails with the MIME resource error, a list at the
// bound still parses. Before PRV-1 the parser recursed once per "(" with no bound, so a server's few MiB of "(" was a
// fatal stack overflow no recover catches.
func TestIMAPValueDepthIsBounded(t *testing.T) {
	atBound := strings.Repeat("(", maxIMAPValueDepth) + "A" + strings.Repeat(")", maxIMAPValueDepth)
	if _, _, err := parseIMAPBodyValue(atBound, 0); err != nil {
		t.Fatalf("a list %d deep: %v, want it parsed", maxIMAPValueDepth, err)
	}
	past := "(" + atBound + ")"
	if _, _, err := parseIMAPBodyValue(past, 0); !errors.Is(err, errSyncMIMEResource) {
		t.Fatalf("a list %d deep: %v, want errSyncMIMEResource", maxIMAPValueDepth+1, err)
	}
	// The bound leaves room for the deepest MIME tree collectIMAPBodyLeaves accepts.
	if maxIMAPValueDepth < maxMIMEDepth*3 {
		t.Fatalf("maxIMAPValueDepth %d is below three list levels per MIME level (%d)", maxIMAPValueDepth, maxMIMEDepth*3)
	}
}

// TestHostileIMAPNestingFailsAsResourceLimit drives ~100k nested lists through both of the wire client's entry points
// the sync parses (Command: the metadata FETCH; FetchResponses: the flags FETCH) and checks each fails with the MIME
// resource error instead of recursing 100k frames deep (PRV-1).
func TestHostileIMAPNestingFailsAsResourceLimit(t *testing.T) {
	const depth = 100_000
	answer := func(attribute string) func(*bufio.Reader, net.Conn) {
		return func(reader *bufio.Reader, conn net.Conn) {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag := strings.Fields(line)[0]
			_, _ = io.WriteString(conn, "* 1 FETCH (UID 1 "+attribute+" "+hostileNesting(depth)+")\r\n"+tag+" OK fetched\r\n")
			_, _ = io.Copy(io.Discard, reader)
		}
	}

	t.Run("Command", func(t *testing.T) {
		client, closeClient := authenticatedFixtureIMAP(t, answer("BODYSTRUCTURE"))
		defer closeClient()
		lines, err := client.Command(context.Background(), syncMetadataCommand("1", false))
		if err != nil {
			t.Fatalf("Command: %v", err)
		}
		if _, err := parseSyncEnvelope(lines, ProviderGeneric, "1"); !errors.Is(err, errSyncMIMEResource) {
			t.Fatalf("parseSyncEnvelope: %v, want errSyncMIMEResource", err)
		}
		for _, line := range lines {
			if _, isFetch, err := parseIMAPFetchResponse(line); isFetch && !errors.Is(err, errSyncMIMEResource) {
				t.Fatalf("parseIMAPFetchResponse: %v, want errSyncMIMEResource", err)
			}
		}
	})

	t.Run("FetchResponses", func(t *testing.T) {
		client, closeClient := authenticatedFixtureIMAP(t, answer("FLAGS"))
		defer closeClient()
		responses, err := client.FetchResponses(context.Background(), "UID FETCH 1 (UID FLAGS)", syncFlagsLiteralBytes, syncFlagsTotalBytes)
		if err != nil {
			t.Fatalf("FetchResponses: %v", err)
		}
		if len(responses) == 0 {
			t.Fatal("FetchResponses: no response")
		}
		for _, response := range responses {
			if _, _, err := parseIMAPFetchResponse(response.Line); !errors.Is(err, errSyncMIMEResource) {
				t.Fatalf("parseIMAPFetchResponse: %v, want errSyncMIMEResource", err)
			}
			if _, err := parseCurrentIMAPFlags([]string{response.Line}); !errors.Is(err, errSyncMIMEResource) {
				t.Fatalf("parseCurrentIMAPFlags: %v, want errSyncMIMEResource", err)
			}
		}
	})
}
