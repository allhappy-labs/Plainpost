package lifecycle

import (
	"context"
	"errors"
	"sync"
)

// managedData is a complete phase-appropriate owner for RestoreGate. Both
// operations are explicit dependencies; a startup-only owner cannot
// accidentally satisfy the destructive purge phase with a refused method.
type managedData struct {
	stop        func(context.Context) error
	purge       func(context.Context) ([32]byte, error)
	stopOnce    sync.Once
	stopErr     error
	purgeOnce   sync.Once
	purgeDigest [32]byte
	purgeErr    error
}

func NewManagedData(stop func(context.Context) error, purge func(context.Context) ([32]byte, error)) (ManagedData, error) {
	if stop == nil || purge == nil {
		return nil, errors.New("managed data stop and purge owners are required")
	}
	return &managedData{stop: stop, purge: purge}, nil
}

func (data *managedData) Stop(ctx context.Context) error {
	if data == nil || ctx == nil {
		return ErrUnavailable
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	data.stopOnce.Do(func() { data.stopErr = data.stop(ctx) })
	return data.stopErr
}

func (data *managedData) Purge(ctx context.Context) ([32]byte, error) {
	if data == nil || ctx == nil {
		return [32]byte{}, ErrUnavailable
	}
	if ctx.Err() != nil {
		return [32]byte{}, ctx.Err()
	}
	data.purgeOnce.Do(func() { data.purgeDigest, data.purgeErr = data.purge(ctx) })
	return data.purgeDigest, data.purgeErr
}
