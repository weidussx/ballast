// Package leader answers "is some Ballast replica currently leading?" by
// reading the leader-election Lease. The webhook uses it to fail open: when
// no replica holds a fresh Lease, nobody would release a gated Pod, so the
// webhook stops gating and readiness goes false.
package leader

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DefaultReadTimeout bounds each shared Lease read when Checker.ReadTimeout
// is not set.
const DefaultReadTimeout = 2 * time.Second

// Checker reports whether the Lease is fresh. Successful results are cached
// for CacheFor so a burst of admission requests costs one API read; concurrent
// cache misses coalesce via singleflight using a detached bounded context so a
// single caller's cancellation cannot abort the shared read or poison others.
type Checker struct {
	Reader      client.Reader
	Namespace   string
	Name        string
	CacheFor    time.Duration
	ReadTimeout time.Duration
	Now         func() time.Time

	mu      sync.Mutex
	checked time.Time
	fresh   bool
	sf      singleflight.Group
}

// Fresh reports whether a holder renewed the Lease within its duration.
func (c *Checker) Fresh(ctx context.Context) (bool, error) {
	if fresh, ok := c.cached(c.now()); ok {
		return fresh, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	ch := c.sf.DoChan("lease", func() (any, error) {
		if fresh, ok := c.cached(c.now()); ok {
			return fresh, nil
		}
		readCtx, cancel := context.WithTimeout(context.Background(), c.readTimeout())
		defer cancel()
		fresh, checkedAt, err := c.read(readCtx)
		if err != nil {
			return false, err
		}
		c.mu.Lock()
		c.fresh = fresh
		c.checked = checkedAt
		c.mu.Unlock()
		return fresh, nil
	})

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return false, res.Err
		}
		return res.Val.(bool), nil
	}
}

func (c *Checker) cached(now time.Time) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.checked.IsZero() && now.Sub(c.checked) < c.CacheFor {
		return c.fresh, true
	}
	return false, false
}

func (c *Checker) read(ctx context.Context) (bool, time.Time, error) {
	var lease coordinationv1.Lease
	if err := c.Reader.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: c.Name}, &lease); err != nil {
		return false, time.Time{}, fmt.Errorf("read lease %s/%s: %w", c.Namespace, c.Name, err)
	}
	now := c.now()
	return IsFresh(&lease, now), now, nil
}

func (c *Checker) readTimeout() time.Duration {
	if c.ReadTimeout > 0 {
		return c.ReadTimeout
	}
	return DefaultReadTimeout
}

// IsFresh reports whether lease has a holder whose last renewal is still
// within the lease duration at now.
func IsFresh(lease *coordinationv1.Lease, now time.Time) bool {
	s := lease.Spec
	if s.HolderIdentity == nil || *s.HolderIdentity == "" || s.RenewTime == nil || s.LeaseDurationSeconds == nil {
		return false
	}
	expires := s.RenewTime.Add(time.Duration(*s.LeaseDurationSeconds) * time.Second)
	return now.Before(expires)
}

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}
