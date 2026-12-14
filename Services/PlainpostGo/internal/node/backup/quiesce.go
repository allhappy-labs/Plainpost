package backup

import (
	"context"
	"errors"
	"sync"
)

// QuiescerGroup acquires independent capture owners in declared order and
// releases them in reverse, so a partial acquisition never leaves work refused.
type QuiescerGroup struct{ owners []Quiescer }

func NewQuiescerGroup(owners ...Quiescer) (*QuiescerGroup, error) {
	if len(owners) == 0 {
		return nil, errors.New("backup quiescer group is empty")
	}
	for _, owner := range owners {
		if owner == nil {
			return nil, errors.New("backup quiescer is unavailable")
		}
	}
	return &QuiescerGroup{owners: append([]Quiescer(nil), owners...)}, nil
}

func (group *QuiescerGroup) Quiesce(ctx context.Context) (func(), error) {
	if group == nil || ctx == nil {
		return nil, errors.New("backup quiescer group is unavailable")
	}
	releases := make([]func(), 0, len(group.owners))
	for _, owner := range group.owners {
		release, err := owner.Quiesce(ctx)
		if err != nil || release == nil {
			for index := len(releases) - 1; index >= 0; index-- {
				releases[index]()
			}
			if err != nil {
				return nil, err
			}
			return nil, errors.New("backup quiescer lease is invalid")
		}
		releases = append(releases, release)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for index := len(releases) - 1; index >= 0; index-- {
				releases[index]()
			}
		})
	}, nil
}
