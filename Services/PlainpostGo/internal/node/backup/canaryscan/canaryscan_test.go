package canaryscan

import (
	"strings"
	"testing"
)

const dump = "COPY s.node_messages (tenant_id, id, subject, search_document) FROM stdin;\n" +
	"t\tm\tCANARY-subject\t'canary-body':1\n" +
	"\\.\n" +
	"COPY s.node_user_records (tenant_id, payload) FROM stdin;\n" +
	"t\t%s\n" +
	"\\.\n"

type recorder struct {
	testing.TB
	failed string
}

func (r *recorder) Helper() {}
func (r *recorder) Fatalf(format string, args ...any) {
	r.failed = format
	panic(r)
}
func (r *recorder) Fatal(args ...any) { r.failed = "fatal"; panic(r) }

func scan(field string, controls ...string) (failed string) {
	r := &recorder{TB: &testing.T{}}
	defer func() {
		if recovered := recover(); recovered != nil && recovered != r {
			panic(recovered)
		}
		failed = r.failed
	}()
	RequireNoPlaintext(r, []byte(strings.Replace(dump, "%s", field, 1)), controls...)
	return ""
}

func TestBytea(t *testing.T) {
	// convert_to('{"x":"CANARY-leak"}','UTF8') as COPY writes it.
	if failed := scan(`\\x7b2278223a2243414e4152592d6c65616b227d`, "CANARY-subject"); !strings.Contains(failed, "plaintext") {
		t.Fatalf("a bytea leak passed the scan (%q)", failed)
	}
	if failed := scan(`\\x0102ff`, "CANARY-subject"); failed != "" {
		t.Fatalf("a clean dump failed the scan: %q", failed)
	}
	if failed := scan(`\\x0102ff`, "CANARY-missing"); !strings.Contains(failed, "vacuous") {
		t.Fatalf("a missing control passed the scan (%q)", failed)
	}
}
