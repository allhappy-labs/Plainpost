package systemdns

import (
	"net"
	"reflect"
	"testing"
)

func wireName(labels ...string) []byte {
	var out []byte
	for _, label := range labels {
		out = append(out, byte(len(label)))
		out = append(out, label...)
	}
	return append(out, 0)
}

func TestParseMXReadsThePreferenceAndTheExchange(t *testing.T) {
	rdata := append([]byte{0, 10}, wireName("mailserver", "purelymail", "com")...)
	got, err := parseMX(rdata)
	if err != nil {
		t.Fatal(err)
	}
	if want := (&net.MX{Host: "mailserver.purelymail.com.", Pref: 10}); !reflect.DeepEqual(got, want) {
		t.Fatalf("parseMX = %+v, want %+v", got, want)
	}
}

func TestParseSRVReadsPriorityWeightPortAndTarget(t *testing.T) {
	rdata := append([]byte{0, 1, 0, 5, 0x03, 0xe1}, wireName("imap", "example", "com")...)
	got, err := parseSRV(rdata)
	if err != nil {
		t.Fatal(err)
	}
	if want := (&net.SRV{Priority: 1, Weight: 5, Port: 993, Target: "imap.example.com."}); !reflect.DeepEqual(got, want) {
		t.Fatalf("parseSRV = %+v, want %+v", got, want)
	}
}

func TestTheRootTargetIsADot(t *testing.T) {
	got, err := parseSRV([]byte{0, 0, 0, 0, 0, 0, 0})
	if err != nil || got.Target != "." {
		t.Fatalf("parseSRV(root) = %+v, %v; want target \".\"", got, err)
	}
}

func TestMalformedDataIsRefused(t *testing.T) {
	for name, rdata := range map[string][]byte{
		"empty":               {},
		"no name":             {0, 10},
		"label past the end":  {0, 10, 5, 'a', 'b'},
		"no terminator":       {0, 10, 1, 'a'},
		"compression pointer": {0, 10, 0xc0, 0x0c},
	} {
		if _, err := parseMX(rdata); err == nil {
			t.Errorf("%s: parseMX(%v) parsed", name, rdata)
		}
	}
}

func TestAnInvalidRecordIsSkippedBesideValidOnes(t *testing.T) {
	good := append([]byte{0, 20}, wireName("b", "example")...)
	best := append([]byte{0, 5}, wireName("a", "example")...)
	got := records([][]byte{good, {0, 1, 0xc0, 0}, best}, parseMX)
	sortMX(got)
	want := []*net.MX{{Host: "a.example.", Pref: 5}, {Host: "b.example.", Pref: 20}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records = %+v, want %+v", got, want)
	}
}

func TestSRVSortsByPriorityThenHigherWeight(t *testing.T) {
	got := []*net.SRV{{Target: "c.", Priority: 2, Weight: 9}, {Target: "a.", Priority: 1, Weight: 1}, {Target: "b.", Priority: 1, Weight: 7}}
	sortSRV(got)
	if got[0].Target != "b." || got[1].Target != "a." || got[2].Target != "c." {
		t.Fatalf("sortSRV order = %s %s %s", got[0].Target, got[1].Target, got[2].Target)
	}
}
