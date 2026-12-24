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

package gstreamer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/frostbyte73/core"
	"github.com/go-gst/go-gst/gst"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

// resetFixture plays an unsynced audio source through a tee into a sink bin to reset and a sibling.
type resetFixture struct {
	pipeline *Pipeline
	parent   *Bin
	target   *Bin
	received atomic.Int64 // buffers entering the sibling
	eos      core.Fuse
}

const resetTarget = "target"

func newResetFixture(t *testing.T, targetElements ...*gst.Element) *resetFixture {
	t.Helper()

	p, err := NewPipeline("sink-reset-test", 0, true, &Callbacks{})
	require.NoError(t, err)
	f := &resetFixture{pipeline: p}

	src := p.NewBin("source")
	testSrc, err := gst.NewElement("audiotestsrc")
	require.NoError(t, err)
	require.NoError(t, src.AddElements(testSrc))
	require.NoError(t, p.AddSourceBin(src))

	f.parent = p.NewBin("parent")
	tee, err := gst.NewElement("tee")
	require.NoError(t, err)
	require.NoError(t, tee.SetProperty("allow-not-linked", true))
	require.NoError(t, f.parent.AddElements(tee))

	f.target = f.parent.NewBin(resetTarget)
	queue, err := BuildQueue("target_queue", 0, true)
	require.NoError(t, err)
	require.NoError(t, f.target.AddElements(append([]*gst.Element{queue}, targetElements...)...))
	require.NoError(t, f.parent.AddSinkBin(f.target))

	sibling := f.parent.NewBin("sibling")
	require.NoError(t, sibling.AddElements(newTestSink(t, "fakesink")))
	sibling.AddOnInput(func(string) BufferFunc {
		return func() { f.received.Inc() }
	})
	require.NoError(t, f.parent.AddSinkBin(sibling))

	require.NoError(t, p.AddSinkBin(f.parent))
	require.NoError(t, p.Link())

	p.SetWatch(func(msg *gst.Message) bool {
		if msg.Type() == gst.MessageEOS {
			f.eos.Break()
		}
		return true
	})
	go func() { _ = p.Run() }()
	t.Cleanup(p.Stop)

	require.Eventually(t, func() bool { return p.GetState() == StateRunning }, 5*time.Second, time.Millisecond)
	f.requireFlow(t)
	return f
}

func newTestSink(t *testing.T, factory string) *gst.Element {
	t.Helper()

	sink, err := gst.NewElement(factory)
	require.NoError(t, err)
	require.NoError(t, sink.SetProperty("async", false))
	return sink
}

// newSlowElement holds each buffer for delay, and a state change to NULL with it.
func newSlowElement(t *testing.T, delay time.Duration) *gst.Element {
	t.Helper()

	slow, err := gst.NewElement("identity")
	require.NoError(t, err)
	require.NoError(t, slow.SetProperty("sleep-time", uint(delay.Microseconds())))
	return slow
}

func (f *resetFixture) requireFlow(t *testing.T) {
	t.Helper()

	seen := f.received.Load()
	require.Eventually(t, func() bool { return f.received.Load() > seen+10 }, 5*time.Second, time.Millisecond,
		"sibling receives no data")
}

// sendEOS returns once the EOS has reached the pad feeding the target.
func (f *resetFixture) sendEOS(t *testing.T) {
	t.Helper()

	f.parent.mu.Lock()
	eosSeen := f.parent.eosSeen[resetTarget]
	f.parent.mu.Unlock()

	f.pipeline.SendEOS()
	require.Eventually(t, eosSeen.Load, 5*time.Second, time.Millisecond, "EOS did not reach the sink bin")
}

func (f *resetFixture) requireEOS(t *testing.T) {
	t.Helper()

	select {
	case <-f.eos.Watch():
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline did not reach EOS")
	}
}

// startReset returns once a reset of the target is in progress. Its result is sent to the channel.
func (f *resetFixture) startReset(t *testing.T) <-chan error {
	t.Helper()

	reset := make(chan error, 1)
	go func() { reset <- f.parent.ResetSinkBin(resetTarget) }()
	require.Eventually(t, f.target.claimed.Load, 5*time.Second, time.Microsecond, "reset did not start")
	return reset
}

