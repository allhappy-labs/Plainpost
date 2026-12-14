// Package nodeclient is the Node accounts' calendar in the core (phase 7 plan, P7-n1; decisions 4, 5 and 9): the
// node-calendar-v1 client over P6-t's session.Lane (Client: the nine routes, batch reads, window paging with the
// README's bounds, Swift NodeCalendarClient's problem mapping), and the engine the core's calendar router asks for a
// Node-backed account (Engine): calls answer from core-calendar.sqlite's Node cache, never the network; submits go
// to the Node and keep the cache; the intent ledger follows every create, edit and response's receipt across
// restarts; and the engine's loop pass (the core's wake group) runs the receipt follow loop, the 5-minute refresh of
// subscribed windows and the background reads a call queued.
//
// The wire is core/calendar/wire's (P7-w1): every body is encoded and decoded with EncodeFamily and DecodeFamily.
// The package imports nothing from internal/ (internal/acceptance runs it against the Node's real clientapi handler).
package nodeclient
