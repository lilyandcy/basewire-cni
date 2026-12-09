package k8s

import (
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"sync"
	"time"
)

// Reflector maintains a scalable List+Watch loop for any Kubernetes resource type,
// automatically recovering from 410 Gone (resourceVersion expired), applying jittered
// exponential backoff on transient failures, and running a low-frequency jittered safety resync.
type Reflector[T any] struct {
	Name            string
	List            func(ctx context.Context) (items []T, resourceVersion string, err error)
	Watch           func(ctx context.Context, resourceVersion string, onEvent func(evType string, obj T)) error
	GetRV           func(obj T) string
	OnReplace       func(items []T)
	OnEvent         func(evType string, obj T)
	OnReconnect     func()
	StopOnForbidden bool
	ResyncMin       time.Duration
	ResyncMax       time.Duration
	InitialBackoff  time.Duration
	MaxBackoff      time.Duration
	Logf            func(format string, args ...interface{})

	mu      sync.Mutex
	lastRV  string
	synced  bool
}

func (r *Reflector[T]) logf(format string, args ...interface{}) {
	if r.Logf != nil {
		r.Logf(format, args...)
		return
	}
	log.Printf("[reflector:%s] "+format, append([]interface{}{r.Name}, args...)...)
}

func (r *Reflector[T]) resyncBounds() (time.Duration, time.Duration) {
	minD := r.ResyncMin
	maxD := r.ResyncMax
	if minD <= 0 {
		minD = 10 * time.Minute
	}
	if maxD < minD {
		maxD = 15 * time.Minute
		if maxD < minD {
			maxD = minD
		}
	}
	return minD, maxD
}

func (r *Reflector[T]) nextResyncDelay() time.Duration {
	minD, maxD := r.resyncBounds()
	if maxD == minD {
		return minD
	}
	return minD + time.Duration(rand.Int64N(int64(maxD-minD)))
}

func (r *Reflector[T]) backoffBounds() (time.Duration, time.Duration) {
	initB := r.InitialBackoff
	maxB := r.MaxBackoff
	if initB <= 0 {
		initB = 500 * time.Millisecond
	}
	if maxB < initB {
		maxB = 30 * time.Second
		if maxB < initB {
			maxB = initB
		}
	}
	return initB, maxB
}

func jitteredDuration(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	// +/- 25% jitter
	half := int64(base) / 4
	if half <= 0 {
		return base
	}
	return base - time.Duration(half) + time.Duration(rand.Int64N(2*half+1))
}

// SyncOnce performs a single List and invokes OnReplace, recording the resulting resourceVersion.
func (r *Reflector[T]) SyncOnce(ctx context.Context) error {
	items, rv, err := r.List(ctx)
	if err != nil {
		return err
	}
	if r.OnReplace != nil {
		r.OnReplace(items)
	}
	r.mu.Lock()
	r.lastRV = rv
	r.synced = true
	r.mu.Unlock()
	return nil
}

// Run blocks until ctx is canceled (or ErrForbidden when StopOnForbidden is true).
func (r *Reflector[T]) Run(ctx context.Context) error {
	initBackoff, maxBackoff := r.backoffBounds()
	backoff := initBackoff

	// Periodic jittered safety resync goroutine (default 10-15 min) that guarantees eventual
	// consistency without hammering the API server.
	resyncDone := make(chan struct{})
	go func() {
		defer close(resyncDone)
		timer := time.NewTimer(r.nextResyncDelay())
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				resyncCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				err := r.SyncOnce(resyncCtx)
				cancel()
				if err != nil && ctx.Err() == nil {
					if errors.Is(err, ErrForbidden) && r.StopOnForbidden {
						return
					}
					r.logf("safety resync failed: %v", err)
				}
				timer.Reset(r.nextResyncDelay())
			}
		}
	}()
	defer func() {
		<-resyncDone
	}()

	for ctx.Err() == nil {
		r.mu.Lock()
		rv := r.lastRV
		synced := r.synced
		r.mu.Unlock()

		if !synced || rv == "" {
			if err := r.SyncOnce(ctx); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				if errors.Is(err, ErrForbidden) && r.StopOnForbidden {
					return err
				}
				r.logf("list failed: %v (retrying in %s)", err, backoff)
				if !sleepContext(ctx, jitteredDuration(backoff)) {
					return nil
				}
				backoff = minDuration(backoff*2, maxBackoff)
				continue
			}
			backoff = initBackoff
			r.mu.Lock()
			rv = r.lastRV
			r.mu.Unlock()
		}

		watchStart := time.Now()
		err := r.Watch(ctx, rv, func(evType string, obj T) {
			if r.GetRV != nil {
				if newRV := r.GetRV(obj); newRV != "" {
					r.mu.Lock()
					r.lastRV = newRV
					r.mu.Unlock()
				}
			}
			if r.OnEvent != nil {
				r.OnEvent(evType, obj)
			}
		})
		if ctx.Err() != nil {
			return nil
		}

		if r.OnReconnect != nil {
			r.OnReconnect()
		}

		if errors.Is(err, ErrForbidden) && r.StopOnForbidden {
			return err
		}

		if errors.Is(err, ErrGone) {
			r.logf("watch resourceVersion expired (410 Gone); relisting immediately")
			r.mu.Lock()
			r.lastRV = ""
			r.synced = false
			r.mu.Unlock()
			backoff = initBackoff
			continue
		}

		if err == nil {
			// Normal server-side timeoutSeconds EOF: immediately resume watch from latest rv.
			if time.Since(watchStart) > 5*time.Second {
				backoff = initBackoff
			}
			continue
		}

		// Reset backoff if the watch was healthy for a sustained period before dropping.
		if time.Since(watchStart) > 30*time.Second {
			backoff = initBackoff
		}
		r.logf("watch ended (%v); backing off %s", err, backoff)
		if !sleepContext(ctx, jitteredDuration(backoff)) {
			return nil
		}
		backoff = minDuration(backoff*2, maxBackoff)
	}
	return nil
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
