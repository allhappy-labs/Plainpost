package sessionauth

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Removing the rejection log's fixed category, or accidentally logging a
// request value, must fail this test. It exercises the real middleware and
// problem writer rather than scanning an unrelated synthetic response.
func TestSessionAuthenticationPrivacyBoundaryDoesNotEchoRejectedRequestMaterial(t *testing.T) {
	marker := []byte("task5-private-marker")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	handler := Middleware(verifierFunc(func(*http.Request, []byte) (Principal, uint64, [32]byte, error) {
		return Principal{}, 0, [32]byte{}, ErrRejected
	}), NewSequenceWindow())(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("rejected request reached application")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages", bytes.NewReader(marker)))
	if response.Code != http.StatusUnauthorized || response.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("rejection response category=status count=%d", response.Code)
	}
	if logs.Len() == 0 {
		t.Fatal("session auth rejection emitted no actual log")
	}

	assertPrivateMaterialAbsent(t, "response", response.Body.Bytes(), marker)
	assertPrivateMaterialAbsent(t, "logs", logs.Bytes(), marker)

	// Contaminate independent copies of the two actual output surfaces. The
	// scanner must detect each representation without ever echoing its value.
	for index, form := range privateMarkerForms(marker) {
		surface := response.Body.Bytes()
		if index%2 == 1 {
			surface = logs.Bytes()
		}
		contaminated := append(append([]byte(nil), surface...), form...)
		// Standard Base64 may contain the unpadded base64url form as a prefix,
		// so the count is intentionally lower-bounded rather than tied to one
		// encoding implementation detail.
		if matches := countPrivateMarker(contaminated, marker); matches < 1 {
			t.Fatalf("privacy contamination category=representation count=%d", matches)
		}
	}
}

func assertPrivateMaterialAbsent(t *testing.T, category string, surface, marker []byte) {
	t.Helper()
	if matches := countPrivateMarker(surface, marker); matches != 0 {
		t.Fatalf("privacy %s category=marker count=%d", category, matches)
	}
}

func privateMarkerForms(marker []byte) [][]byte {
	return [][]byte{
		append([]byte(nil), marker...),
		[]byte(base64.RawURLEncoding.EncodeToString(marker)),
		[]byte(base64.StdEncoding.EncodeToString(marker)),
		[]byte(hex.EncodeToString(marker)),
	}
}

func countPrivateMarker(haystack, marker []byte) int {
	count := 0
	for _, form := range privateMarkerForms(marker) {
		count += bytes.Count(haystack, form)
	}
	return count
}