func (f *resetFixture) targetInPipeline() bool {
	_, err := f.pipeline.bin.GetElementByName(resetTarget)
	return err == nil
}

func (f *resetFixture) requireRemoved(t *testing.T) {
	t.Helper()

	require.Eventually(t, func() bool {
		return !f.targetInPipeline() && f.target.bin.GetCurrentState() == gst.StateNull
	}, 5*time.Second, time.Millisecond, "sink bin not removed")
}

// newUnrestartableSink returns a sink that runs, and fails to start again once breakSink is called.
func newUnrestartableSink(t *testing.T) (sink *gst.Element, breakSink func()) {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "out")
	require.NoError(t, os.Mkdir(dir, 0o755))
	sink = newTestSink(t, "filesink")
	require.NoError(t, sink.SetProperty("location", filepath.Join(dir, "audio")))
	return sink, func() { require.NoError(t, os.RemoveAll(dir)) }
}

// A sink bin that is reset starts again, and takes its input again.
func TestResetSinkBinResumesOutput(t *testing.T) {
	gst.Init(nil)

	sink := newTestSink(t, "fakesink")
	var delivered, starts atomic.Int64
	sinkPad := sink.GetStaticPad("sink")
	sinkPad.AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		delivered.Inc()
		return gst.PadProbeOK
	})
	sinkPad.AddProbe(gst.PadProbeTypeEventDownstream, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
		if event := info.GetEvent(); event != nil && event.Type() == gst.EventTypeStreamStart {
			starts.Inc()
		}
		return gst.PadProbeOK
	})
	f := newResetFixture(t, sink)

	for i := range 3 {
		require.NoError(t, f.parent.ResetSinkBin(resetTarget))

		seen := delivered.Load()
		require.Eventually(t, func() bool { return delivered.Load() > seen+10 }, 5*time.Second, time.Millisecond,
			"sink bin receives no data after reset %d", i+1)
		// a sink that starts is sent the stream start
		require.EqualValues(t, i+2, starts.Load(), "sink bin not restarted by reset %d", i+1)
	}
}

// An EOS queued in the sink bin when it is reset is lost with the queue, and has to be delivered again.
func TestResetSinkBinRedeliversEOS(t *testing.T) {
	gst.Init(nil)
	// the queue holds 200 buffers, far more than the sink takes before the test times out
	f := newResetFixture(t, newSlowElement(t, 200*time.Millisecond), newTestSink(t, "fakesink"))

	f.sendEOS(t)
	require.NoError(t, f.parent.ResetSinkBin(resetTarget))
	f.requireEOS(t)
}

// An EOS that arrives while the sink bin is reset is dropped with the rest of its input, and has to be delivered again.
func TestEOSDuringSinkBinReset(t *testing.T) {
	gst.Init(nil)
	f := newResetFixture(t, newSlowElement(t, time.Second), newTestSink(t, "fakesink"))

	reset := f.startReset(t)
	f.requireFlow(t)

	f.sendEOS(t)
	require.Empty(t, reset, "precondition: the reset is still in progress")

	require.NoError(t, <-reset)
	f.requireEOS(t)
}

// The probe that drops the EOS can still be running when the reset finishes. The pad does not have the EOS pending until
// the probe returns, so it cannot be relied on to resend it.
func TestEOSDropOutlastsSinkBinReset(t *testing.T) {
	gst.Init(nil)
	f := newResetFixture(t, newTestSink(t, "fakesink"))

	var release core.Fuse
	defer release.Break()
	f.parent.mu.Lock()
	teePad := f.parent.pads[resetTarget].GetTarget()
	f.parent.mu.Unlock()
	teePad.AddProbe(gst.PadProbeTypeEventDownstream, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
		if event := info.GetEvent(); event == nil || event.Type() != gst.EventTypeEOS {
			return gst.PadProbeOK
		}
		<-release.Watch()
		return gst.PadProbeDrop
	})

	f.sendEOS(t)
	require.NoError(t, f.parent.ResetSinkBin(resetTarget))
	release.Break()
	f.requireEOS(t)
}

