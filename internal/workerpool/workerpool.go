// Copyright 2021 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package workerpool

import (
	"context"
	"sync"
)

type WorkerPool struct {
	jobs    chan func()
	pending sync.WaitGroup
	workers sync.WaitGroup
	ctx     context.Context
}

func New(ctx context.Context, concurrency int) *WorkerPool {
	pool := &WorkerPool{ctx: ctx}

	if concurrency <= 0 {
		return pool
	}

	pool.jobs = make(chan func(), concurrency)

	for range concurrency {
		pool.workers.Go(func() {
			for job := range pool.jobs {
				if pool.ctx.Err() == nil {
					job()
				}
				pool.pending.Done()
			}
		})
	}

	return pool
}

func (pool *WorkerPool) Submit(fn func()) error {
	if err := pool.ctx.Err(); err != nil {
		return err
	}

	if pool.jobs == nil {
		fn()
		return nil
	}

	pool.pending.Add(1)

	select {
	case pool.jobs <- fn:
		return nil
	case <-pool.ctx.Done():
		pool.pending.Done()
		return pool.ctx.Err()
	}
}

func (pool *WorkerPool) Wait() {
	pool.pending.Wait()
}

func (pool *WorkerPool) CloseWait() {
	if pool.jobs != nil {
		close(pool.jobs)
		pool.workers.Wait()
	}
}
