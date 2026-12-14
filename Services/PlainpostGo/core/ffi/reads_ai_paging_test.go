//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"reflect"
	"strconv"
	"testing"
)

// SmartInboxInputs pages by message id (after, limit): the pages together are the unpaged read, in the same order, so
// a host that pages a large mailbox under the reply bound reads every input once.
func TestSmartInboxInputsPagesAreTheWholeRead(t *testing.T) {
	handle, _ := openCore(t, nil, Host{})
	seedListMessages(t, handle, 23)
	seedBodies(t, handle, 500)
	whole := readOK(t, handle, `{"kind":"SmartInboxInputs","accountID":"acc_me"}`).SmartInboxInputsResult
	if whole == nil || len(whole.Inputs) != 23 {
		t.Fatalf("the unpaged read = %+v, want 23 inputs", whole)
	}
	var paged []string
	after := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("the pages never ended")
		}
		request := `{"kind":"SmartInboxInputs","accountID":"acc_me","limit":5`
		if after != "" {
			request += `,"after":` + strconv.Quote(after)
		}
		page := readOK(t, handle, request+`}`).SmartInboxInputsResult
		for _, input := range page.Inputs {
			paged = append(paged, input.Message.ID)
		}
		if len(page.Inputs) < 5 {
			break
		}
		after = page.Inputs[len(page.Inputs)-1].Message.ID
	}
	var want []string
	for _, input := range whole.Inputs {
		want = append(want, input.Message.ID)
	}
	if !reflect.DeepEqual(paged, want) {
		t.Fatalf("pages = %v, want %v", paged, want)
	}
}
