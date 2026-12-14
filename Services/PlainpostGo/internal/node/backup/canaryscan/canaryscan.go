// Package canaryscan is the §15 backup check tests run over a dump's plain
// SQL (pg_restore --file=-; a custom-format archive compresses table data, so
// its raw bytes prove nothing). It is a test helper: it imports nothing of
// the Node.
package canaryscan

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

// Marker is the prefix every content canary starts with (matched
// case-insensitively).
const Marker = "canary-"

// Text is sql as the scan reads it: lower-cased, with every COPY field that
// is a bytea value (\\x<hex>) hex-decoded, and the node_messages
// search_document field blanked (it keeps body terms readable by design,
// §7.1). excluded counts the node_messages rows.
func Text(t testing.TB, sql []byte) (text string, excluded int) {
	t.Helper()
	var kept strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(sql))
	scanner.Buffer(make([]byte, 0, 1<<20), 128<<20)
	inCopy, searchColumn := false, -1
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case !inCopy && strings.HasPrefix(line, "COPY ") && strings.HasSuffix(line, "FROM stdin;"):
			inCopy, searchColumn = true, -1
			if strings.Contains(line, ".node_messages (") || strings.HasPrefix(line, "COPY node_messages (") {
				columns := strings.Split(line[strings.Index(line, "(")+1:strings.Index(line, ")")], ", ")
				for index, column := range columns {
					if strings.Trim(column, `"`) == "search_document" {
						searchColumn = index
					}
				}
				if searchColumn < 0 {
					t.Fatalf("node_messages COPY has no search_document column: %s", line)
				}
			}
		case inCopy && line == `\.`:
			inCopy, searchColumn = false, -1
		case inCopy:
			fields := strings.Split(line, "\t")
			if searchColumn >= 0 {
				if len(fields) <= searchColumn {
					t.Fatalf("node_messages COPY row has %d fields, want more than %d", len(fields), searchColumn)
				}
				fields[searchColumn] = ""
				excluded++
			}
			for index, field := range fields {
				// COPY text format escapes the bytea output's backslash.
				if encoded, ok := strings.CutPrefix(field, `\\x`); ok {
					decoded, err := hex.DecodeString(encoded)
					if err != nil {
						t.Fatalf("COPY bytea field does not decode: %.40q", field)
					}
					fields[index] = string(decoded)
				}
			}
			line = strings.Join(fields, "\t")
		}
		kept.WriteString(strings.ToLower(line))
		kept.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return kept.String(), excluded
}

// RequireNoPlaintext fails t unless sql holds no canary outside
// node_messages.search_document, and holds every control (a readable
// header's canary), so the scan is not vacuous.
func RequireNoPlaintext(t testing.TB, sql []byte, controls ...string) {
	t.Helper()
	text, excluded := Text(t, sql)
	if excluded == 0 {
		t.Fatal("the dump has no node_messages rows; the canary scan would be vacuous")
	}
	controlCount := 0
	for _, control := range controls {
		count := strings.Count(text, strings.ToLower(control))
		if count == 0 {
			t.Fatalf("the dump does not hold the readable control %q; the canary scan is vacuous", control)
		}
		controlCount += count
	}
	if found := strings.Count(text, Marker); found != controlCount {
		var leaks []string
		for _, line := range strings.Split(text, "\n") {
			rest := line
			for _, control := range controls {
				rest = strings.ReplaceAll(rest, strings.ToLower(control), "")
			}
			if index := strings.Index(rest, Marker); index >= 0 {
				leaks = append(leaks, rest[max(0, index-60):min(len(rest), index+60)])
			}
		}
		t.Fatalf("the dump holds plaintext content (%d canaries, %d of them readable controls): %q", found, controlCount, leaks)
	}
}
