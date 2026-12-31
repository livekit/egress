// Copyright 2023 LiveKit, Inc.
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

package gstreamer

import (
	"fmt"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/frostbyte73/core"
	"github.com/go-gst/go-glib/glib"
	"github.com/go-gst/go-gst/gst"
	"github.com/linkdata/deadlock"
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/protocol/logger"
)

const (
	removeSourceBinTimeout = 3 * time.Second
	drainInputTimeout      = 3 * time.Second
)

// Locking rules for Bin/StateManager (maintainer reference):
//  1. if both state and bin data are needed, take StateManager lock first
//     (LockState/LockStateShared), then Bin.mu.
//  2. for multi-bin operations, take the "owner"/parent bin mutex before peer
//     bin mutexes (for example: b.mu -> src.mu -> sink.mu).
//  3. do not introduce paths that acquire locks in the reverse order
//     (peer/child -> parent), or AB-BA deadlocks are possible.
//  4. for work executed later on the GLib loop (IdleAdd callbacks), snapshot
//     fields while holding the lock that protects them:
//     - State under StateManager lock.
//     - Bin fields (`srcs`, `sinks`, `elements`, `pads`, etc.) under `b.mu`.
//     Then unlock before scheduling the callback. Avoid holding these locks
//     while waiting for the callback to run on the GLib loop.
//

// Bin is designed to hold a single stream, with any number of sources and sinks
type Bin struct {
	*Callbacks
	*StateManager

	pipeline *gst.Pipeline
	mu       deadlock.Mutex
	bin      *gst.Bin
	latency  time.Duration
	live     bool
	monitors *QueueMonitors // shared by every bin of the pipeline

	linkFunc   func([]*gst.Element) error
	shouldLink func(string) bool
	eosFunc    func() bool
	getSrcPad  func(string) *gst.Pad
	getSinkPad func(string) *gst.Pad
	onInput    []InputFunc

	added    bool
	claimed  atomic.Bool              // held while the bin is reset, and for good once it is detached
	srcs     []*Bin                   // source bins
	elements []*gst.Element           // elements within this bin
	queues   map[string]*gst.Element  // used with BinTypeMultiStream
	pads     map[string]*gst.GhostPad // ghost pads by bin name
	eosSeen  map[string]*atomic.Bool  // downstream EOS seen per peer bin name
	sinks    []*Bin                   // sink bins
}

func (b *Bin) NewBin(name string) *Bin {
	return b.newBin(gst.NewBin(name))
}

func (b *Bin) newBin(bin *gst.Bin) *Bin {
	return &Bin{
		Callbacks:    b.Callbacks,
		StateManager: b.StateManager,
		pipeline:     b.pipeline,
		bin:          bin,
		monitors:     b.monitors,
		pads:         make(map[string]*gst.GhostPad),
		eosSeen:      make(map[string]*atomic.Bool),
	}
}

// QueueLosses returns what each leaky queue the pipeline has built has dropped so far.
func (b *Bin) QueueLosses() []QueueLoss {
	return b.monitors.Losses()
}

// SinkLinks names a sink bin and the source bins linked to it.
type SinkLinks struct {
	Sink    string
	Sources []string
}

// SinkLinks returns each of the bin's sink bins with the source bins linked to it.
func (b *Bin) SinkLinks() []SinkLinks {
	b.mu.Lock()
	defer b.mu.Unlock()

	links := make([]SinkLinks, 0, len(b.sinks))
	for _, sink := range b.sinks {
		link := SinkLinks{Sink: sink.bin.GetName()}
		for _, src := range b.srcs {
			src.mu.Lock()
			_, linked := src.pads[link.Sink]
			src.mu.Unlock()
			if linked {
				link.Sources = append(link.Sources, src.bin.GetName())
			}
		}
		links = append(links, link)
	}
	return links
}

func (b *Bin) GetName() string {
	return b.bin.GetName()
}

// AddSourceBin - adds src as a source of b. This should only be called once for each source bin
func (b *Bin) AddSourceBin(src *Bin) error {
	logger.Debugw(fmt.Sprintf("adding src %s to %s", src.bin.GetName(), b.bin.GetName()))
	return b.addBin(src, gst.PadDirectionSource)
}

// AddSinkBin - adds sink as a sink of b. This should only be called once for each sink bin
func (b *Bin) AddSinkBin(sink *Bin) error {
	logger.Debugw(fmt.Sprintf("adding sink %s to %s", sink.bin.GetName(), b.bin.GetName()))
	return b.addBin(sink, gst.PadDirectionSink)
}

