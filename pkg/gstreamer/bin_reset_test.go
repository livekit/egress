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

func (f *resetFixture) targetInPipeline() bool {
	_, err := f.pipeline.bin.GetElementByName(resetTarget)
	return err == nil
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

	var reset core.Fuse
	var resetErr error
	go func() {
		resetErr = f.parent.ResetSinkBin(resetTarget)
		reset.Break()
	}()
	require.Eventually(t, f.target.claimed.Load, 5*time.Second, time.Microsecond, "reset did not start")
	f.requireFlow(t)

	f.sendEOS(t)
	require.False(t, reset.IsBroken(), "precondition: the reset is still in progress")

	<-reset.Watch()
	require.NoError(t, resetErr)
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

	var reset core.Fuse
	var resetErr error
	go func() {
		resetErr = f.parent.ResetSinkBin(resetTarget)
		reset.Break()
	}()
	require.Eventually(t, f.target.claimed.Load, 5*time.Second, time.Microsecond, "reset did not start")

	require.NoError(t, f.parent.RemoveSinkBin(resetTarget))
	f.requireFlow(t)
	require.False(t, reset.IsBroken(), "precondition: the reset is still in progress")
	require.True(t, f.targetInPipeline(), "sink bin detached during its reset")

	<-reset.Watch()
	require.NoError(t, resetErr)
	require.Eventually(t, func() bool {
		return !f.targetInPipeline() && f.target.bin.GetCurrentState() == gst.StateNull
	}, 5*time.Second, time.Millisecond, "sink bin not removed after its reset")
	f.requireFlow(t)
}

// A sink bin that cannot restart reports an error, leaves its sibling running and can still be removed.
func TestResetSinkBinFailure(t *testing.T) {
	gst.Init(nil)

	dir := filepath.Join(t.TempDir(), "out")
	require.NoError(t, os.Mkdir(dir, 0o755))
	fileSink := newTestSink(t, "filesink")
	require.NoError(t, fileSink.SetProperty("location", filepath.Join(dir, "audio")))
	f := newResetFixture(t, fileSink)

	require.NoError(t, os.RemoveAll(dir))
	require.Error(t, f.parent.ResetSinkBin(resetTarget))
	f.requireFlow(t)

	require.NoError(t, f.parent.RemoveSinkBin(resetTarget))
	require.Eventually(t, func() bool { return !f.targetInPipeline() }, 5*time.Second, time.Millisecond,
		"sink bin not removed")
	f.requireFlow(t)
}
