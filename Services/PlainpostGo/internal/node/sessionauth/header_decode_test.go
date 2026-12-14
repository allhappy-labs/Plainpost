package sessionauth

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

// The header decoder before the one-pass rewrite, kept as the reference
// the rewrite must agree with on every input.
func legacyDecodeSignedRequestHeader(value string) (nodesession.SignedRequestV1, error) {
	if len(value) == 0 || len(value) > 8192 || legacyRejectDuplicateJSON([]byte(value)) != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	var fields map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader([]byte(value)))
	if decoder.Decode(&fields) != nil || decoder.Decode(&struct{}{}) != io.EOF || len(fields) != 12 {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	get := func(name string) (string, error) {
		raw, ok := fields[name]
		if !ok {
			return "", ErrRejected
		}
		var result string
		if json.Unmarshal(raw, &result) != nil {
			return "", ErrRejected
		}
		return result, nil
	}
	accountText, err := get("accountID")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	clientText, err := get("clientID")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	nodeText, err := get("nodeID")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	epochText, err := get("trustEpoch")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	sequenceText, err := get("sequence")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	audience, err := get("audience")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	method, err := get("method")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	path, err := get("path")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	bodyText, err := get("bodySHA256")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	issuedText, err := get("issuedAt")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	signatureText, err := get("signature")
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	kind, err := get("kind")
	if err != nil || kind != "node.signed-request.v1" {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	accountID, err := identity.ParseAccountID(accountText)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	clientID, err := identity.ParseDeviceID(clientText)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	nodeID, err := identity.ParseDeviceID(nodeText)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	epochValue, err := strconv.ParseUint(epochText, 10, 64)
	if err != nil || strconv.FormatUint(epochValue, 10) != epochText {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	epoch, err := identity.NewTrustEpoch(epochValue)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	sequence, err := strconv.ParseUint(sequenceText, 10, 64)
	if err != nil || strconv.FormatUint(sequence, 10) != sequenceText {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	body, err := nodesession.DecodeBase64URLV1(bodyText)
	if err != nil || len(body) != sha256.Size {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	signature, err := nodesession.DecodeBase64URLV1(signatureText)
	if err != nil || len(signature) != 64 {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	issued, err := nodesession.ParseTimestampV1(issuedText)
	if err != nil {
		return nodesession.SignedRequestV1{}, ErrRejected
	}
	var digest [sha256.Size]byte
	copy(digest[:], body)
	return nodesession.NewSignedRequestV1(nodesession.SignedRequestV1{AccountID: accountID, ClientID: clientID, NodeID: nodeID, TrustEpoch: epoch, Audience: audience, Sequence: sequence, Method: method, Path: path, BodySHA256: digest, IssuedAt: issued, Signature: signature})
}

func legacyRejectDuplicateJSON(document []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(document))
	var walk func() error
	walk = func() error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delimiter, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delimiter {
		case '{':
			seen := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || seen[name] {
					return errors.New("duplicate")
				}
				seen[name] = true
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = decoder.Token()
			return err
		case '[':
			for decoder.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = decoder.Token()
			return err
		default:
			return fmt.Errorf("invalid json")
		}
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("trailing")
	}
	return nil
}

func headerDecodeCorpus(t testing.TB) []string {
	t.Helper()
	epoch, _ := identity.NewTrustEpoch(7)
	signed := nodesession.SignedRequestV1{AccountID: identity.AccountID(mustUUIDBytes("10000000-0000-4000-8000-000000000001")), ClientID: identity.DeviceID(mustUUIDBytes("10000000-0000-4000-8000-000000000002")), NodeID: identity.DeviceID(mustUUIDBytes("10000000-0000-4000-8000-000000000003")), TrustEpoch: epoch, Audience: "node.example", Sequence: 42, Method: "POST", Path: "/v1/mail/deltas", BodySHA256: sha256.Sum256([]byte("{}")), IssuedAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), Signature: bytes.Repeat([]byte{7}, 64)}
	valid, err := EncodeSignedRequestHeader(signed)
	if err != nil {
		t.Fatal(err)
	}
	corpus := []string{valid, " " + valid + " \n", valid + "{}", valid + "x", "[" + valid + "]", "", "{}", "null", `"x"`, "{", valid[:len(valid)-1]}
	var members map[string]string
	if err := json.Unmarshal([]byte(valid), &members); err != nil {
		t.Fatal(err)
	}
	encode := func(order []string, values map[string]string, extra string) string {
		var builder strings.Builder
		builder.WriteString("{")
		for index, name := range order {
			if index > 0 {
				builder.WriteString(",")
			}
			value, ok := values[name]
			if !ok {
				value = strconv.Quote("x")
			}
			builder.WriteString(strconv.Quote(name) + ":" + value)
		}
		builder.WriteString(extra + "}")
		return builder.String()
	}
	quoted := map[string]string{}
	names := make([]string, 0, len(members))
	for name, value := range members {
		quoted[name] = strconv.Quote(value)
		names = append(names, name)
	}
	corpus = append(corpus, encode(names, quoted, ""))
	for _, name := range names {
		without := []string{}
		for _, other := range names {
			if other != name {
				without = append(without, other)
			}
		}
		corpus = append(corpus,
			encode(without, quoted, ""),                                     // missing
			encode(names, quoted, ","+strconv.Quote(name)+":"+quoted[name]), // repeated
			encode(without, quoted, `,"other":"x"`),                         // replaced by unknown
			encode(names, quoted, `,"other":"x"`),                           // extra unknown
			encode(names, quoted, `,"other":{"a":1,"a":2}`),                 // nested duplicate
		)
		for _, replacement := range []string{"null", "1", "true", `{}`, `[]`, `""`, `"\u0000"`, `"\ud800"`, `{"a":"b"}`, `["x"]`, strings.ToUpper(quoted[name])} {
			changed := map[string]string{}
			for key, value := range quoted {
				changed[key] = value
			}
			changed[name] = replacement
			corpus = append(corpus, encode(names, changed, ""))
		}
		renamed := strings.Replace(encode(names, quoted, ""), strconv.Quote(name), strconv.Quote(strings.ToUpper(name[:1])+name[1:]), 1)
		corpus = append(corpus, renamed)
	}
	return corpus
}

func sameDecode(t testing.TB, header string) {
	t.Helper()
	got, gotErr := DecodeSignedRequestHeader(header)
	want, wantErr := legacyDecodeSignedRequestHeader(header)
	if (gotErr == nil) != (wantErr == nil) || !reflect.DeepEqual(got, want) {
		t.Fatalf("header %q: decoded %+v, %v; the reference %+v, %v", header, got, gotErr, want, wantErr)
	}
}

func TestDecodeSignedRequestHeaderAgreesWithTheReference(t *testing.T) {
	accepted := 0
	for _, header := range headerDecodeCorpus(t) {
		sameDecode(t, header)
		if _, err := DecodeSignedRequestHeader(header); err == nil {
			accepted++
		}
	}
	if accepted < 3 {
		t.Fatalf("only %d corpus headers decode; the corpus lost its valid cases", accepted)
	}
}

func FuzzDecodeSignedRequestHeaderAgreesWithTheReference(f *testing.F) {
	for _, header := range headerDecodeCorpus(f) {
		f.Add(header)
	}
	f.Fuzz(func(t *testing.T, header string) { sameDecode(t, header) })
}

func BenchmarkDecodeSignedRequestHeader(b *testing.B) {
	header := headerDecodeCorpus(b)[0]
	b.Run("one-pass", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := DecodeSignedRequestHeader(header); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("reference", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := legacyDecodeSignedRequestHeader(header); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func mustUUIDBytes(text string) [16]byte {
	var out [16]byte
	raw, err := hex.DecodeString(strings.ReplaceAll(text, "-", ""))
	if err != nil || len(raw) != 16 {
		panic(text)
	}
	copy(out[:], raw)
	return out
}
