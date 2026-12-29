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
// destination has one clock per upstream bin that feeds it, set at the input
// of the destination's bin, in front of any queue. Behind a leaky queue the
// clocks run whatever the sink does, so a stall means the pipeline stopped
// producing. With no leaky queue in between, as for a single file, segment or
// websocket output or a non-live pipeline, a blocked sink stops the clocks
// too. A destination is stalled when any input that has to be fed is quiet.
// An input does not have to be fed while the source track it carries is
// inactive, which only a pipeline that copies its tracks reports.
//
// A destination whose sink registers a delivery check is also watched on the
// far side: it is delivery-stalled while the pipeline produces media for it
// and the check reports that the media is not reaching the destination on
// time. A production stall takes precedence: delivery is measured up to the
// last media in, so no time is in both.
//
// Destinations count as active, and stalls are measured, between the pipeline
// reaching PLAYING and EOS.
//
// A destination that delivers while the egress runs (a stream, a websocket,
// segments, images) has its first output tracked: its sink calls
// TrackFirstOutput, and MarkFirstOutput once the destination has taken media.
// The time from the request to that mark is observed once. A destination still
// unmarked firstOutputTimeout, plus its allowance, after it became active is
// counted once. A file is delivered when the egress ends, and is not tracked.
package watchdog

import (
	"slices"
	"time"

	"github.com/frostbyte73/core"
	"github.com/linkdata/deadlock"
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/logger"
)

const (
	// stallThreshold is how long an input may deliver nothing before its destination is stalled
	stallThreshold = 10 * time.Second
	checkInterval  = 2 * time.Second
	// firstOutputTimeout is how long an active destination may wait for its first output
	firstOutputTimeout = 30 * time.Second
)

// Recorder receives the counts the watchdog emits. Every attach is matched by
// a detach and every stall start by a stall end. The downtime reported for a
// delivery stall adds up to its duration. A destination has at most one time
// to first output and one first output timeout.
type Recorder interface {
	DestinationAttached(requestType, outputKind string)
	DestinationDetached(requestType, outputKind string)
	ProductionStallStarted(requestType, outputKind string)
	ProductionStallEnded(requestType, outputKind string, stalledFor time.Duration)
	DeliveryStallStarted(requestType, outputKind string)
	DeliveryStallEnded(requestType, outputKind string, stalledFor time.Duration)
	DeliveryDowntime(requestType, outputKind string, downtime time.Duration)
	ObserveTimeToFirstOutput(requestType, outputKind string, elapsed time.Duration)
	IncFirstOutputTimeouts(requestType, outputKind string)
}

// DeliveryCheck reports since when a destination has been failing to deliver
// what the pipeline hands it, and why. A zero time means it is delivering.
type DeliveryCheck func(now time.Time) (since time.Time, reason string)

type Options struct {
	// Position reports the pipeline's playhead position, which is logged with
	// the stalls the periodic check finds.
	Position func() (time.Duration, bool)
	// RequestedAt is when the egress was requested, which time to first output is measured from.
	RequestedAt time.Time
}

// FirstOutput sets how a destination's first output is tracked.
type FirstOutput struct {
	// RequestedAt is when the destination was requested, for one added after the egress request
	RequestedAt time.Time
	// Allowance is added to the first output timeout, for output that takes a known time to produce
	Allowance time.Duration
}

type state int

const (
	stateIdle state = iota
	stateRunning
	stateStopped
)

// input is one upstream bin feeding a destination.
type input struct {
	name       string
	progressAt atomic.Int64

	// since is when the input was registered or last started having to be fed; guarded by Watchdog.mu
	since time.Time
}

// track is a source track reported by a pipeline that copies its tracks, and
// the name of the input its media arrives on.
type track struct {
	input  string
	active bool
}

// Destination is one output destination and the clocks of its inputs.
type Destination struct {
	w    *Watchdog
	kind types.EgressType
	name string

	// guarded by Watchdog.mu
	inputs     []*input
	clockStart time.Time
	stallStart time.Time
	counted    bool

	// the delivery side, guarded by Watchdog.mu
	delivery       DeliveryCheck
	deliveryStall  time.Time // start of the open delivery stall
	deliveryReason string
	deliveryFrom   time.Time // a delivery stall starts no earlier than this
	accruedTo      time.Time // downtime of the open delivery stall is counted up to here

	// awaiting is set from TrackFirstOutput until the first mark or Detach
	awaiting atomic.Bool

	// the first output, guarded by Watchdog.mu
	requestedAt  time.Time
	firstTimeout time.Duration
	firstFrom    time.Time // the first output timeout starts no earlier than this
	firstLate    bool
}

