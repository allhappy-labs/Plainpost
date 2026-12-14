package provider

import "testing"

// The catalog reuses the Node's fixed endpoints; it must not drift from them or change them.
func TestCatalogProfilesMatchTheFixedProfiles(t *testing.T) {
	for kind, provider := range map[ProviderKind]CatalogProvider{ProviderGmail: CatalogGmail, ProviderICloud: CatalogICloud} {
		fixed, ok := productionFixedProfile(kind)
		catalog, found := CatalogProfileFor(provider)
		if !ok || !found || fixed.IMAP != catalog.IMAP || fixed.SMTP != catalog.SMTP {
			t.Errorf("%s: catalog %+v, fixed %+v", provider, catalog, fixed)
		}
	}
	imap, smtp := microsoftEndpoints()
	if catalog, _ := CatalogProfileFor(CatalogMicrosoft); catalog.IMAP != imap || catalog.SMTP != smtp {
		t.Errorf("microsoft: catalog %+v, endpoints %+v %+v", catalog, imap, smtp)
	}
	if _, ok := productionFixedProfile(ProviderKind(CatalogYahoo)); ok {
		t.Error("a catalog-only provider became a fixed session profile")
	}
	for _, provider := range CatalogProviders() {
		if profile, ok := CatalogProfileFor(provider); !ok || profile.Provider != provider || profile.Name == "" {
			t.Errorf("%s: %+v", provider, profile)
		}
	}
	if _, ok := CatalogProfileFor("generic"); ok {
		t.Error("generic is no catalog provider")
	}
}