func (b *Bin) addBin(bin *Bin, direction gst.PadDirection) error {
	bin.mu.Lock()
	alreadyAdded := bin.added
	bin.added = true
	bin.mu.Unlock()
	if alreadyAdded {
		return errors.ErrBinAlreadyAdded
	}

	b.LockStateShared()
	defer b.UnlockStateShared()

	state := b.GetStateLocked()
	if state > StateRunning {
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if direction == gst.PadDirectionSource {
		b.srcs = append(b.srcs, bin)
	} else {
		b.sinks = append(b.sinks, bin)
	}

	if err := b.pipeline.Add(bin.bin.Element); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	if state == StateBuilding {
		return nil
	}

	if err := bin.link(); err != nil {
		return err
	}

	var err error
	bin.mu.Lock()
	if direction == gst.PadDirectionSource {
		err = linkPeersLocked(bin, b, state == StateStarted)
	} else {
		err = linkPeersLocked(b, bin, false)
	}
	bin.mu.Unlock()
	if err != nil {
		return err
	}

	return nil
}

// AddElement - adds element to the bin. Elements will be linked in the order they are added
func (b *Bin) AddElement(e *gst.Element) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.elements = append(b.elements, e)
	if err := b.bin.Add(e); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	return nil
}

// AddElements - adds elements to the bin. Elements will be linked in the order they are added
func (b *Bin) AddElements(elements ...*gst.Element) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.elements = append(b.elements, elements...)
	if err := b.bin.AddMany(elements...); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	return nil
}

func (b *Bin) RemoveSourceBin(name string) error {
	logger.Debugw(fmt.Sprintf("removing src %s from %s", name, b.bin.GetName()))
	return b.removeBin(name, gst.PadDirectionSource)
}

func (b *Bin) RemoveSinkBin(name string) error {
	logger.Debugw(fmt.Sprintf("removing sink %s from %s", name, b.bin.GetName()))
	return b.removeBin(name, gst.PadDirectionSink)
}

func (b *Bin) removeSourceLocked(name string) *Bin {
	for i, s := range b.srcs {
		if s.bin.GetName() == name {
			b.srcs = append(b.srcs[:i], b.srcs[i+1:]...)
			return s
		}
	}
	return nil
}

func (b *Bin) removeBin(name string, direction gst.PadDirection) error {
	b.LockStateShared()
	defer b.UnlockStateShared()

	state := b.GetStateLocked()
	if state > StateRunning {
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	var bin *Bin
	if direction == gst.PadDirectionSource {
		bin = b.removeSourceLocked(name)
	} else {
		for i, s := range b.sinks {
			if s.bin.GetName() == name {
				bin = s
				b.sinks = append(b.sinks[:i], b.sinks[i+1:]...)
				break
			}
		}
	}
	if bin == nil {
		return nil
	}

	if state == StateBuilding {
		if err := b.pipeline.Remove(bin.bin.Element); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		return nil
	}

	if direction == gst.PadDirectionSource {
		b.probeRemoveSource(bin)
	} else {
		b.probeRemoveSink(bin)
	}

	return nil
}

func (b *Bin) probeRemoveSource(src *Bin) {
	src.mu.Lock()
	srcGhostPad, sinkGhostPad, ok := deleteGhostPadsLocked(src, b)
	src.mu.Unlock()
	if !ok {
		return
	}

	var removed atomic.Bool
	var removalScheduled atomic.Bool
	srcPad := srcGhostPad.GetTarget()
	sinkPad := sinkGhostPad.GetTarget()

	var eosSeen *atomic.Bool
	src.mu.Lock()
	if seen, ok := src.eosSeen[b.bin.GetName()]; ok {
		eosSeen = seen
	}
	src.mu.Unlock()

	scheduleRemoval := func(reason string) {
		if !removalScheduled.CompareAndSwap(false, true) {
			return
		}

		if _, err := glib.IdleAdd(func() bool {
			removed.Store(true)
			logger.Debugw("removing source bin", "bin", src.bin.GetName(), "reason", reason)
			if err := detachSourceBin(src, srcGhostPad, sinkGhostPad, b.elements[0], b.bin, b.pipeline); err != nil {
				logger.Errorw("failed to detach source bin", err, "bin", src.bin.GetName())
			}
			return false
		}); err != nil {
			logger.Errorw("failed to schedule source bin removal", err, "bin", src.bin.GetName())
		}
	}

	probe := func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
		if removed.Load() {
			return gst.PadProbeRemove
		}

		if info.Type()&gst.PadProbeTypeEventDownstream != 0 {
			if event := info.GetEvent(); event != nil && event.Type() == gst.EventTypeEOS {
				logger.Debugw("received EOS", "bin", src.bin.GetName())
				if eosSeen != nil {
					eosSeen.Store(true)
				}
				scheduleRemoval("eos")
			}
		}

		return gst.PadProbeOK
	}
	srcPad.AddProbe(gst.PadProbeTypeEventDownstream, probe)
	sinkPad.AddProbe(gst.PadProbeTypeEventDownstream, probe)

	if eosSeen != nil && eosSeen.Load() {
		logger.Debugw("eos already seen, removing source bin", "bin", src.bin.GetName(), "reason", "eos-seen-after-probe")
		scheduleRemoval("eos-seen-after-probe")
		return
	}

	time.AfterFunc(removeSourceBinTimeout, func() {
		if removalScheduled.Load() {
			return
		}
		logger.Warnw("timeout waiting for EOS before removing source bin", nil, "bin", src.bin.GetName())
		scheduleRemoval("timeout")
	})
}

