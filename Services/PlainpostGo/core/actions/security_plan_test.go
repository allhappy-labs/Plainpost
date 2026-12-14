package actions

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// Finding 6 of the slice 5 security review: an account without the role folder its inverse needs loses only its
// own inverse, and is named. Not done to a2 (acc-a, in Work) and b1 (acc-b, whose cached list names no Inbox):
// acc-a's inverse moves a2 back to Work; acc-b has none, where the whole plan used to be nil.
func TestAnAccountWithoutARoleFolderSkipsOnlyItsInverse(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	e, _ := newFake(&now, nil)
	folders := e.cfg.Folders.(fakeFolders)
	folders["acc-b"] = device.AccountRoles{Archive: "[Gmail]/All Mail", Trash: "[Gmail]/Trash", Listed: true}
	result, err := e.Perform(context.Background(), api.PerformAction{Action: mailactionsv1.Action{Unarchive: &mailactionsv1.Unarchive{MessageIDs: []string{"a2", "b1"}}},
		Actor: human(), Context: attended, IdempotencyKey: key})
	if err != nil || result.Status != api.ActionResultStatusDone || result.Undo == nil {
		t.Fatalf("result %+v %v", result, err)
	}
	got, _ := json.Marshal(result.Undo.Actions)
	if want := `[{"kind":"mail.move","messageIDs":["a2"],"destination":"Work","shownIn":"INBOX"}]`; string(got) != want {
		t.Fatalf("inverse %s, want %s", got, want)
	}
	if !slices.Equal(result.Undo.SkippedAccountIDs, []string{"acc-b"}) {
		t.Fatalf("skipped %v", result.Undo.SkippedAccountIDs)
	}
}

// Finding 5: a label write is fenced on the source generation read before the decision, as SetMessageLabel is.
func TestALabelWriteIsFencedOnTheSourceItWasDecidedUnder(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	e, _ := newFake(&now, nil)
	store := e.cfg.Store.(fakeStore)
	store.sources["acc-a"] = sqlite.AccountMailSource{AccountID: "acc-a", Kind: "direct", Generation: 3}
	if _, err := e.Perform(context.Background(), api.PerformAction{Action: mailactionsv1.Action{LabelAdd: &mailactionsv1.LabelAdd{
		MessageIDs: []string{"a1", "b1"}, LabelID: "lbl"}}, Actor: human(), Context: attended, IdempotencyKey: key}); err != nil {
		t.Fatal(err)
	}
	fences := *store.fences
	if len(fences) != 2 || fences[0] == nil || *fences[0] != (sqlite.SourceFence{AccountID: "acc-a", Generation: 3}) || fences[1] != nil {
		t.Fatalf("fences %+v", fences)
	}
}
