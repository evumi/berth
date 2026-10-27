package gitsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	DefaultStallTimeout = 2 * time.Minute
	cloneNoticeInterval = 20 * time.Second
)

var ErrStalled = errors.New("git remote stalled")

type observationKey struct{}

// This state belongs to one checkout, including its transport requests and sideband writer.
type cloneObservation struct {
	mu       sync.Mutex
	logMu    sync.Mutex
	started  time.Time
	lastData time.Time
	bytes    int64
	stage    string
	network  bool
	requests int
	stall    time.Duration
	timeout  time.Duration
	logf     func(string, ...any)
	token    string
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func observeClone(ctx context.Context, opts Options, network bool) (context.Context, *cloneObservation, context.CancelCauseFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stall := opts.StallTimeout
	if stall <= 0 {
		stall = DefaultStallTimeout
	}
	o := &cloneObservation{started: time.Now(), lastData: time.Now(), stage: "fetching", network: network,
		stall: stall, timeout: opts.Timeout, logf: opts.Logf, token: opts.Token, stop: make(chan struct{}), done: make(chan struct{})}
	ctx = context.WithValue(ctx, observationKey{}, o)
	go o.watch(ctx, cancel)
	return ctx, o, cancel
}

func observation(ctx context.Context) *cloneObservation {
	o, _ := ctx.Value(observationKey{}).(*cloneObservation)
	return o
}

func (o *cloneObservation) close() {
	o.stopOnce.Do(func() { close(o.stop) })
	<-o.done
}

func (o *cloneObservation) watch(ctx context.Context, cancel context.CancelCauseFunc) {
	defer close(o.done)
	tick := time.NewTicker(max(time.Millisecond, min(o.stall/4, cloneNoticeInterval)))
	defer tick.Stop()
	notice := time.Now()
	for {
		select {
		case <-o.stop:
			return
		case <-ctx.Done():
			return
		case now := <-tick.C:
			o.mu.Lock()
			last, total, network, stage := o.lastData, o.bytes, o.network, o.stage
			o.mu.Unlock()
			if network && now.Sub(last) >= o.stall {
				cancel(fmt.Errorf("gitsrc: no data from the remote for %s (network stalled or remote unreachable): %w", o.stall, ErrStalled))
				return
			}
			if now.Sub(notice) >= cloneNoticeInterval {
				notice = now
				if network {
					o.log("still cloning: %.1f MiB so far, last data %s ago (%s)", float64(total)/(1<<20), now.Sub(last).Round(time.Second), stage)
				} else {
					o.log("still cloning: %s (%s elapsed)", stage, now.Sub(o.started).Round(time.Second))
				}
			}
		}
	}
}

func (o *cloneObservation) log(format string, args ...any) {
	if o == nil || o.logf == nil {
		return
	}
	// Scrub before bounding: truncating a token first could leave an unredactable prefix.
	msg := Scrub(fmt.Sprintf(format, args...), o.token)
	var safe strings.Builder
	for _, r := range msg {
		if unicode.IsPrint(r) {
			if safe.Len()+len(string(r)) > 1024 {
				break
			}
			safe.WriteRune(r)
		}
	}
	o.logMu.Lock()
	defer o.logMu.Unlock()
	o.logf("%s", safe.String())
}

func (o *cloneObservation) setStage(stage string, network bool) {
	o.mu.Lock()
	o.stage, o.network = stage, network
	o.mu.Unlock()
	o.log("%s (%s elapsed)", stage, time.Since(o.started).Round(time.Millisecond))
}

func (o *cloneObservation) data(n int, countBytes bool) {
	if o == nil || n <= 0 {
		return
	}
	o.mu.Lock()
	o.lastData = time.Now()
	if countBytes {
		o.bytes += int64(n)
	}
	o.mu.Unlock()
}

func (o *cloneObservation) downloaded() {
	o.mu.Lock()
	n := o.bytes
	o.network = false
	o.mu.Unlock()
	if n > 0 {
		o.log("downloaded %.1f MiB in %s", float64(n)/(1<<20), time.Since(o.started).Round(time.Millisecond))
	}
}

func (o *cloneObservation) requestStarted() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.requests++
	o.network = true
	o.lastData = time.Now()
	o.mu.Unlock()
}

func (o *cloneObservation) requestFinished() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.requests--
	if o.requests == 0 {
		o.network = false
	}
	o.mu.Unlock()
}

type observedProgress struct {
	o    *cloneObservation
	next io.Writer
}

func (p *observedProgress) Write(b []byte) (int, error) {
	p.o.data(len(b), false)
	if p.next != nil {
		return p.next.Write(b)
	}
	return len(b), nil
}