func (b *Bin) probeRemoveSink(sink *Bin) {
	sink.mu.Lock()
	srcGhostPad, sinkGhostPad, ok := deleteGhostPadsLocked(b, sink)
	sink.mu.Unlock()
	if !ok {
		return
	}

	// the probe fires on every buffer, downstream event and query, on more than one thread;
	// the sender of an upstream event may hold the sink's state lock, which the detach needs
	mask := gst.PadProbeTypeDataDownstream | gst.PadProbeTypeQueryBoth
	srcGhostPad.AddProbe(mask, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		if !sink.claimed.CompareAndSwap(false, true) {
			// a reset is in progress, detach on a later firing
			return gst.PadProbeOK
		}
		b.detachSinkBin(sink, srcGhostPad, sinkGhostPad)
		return gst.PadProbeRemove
	})
}

// ResetSinkBin restarts a sink bin, dropping its input meanwhile so that no flow return from its stopped pads reaches
// its siblings. A bin that fails to restart is removed; b must end in a tee that allows unlinked pads.
func (b *Bin) ResetSinkBin(name string) error {
	sink, srcGhostPad, sinkGhostPad, eosSeen := b.linkedSink(name)
	if sink == nil || b.GetState() >= StateStopping || !sink.claimed.CompareAndSwap(false, true) {
		return nil
	}

	teePad := srcGhostPad.GetTarget()
	hold := teePad.AddProbe(gst.PadProbeTypeDataDownstream, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		return gst.PadProbeDrop
	})
	if err := restartDrained(sink, teePad); err != nil {
		// the claim and the hold stay, and RemoveSinkBin does nothing once the pipeline is ending
		go b.detachSinkBin(sink, srcGhostPad, sinkGhostPad)
		return err
	}
	teePad.RemoveProbe(hold)
	defer func() {
		sink.claimed.Store(false)
		if eosSeen.Load() {
			// a removal requested meanwhile detaches on the next event, and none follows an EOS
			go func() {
				srcGhostPad.PushEvent(gst.NewGapEvent(0, 0))
				// the detach drops every other reference to the pad while the push is still using it
				runtime.KeepAlive(srcGhostPad)
			}()
		}
	}()

	if b.GetState() >= StateStopping {
		// the pipeline may have stopped the bin before it was restarted
		return sink.SetState(gst.StateNull)
	}

	if eosSeen.Load() {
		// nothing is pushed after an EOS, so the pads do not resend it; a sink that did receive it discards this one
		sinkGhostPad.SendEvent(gst.NewEOSEvent())
	}
	return nil
}

// linkedSink returns a sink bin with the ghost pads linking it to b, or nil if it is not linked.
func (b *Bin) linkedSink(name string) (*Bin, *gst.GhostPad, *gst.GhostPad, *atomic.Bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	i := slices.IndexFunc(b.sinks, func(sink *Bin) bool { return sink.bin.GetName() == name })
	if i < 0 {
		return nil, nil, nil, nil
	}
	sink := b.sinks[i]
	sink.mu.Lock()
	defer sink.mu.Unlock()

	srcGhostPad, sinkGhostPad := b.pads[name], sink.pads[b.bin.GetName()]
	if srcGhostPad == nil || sinkGhostPad == nil {
		return nil, nil, nil, nil
	}
	return sink, srcGhostPad, sinkGhostPad, b.eosSeen[name]
}

