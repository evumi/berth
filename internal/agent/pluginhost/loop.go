package pluginhost

import (
	"context"
	"os"
	"time"
)

// LoopHooks configures a supervised plugin lifecycle loop that holds zero active
// timers and performs no polling while the plugin is disabled.
type LoopHooks struct {
	// RuntimeDir is removed once whenever the plugin transitions to disabled.
	RuntimeDir string
	// Interval is the health-check interval while enabled (defaults to 1s).
	Interval time.Duration
	// Enabled reports whether the plugin should currently be running.
	Enabled func() bool
	// OnWake is called when Kick() arrives before evaluating Enabled.
	OnWake func()
	// OnDisabled is called when transitioning to disabled.
	OnDisabled func()
	// OnTick is called on each enabled tick (and immediately on wake when enabled).
	OnTick func(ctx context.Context)
	// OnStop is called when the loop exits or transitions to disabled.
	OnStop func()
}

// Loop supervises an optional plugin without waking up while disabled.
type Loop struct {
	ctx    context.Context
	cancel context.CancelFunc
	hooks  LoopHooks
	wake   chan struct{}
	done   chan struct{}
}

// NewLoop starts the supervision loop in a background goroutine.
// Call Close() to stop it and wait for clean shutdown.
func NewLoop(ctx context.Context, hooks LoopHooks) *Loop {
	if hooks.Interval <= 0 {
		hooks.Interval = time.Second
	}
	cctx, cancel := context.WithCancel(ctx)
	l := &Loop{
		ctx:    cctx,
		cancel: cancel,
		hooks:  hooks,
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go l.run()
	l.Kick()
	return l
}

// Kick wakes the supervision loop to reconcile state immediately.
func (l *Loop) Kick() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Close stops the loop and blocks until its goroutine exits.
func (l *Loop) Close() {
	l.cancel()
	<-l.done
}

func (l *Loop) run() {
	defer close(l.done)
	var ticker *time.Ticker
	var ticks <-chan time.Time
	stopTicker := func() {
		if ticker != nil {
			ticker.Stop()
			ticker = nil
			ticks = nil
		}
	}
	defer func() {
		stopTicker()
		if l.hooks.OnStop != nil {
			l.hooks.OnStop()
		}
	}()

	cleaned := false
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-l.wake:
			if l.hooks.OnWake != nil {
				l.hooks.OnWake()
			}
		case <-ticks:
		}
		if l.hooks.Enabled == nil || !l.hooks.Enabled() {
			stopTicker()
			if l.hooks.OnStop != nil {
				l.hooks.OnStop()
			}
			if l.hooks.OnDisabled != nil {
				l.hooks.OnDisabled()
			}
			if !cleaned && l.hooks.RuntimeDir != "" {
				_ = os.RemoveAll(l.hooks.RuntimeDir)
				cleaned = true
			}
			continue
		}
		cleaned = false
		if ticker == nil {
			ticker = time.NewTicker(l.hooks.Interval)
			ticks = ticker.C
		}
		if l.hooks.OnTick != nil {
			l.hooks.OnTick(l.ctx)
		}
	}
}
