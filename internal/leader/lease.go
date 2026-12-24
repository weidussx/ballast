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

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Checker reports whether the Lease is fresh. Results are cached for
// CacheFor so a burst of admission requests costs one API read.
type Checker struct {
	Reader    client.Reader
	Namespace string
	Name      string
	CacheFor  time.Duration
	Now       func() time.Time

	mu      sync.Mutex
	checked time.Time
	fresh   bool
	lastErr error
}

// Fresh reports whether a holder renewed the Lease within its duration.
func (c *Checker) Fresh(ctx context.Context) (bool, error) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.checked.IsZero() && now.Sub(c.checked) < c.CacheFor {
		return c.fresh, c.lastErr
	}
	c.fresh, c.lastErr = c.read(ctx, now)
	c.checked = now
	return c.fresh, c.lastErr
}

func (c *Checker) read(ctx context.Context, now time.Time) (bool, error) {
	var lease coordinationv1.Lease
	if err := c.Reader.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: c.Name}, &lease); err != nil {
		return false, fmt.Errorf("read lease %s/%s: %w", c.Namespace, c.Name, err)
	}
	return IsFresh(&lease, now), nil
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
