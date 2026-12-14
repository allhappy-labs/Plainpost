package main

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

func TestCalendarWrapperForwardsEveryCapability(t *testing.T) {
	spy := &calendarWrapperSpy{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: spy, Controls: spy})
	var service clientapi.CalendarService = api
	ctx := context.Background()
	p := sessionauth.Principal{}
	if _, err := service.CalendarCapabilities(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CalendarConnections(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ConfigureCalendar(ctx, p, clientapi.CalendarConnectionCommand{}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.DisconnectCalendar(ctx, p, clientapi.CalendarDisconnectCommand{}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CalendarWindow(ctx, p, clientapi.CalendarWindowRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CalendarEvent(ctx, p, clientapi.CalendarEventRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CalendarInvitations(ctx, p, clientapi.CalendarInvitationReadRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SubmitCalendar(ctx, p, clientapi.CalendarCommandRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CalendarReceipts(ctx, p, clientapi.CalendarOperationReadRequest{}); err != nil {
		t.Fatal(err)
	}
	if spy.calls != 9 {
		t.Fatal("unwired routes", spy.calls)
	}
}

type calendarWrapperSpy struct {
	*nodeClientAPIServiceStub
	calls int
}

func (s *calendarWrapperSpy) CalendarCapabilities(context.Context, sessionauth.Principal) (clientapi.CalendarCapabilities, error) {
	s.calls++
	return clientapi.CalendarCapabilities{}, nil
}
func (s *calendarWrapperSpy) CalendarConnections(context.Context, sessionauth.Principal) (clientapi.CalendarConnectionsResult, error) {
	s.calls++
	return clientapi.CalendarConnectionsResult{}, nil
}
func (s *calendarWrapperSpy) ConfigureCalendar(context.Context, sessionauth.Principal, clientapi.CalendarConnectionCommand) (clientapi.CalendarConnectionResult, error) {
	s.calls++
	return clientapi.CalendarConnectionResult{}, nil
}
func (s *calendarWrapperSpy) DisconnectCalendar(context.Context, sessionauth.Principal, clientapi.CalendarDisconnectCommand) (clientapi.CalendarConnectionResult, error) {
	s.calls++
	return clientapi.CalendarConnectionResult{}, nil
}
func (s *calendarWrapperSpy) CalendarWindow(context.Context, sessionauth.Principal, clientapi.CalendarWindowRequest) (clientapi.CalendarWindowResult, error) {
	s.calls++
	return clientapi.CalendarWindowResult{}, nil
}
func (s *calendarWrapperSpy) CalendarEvent(context.Context, sessionauth.Principal, clientapi.CalendarEventRequest) (clientapi.CalendarEventResult, error) {
	s.calls++
	return clientapi.CalendarEventResult{}, nil
}
func (s *calendarWrapperSpy) CalendarInvitations(context.Context, sessionauth.Principal, clientapi.CalendarInvitationReadRequest) (clientapi.CalendarInvitationReadResult, error) {
	s.calls++
	return clientapi.CalendarInvitationReadResult{}, nil
}
func (s *calendarWrapperSpy) SubmitCalendar(context.Context, sessionauth.Principal, clientapi.CalendarCommandRequest) (clientapi.CalendarCommandResult, error) {
	s.calls++
	return clientapi.CalendarCommandResult{}, nil
}
func (s *calendarWrapperSpy) CalendarReceipts(context.Context, sessionauth.Principal, clientapi.CalendarOperationReadRequest) (clientapi.CalendarOperationReadResult, error) {
	s.calls++
	return clientapi.CalendarOperationReadResult{}, nil
}

type calendarShutdownProbe struct {
	called bool
	err    error
}

func (p *calendarShutdownProbe) StopCalendarWorkers(context.Context) error {
	p.called = true
	return p.err
}
func TestCalendarShutdownDrainsBeforeRuntimeTeardown(t *testing.T) {
	probe := &calendarShutdownProbe{err: errors.New("calendar transition still running")}
	cancelled := false
	safe, e := shutdownNodeServers(context.Background(), nil, nil, nil, func() { cancelled = true }, nil, probe)
	if safe || e == nil || !probe.called || cancelled {
		t.Fatal("calendar journal abandoned during shutdown", safe, e, probe.called, cancelled)
	}
	probe.err = nil
	safe, e = shutdownNodeServers(context.Background(), nil, nil, nil, func() { cancelled = true }, nil, probe)
	if !safe || e != nil || !cancelled {
		t.Fatal(safe, e, cancelled)
	}
}
