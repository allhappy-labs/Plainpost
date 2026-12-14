package reach

import (
	"context"
	"io"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
)

// The recorder is the lane's activity sink (P6-t's session.Config.Activity).
var _ session.Activity = (*ActivityRecorder)(nil)

// trackActivity wraps a session so each Send and Stream records its hold and its answer into a. Test-only: it
// records around the whole call, including any wait for the lane's slot (see ActivityRecorder).
func trackActivity(a *ActivityRecorder, s nodeclient.Session) nodeclient.Session {
	return trackedSession{Session: s, activity: a}
}

type trackedSession struct {
	nodeclient.Session
	activity *ActivityRecorder
}

func (s trackedSession) Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	s.activity.Acquired()
	defer s.activity.Released()
	response, err := s.Session.Send(ctx, request)
	if err == nil {
		s.activity.Response(response.Status)
	}
	return response, err
}

func (s trackedSession) Stream(ctx context.Context, request nodeclient.Request, dst io.Writer) (nodeclient.StreamResponse, error) {
	s.activity.Acquired()
	defer s.activity.Released()
	response, err := s.Session.Stream(ctx, request, dst)
	if err == nil {
		s.activity.Response(response.Status)
	}
	return response, err
}
