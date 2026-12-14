package main

import (
	"context"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/eraseauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestNodeFeaturesAreACanonicalCapabilityList(t *testing.T) {
	for _, mode := range []tenant.Mode{tenant.Single, tenant.Multi} {
		if _, err := clientapi.EncodeNodeCapabilitiesV1(clientapi.NodeCapabilities{Features: nodeFeatures(mode)}); err != nil {
			t.Fatalf("nodeFeatures(%v) is not sorted, unique and well-formed: %v", mode, err)
		}
	}
}

// A Node that orders its account's trust lists the trust routes' feature
// beside its own; the list must still encode (the feature grammar is `name.vN`).
func TestNodeFeaturesWithTrustCapabilityAreACanonicalCapabilityList(t *testing.T) {
	for _, mode := range []tenant.Mode{tenant.Single, tenant.Multi} {
		features := append(nodeFeatures(mode), accounttrust.TrustCapability)
		slices.Sort(features)
		if _, err := clientapi.EncodeNodeCapabilitiesV1(clientapi.NodeCapabilities{Features: features}); err != nil {
			t.Fatalf("the trust capability breaks the %v capability list: %v", mode, err)
		}
	}
}

// Send Later and follow-up reminders are advertised (they were held back until the clients'
// acceptance test passed, sl-swC Task 14). An app shows them only for a Node that lists them
// (platform D5).
func TestNodeFeaturesAdvertiseSendLaterAndFollowUps(t *testing.T) {
	want := []string{"bulk_mail_intents.v1", "conversation_objects.v1", "data_export.v1", "device_activity.v1", "draft_uploads.v1", "erase_authorization.v1", "follow_up.v1", "gmail_app_password.v1", "mail_deltas_calendar.v1", "mail_deltas_wait.v1", "mail_mailbox_pages.v1", "mail_unread_conversations.v1", "mail_unread_counts.v1", "mail_view_pages.v1", "microsoft_oauth.v1", "provider_search.v1", "rules.v1", "scheduled_send.v1", "scheduler.v1", "search_settings.v1", "snooze.v1", "templates.v1", "user_records.v1", "user_records_cas.v1"}
	got := nodeFeatures(tenant.Single)
	if len(got) != len(want) {
		t.Fatalf("nodeFeatures(tenant.Single) = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("nodeFeatures(tenant.Single) = %v, want %v", got, want)
		}
	}
}

// provider_search.v1: POST /v1/search answers search v2 (provider text search
// merged with the index, and bodySearched) on every Node.
func TestNodeFeaturesListProviderSearch(t *testing.T) {
	for _, mode := range []tenant.Mode{tenant.Single, tenant.Multi} {
		features := nodeFeatures(mode)
		if !slices.Contains(features, clientapi.ProviderSearchCapability) || !slices.Contains(features, clientapi.SearchSettingsCapability) {
			t.Fatalf("nodeFeatures(%v) = %v; want provider_search.v1 beside search_settings.v1", mode, features)
		}
	}
}

func TestNodeFeaturesAdvertiseRulesOnceTheNodeRunsThem(t *testing.T) {
	if !slices.Contains(nodeFeatures(tenant.Single), "rules.v1") {
		t.Fatal(`nodeFeatures(tenant.Single) must list "rules.v1" now that the rules hook, worker and status run`)
	}
}

type capabilitiesControlStub struct {
	clientapi.HTTPService
	features []string
}

func (stub capabilitiesControlStub) Capabilities(context.Context, sessionauth.Principal) (clientapi.NodeCapabilities, error) {
	return clientapi.NodeCapabilities{Features: stub.features}, nil
}

func TestNodeClientAPIForwardsCapabilities(t *testing.T) {
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	api.Configure(nodeClientAPIDependencies{Reads: capabilitiesControlStub{}, Controls: capabilitiesControlStub{features: []string{"user_records.v1"}}})
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	got, err := api.Capabilities(context.Background(), sessionauth.Principal{AccountID: account})
	if err != nil || len(got.Features) != 1 || got.Features[0] != "user_records.v1" {
		t.Fatalf("forwarded = %#v, %v", got, err)
	}
}

// Templates sync through the Node's user records (kind template.v1), and the apps sync and
// show them only for a Node that lists templates.v1 (platform D5, templates plan §1). It
// was never listed, so template sync never ran and Settings said "Needs a Sync Node update".
func TestNodeFeaturesAdvertiseTemplates(t *testing.T) {
	for _, feature := range nodeFeatures(tenant.Single) {
		if feature == "templates.v1" {
			return
		}
	}
	t.Fatalf("nodeFeatures(tenant.Single) = %v, want templates.v1 listed", nodeFeatures(tenant.Single))
}

// Clients long-poll POST /v1/mail/deltas only on a Node that lists this string.
func TestNodeFeaturesAdvertiseMailDeltasWait(t *testing.T) {
	if !slices.Contains(nodeFeatures(tenant.Single), clientapi.MailDeltasWaitCapability) {
		t.Fatalf("nodeFeatures(tenant.Single) = %v, want %q", nodeFeatures(tenant.Single), clientapi.MailDeltasWaitCapability)
	}
}

// gmail_app_password.v1: POST /v1/mail/providers/gmail/password-import is
// served on every Node, so the app may offer a Gmail app password on a
// self-hosted Node and on a hosted one (where it is the only way in).
func TestNodeFeaturesListMicrosoftOAuth(t *testing.T) {
	for _, mode := range []tenant.Mode{tenant.Single, tenant.Multi} {
		if !slices.Contains(nodeFeatures(mode), clientapi.MicrosoftOAuthCapability) || clientapi.MicrosoftOAuthCapability != "microsoft_oauth.v1" {
			t.Fatalf("nodeFeatures(%v) = %v, want microsoft_oauth.v1", mode, nodeFeatures(mode))
		}
	}
}

func TestNodeFeaturesListGmailAppPassword(t *testing.T) {
	if !slices.Contains(nodeFeatures(tenant.Single), clientapi.GmailAppPasswordCapability) || clientapi.GmailAppPasswordCapability != "gmail_app_password.v1" {
		t.Fatalf("nodeFeatures(tenant.Single) = %v, want %q listed", nodeFeatures(tenant.Single), "gmail_app_password.v1")
	}
}

// hosted.v1: a multi-mode Node reports its tenant's hosted state in
// GET /v1/status and refuses scheduling while paused; a self-hosted one
// never lists it.
func TestNodeFeaturesHostedOnlyInMulti(t *testing.T) {
	if slices.Contains(nodeFeatures(tenant.Single), clientapi.HostedCapability) {
		t.Fatalf("nodeFeatures(Single) = %v lists %q", nodeFeatures(tenant.Single), clientapi.HostedCapability)
	}
	multi := nodeFeatures(tenant.Multi)
	if !slices.Contains(multi, clientapi.HostedCapability) || clientapi.HostedCapability != "hosted.v1" {
		t.Fatalf("nodeFeatures(Multi) = %v, want %q", multi, "hosted.v1")
	}
	if !slices.IsSorted(multi) || len(slices.Compact(slices.Clone(multi))) != len(multi) {
		t.Fatalf("nodeFeatures(Multi) = %v is not sorted and unique", multi)
	}
	single := nodeFeatures(tenant.Single)
	if want := append(slices.Clone(single), clientapi.EraseScheduleCapability, clientapi.HostedCapability); len(multi) != len(want) || !slices.Equal(multi, slices.Sorted(slices.Values(want))) {
		t.Fatalf("multi %v differs from single %v by more than erase_schedule.v1 and hosted.v1", multi, single)
	}
}

// erase_schedule.v1 is listed only in multi mode, as hosted.v1 is: a
// self-hosted Node has no tenant admin listener and can never hold a
// schedule.
func TestNodeFeaturesListEraseScheduleOnlyInMulti(t *testing.T) {
	if clientapi.EraseScheduleCapability != "erase_schedule.v1" {
		t.Fatalf("EraseScheduleCapability = %q", clientapi.EraseScheduleCapability)
	}
	if slices.Contains(nodeFeatures(tenant.Single), clientapi.EraseScheduleCapability) {
		t.Fatalf("nodeFeatures(Single) = %v lists erase_schedule.v1", nodeFeatures(tenant.Single))
	}
	if !slices.Contains(nodeFeatures(tenant.Multi), clientapi.EraseScheduleCapability) {
		t.Fatalf("nodeFeatures(Multi) = %v; want erase_schedule.v1", nodeFeatures(tenant.Multi))
	}
}

// search_settings.v1: GET and PUT /v1/search/settings are served on every
// Node, self-hosted and hosted.
func TestNodeFeaturesListSearchSettings(t *testing.T) {
	if clientapi.SearchSettingsCapability != "search_settings.v1" {
		t.Fatalf("SearchSettingsCapability = %q", clientapi.SearchSettingsCapability)
	}
	for _, mode := range []tenant.Mode{tenant.Single, tenant.Multi} {
		features := nodeFeatures(mode)
		if !slices.Contains(features, clientapi.SearchSettingsCapability) {
			t.Fatalf("nodeFeatures(%v) = %v, want %q", mode, features, clientapi.SearchSettingsCapability)
		}
		if _, err := clientapi.EncodeNodeCapabilitiesV1(clientapi.NodeCapabilities{Features: features}); err != nil {
			t.Fatalf("nodeFeatures(%v) is not canonical: %v", mode, err)
		}
	}
}

// device_activity.v1 is listed on every Node, single and multi: the device
// list's "not seen" hint asks whichever Node the member uses.
func TestNodeFeaturesListDeviceActivity(t *testing.T) {
	if clientapi.DeviceActivityCapability != "device_activity.v1" {
		t.Fatalf("DeviceActivityCapability = %q", clientapi.DeviceActivityCapability)
	}
	for _, mode := range []tenant.Mode{tenant.Single, tenant.Multi} {
		if !slices.Contains(nodeFeatures(mode), clientapi.DeviceActivityCapability) {
			t.Fatalf("nodeFeatures(%v) = %v; want device_activity.v1", mode, nodeFeatures(mode))
		}
	}
}

// data_export.v1 is listed on every Node, single and multi.
func TestNodeFeaturesListDataExport(t *testing.T) {
	for _, mode := range []tenant.Mode{tenant.Single, tenant.Multi} {
		if !slices.Contains(nodeFeatures(mode), clientapi.DataExportCapability) {
			t.Fatalf("nodeFeatures(%v) = %v; want data_export.v1", mode, nodeFeatures(mode))
		}
	}
}

// erase_authorization.v1 is listed on every Node, single and multi.
func TestNodeFeaturesListEraseAuthorization(t *testing.T) {
	if eraseauth.Capability != "erase_authorization.v1" {
		t.Fatalf("eraseauth.Capability = %q", eraseauth.Capability)
	}
	for _, mode := range []tenant.Mode{tenant.Single, tenant.Multi} {
		if !slices.Contains(nodeFeatures(mode), eraseauth.Capability) {
			t.Fatalf("nodeFeatures(%v) = %v; want erase_authorization.v1", mode, nodeFeatures(mode))
		}
	}
}
