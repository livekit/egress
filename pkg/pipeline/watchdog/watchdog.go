// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package watchdog detects destinations that have stopped receiving media. A
// destination's clock is fed from the input of its bin, in front of any queue.
// Behind a leaky queue the clock runs whatever the sink does, so a stall means
// the pipeline stopped producing. With no leaky queue in between, as for a
// single file, segment or websocket output or a non-live pipeline, a blocked
// sink stops the clock too. Destinations count as active, and stalls are
// measured, between the pipeline reaching PLAYING and EOS.
package watchdog

import (
	"time"

	"github.com/frostbyte73/core"
	"github.com/linkdata/deadlock"
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/logger"
)

const (
	// stallThreshold is how long a destination may receive nothing before it is stalled
	stallThreshold = 10 * time.Second
	checkInterval  = 2 * time.Second
)

// Recorder receives the counts the watchdog emits. Every attach is matched by
// a detach and every stall start by a stall end.
type Recorder interface {
	DestinationAttached(requestType, outputKind string)
	DestinationDetached(requestType, outputKind string)
	ProductionStallStarted(requestType, outputKind string)
	ProductionStallEnded(requestType, outputKind string, stalledFor time.Duration)
}

type state int

const (
	stateIdle state = iota
	stateRunning
	stateStopped
)

// Destination is one output destination's production clock.
type Destination struct {
	kind types.EgressType
	name string
	now  func() time.Time

	progressAt atomic.Int64

	// guarded by Watchdog.mu
	clockStart time.Time
	stallStart time.Time
	counted    bool
}

// Touch records that the pipeline handed this destination media. It is safe
// to call from any thread.
func (d *Destination) Touch() {
	d.progressAt.Store(d.now().UnixNano())
}

func (d *Destination) lastProgress() time.Time {
	last := d.clockStart
	if ns := d.progressAt.Load(); ns > 0 {
		if t := time.Unix(0, ns); t.After(last) {
			last = t
		}
	}
	return last
}

func (d *Destination) stalled() bool {
	return !d.stallStart.IsZero()
}

// closeStall ends an open stall at now without a recovery.
func (d *Destination) closeStall(now time.Time) (event, bool) {
	if !d.stalled() {
		return event{}, false
	}
	e := event{kind: d.kind, name: d.name, stalledFor: max(now.Sub(d.stallStart), 0)}
	d.stallStart = time.Time{}
	return e, true
}

// event is a stall starting or ending. A stall ends by recovering, or is closed when its destination is detached
// or the clocks pause.
type event struct {
	kind       types.EgressType
	name       string
	started    bool
	recovered  bool
	stalledFor time.Duration
}

// Watchdog owns the destinations of one egress and the goroutine that checks them.
type Watchdog struct {
	requestType string
	recorder    Recorder
	now         func() time.Time
	threshold   time.Duration
	interval    time.Duration

	mu           deadlock.Mutex
	state        state
	watching     bool
	closed       core.Fuse
	done         chan struct{}
	destinations map[*Destination]struct{}

	// tracks holds whether each reported source track is active; the clocks
	// pause while tracks are reported and none is active
	tracks map[string]bool
	paused bool
}

func New(requestType types.RequestType, recorder Recorder) *Watchdog {
	return &Watchdog{
		requestType:  string(requestType),
		recorder:     recorder,
		now:          time.Now,
		threshold:    stallThreshold,
		interval:     checkInterval,
		done:         make(chan struct{}),
		destinations: make(map[*Destination]struct{}),
		tracks:       make(map[string]bool),
	}
}

// Attach registers a destination. It counts as active from now if the
// pipeline is playing, otherwise from the moment it does. After the watchdog
// has stopped, the destination is not registered.
func (w *Watchdog) Attach(kind types.EgressType, name string) *Destination {
	d := &Destination{kind: kind, name: name, now: w.now}

	w.mu.Lock()
	if w.state == stateStopped {
		w.mu.Unlock()
		return d
	}
	counted := w.state == stateRunning
	if counted {
		d.clockStart = w.now()
		d.counted = true
	}
	w.destinations[d] = struct{}{}
	w.mu.Unlock()

	if counted {
		w.recorder.DestinationAttached(w.requestType, string(kind))
	}
	return d
}

// Detach unregisters a destination, ending its stall if one is open.
func (w *Watchdog) Detach(d *Destination) {
	w.mu.Lock()
	events, counted := w.detachLocked(d, w.now())
	w.mu.Unlock()

	w.record(events)
	if counted {
		w.recorder.DestinationDetached(w.requestType, string(d.kind))
	}
}

func (w *Watchdog) detachLocked(d *Destination, now time.Time) ([]event, bool) {
	if _, ok := w.destinations[d]; !ok {
		return nil, false
	}
	delete(w.destinations, d)

	var events []event
	if e, ok := d.closeStall(now); ok {
		events = append(events, e)
	}
	return events, d.counted
}

