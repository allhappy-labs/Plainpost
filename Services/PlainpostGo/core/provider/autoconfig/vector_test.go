package autoconfig

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

type xmlParseInput struct {
	XML    string `json:"xml"`
	Domain string `json:"domain"`
}

type xmlPair struct {
	Settings     Settings `json:"settings"`
	ProviderName string   `json:"providerName"`
}

func TestVectorAutoconfigXMLParse(t *testing.T) {
	result := contracttest.Run(t, "autoconfig-v1", "xml-parse.json", func(t *testing.T, c contracttest.Case) {
		var input xmlParseInput
		var expect struct {
			Pairs []xmlPair `json:"pairs"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		got := []xmlPair{}
		for _, found := range ParseConfig([]byte(input.XML), input.Domain) {
			got = append(got, xmlPair{found.Settings, found.ProviderName})
		}
		if expect.Pairs == nil {
			expect.Pairs = []xmlPair{}
		}
		if !reflect.DeepEqual(got, expect.Pairs) {
			t.Fatalf("pairs\n got %+v\nwant %+v", got, expect.Pairs)
		}
	})
	if result.Ran != 18 {
		t.Fatalf("ran %d cases", result.Ran)
	}
}

type detectionExpect struct {
	Found        bool      `json:"found"`
	Profile      Profile   `json:"profile"`
	DNSQueries   *[]string `json:"dnsQueries"`
	HTTPRequests *[]string `json:"httpRequests"`
}

func TestVectorAutoconfigDetection(t *testing.T) {
	if DefaultOverallBudget != 8*time.Second || DefaultStageBudget != 3*time.Second {
		t.Fatalf("budgets %v/%v, want the apps' 8 s/3 s", DefaultOverallBudget, DefaultStageBudget)
	}
	result := contracttest.Run(t, "autoconfig-v1", "detection.json", func(t *testing.T, c contracttest.Case) {
		t.Parallel()
		var expect detectionExpect
		var input ScriptedCase
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		got, err := DetectScripted(context.Background(), input)
		if err != nil {
			t.Fatalf("error %v", err)
		}
		if got.Found != expect.Found || !reflect.DeepEqual(got.Profile, expect.Profile) {
			t.Fatalf("got found=%v %+v\nwant found=%v %+v", got.Found, got.Profile, expect.Found, expect.Profile)
		}
		check := func(what string, got []string, want *[]string) {
			if want != nil && !reflect.DeepEqual(got, append([]string{}, *want...)) {
				t.Errorf("%s\n got %v\nwant %v", what, got, *want)
			}
		}
		check("dns queries", got.DNSQueries, expect.DNSQueries)
		check("http requests", got.HTTPRequests, expect.HTTPRequests)
	})
	if result.Ran != 59 {
		t.Fatalf("ran %d cases", result.Ran)
	}
}

// TestVectorAutoconfigConsumerDomains pins the catalog's Google and Microsoft
// consumer domains to consumer-domains.json, which the apps' provider picker
// (MailProviderCatalog.consumerRoute) reads too: one list on both sides.
func TestVectorAutoconfigConsumerDomains(t *testing.T) {
	result := contracttest.Run(t, "autoconfig-v1", "consumer-domains.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Provider string `json:"provider"`
		}
		var expect struct {
			Domains []string `json:"domains"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		var lists map[string]bool
		switch input.Provider {
		case "google":
			lists = googleDomains
		case "microsoft":
			lists = microsoftDomains
		case "none":
			for _, domain := range expect.Domains {
				if googleDomains[domain] || microsoftDomains[domain] {
					t.Fatalf("%s is a consumer domain", domain)
				}
			}
			return
		default:
			t.Fatalf("provider %q", input.Provider)
		}
		want := map[string]bool{}
		for _, domain := range expect.Domains {
			want[domain] = true
		}
		if !reflect.DeepEqual(lists, want) {
			t.Fatalf("%s domains\n got %v\nwant %v", input.Provider, lists, want)
		}
	})
	if result.Ran != 3 {
		t.Fatalf("ran %d cases", result.Ran)
	}
}