// WatchDelivery registers the check the watchdog runs on every tick while the
// destination is attached and its production is not stalled.
func (d *Destination) WatchDelivery(check DeliveryCheck) {
	d.w.mu.Lock()
	d.delivery = check
	d.w.mu.Unlock()
}

// TrackFirstOutput starts tracking the destination's first output: the time to its first mark, and its timeout.
func (d *Destination) TrackFirstOutput(o FirstOutput) {
	w := d.w
	w.mu.Lock()
	defer w.mu.Unlock()

	d.requestedAt = o.RequestedAt
	if d.requestedAt.IsZero() {
		d.requestedAt = w.opts.RequestedAt
	}
	d.firstTimeout = firstOutputTimeout + o.Allowance
	d.awaiting.Store(true)
}

// MarkFirstOutput reports that the destination has delivered output. The first mark of a tracked destination is
// observed, also after EOS, unless the destination was detached or the watchdog closed.
func (d *Destination) MarkFirstOutput() {
	if d == nil || !d.awaiting.Load() {
		return
	}

	w := d.w
	w.mu.Lock()
	if !d.awaiting.Load() || w.closed.IsBroken() {
		w.mu.Unlock()
		return
	}
	d.awaiting.Store(false)
	elapsed := max(w.now().Sub(d.requestedAt), 0)
	late := d.firstLate
	w.recorder.ObserveTimeToFirstOutput(w.requestType, string(d.kind), elapsed)
	w.mu.Unlock()

	logger.Debugw("first output",
		"outputKind", d.kind,
		"destination", d.name,
		"timeToFirstOutput", elapsed,
		"afterTimeout", late,
		"requestType", w.requestType,
	)
}

// Input registers an upstream bin that feeds the destination and returns the
// function to call for every buffer it delivers. That function takes no lock
// and is safe to call from any thread. Input is passed to a bin as its
// gstreamer.InputFunc.
func (d *Destination) Input(srcBin string) func() {
	now := d.w.now
	in := &input{name: srcBin, since: now()}
	d.w.mu.Lock()
	d.inputs = append(d.inputs, in)
	d.w.mu.Unlock()

	return func() {
		in.progressAt.Store(now().UnixNano())
	}
}

