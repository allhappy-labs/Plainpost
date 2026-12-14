package tenantadmin

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

type fakeNotices struct {
	seen map[string]string
	err  error
}

func (f *fakeNotices) RecordServiceNotice(_ context.Context, id tenant.ID, requestID, notice string) error {
	if f.err != nil {
		return f.err
	}
	if f.seen == nil {
		f.seen = map[string]string{}
	}
	if _, repeat := f.seen[id.String()+requestID]; !repeat {
		f.seen[id.String()+requestID] = notice
	}
	return nil
}

func noticeHandler(t *testing.T, lifecycle tenant.Lifecycle) (*handler, *fakeNotices, tenant.ID) {
	t.Helper()
	id := tenant.NewID()
	backend := &fakeBackend{records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: lifecycle}}}
	h := newFakeHandler(t, backend, nil, nil)
	notices := &fakeNotices{}
	h.notices = notices
	return h, notices, id
}

func noticeBody(id, notice string) string {
	return `{"id":"` + id + `","kind":"node-admin.notice-request.v1","notice":"` + notice + `"}`
}

func TestNoticeRecordsOneEventForRepeatedID(t *testing.T) {
	h, notices, id := noticeHandler(t, tenant.Paused)
	path := "/admin/v1/tenants/" + id.String() + "/notice"
	for range 2 {
		if response := serve(h, http.MethodPost, path, noticeBody("erase-7d", "erase_in_7_days")); response.Code != http.StatusNoContent || response.Body.Len() != 0 {
			t.Fatalf("notice = %d %s", response.Code, response.Body)
		}
	}
	if len(notices.seen) != 1 {
		t.Fatalf("recorded %v", notices.seen)
	}
}

func TestNoticeRefusesAnUnknownNoticeAndATenantErasing(t *testing.T) {
	h, _, id := noticeHandler(t, tenant.Paused)
	path := "/admin/v1/tenants/" + id.String() + "/notice"
	for _, body := range []string{noticeBody("n", "erase_in_2_days"), noticeBody("", "erase_in_1_day"), noticeBody("bad id!", "erase_in_1_day"), `{"kind":"node-admin.notice-request.v1"}`, `{`} {
		if response := serve(h, http.MethodPost, path, body); response.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", body, response.Code, response.Body)
		}
	}
	erasing, _, erasingID := noticeHandler(t, tenant.Erasing)
	if response := serve(erasing, http.MethodPost, "/admin/v1/tenants/"+erasingID.String()+"/notice", noticeBody("n", "erase_in_1_day")); response.Code != http.StatusConflict {
		t.Fatalf("erasing = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+tenant.NewID().String()+"/notice", noticeBody("n", "erase_in_1_day")); response.Code != http.StatusNotFound {
		t.Fatalf("unknown = %d %s", response.Code, response.Body)
	}
	broken, notices, brokenID := noticeHandler(t, tenant.Paused)
	notices.err = errors.New("sealing key unavailable")
	if response := serve(broken, http.MethodPost, "/admin/v1/tenants/"+brokenID.String()+"/notice", noticeBody("n", "erase_in_1_day")); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("store failure = %d %s", response.Code, response.Body)
	}
}

func TestBetaNoticeTextNamesTheDate(t *testing.T) {
	at := time.Date(2027, 3, 4, 12, 0, 0, 0, time.UTC)
	want := "Your free Plainpost Sync beta ends on 4 March 2027. Choose a plan to keep using it. Your mail stays in your email account."
	for _, notice := range []string{"beta_ends_in_30_days", "beta_ends_in_7_days"} {
		if got, ok := noticeText(notice, &at); !ok || got != want {
			t.Fatalf("%s: %q %t", notice, got, ok)
		}
		if _, ok := noticeText(notice, nil); ok {
			t.Fatalf("%s with no date", notice)
		}
	}
	if got, ok := noticeText("erase_in_7_days", nil); !ok || !strings.Contains(got, "7 days") {
		t.Fatalf("%q %t", got, ok)
	}
	if _, ok := noticeText("erase_in_7_days", &at); ok {
		t.Fatal("a date it doesn't use")
	}
	if _, ok := noticeText("something_else", nil); ok {
		t.Fatal("not a closed set")
	}
}

func TestSignInNoticeTextsNameTheDate(t *testing.T) {
	at := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	for notice, want := range map[string]string{
		"sign_in_changed":      "changed on 23 November 2026.",
		"sign_in_passkey_hold": "starts working on 23 November 2026 unless you cancel it",
	} {
		if got, ok := noticeText(notice, &at); !ok || !strings.Contains(got, want) {
			t.Fatalf("%s: %q %t", notice, got, ok)
		}
		if _, ok := noticeText(notice, nil); ok {
			t.Fatalf("%s with no date", notice)
		}
	}
}

func TestBetaNoticeRequestCarriesAnOptionalDate(t *testing.T) {
	h, notices, id := noticeHandler(t, tenant.Active)
	path := "/admin/v1/tenants/" + id.String() + "/notice"
	body := `{"at":"2027-03-04T12:00:00Z","id":"beta-1","kind":"node-admin.notice-request.v1","notice":"beta_ends_in_7_days"}`
	if response := serve(h, http.MethodPost, path, body); response.Code != http.StatusNoContent {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	if got := notices.seen[id.String()+"beta-1"]; !strings.Contains(got, "4 March 2027") {
		t.Fatalf("%q", got)
	}
	if response := serve(h, http.MethodPost, path, noticeBody("beta-2", "beta_ends_in_7_days")); response.Code != http.StatusBadRequest {
		t.Fatalf("no date: %d", response.Code)
	}
}
