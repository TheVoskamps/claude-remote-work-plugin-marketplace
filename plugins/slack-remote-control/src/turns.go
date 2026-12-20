package main

import (
	"context"
	"slices"
	"sync"
)

// turns gives out one turn at a time per key, in the order they were asked for.
type turns struct {
	mu    sync.Mutex
	lines map[string][]chan struct{}
}

// take waits for the caller's turn and returns the function that ends it. When
// ctx ends first, take leaves the line and returns ctx's error.
func (t *turns) take(ctx context.Context, key string) (end func(), err error) {
	place := make(chan struct{})
	t.mu.Lock()
	if t.lines == nil {
		t.lines = map[string][]chan struct{}{}
	}
	t.lines[key] = append(t.lines[key], place)
	if len(t.lines[key]) == 1 {
		close(place)
	}
	t.mu.Unlock()

	select {
	case <-place:
		return func() { t.leave(key, place) }, nil
	case <-ctx.Done():
		t.leave(key, place)
		return nil, ctx.Err()
	}
}

func (t *turns) leave(key string, place chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	position := slices.Index(t.lines[key], place)
	t.lines[key] = slices.Delete(t.lines[key], position, position+1)
	if len(t.lines[key]) == 0 {
		delete(t.lines, key)
	} else if position == 0 {
		close(t.lines[key][0])
	}
}
