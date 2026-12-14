// Package host holds the ports the mail core asks its host for (Spec A, A4): secrets at rest and the
// account scope a call runs in. The core never reaches a store, a tenant or the environment by itself;
// the Sync Node implements these ports with internal/node/secrets and internal/node/tenant, and the apps
// will implement them over the ABI (phase 2 on).
//
// The package imports nothing under internal/ and no driver; internal/boundary pins that.
package host