// restartDrained restarts sink once no push through input is in progress. New pushes must already be held.
func restartDrained(sink *Bin, input *gst.Pad) error {
	var drained core.Fuse
	input.AddProbe(gst.PadProbeTypeIdle, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		drained.Break()
		return gst.PadProbeRemove
	})
	select {
	case <-drained.Watch():
	case <-time.After(drainInputTimeout):
		return errors.New("timed out draining sink bin input")
	}

	if err := sink.SetState(gst.StateNull); err != nil {
		return err
	}
	return sink.SetState(gst.StatePlaying)
}

// detachSinkBin performs the GStreamer operations to disconnect and remove a sink bin.
func (b *Bin) detachSinkBin(sink *Bin, srcGhostPad, sinkGhostPad *gst.GhostPad) {
	srcGhostPad.Unlink(sinkGhostPad.Pad)
	// this also waits for a push in progress, which would return FLUSHING to the siblings if the bin stopped first
	sinkGhostPad.SendEvent(gst.NewEOSEvent())

	b.mu.Lock()
	err := b.pipeline.Remove(sink.bin.Element)
	b.mu.Unlock()

	if err != nil {
		// one output's teardown is never a reason to fail the egress, and the rest of
		// the detach still has to run or the bin and its request pad stay live
		logger.Warnw("failed to remove sink bin", err, "bin", sink.bin.GetName())
	}

	if err = sink.SetState(gst.StateNull); err != nil {
		logger.Warnw(fmt.Sprintf("failed to change %s state", sink.bin.GetName()), err)
	}

	b.elements[len(b.elements)-1].ReleaseRequestPad(srcGhostPad.GetTarget())
	b.bin.RemovePad(srcGhostPad.Pad)
}

// detachSourceBin performs the GStreamer operations to disconnect and remove a source bin.
// Must be called on the GLib main loop thread.
func detachSourceBin(src *Bin, srcGhostPad, sinkGhostPad *gst.GhostPad, peerElement *gst.Element, parentBin *gst.Bin, pipeline *gst.Pipeline) error {
	sinkPad := sinkGhostPad.GetTarget()

	peerElement.ReleaseRequestPad(sinkPad)
	srcGhostPad.Unlink(sinkGhostPad.Pad)
	parentBin.RemovePad(sinkGhostPad.Pad)

	if err := pipeline.Remove(src.bin.Element); err != nil {
		logger.Warnw("failed to remove bin", err, "bin", src.bin.GetName())
		return errors.ErrGstPipelineError(err)
	}

	if err := src.bin.SetState(gst.StateNull); err != nil {
		logger.Warnw("failed to change bin state", err, "bin", src.bin.GetName())
		return errors.ErrGstPipelineError(err)
	}

	return nil
}

func deleteGhostPadsLocked(src, sink *Bin) (*gst.GhostPad, *gst.GhostPad, bool) {
	srcPad, srcOK := src.pads[sink.bin.GetName()]
	if !srcOK {
		logger.Errorw("source pad missing", nil, "bin", src.bin.GetName())
	}
	delete(src.pads, sink.bin.GetName())
	// keep eosSeen so probeRemoveSource can still detect prior EOS when called after pad deletion

	sinkPad, sinkOK := sink.pads[src.bin.GetName()]
	if !sinkOK {
		logger.Errorw("sink pad missing", nil, "bin", sink.bin.GetName())
	}
	delete(sink.pads, src.bin.GetName())

	return srcPad, sinkPad, srcOK && sinkOK
}

func (b *Bin) SetState(state gst.State) error {
	stateErr := make(chan error, 1)
	go func() {
		stateErr <- b.bin.SetState(state)
	}()
	select {
	case <-time.After(stateChangeTimeout):
		return errors.ErrPipelineFrozen
	case err := <-stateErr:
		if err != nil {
			return errors.ErrGstPipelineError(err)
		}
	}
	return nil
}

// SetLinkFunc - sets a custom linking function for this bin's elements (used when you need to modify chain functions)
func (b *Bin) SetLinkFunc(f func([]*gst.Element) error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.linkFunc = f
}

func (b *Bin) SetShouldLink(f func(string) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.shouldLink = f
}