// A sink bin that takes long to stop does not hold up its sibling, and a removal requested meanwhile happens once the
// reset is done.
func TestRemoveSinkBinDuringReset(t *testing.T) {
	gst.Init(nil)
	f := newResetFixture(t, newSlowElement(t, time.Second), newTestSink(t, "fakesink"))

	reset := f.startReset(t)

	require.NoError(t, f.parent.RemoveSinkBin(resetTarget))
	f.requireFlow(t)
	require.Empty(t, reset, "precondition: the reset is still in progress")
	require.True(t, f.targetInPipeline(), "sink bin detached during its reset")

	require.NoError(t, <-reset)
	f.requireRemoved(t)
	f.requireFlow(t)
}

// Nothing follows an EOS to trigger a removal that waits for a reset, and the pipeline must finish without the sink bin.
func TestRemoveSinkBinWithEOSDuringReset(t *testing.T) {
	gst.Init(nil)

	run := func(t *testing.T, sink *gst.Element, duringReset func()) error {
		f := newResetFixture(t, newSlowElement(t, time.Second), sink)
		reset := f.startReset(t)
		duringReset()
		require.NoError(t, f.parent.RemoveSinkBin(resetTarget))
		f.sendEOS(t)
		require.Empty(t, reset, "precondition: the reset is still in progress")

		err := <-reset
		f.requireRemoved(t)
		f.requireEOS(t)
		return err
	}

	t.Run("sink finishes", func(t *testing.T) {
		require.NoError(t, run(t, newTestSink(t, "fakesink"), func() {}))
	})
	t.Run("sink never finishes", func(t *testing.T) {
		sink := newTestSink(t, "fakesink")
		sink.GetStaticPad("sink").AddProbe(gst.PadProbeTypeEventDownstream, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			if event := info.GetEvent(); event != nil && event.Type() == gst.EventTypeEOS {
				return gst.PadProbeDrop
			}
			return gst.PadProbeOK
		})
		require.NoError(t, run(t, sink, func() {}))
	})
	t.Run("sink fails to restart", func(t *testing.T) {
		sink, breakSink := newUnrestartableSink(t)
		require.Error(t, run(t, sink, breakSink))
	})
}

// A removal that waits for a reset does not run on the caller of the reset, which it could hold for as long as the sink
// bin takes to stop.
func TestResetSinkBinDoesNotWaitForRemoval(t *testing.T) {
	gst.Init(nil)
	f := newResetFixture(t, newSlowElement(t, time.Second), newTestSink(t, "fakesink"))

	var detaching, release core.Fuse
	defer release.Break()
	f.parent.mu.Lock()
	srcGhostPad := f.parent.pads[resetTarget]
	f.parent.mu.Unlock()
	_, err := srcGhostPad.Connect("unlinked", func(_, _ any) {
		detaching.Break()
		<-release.Watch()
	})
	require.NoError(t, err)

	reset := f.startReset(t)
	require.NoError(t, f.parent.RemoveSinkBin(resetTarget))
	f.sendEOS(t)
	require.Empty(t, reset, "precondition: the reset is still in progress")

	select {
	case err = <-reset:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("reset waits for the removal")
	}
	select {
	case <-detaching.Watch():
	case <-time.After(5 * time.Second):
		t.Fatal("sink bin not detached")
	}
	release.Break()
	f.requireRemoved(t)
	f.requireEOS(t)
}

// A sink bin that cannot restart reports an error and is removed, and leaves its sibling running.
func TestResetSinkBinFailure(t *testing.T) {
	gst.Init(nil)

	sink, breakSink := newUnrestartableSink(t)
	f := newResetFixture(t, sink)

	breakSink()
	require.Error(t, f.parent.ResetSinkBin(resetTarget))
	f.requireRemoved(t)
	f.requireFlow(t)

	require.NoError(t, f.parent.RemoveSinkBin(resetTarget))
	f.requireFlow(t)
}

