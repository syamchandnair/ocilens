package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDedupesConcurrentLoadsAndExpires(t *testing.T) {
	c := New[int](50 * time.Millisecond)
	var n atomic.Int32
	load := func(context.Context) (int, error) { time.Sleep(20 * time.Millisecond); return int(n.Add(1)), nil }
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); c.Get(context.Background(), "k", false, load) }()
	}
	wg.Wait()
	if n.Load() != 1 {
		t.Fatalf("expected 1 upstream load, got %d", n.Load())
	}
	time.Sleep(60 * time.Millisecond)
	if v, _ := c.Get(context.Background(), "k", false, load); v != 2 {
		t.Fatalf("expected reload after ttl, got %d", v)
	}
	if v, _ := c.Get(context.Background(), "k", true, load); v != 3 {
		t.Fatal("fresh must bypass cache")
	}
}

func TestErrorsNotCached(t *testing.T) {
	c := New[int](time.Minute)
	if _, err := c.Get(context.Background(), "k", false, func(context.Context) (int, error) { return 0, errors.New("x") }); err == nil {
		t.Fatal("want error")
	}
	if v, err := c.Get(context.Background(), "k", false, func(context.Context) (int, error) { return 7, nil }); err != nil || v != 7 {
		t.Fatal("error was cached")
	}
}

func TestInvalidateDuringLoadIsNotCached(t *testing.T) {
	c := New[int](time.Minute)
	started, release := make(chan struct{}), make(chan struct{})
	go c.Get(context.Background(), "k", false, func(context.Context) (int, error) {
		close(started)
		<-release
		return 1, nil // value read before the change
	})
	<-started
	c.InvalidatePrefix("k")
	close(release)
	v, err := c.Get(context.Background(), "k", false, func(context.Context) (int, error) { return 2, nil })
	if err != nil || v != 2 {
		t.Fatalf("got %d %v, want the post-invalidation value 2", v, err)
	}
}

func TestCallerDeadlineDoesNotAbortLoad(t *testing.T) {
	c := New[int](time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Get(ctx, "k", false, func(context.Context) (int, error) { time.Sleep(150 * time.Millisecond); return 5, nil })
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("Get must return at the caller's deadline: %v after %v", err, time.Since(start))
	}
	time.Sleep(200 * time.Millisecond)
	v, err := c.Get(context.Background(), "k", false, func(context.Context) (int, error) { return 9, nil })
	if err != nil || v != 5 {
		t.Fatalf("the background load must finish and be cached: %d %v", v, err)
	}
}

func TestLoadTimeout(t *testing.T) {
	c := New[int](time.Minute).WithLoadTimeout(20 * time.Millisecond)
	_, err := c.Get(context.Background(), "k", false, func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the load's deadline", err)
	}
}
