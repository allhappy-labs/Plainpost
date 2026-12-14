package calendar

import (
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
)

// CAL-5: a setup may carry origins the person approved beyond the endpoint's (https origins, spelled as the
// origin_approval_required result's approvalOrigin); anything else is refused before any work.
func TestConfigureAcceptsApprovedHTTPSOrigins(t *testing.T) {
	request := func(origins ...string) ConfigureRequest {
		return ConfigureRequest{AccountID: "a", OperationID: "op", CalDAV: &setup.CalDAVConfiguration{Endpoint: "https://caldav.icloud.com/", Username: "me", Password: "p", ApprovedRedirectOrigins: origins}}
	}
	for _, origins := range [][]string{{}, {"https://p07-caldav.icloud.com"}, {"https://dav.example.test:8443", "https://p07-caldav.icloud.com"}} {
		if err := request(origins...).validate(accounts.Account{}); err != nil {
			t.Errorf("%v refused: %v", origins, err)
		}
	}
	for _, origins := range [][]string{{"http://p07-caldav.icloud.com"}, {"https://p07-caldav.icloud.com/path"}, {"https://P07-caldav.icloud.com"}, {"https://u:p@dav.example.test"}, make([]string, 17)} {
		if err := request(origins...).validate(accounts.Account{}); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%v: err = %v, want ErrInvalidRequest", origins, err)
		}
	}
}