// The detached hook runs once the sink bin is out of the pipeline and stopped, whichever way it is detached.
func TestSinkBinDetachedHook(t *testing.T) {
	gst.Init(nil)

	watchDetached := func(f *resetFixture) func(*testing.T) {
		var detached core.Fuse
		var state gst.State
		var inPipeline bool
		f.target.SetOnDetached(func() {
			state, inPipeline = f.target.bin.GetCurrentState(), f.targetInPipeline()
			detached.Break()
		})
		return func(t *testing.T) {
			select {
			case <-detached.Watch():
			case <-time.After(5 * time.Second):
				t.Fatal("detached hook did not run")
			}
			require.Equal(t, gst.StateNull, state)
			require.False(t, inPipeline)
		}
	}

	t.Run("removal", func(t *testing.T) {
		f := newResetFixture(t, newTestSink(t, "fakesink"))
		requireDetached := watchDetached(f)

		require.NoError(t, f.parent.RemoveSinkBin(resetTarget))
		requireDetached(t)
		f.requireFlow(t)
	})

	t.Run("failed reset", func(t *testing.T) {
		sink, breakSink := newUnrestartableSink(t)
		f := newResetFixture(t, sink)
		requireDetached := watchDetached(f)

		breakSink()
		require.Error(t, f.parent.ResetSinkBin(resetTarget))
		requireDetached(t)
		f.requireFlow(t)
	})
}

// A push that outlasts the drain is still in the sink bin when the reset gives up, and must not fail its sibling.
func TestResetSinkBinDrainTimeout(t *testing.T) {
	gst.Init(nil)

	f := newResetFixture(t, newTestSink(t, "fakesink"))
	queue, err := f.target.bin.GetElementByName("target_queue")
	require.NoError(t, err)

	var stall, stalled, resumed atomic.Bool
	queue.GetStaticPad("sink").AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		if stall.CompareAndSwap(true, false) {
			stalled.Store(true)
			time.Sleep(drainInputTimeout + time.Second)
			resumed.Store(true)
		}
		return gst.PadProbeOK
	})
	stall.Store(true)
	require.Eventually(t, stalled.Load, 5*time.Second, time.Millisecond)

	require.Error(t, f.parent.ResetSinkBin(resetTarget))
	require.False(t, resumed.Load(), "precondition: the push is still in progress")

	f.requireRemoved(t)
	f.requireFlow(t)
	f.pipeline.SendEOS()
	f.requireEOS(t)
}

// RemoveSinkBin does nothing after an EOS, and the pipeline must finish without a sink bin that failed to restart.
func TestResetSinkBinFailureAfterEOS(t *testing.T) {
	gst.Init(nil)

	sink, breakSink := newUnrestartableSink(t)
	f := newResetFixture(t, newSlowElement(t, time.Second), sink)

	reset := f.startReset(t)
	breakSink()
	f.sendEOS(t)
	require.Empty(t, reset, "precondition: the reset is still in progress")

	require.Error(t, <-reset)
	require.NoError(t, f.parent.RemoveSinkBin(resetTarget))
	f.requireRemoved(t)
	f.requireEOS(t)
}

// A sink bin does not keep running in a pipeline that is stopped while the bin is reset.
func TestStopDuringSinkBinReset(t *testing.T) {
	gst.Init(nil)

	run := func(t *testing.T, sink *gst.Element, duringReset func()) error {
		f := newResetFixture(t, newSlowElement(t, time.Second), sink)
		reset := f.startReset(t)
		duringReset()
		go f.pipeline.Stop()
		require.Eventually(t, func() bool { return f.pipeline.GetState() >= StateStopping }, 5*time.Second, time.Microsecond)
		require.Empty(t, reset, "precondition: the reset is still in progress")

		err := <-reset
		require.Eventually(t, func() bool {
			return f.pipeline.GetState() == StateFinished && f.target.bin.GetCurrentState() == gst.StateNull
		}, 5*time.Second, time.Millisecond, "sink bin not stopped")
		return err
	}

	t.Run("sink restarts", func(t *testing.T) {
		require.NoError(t, run(t, newTestSink(t, "fakesink"), func() {}))
	})
	t.Run("sink fails to restart", func(t *testing.T) {
		sink, breakSink := newUnrestartableSink(t)
		require.Error(t, run(t, sink, breakSink))
	})
}
