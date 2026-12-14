package caldav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

const createdData = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:abc@plainpost\r\nDTSTAMP:20260913T120000Z\r\nDTSTART:20260914T120000Z\r\nDTEND:20260914T130000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func createdFixture(t *testing.T, handle func(http.ResponseWriter, *http.Request)) (*Client, calendar.Collection, calendar.Resource) {
	t.Helper()
	c, s := fixture(t, handle)
	col := calendar.Collection{ProviderID: s.URL + "/cal/", Writable: true}
	return c, col, calendar.Resource{Kind: "caldav", ProviderID: s.URL + "/cal/abc.ics", Data: []byte(createdData)}
}

func TestCreateCalDAVWritesIfNoneMatch(t *testing.T) {
	var puts int
	c, col, r := createdFixture(t, func(w http.ResponseWriter, q *http.Request) {
		puts++
		body, _ := io.ReadAll(q.Body)
		if q.Method != "PUT" || q.Header.Get("If-None-Match") != "*" || q.Header.Get("If-Match") != "" || !strings.HasSuffix(q.URL.Path, "/cal/abc.ics") || string(body) != createdData {
			t.Errorf("%s %s %v", q.Method, q.URL, q.Header)
		}
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(201)
	})
	got, err := c.Create(context.Background(), col, r)
	if err != nil || got.Revision != `"v1"` || got.ProviderID != r.ProviderID || puts != 1 {
		t.Fatalf("%+v %v, puts %d", got, err, puts)
	}
}

func TestCreateCalDAVRetryAfterLostReplyReadsTheSameEvent(t *testing.T) {
	var puts, gets int
	c, col, r := createdFixture(t, func(w http.ResponseWriter, q *http.Request) {
		if q.Method == "PUT" {
			puts++
			w.WriteHeader(412)
			return
		}
		gets++
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(createdData))
	})
	got, err := c.Create(context.Background(), col, r)
	if !errors.Is(err, calendar.ErrAlreadyCreated) || got.Revision != `"v1"` || puts != 1 || gets != 1 {
		t.Fatalf("%+v %v, puts %d gets %d", got, err, puts, gets)
	}
}

func TestCreateCalDAV412WithForeignUIDConflicts(t *testing.T) {
	c, col, r := createdFixture(t, func(w http.ResponseWriter, q *http.Request) {
		if q.Method == "PUT" {
			w.WriteHeader(412)
			return
		}
		w.Header().Set("ETag", `"other"`)
		_, _ = w.Write([]byte(strings.Replace(createdData, "abc@plainpost", "someone-else", 1)))
	})
	if _, err := c.Create(context.Background(), col, r); !errors.Is(err, calendar.ErrConflict) {
		t.Fatalf("foreign resource: %v", err)
	}
}

func TestCreateCalDAVSortsRefusals(t *testing.T) {
	for status, check := range map[int]func(error) bool{
		403: func(e error) bool { return errors.Is(e, calendar.ErrConflict) },
		507: func(e error) bool { return !errors.Is(e, calendar.ErrConflict) },
		429: func(e error) bool { var u *calendar.NotDispatchedError; return errors.As(e, &u) },
	} {
		c, col, r := createdFixture(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		if _, err := c.Create(context.Background(), col, r); err == nil || !check(err) {
			t.Errorf("status %d: %v", status, err)
		}
	}
}

func TestCreateCalDAVFenceFailureNeverWrites(t *testing.T) {
	var calls int
	c, col, r := createdFixture(t, func(http.ResponseWriter, *http.Request) { calls++ })
	fenced := calendar.WithDispatchFence(context.Background(), func(context.Context) error { return calendar.ErrTrustChanged })
	var undispatched *calendar.NotDispatchedError
	if _, err := c.Create(fenced, col, r); !errors.As(err, &undispatched) || calls != 0 {
		t.Fatalf("%v, calls %d", err, calls)
	}
}

// A PUT answered without an ETag is re-read; a server's rewritten copy is still a
// write of ours, not an existing event.
func TestCreateCalDAVRewrittenCopyIsNotAnExistingEvent(t *testing.T) {
	c, col, r := createdFixture(t, func(w http.ResponseWriter, q *http.Request) {
		if q.Method == "PUT" {
			w.WriteHeader(201)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(strings.Replace(createdData, "20260913T120000Z", "20260913T130000Z", 1)))
	})
	got, err := c.Create(context.Background(), col, r)
	if err != nil || got.Revision != `"v1"` {
		t.Fatalf("%+v %v", got, err)
	}
}