// Watch starts checking once playing closes and stops when eos or stopped
// closes, or when Close is called. Close waits for it.
func (w *Watchdog) Watch(playing, eos, stopped <-chan struct{}) {
	w.mu.Lock()
	if w.watching || w.state == stateStopped {
		w.mu.Unlock()
		return
	}
	w.watching = true
	w.mu.Unlock()

	go func() {
		defer close(w.done)
		defer w.stop()

		select {
		case <-playing:
		case <-eos:
			return
		case <-stopped:
			return
		case <-w.closed.Watch():
			return
		}
		w.start()

		ticker := time.NewTicker(w.interval)
		defer ticker.Stop()
		for {
			select {
			case <-eos:
				return
			case <-stopped:
				return
			case <-w.closed.Watch():
				return
			case <-ticker.C:
				w.check()
			}
		}
	}()
}

// Close stops the watchdog. If Watch was called, the watching goroutine is
// the one that stops it, at EOS, at pipeline stop or at Close, whichever
// comes first, and Close waits for it.
func (w *Watchdog) Close() {
	w.closed.Break()

	w.mu.Lock()
	watching := w.watching
	w.mu.Unlock()

	if watching {
		<-w.done
		return
	}
	w.stop()
}

func (w *Watchdog) start() {
	w.mu.Lock()
	if w.state != stateIdle {
		w.mu.Unlock()
		return
	}
	w.state = stateRunning
	now := w.now()
	kinds := make([]types.EgressType, 0, len(w.destinations))
	for d := range w.destinations {
		d.clockStart = now
		d.counted = true
		kinds = append(kinds, d.kind)
	}
	w.mu.Unlock()

	for _, kind := range kinds {
		w.recorder.DestinationAttached(w.requestType, string(kind))
	}
}

func (w *Watchdog) stop() {
	w.mu.Lock()
	if w.state == stateStopped {
		w.mu.Unlock()
		return
	}
	w.state = stateStopped
	now := w.now()
	var events []event
	var detached []types.EgressType
	for d := range w.destinations {
		ended, counted := w.detachLocked(d, now)
		events = append(events, ended...)
		if counted {
			detached = append(detached, d.kind)
		}
	}
	w.mu.Unlock()

	w.record(events)
	for _, kind := range detached {
		w.recorder.DestinationDetached(w.requestType, string(kind))
	}
}

// check evaluates every destination and records the stalls that started or ended.
func (w *Watchdog) check() []event {
	w.mu.Lock()
	if w.state != stateRunning || w.paused {
		w.mu.Unlock()
		return nil
	}
	now := w.now()
	var events []event
	for d := range w.destinations {
		last := d.lastProgress()
		if d.stalled() {
			if last.After(d.stallStart) {
				events = append(events, event{kind: d.kind, name: d.name, recovered: true, stalledFor: last.Sub(d.stallStart)})
				d.stallStart = time.Time{}
			}
			continue
		}
		if quiet := now.Sub(last); quiet >= w.threshold {
			d.stallStart = last
			events = append(events, event{kind: d.kind, name: d.name, started: true, stalledFor: quiet})
		}
	}
	w.mu.Unlock()

	w.record(events)
	return events
}

func (w *Watchdog) record(events []event) {
	for _, e := range events {
		if e.started {
			w.recorder.ProductionStallStarted(w.requestType, string(e.kind))
			logger.Warnw("production stalled", nil,
				"outputKind", e.kind,
				"destination", e.name,
				"stalledFor", e.stalledFor,
				"requestType", w.requestType,
			)
		} else {
			w.recorder.ProductionStallEnded(w.requestType, string(e.kind), e.stalledFor)
			msg := "production stall closed"
			if e.recovered {
				msg = "production resumed"
			}
			logger.Infow(msg,
				"outputKind", e.kind,
				"destination", e.name,
				"stalledFor", e.stalledFor,
				"requestType", w.requestType,
			)
		}
	}
}

// TrackAdded reports a source track. A pipeline whose output is a copy of its
// input reports its tracks so that quiet input is not read as a stall.
func (w *Watchdog) TrackAdded(trackID string) {
	w.mu.Lock()
	if _, ok := w.tracks[trackID]; !ok {
		w.tracks[trackID] = true
	}
	events := w.updatePausedLocked()
	w.mu.Unlock()

	w.record(events)
}

// SetTrackActive reports a source track going quiet (muted, or sending nothing) or resuming.
func (w *Watchdog) SetTrackActive(trackID string, active bool) {
	w.mu.Lock()
	w.tracks[trackID] = active
	events := w.updatePausedLocked()
	w.mu.Unlock()

	w.record(events)
}

func (w *Watchdog) TrackRemoved(trackID string) {
	w.mu.Lock()
	delete(w.tracks, trackID)
	events := w.updatePausedLocked()
	w.mu.Unlock()

	w.record(events)
}

// updatePausedLocked pauses the clocks while no reported track is active. Pausing closes every open stall, since
// quiet input from then on is not a stall; resuming restarts every clock.
func (w *Watchdog) updatePausedLocked() []event {
	paused := true
	for _, active := range w.tracks {
		if active {
			paused = false
			break
		}
	}
	if paused == w.paused {
		return nil
	}
	w.paused = paused

	now := w.now()
	var events []event
	for d := range w.destinations {
		if !paused {
			d.clockStart = now
		} else if e, ok := d.closeStall(now); ok {
			events = append(events, e)
		}
	}
	return events
}