// SetGetSrcPad - sets a custom linking function which returns a pad for the named src bin
func (b *Bin) SetGetSrcPad(f func(srcName string) *gst.Pad) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.getSrcPad = f
}

// SetGetSinkPad - sets a custom linking function which returns a pad for the named sink bin
func (b *Bin) SetGetSinkPad(f func(sinkName string) *gst.Pad) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.getSinkPad = f
}

// BufferFunc runs for every buffer or buffer list a link delivers.
type BufferFunc = func()

// InputFunc is called once for each upstream bin linked into a bin, with that bin's name. It returns the
// BufferFunc for that input, or nil to leave the input alone.
type InputFunc func(srcBin string) BufferFunc

// AddOnInput watches the buffers entering the bin from upstream bins, before any queue a link adds. It applies to
// the links made after it is called.
func (b *Bin) AddOnInput(onInput InputFunc) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.onInput = append(b.onInput, onInput)
}

func (b *Bin) probeInputLocked(pad *gst.Pad, srcBin string) {
	var onBuffer []BufferFunc
	for _, onInput := range b.onInput {
		if f := onInput(srcBin); f != nil {
			onBuffer = append(onBuffer, f)
		}
	}
	if len(onBuffer) == 0 {
		return
	}
	pad.AddProbe(gst.PadProbeTypeBuffer|gst.PadProbeTypeBufferList, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		for _, f := range onBuffer {
			f()
		}
		return gst.PadProbeOK
	})
}

// SetEOSFunc - sets a custom EOS function (used for appsrc, input-selector). If it returns true, EOS will also be sent to src bins
func (b *Bin) SetEOSFunc(f func() bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.eosFunc = f
}

func (b *Bin) sendEOS() {
	b.mu.Lock()
	eosFunc := b.eosFunc
	srcs := b.srcs
	b.mu.Unlock()

	if eosFunc != nil && !eosFunc() {
		return
	}

	if len(srcs) > 0 {
		var wg sync.WaitGroup
		wg.Add(len(b.srcs))
		for _, src := range srcs {
			go func(s *Bin) {
				s.sendEOS()
				wg.Done()
			}(src)
		}
		wg.Wait()
	} else if len(b.elements) > 0 {
		b.bin.SendEvent(gst.NewEOSEvent())
	}
}

// AddOnEOSReceived adds a callback to be called when EOS is received on every pad of the last element in the bin
func (b *Bin) AddOnEOSReceived(f func()) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.elements) == 0 {
		return nil
	}

	sink := b.elements[len(b.elements)-1]
	sinkPads, err := sink.GetSinkPads()
	if err != nil {
		return err
	}

	var expecting atomic.Int32
	expecting.Add(int32(len(sinkPads)))

	for _, sinkPad := range sinkPads {
		sinkPad.AddProbe(gst.PadProbeTypeEventDownstream, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			if event := info.GetEvent(); event != nil && event.Type() == gst.EventTypeEOS {
				if expecting.Dec() == 0 {
					f()
				}
				return gst.PadProbeRemove
			}
			return gst.PadProbeOK
		})
	}

	return nil
}

// ----- Internal -----

func (b *Bin) link() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, src := range b.srcs {
		if err := src.link(); err != nil {
			return err
		}
	}
	for _, sink := range b.sinks {
		if err := sink.link(); err != nil {
			return err
		}
	}

	if len(b.elements) > 0 {
		if b.linkFunc != nil {
			if err := b.linkFunc(b.elements); err != nil {
				return err
			}
		} else {
			// link elements
			if err := gst.ElementLinkMany(b.elements...); err != nil {
				return errors.ErrGstPipelineError(err)
			}
		}

		for _, src := range getPeerSrcs(b.srcs) {
			src.mu.Lock()
			err := linkPeersLocked(src, b, false)
			src.mu.Unlock()
			if err != nil {
				return err
			}
		}

		for _, sink := range getPeerSinks(b.sinks) {
			sink.mu.Lock()
			err := linkPeersLocked(b, sink, false)
			sink.mu.Unlock()
			if err != nil {
				return err
			}
		}
	} else {
		// link src bins to sink bins
		srcs := getPeerSrcs(b.srcs)
		sinks := getPeerSinks(b.sinks)

		addQueues := len(sinks) > 1
		for _, src := range srcs {
			src.mu.Lock()
			for _, sink := range sinks {
				sink.mu.Lock()
				var err error
				if addQueues {
					err = b.queueLinkPeersLocked(src, sink)
				} else {
					err = linkPeersLocked(src, sink, false)
				}
				sink.mu.Unlock()
				if err != nil {
					src.mu.Unlock()
					return err
				}
			}
			src.mu.Unlock()
		}
	}

	return nil
}

