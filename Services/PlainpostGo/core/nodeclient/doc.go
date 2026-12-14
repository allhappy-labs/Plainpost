// Package nodeclient is the device side of the Sync Node in the shared core (Spec A phase 6; plan
// docs/plans/2026-11-11-core-phase6-node-client-plan.md). It replaces the Swift client
// (Sources/PlainpostNodeMailMode, NodeSessionTransport's HTTP half): the session lane, the mirror, the
// intent router, the reachability supervisor, the source switcher, search and user-record sync.
//
// The core speaks HTTPS to the Node itself; the host keeps custody of the signing key and the request
// sequence (decision 3). This package holds only the seams the client packages are built against:
//
//   - Custody: the host's NodeSession port (nodeSession* host requests, P6-a);
//   - HostFacts: the account facts (P6-a's nodeHostFacts host request; the core's own store since CR-5);
//   - Lane and Session: one signed lane per Node and one account's session on it (P6-t builds them);
//   - Clock: injected time, so nothing in the client reads the wall clock;
//   - Dialer: the dial seam under the HTTPS transport (P6-x1 may give it a Network.Dial host port).
//
// Subpackages implement them (transport, session, mirror, router, reach, switcher, search, userrecords,
// wire). nodetest is a scripted fake Node with fake custody, host facts, clock and lane, so those
// packages build and test in parallel before the real lane exists.
package nodeclient
