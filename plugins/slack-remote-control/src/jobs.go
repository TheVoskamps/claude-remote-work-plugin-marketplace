package main

import (
	"context"
	"sync"
)

// jobs runs functions one at a time, in the order they were added.
type jobs struct {
	mu      sync.Mutex
	waiting []func()
	added   chan struct{} // gets an item with each job, unless it holds one
	stopped chan struct{} // closed once run has returned
}

func newJobs() *jobs {
	return &jobs{added: make(chan struct{}, 1), stopped: make(chan struct{})}
}

// add adds a job without waiting for it.
func (j *jobs) add(job func()) {
	j.mu.Lock()
	j.waiting = append(j.waiting, job)
	j.mu.Unlock()
	select {
	case j.added <- struct{}{}:
	default:
	}
}

// run runs the jobs until ctx ends, and drops those that wait then.
func (j *jobs) run(ctx context.Context) {
	defer close(j.stopped)
	for ctx.Err() == nil {
		j.mu.Lock()
		var next func()
		if len(j.waiting) > 0 {
			next, j.waiting = j.waiting[0], j.waiting[1:]
		}
		j.mu.Unlock()
		if next != nil {
			next()
			continue
		}
		select {
		case <-j.added:
		case <-ctx.Done():
		}
	}
}