// startMissedBins starts the source bins that no state pass of the pipeline visited.
func (b *Bin) startMissedBins() {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, src := range b.srcs {
		src.startMissedBins()
		if src.bin.GetCurrentState() != gst.StateNull {
			continue
		}
		logger.Debugw("starting missed bin", "bin", src.bin.GetName())
		if !src.bin.SyncStateWithParent() {
			b.OnError(errors.ErrGstPipelineError(fmt.Errorf("failed to sync %s state with parent", src.bin.GetName())))
		}
	}
	for _, sink := range b.sinks {
		sink.startMissedBins()
	}
}

// linkPeersLocked links src to sink. With starting set, a src bin in NULL is left for the pipeline's state passes to start.
func linkPeersLocked(src, sink *Bin, starting bool) error {
	srcPad, sinkPad, err := createGhostPadsLocked(src, sink, nil)
	if err != nil {
		return err
	}

	srcState := src.bin.GetCurrentState()
	sinkState := sink.bin.GetCurrentState()

	if srcState != sinkState {
		if srcState == gst.StateNull {
			srcPad.AddProbe(gst.PadProbeTypeBlockDownstream, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
				if padReturn := srcPad.Link(sinkPad.Pad); padReturn != gst.PadLinkOK {
					logger.Errorw("failed to link", errors.ErrPadLinkFailed(src.bin.GetName(), sink.bin.GetName(), padReturn.String()))
				}
				return gst.PadProbeRemove
			})
			if starting {
				logger.Debugw("leaving bin start to the pipeline", "bin", src.bin.GetName())
				return nil
			}
			if !src.bin.SyncStateWithParent() {
				return fmt.Errorf("failed to sync %s state with parent", src.bin.GetName())
			}
			return nil
		}

		if sinkState == gst.StateNull {
			srcPad.AddProbe(gst.PadProbeTypeBlockDownstream, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
				if err = sink.SetState(gst.StatePlaying); err != nil {
					src.OnError(errors.ErrGstPipelineError(err))
					return gst.PadProbeHandled
				}

				return gst.PadProbeRemove
			})
		}
	}

	if padReturn := srcPad.Link(sinkPad.Pad); padReturn != gst.PadLinkOK {
		return errors.ErrPadLinkFailed(src.bin.GetName(), sink.bin.GetName(), padReturn.String())
	}

	return nil
}

func (b *Bin) queueLinkPeersLocked(src, sink *Bin) error {
	srcName := src.bin.GetName()
	sinkName := sink.bin.GetName()

	if (src.shouldLink != nil && !src.shouldLink(sinkName)) || (sink.shouldLink != nil && !sink.shouldLink(srcName)) {
		return nil
	}

	queueName := fmt.Sprintf("%s_%s_queue", srcName, sinkName)
	queue, err := b.BuildQueue(queueName, b.latency, b.live, QueueTag{
		Point:  LossPointOutput,
		Kind:   srcName,
		Output: sinkName,
	})
	if err != nil {
		return err
	}
	b.queues[queueName] = queue
	if err = sink.bin.Add(queue); err != nil {
		return err
	}

	srcPad, sinkPad, err := createGhostPadsLocked(src, sink, queue)
	if err != nil {
		return err
	}
	if padReturn := srcPad.Link(sinkPad.Pad); padReturn != gst.PadLinkOK {
		return errors.ErrPadLinkFailed(srcName, queueName, padReturn.String())
	}

	return nil
}

func getPeerSrcs(srcs []*Bin) []*Bin {
	flattened := make([]*Bin, 0, len(srcs))
	for _, src := range srcs {
		if len(src.elements) > 0 {
			flattened = append(flattened, src)
		} else {
			flattened = append(flattened, getPeerSrcs(src.srcs)...)
		}
	}
	return flattened
}

func getPeerSinks(sinks []*Bin) []*Bin {
	flattened := make([]*Bin, 0, len(sinks))
	for _, sink := range sinks {
		if len(sink.elements) > 0 {
			flattened = append(flattened, sink)
		} else {
			flattened = append(flattened, getPeerSinks(sink.sinks)...)
		}
	}
	return flattened
}
