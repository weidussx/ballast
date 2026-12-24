package leader

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var now = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

func lease(holder *string, renew *time.Time, durSec *int32) *coordinationv1.Lease {
	l := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "ballast", Name: "ballast-leader"}}
	l.Spec.HolderIdentity = holder
	if renew != nil {
		l.Spec.RenewTime = &metav1.MicroTime{Time: *renew}
	}
	l.Spec.LeaseDurationSeconds = durSec
	return l
}

func TestIsFresh(t *testing.T) {
	cases := []struct {
		name string
		l    *coordinationv1.Lease
		want bool
	}{
		{"fresh", lease(ptr("pod-a"), ptr(now.Add(-5*time.Second)), ptr[int32](15)), true},
		{"renewed just now", lease(ptr("pod-a"), ptr(now), ptr[int32](15)), true},
		{"nil holder", lease(nil, ptr(now), ptr[int32](15)), false},
		{"empty holder", lease(ptr(""), ptr(now), ptr[int32](15)), false},
		{"nil renewTime", lease(ptr("pod-a"), nil, ptr[int32](15)), false},
		{"nil duration", lease(ptr("pod-a"), ptr(now), nil), false},
		{"expired", lease(ptr("pod-a"), ptr(now.Add(-16*time.Second)), ptr[int32](15)), false},
		{"expires exactly now", lease(ptr("pod-a"), ptr(now.Add(-15*time.Second)), ptr[int32](15)), false},
		{"renewTime in the future", lease(ptr("pod-a"), ptr(now.Add(time.Second)), ptr[int32](15)), true},
	}
	for _, tc := range cases {
		if got := IsFresh(tc.l, now); got != tc.want {
			t.Errorf("%s: IsFresh = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// countingReader counts Get calls on the wrapped Reader.
type countingReader struct {
	client.Reader
	gets atomic.Int32
}

func (c *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets.Add(1)
	return c.Reader.Get(ctx, key, obj, opts...)
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestCheckerCaches(t *testing.T) {
	l := lease(ptr("pod-a"), ptr(now), ptr[int32](15))
	cl := fake.NewClientBuilder().WithObjects(l).Build()
	r := &countingReader{Reader: cl}
	clk := &clock{t: now}
	c := &Checker{Reader: r, Namespace: "ballast", Name: "ballast-leader", CacheFor: 2 * time.Second, Now: clk.now}
	ctx := context.Background()

	fresh, err := c.Fresh(ctx)
	if err != nil || !fresh {
		t.Fatalf("first Fresh = %v, %v; want true, nil", fresh, err)
	}
	if r.gets.Load() != 1 {
		t.Fatalf("gets = %d, want 1", r.gets.Load())
	}

	// Make the stored Lease stale; the cached answer is still returned.
	l.Spec.HolderIdentity = ptr("")
	if err := cl.Update(ctx, l); err != nil {
		t.Fatal(err)
	}
	clk.advance(1999 * time.Millisecond)
	fresh, err = c.Fresh(ctx)
	if err != nil || !fresh {
		t.Fatalf("cached Fresh = %v, %v; want true, nil", fresh, err)
	}
	if r.gets.Load() != 1 {
		t.Fatalf("gets = %d within CacheFor, want 1", r.gets.Load())
	}

	// After CacheFor the Lease is read again and the new state is returned.
	clk.advance(time.Millisecond)
	fresh, err = c.Fresh(ctx)
	if err != nil || fresh {
		t.Fatalf("Fresh after CacheFor = %v, %v; want false, nil", fresh, err)
	}
	if r.gets.Load() != 2 {
		t.Fatalf("gets = %d after CacheFor, want 2", r.gets.Load())
	}
}

func TestCheckerUsesCheckTimeForFreshness(t *testing.T) {
	// Lease renewed at now, 15 s duration. At now+16s (after cache expiry) it
	// is stale even though nothing changed in the API.
	cl := fake.NewClientBuilder().WithObjects(lease(ptr("pod-a"), ptr(now), ptr[int32](15))).Build()
	clk := &clock{t: now}
	c := &Checker{Reader: cl, Namespace: "ballast", Name: "ballast-leader", CacheFor: time.Second, Now: clk.now}
	if fresh, _ := c.Fresh(context.Background()); !fresh {
		t.Fatal("want fresh at renew time")
	}
	clk.advance(16 * time.Second)
	if fresh, _ := c.Fresh(context.Background()); fresh {
		t.Fatal("want stale 16s after renewal of a 15s Lease")
	}
}

func TestCheckerLeaseMissing(t *testing.T) {
	cl := fake.NewClientBuilder().Build()
	r := &countingReader{Reader: cl}
	clk := &clock{t: now}
	c := &Checker{Reader: r, Namespace: "ballast", Name: "ballast-leader", CacheFor: time.Second, Now: clk.now}
	fresh, err := c.Fresh(context.Background())
	if err == nil || fresh {
		t.Fatalf("Fresh = %v, %v; want false and an error", fresh, err)
	}
	if !apierrors.IsNotFound(err) {
		t.Errorf("error %v does not wrap NotFound", err)
	}
	// Transient errors are not cached: once the Lease is created, the very next
	// call recovers immediately without waiting for CacheFor.
	if err := cl.Create(context.Background(), lease(ptr("pod-a"), ptr(now), ptr[int32](15))); err != nil {
		t.Fatal(err)
	}
	fresh, err = c.Fresh(context.Background())
	if err != nil || !fresh {
		t.Errorf("Fresh after Lease created = %v, %v; want true, nil", fresh, err)
	}
	if r.gets.Load() != 2 {
		t.Errorf("gets = %d, want 2 (error was not cached)", r.gets.Load())
	}
}

type blockingReader struct {
	client.Reader
	gets    atomic.Int32
	started chan struct{}
	release chan struct{}
	fail    atomic.Bool
}

func (r *blockingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.gets.Add(1)
	select {
	case r.started <- struct{}{}:
	default:
	}
	select {
	case <-r.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	if r.fail.Load() {
		return errors.New("transient api error")
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestCheckerCoalescesConcurrentCallers(t *testing.T) {
	cl := fake.NewClientBuilder().WithObjects(lease(ptr("pod-a"), ptr(now), ptr[int32](15))).Build()
	r := &blockingReader{
		Reader:  cl,
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	c := &Checker{Reader: r, Namespace: "ballast", Name: "ballast-leader", CacheFor: 2 * time.Second, Now: func() time.Time { return now }}

	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Go(func() {
			fresh, err := c.Fresh(context.Background())
			if err != nil {
				errs <- err
				return
			}
			if !fresh {
				errs <- errors.New("want fresh=true")
			}
		})
	}
	<-r.started
	// Give the remaining goroutines a moment to join the in-flight call.
	time.Sleep(20 * time.Millisecond)
	close(r.release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := r.gets.Load(); got != 1 {
		t.Errorf("gets = %d for %d concurrent callers, want 1", got, callers)
	}
}

func TestCheckerCanceledCallerDoesNotCancelOrPoisonOthers(t *testing.T) {
	cl := fake.NewClientBuilder().WithObjects(lease(ptr("pod-a"), ptr(now), ptr[int32](15))).Build()
	r := &blockingReader{
		Reader:  cl,
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	c := &Checker{
		Reader:      r,
		Namespace:   "ballast",
		Name:        "ballast-leader",
		CacheFor:    2 * time.Second,
		ReadTimeout: 2 * time.Second,
		Now:         func() time.Time { return now },
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		_, err := c.Fresh(ctx1)
		done1 <- err
	}()
	<-r.started

	// Second caller joins the same in-flight singleflight call.
	type result struct {
		fresh bool
		err   error
	}
	done2 := make(chan result, 1)
	go func() {
		fresh, err := c.Fresh(context.Background())
		done2 <- result{fresh: fresh, err: err}
	}()
	time.Sleep(20 * time.Millisecond)

	// Cancel caller 1 before the API read finishes; caller 1 must return
	// context.Canceled promptly without aborting the shared API read.
	cancel1()
	select {
	case err := <-done1:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1 err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller 1 did not return promptly after cancellation")
	}

	// Let the shared API read complete; caller 2 and subsequent callers succeed.
	close(r.release)
	select {
	case res := <-done2:
		if res.err != nil || !res.fresh {
			t.Fatalf("caller 2 = %v, %v; want true, nil", res.fresh, res.err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller 2 did not finish")
	}

	// Subsequent caller within CacheFor hits the populated cache with no extra Get.
	fresh, err := c.Fresh(context.Background())
	if err != nil || !fresh {
		t.Fatalf("subsequent Fresh = %v, %v; want true, nil", fresh, err)
	}
	if got := r.gets.Load(); got != 1 {
		t.Errorf("gets = %d, want 1", got)
	}
}

func TestCheckerTransientErrorNotCached(t *testing.T) {
	cl := fake.NewClientBuilder().WithObjects(lease(ptr("pod-a"), ptr(now), ptr[int32](15))).Build()
	r := &blockingReader{
		Reader:  cl,
		started: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	close(r.release)
	r.fail.Store(true)
	clk := &clock{t: now}
	c := &Checker{Reader: r, Namespace: "ballast", Name: "ballast-leader", CacheFor: 10 * time.Second, Now: clk.now}

	if fresh, err := c.Fresh(context.Background()); err == nil || fresh {
		t.Fatalf("first Fresh = %v, %v; want false and transient error", fresh, err)
	}
	// Without advancing the clock, the next call retries and succeeds once the
	// transient error clears.
	r.fail.Store(false)
	if fresh, err := c.Fresh(context.Background()); err != nil || !fresh {
		t.Fatalf("second Fresh = %v, %v; want true, nil", fresh, err)
	}
	if got := r.gets.Load(); got != 2 {
		t.Errorf("gets = %d, want 2", got)
	}
}

func TestCheckerZeroCacheAlwaysReads(t *testing.T) {
	cl := fake.NewClientBuilder().WithObjects(lease(ptr("pod-a"), ptr(now), ptr[int32](15))).Build()
	r := &countingReader{Reader: cl}
	c := &Checker{Reader: r, Namespace: "ballast", Name: "ballast-leader", Now: func() time.Time { return now }}
	for range 3 {
		if _, err := c.Fresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if r.gets.Load() != 3 {
		t.Errorf("gets = %d with CacheFor 0, want 3", r.gets.Load())
	}
}

func TestCheckerDefaultClock(t *testing.T) {
	cl := fake.NewClientBuilder().WithObjects(lease(ptr("pod-a"), ptr(time.Now()), ptr[int32](60))).Build()
	c := &Checker{Reader: cl, Namespace: "ballast", Name: "ballast-leader", CacheFor: time.Second}
	if fresh, err := c.Fresh(context.Background()); err != nil || !fresh {
		t.Errorf("Fresh with real clock = %v, %v; want true, nil", fresh, err)
	}
}