// lastDelivery is when an input last delivered a buffer. Nothing before the
// destination's clock started, or before the input last started having to be
// fed, is held against it.
func (d *Destination) lastDelivery(in *input) time.Time {
	last := d.clockStart
	if in.since.After(last) {
		last = in.since
	}
	if ns := in.progressAt.Load(); ns > 0 {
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

func (d *Destination) deliveryStalled() bool {
	return !d.deliveryStall.IsZero()
}

// event is a stall starting or ending. A stall ends by recovering, or is closed when its destination is detached
// or the input causing it no longer has to be fed. input names the quiet input when the destination has several.
// A delivery stall carries the reason its check gave, and is also closed when a production stall takes over.
type event struct {
	kind        types.EgressType
	name        string
	input       string
	delivery    bool
	reason      string
	started     bool
	recovered   bool
	stalledFor  time.Duration
	position    time.Duration
	hasPosition bool
}

// Watchdog owns the destinations of one egress and the goroutine that checks them.
type Watchdog struct {
	requestType string
	recorder    Recorder
	opts        Options
	now         func() time.Time
	threshold   time.Duration
	interval    time.Duration

	mu           deadlock.Mutex
	state        state
	watching     bool
	closed       core.Fuse
	done         chan struct{}
	destinations map[*Destination]struct{}

	// tracks holds the source tracks a pipeline that copies its tracks has
	// reported, by track ID
	tracks map[string]*track
}

func New(requestType types.RequestType, recorder Recorder, opts Options) *Watchdog {
	return &Watchdog{
		requestType:  string(requestType),
		recorder:     recorder,
		opts:         opts,
		now:          time.Now,
		threshold:    stallThreshold,
		interval:     checkInterval,
		done:         make(chan struct{}),
		destinations: make(map[*Destination]struct{}),
		tracks:       make(map[string]*track),
	}
}

// Attach registers a destination. It counts as active from now if the
// pipeline is playing, otherwise from the moment it does. After the watchdog
// has stopped, the destination is not registered.
func (w *Watchdog) Attach(kind types.EgressType, name string) *Destination {
	d := &Destination{w: w, kind: kind, name: name}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state == stateStopped {
		return d
	}
	if w.state == stateRunning {
		d.clockStart = w.now()
		d.counted = true
		w.recorder.DestinationAttached(w.requestType, string(kind))
	}
	w.destinations[d] = struct{}{}
	return d
}

// Inputs returns the names of the inputs registered for each attached
// destination, by destination name.
func (w *Watchdog) Inputs() map[string][]string {
	w.mu.Lock()
	defer w.mu.Unlock()

	inputs := make(map[string][]string, len(w.destinations))
	for d := range w.destinations {
		names := inputs[d.name]
		for _, in := range d.inputs {
			names = append(names, in.name)
		}
		inputs[d.name] = names
	}
	return inputs
}

// Detach unregisters a destination, ending its stalls if any are open. Its first output is no longer tracked.
func (w *Watchdog) Detach(d *Destination) {
	w.mu.Lock()
	d.awaiting.Store(false)
	events := w.detachLocked(d, w.now())
	w.mu.Unlock()

	w.log(events)
}

// detachLocked removes a destination and records the end of its stalls and its detach.
func (w *Watchdog) detachLocked(d *Destination, now time.Time) []event {
	if _, ok := w.destinations[d]; !ok {
		return nil
	}
	delete(w.destinations, d)

	var events []event
	if e, ok := d.closeStall(now); ok {
		events = append(events, e)
	}
	if e, ok := w.closeDeliveryStallLocked(d, now, false); ok {
		events = append(events, e)
	}
	w.recordLocked(events)
	if d.counted {
		w.recorder.DestinationDetached(w.requestType, string(d.kind))
	}
	return events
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
	defer w.mu.Unlock()
	if w.state != stateIdle {
		return
	}
	w.state = stateRunning
	now := w.now()
	for d := range w.destinations {
		d.clockStart = now
		d.counted = true
		w.recorder.DestinationAttached(w.requestType, string(d.kind))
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
	for d := range w.destinations {
		events = append(events, w.detachLocked(d, now)...)
	}
	w.mu.Unlock()

	w.log(events)
}

// check evaluates every destination and reports the stalls that started or ended.
func (w *Watchdog) check() []event {
	w.mu.Lock()
	if w.state != stateRunning {
		w.mu.Unlock()
		return nil
	}
	now := w.now()
	var events []event
	var late []*Destination
	for d := range w.destinations {
		wasStalled := d.stalled()
		if e, ok := w.checkProductionLocked(d, now); ok {
			events = append(events, e)
		}
		if e, ok := w.checkDeliveryLocked(d, now, wasStalled || d.stalled()); ok {
			events = append(events, e)
		}
		if w.checkFirstOutputLocked(d, now) {
			late = append(late, d)
		}
	}
	w.recordLocked(events)
	w.mu.Unlock()

	for _, d := range late {
		logger.Warnw("no first output", nil,
			"outputKind", d.kind,
			"destination", d.name,
			"timeout", d.firstTimeout,
			"requestType", w.requestType,
		)
	}

	if len(events) > 0 && w.opts.Position != nil {
		if position, ok := w.opts.Position(); ok {
			for i := range events {
				events[i].position, events[i].hasPosition = position, true
			}
		}
	}
	w.log(events)
	return events
}

// checkProductionLocked evaluates the destination's inputs and returns the production stall that started or ended.
func (w *Watchdog) checkProductionLocked(d *Destination, now time.Time) (event, bool) {
	last, quietInput, exempt := w.progressLocked(d)
	overdue := !exempt && now.Sub(last) >= w.threshold
	if d.stalled() {
		if exempt {
			return d.closeStall(now)
		}
		if !overdue {
			e := event{kind: d.kind, name: d.name, recovered: true, stalledFor: last.Sub(d.stallStart)}
			d.stallStart = time.Time{}
			return e, true
		}
		return event{}, false
	}
	if !overdue {
		return event{}, false
	}
	d.stallStart = last
	e := event{kind: d.kind, name: d.name, started: true, stalledFor: now.Sub(last)}
	if len(d.inputs) > 1 {
		e.input = quietInput
	}
	return e, true
}

// checkFirstOutputLocked counts a destination whose first output is a timeout late, once. The timeout is held back
// while none of the destination's inputs has to be fed.
func (w *Watchdog) checkFirstOutputLocked(d *Destination, now time.Time) bool {
	if d.firstLate || !d.awaiting.Load() {
		return false
	}
	if _, _, exempt := w.progressLocked(d); exempt && len(d.inputs) > 0 {
		d.firstFrom = now
		return false
	}
	from := d.clockStart
	if d.firstFrom.After(from) {
		from = d.firstFrom
	}
	if now.Sub(from) < d.firstTimeout {
		return false
	}
	d.firstLate = true
	w.recorder.IncFirstOutputTimeouts(w.requestType, string(d.kind))
	return true
}

// checkDeliveryLocked returns the delivery stall that started or ended. A production stall takes precedence.
func (w *Watchdog) checkDeliveryLocked(d *Destination, now time.Time, productionStalled bool) (event, bool) {
	if d.delivery == nil {
		return event{}, false
	}
	until := w.lastMediaLocked(d, now)
	if productionStalled {
		e, ok := w.closeDeliveryStallLocked(d, until, false)
		d.deliveryFrom = now
		return e, ok
	}

	since, reason := d.delivery(now)
	if since.IsZero() {
		return w.closeDeliveryStallLocked(d, until, true)
	}
	if d.deliveryStalled() {
		w.accrueDowntimeLocked(d, until)
		return event{}, false
	}

	for _, from := range []time.Time{d.clockStart, d.deliveryFrom} {
		if since.Before(from) {
			since = from
		}
	}
	if !since.Before(until) {
		return event{}, false
	}
	d.deliveryStall, d.deliveryReason, d.accruedTo = since, reason, since
	w.accrueDowntimeLocked(d, until)
	return event{
		kind: d.kind, name: d.name, delivery: true, reason: reason, started: true, stalledFor: until.Sub(since),
	}, true
}

// lastMediaLocked returns when media last entered the destination, the time delivery is measured up to.
func (w *Watchdog) lastMediaLocked(d *Destination, now time.Time) time.Time {
	last, _, exempt := w.progressLocked(d)
	if exempt || last.After(now) {
		return now
	}
	return last
}

// closeDeliveryStallLocked ends an open delivery stall at the given time, counting its downtime up to then.
func (w *Watchdog) closeDeliveryStallLocked(d *Destination, at time.Time, recovered bool) (event, bool) {
	if !d.deliveryStalled() {
		return event{}, false
	}
	if at.Before(d.accruedTo) {
		at = d.accruedTo
	}
	w.accrueDowntimeLocked(d, at)
	e := event{
		kind: d.kind, name: d.name, delivery: true, reason: d.deliveryReason, recovered: recovered,
		stalledFor: at.Sub(d.deliveryStall),
	}
	d.deliveryStall, d.deliveryReason, d.accruedTo = time.Time{}, "", time.Time{}
	d.deliveryFrom = at
	return e, true
}

// accrueDowntimeLocked counts the time an open delivery stall has lasted since it was last counted.
func (w *Watchdog) accrueDowntimeLocked(d *Destination, until time.Time) {
	if elapsed := until.Sub(d.accruedTo); elapsed > 0 {
		w.recorder.DeliveryDowntime(w.requestType, string(d.kind), elapsed)
		d.accruedTo = until
	}
}

// progressLocked returns when the destination last made progress: the least
// recent delivery among the inputs that have to be fed, and that input's
// name. exempt is true when none of its inputs has to be fed, so it cannot be
// stalled; a destination with no inputs is exempt.
func (w *Watchdog) progressLocked(d *Destination) (last time.Time, quietInput string, exempt bool) {
	found := false
	for _, in := range d.inputs {
		if w.exemptLocked(in.name) {
			continue
		}
		if t := d.lastDelivery(in); !found || t.Before(last) {
			last, quietInput = t, in.name
		}
		found = true
	}
	return last, quietInput, !found
}

// exemptLocked reports whether an input does not have to be fed: tracks have
// been reported for it and none of them is active.
func (w *Watchdog) exemptLocked(input string) bool {
	reported := false
	for _, t := range w.tracks {
		if t.input != input {
			continue
		}
		if t.active {
			return false
		}
		reported = true
	}
	return reported
}

// recordLocked counts stall starts and ends while the lock that decided them is held, so the counts are never
// seen out of order.
func (w *Watchdog) recordLocked(events []event) {
	for _, e := range events {
		switch {
		case e.delivery && e.started:
			w.recorder.DeliveryStallStarted(w.requestType, string(e.kind))
		case e.delivery:
			w.recorder.DeliveryStallEnded(w.requestType, string(e.kind), e.stalledFor)
		case e.started:
			w.recorder.ProductionStallStarted(w.requestType, string(e.kind))
		default:
			w.recorder.ProductionStallEnded(w.requestType, string(e.kind), e.stalledFor)
		}
	}
}

func (w *Watchdog) log(events []event) {
	for _, e := range events {
		fields := []any{
			"outputKind", e.kind,
			"destination", e.name,
			"stalledFor", e.stalledFor,
			"requestType", w.requestType,
		}
		if e.input != "" {
			fields = append(fields, "input", e.input)
		}
		if e.hasPosition {
			fields = append(fields, "position", e.position)
		}
		stalled, resumed, closed := "production stalled", "production resumed", "production stall closed"
		if e.delivery {
			fields = append(fields, "reason", e.reason)
			stalled, resumed, closed = "delivery stalled", "delivery resumed", "delivery stall closed"
		}
		switch {
		case e.started:
			logger.Warnw(stalled, nil, fields...)
		case e.recovered:
			logger.Infow(resumed, fields...)
		default:
			logger.Infow(closed, fields...)
		}
	}
}

// TrackAdded reports a source track and the name of the input its media
// arrives on. A pipeline that copies its tracks reports them, since it has
// nothing to deliver for a track that is quiet.
func (w *Watchdog) TrackAdded(trackID, input string) {
	w.mu.Lock()
	wasExempt := w.exemptLocked(input)
	w.trackLocked(trackID).input = input
	events := w.exemptionChangedLocked(input, wasExempt)
	w.mu.Unlock()

	w.log(events)
}

// SetTrackActive reports a source track going quiet (muted, or sending nothing) or resuming.
func (w *Watchdog) SetTrackActive(trackID string, active bool) {
	w.mu.Lock()
	t := w.trackLocked(trackID)
	wasExempt := w.exemptLocked(t.input)
	t.active = active
	events := w.exemptionChangedLocked(t.input, wasExempt)
	w.mu.Unlock()

	w.log(events)
}

// TrackRemoved reports a source track leaving. An input that carried only
// that track goes with it; an input shared by its kind stays, exempt.
func (w *Watchdog) TrackRemoved(trackID string) {
	w.mu.Lock()
	t, ok := w.tracks[trackID]
	if !ok {
		w.mu.Unlock()
		return
	}
	var events []event
	if t.input == trackID {
		delete(w.tracks, trackID)
		for d := range w.destinations {
			d.inputs = slices.DeleteFunc(d.inputs, func(in *input) bool { return in.name == trackID })
		}
		events = w.closeResolvedLocked(w.now())
	} else {
		wasExempt := w.exemptLocked(t.input)
		t.active = false
		events = w.exemptionChangedLocked(t.input, wasExempt)
	}
	w.mu.Unlock()

	w.log(events)
}

// trackLocked returns the track's entry. A track reported for the first time is active.
func (w *Watchdog) trackLocked(trackID string) *track {
	t, ok := w.tracks[trackID]
	if !ok {
		t = &track{active: true}
		w.tracks[trackID] = t
	}
	return t
}

// exemptionChangedLocked follows up a track change on its input. An input
// that has to be fed again is measured from now; an input that no longer has
// to be fed ends the stalls it alone was causing.
func (w *Watchdog) exemptionChangedLocked(name string, wasExempt bool) []event {
	isExempt := w.exemptLocked(name)
	if isExempt == wasExempt {
		return nil
	}
	now := w.now()
	if isExempt {
		return w.closeResolvedLocked(now)
	}
	for d := range w.destinations {
		for _, in := range d.inputs {
			if in.name == name {
				in.since = now
			}
		}
	}
	return nil
}

// closeResolvedLocked ends the stalls that no input which has to be fed is causing any more.
func (w *Watchdog) closeResolvedLocked(now time.Time) []event {
	var events []event
	for d := range w.destinations {
		if !d.stalled() {
			continue
		}
		if last, _, exempt := w.progressLocked(d); exempt || now.Sub(last) < w.threshold {
			e, _ := d.closeStall(now)
			events = append(events, e)
		}
	}
	w.recordLocked(events)
	return events
}
