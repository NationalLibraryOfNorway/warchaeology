// Copyright 2024 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package workerpool_test

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/nationallibraryofnorway/warchaeology/v10/internal/workerpool"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func mustSubmit(t *testing.T, pool *workerpool.WorkerPool, job func()) {
	t.Helper()
	if err := pool.Submit(job); err != nil {
		t.Fatal(err)
	}
}

func TestCreatePool(t *testing.T) {
	pool := workerpool.New(context.Background(), 1)
	pool.CloseWait()
}

func TestSubmitJob(t *testing.T) {
	pool := workerpool.New(context.Background(), 1)
	mustSubmit(t, pool, func() {})
	pool.CloseWait()
}

func TestSubmitToClosedWorkQueue(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Errorf("expected panic")
		}
	}()
	queue := workerpool.New(context.Background(), 1)
	queue.CloseWait()
	mustSubmit(t, queue, func() {})
}

func TestWait(t *testing.T) {
	pool := workerpool.New(context.Background(), 4)
	defer pool.CloseWait()

	var executed atomic.Int32

	for round := 1; round <= 3; round++ {
		for range 100 {
			if err := pool.Submit(func() {
				executed.Add(1)
			}); err != nil {
				t.Fatal(err)
			}
		}

		pool.Wait()

		if got := executed.Load(); got != int32(round*100) {
			t.Fatalf("expected %d executed jobs, got %d",
				round*100, got)
		}
	}
}

func TestSynchronousPool(t *testing.T) {
	pool := workerpool.New(context.Background(), 0)
	defer pool.CloseWait()

	executed := false

	if err := pool.Submit(func() {
		executed = true
	}); err != nil {
		t.Fatal(err)
	}

	if !executed {
		t.Fatal("job did not execute synchronously")
	}

	pool.Wait()
}

func TestWorkerPool(t *testing.T) {
	const concurrency = 16
	const jobs = 1024
	var executed atomic.Int32

	queue := workerpool.New(context.Background(), concurrency)
	for range jobs {
		mustSubmit(t, queue, func() { executed.Add(1) })
	}
	queue.CloseWait()

	if executed.Load() != int32(jobs) {
		t.Errorf("expected %d jobs to have been executed, but got %d", jobs, executed.Load())
	}
}

func TestSubmitAfterCancellation(t *testing.T) {
	for _, concurrency := range []int{0, 1} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		pool := workerpool.New(ctx, concurrency)

		err := pool.Submit(func() {
			t.Error("cancelled job executed")
		})
		if err != context.Canceled {
			t.Errorf("concurrency %d: expected context.Canceled, got %v",
				concurrency, err)
		}

		pool.CloseWait()
	}
}

func TestBlockedSubmitCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pool := workerpool.New(ctx, 1)
		release := make(chan struct{})

		mustSubmit(t, pool, func() { <-release })
		mustSubmit(t, pool, func() {})

		result := make(chan error, 1)
		go func() {
			result <- pool.Submit(func() {
				t.Error("cancelled job executed")
			})
		}()

		synctest.Wait()
		cancel()

		if err := <-result; err != context.Canceled {
			t.Errorf("expected context.Canceled, got %v", err)
		}

		close(release)
		pool.CloseWait()
	})
}

func TestDiscardQueuedJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pool := workerpool.New(ctx, 1)
		release := make(chan struct{})

		mustSubmit(t, pool, func() { <-release })
		mustSubmit(t, pool, func() {
			t.Error("queued job executed after cancellation")
		})

		synctest.Wait()
		cancel()
		close(release)

		pool.CloseWait()
	})
}
