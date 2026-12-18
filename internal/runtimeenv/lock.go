package runtimeenv

import (
	"context"
	"errors"
	"time"

	"github.com/gofrs/flock"
)

type fileLock struct {
	f *flock.Flock
}

func acquireLock(ctx context.Context, path string) (*fileLock, error) {
	l := flock.New(path)
	ok, err := l.TryLockContext(ctx, 250*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !ok {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not acquire runtime environment lock")
	}
	return &fileLock{f: l}, nil
}

func (l *fileLock) release() {
	if l != nil && l.f != nil {
		_ = l.f.Unlock()
	}
}
