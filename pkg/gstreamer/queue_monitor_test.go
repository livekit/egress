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
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/go-gst/go-gst/gst/app"
	"github.com/stretchr/testify/require"
)

const testBufferDuration = 20 * time.Millisecond

// A drop is known once a later item is pushed, and lasts until the item that came in after the dropped one.
func TestLeakyQueueMonitorCountsLeaks(t *testing.T) {
	pipeline, queue, src := newLeakyQueuePipeline(t, "max-size-buffers=1 max-size-bytes=0 max-size-time=0")
	monitor := NewLeakyQueueMonitor("q", queue)

	const bufferCount = 10
	release := stallSink(t, pipeline, queue, src, bufferCount)

	// the queue has leaked, and nothing it pushed shows it yet
	held := monitor.Snapshot()
	require.Equal(t, uint64(bufferCount), held.In)
	require.Equal(t, uint64(1), held.Out)
	require.Zero(t, held.Dropped)

	release()
	require.Equal(t, gst.FlowOK, src.EndStream())
	structure := waitForLeakyQueueStats(t, pipeline.GetPipelineBus()).GetStructure()
	require.NotNil(t, structure)

	stats := monitor.Snapshot()
	require.Equal(t, uint64(bufferCount), stats.In)
	require.GreaterOrEqual(t, stats.Out, uint64(2))
	require.Less(t, stats.Out, stats.In)
	require.Equal(t, stats.In-stats.Out, stats.Dropped)
	require.Equal(t, time.Duration(stats.Dropped)*testBufferDuration, stats.DroppedDuration)

	require.Equal(t, stats.In, requireUint64Field(t, structure, "in"))
	require.Equal(t, stats.Out, requireUint64Field(t, structure, "out"))
	require.Equal(t, stats.Dropped, requireUint64Field(t, structure, "dropped"))
}

// A queue that pushes nothing still shows what it leaked, once that is older than it can hold.
func TestLeakyQueueMonitorCountsLeaksOfStalledQueue(t *testing.T) {
	const maxTime = 5 * testBufferDuration
	pipeline, queue, src := newLeakyQueuePipeline(t, fmt.Sprintf("max-size-buffers=0 max-size-bytes=0 max-size-time=%d", maxTime.Nanoseconds()))
	monitor := NewLeakyQueueMonitor("q", queue)

	const bufferCount = 30
	release := stallSink(t, pipeline, queue, src, bufferCount)

	// the first buffer is out, and the rest count once they are more than twice the queue's time behind the last but one
	const aged = bufferCount - 1 - 2*int(maxTime/testBufferDuration) - 2
	stalled := monitor.Snapshot()
	require.Equal(t, uint64(bufferCount), stalled.In)
	require.Equal(t, uint64(1), stalled.Out)
	require.Equal(t, uint64(aged), stalled.Dropped)
	require.Equal(t, time.Duration(aged)*testBufferDuration, stalled.DroppedDuration)

	release()
	require.Equal(t, gst.FlowOK, src.EndStream())
	waitForLeakyQueueStats(t, pipeline.GetPipelineBus())

	stats := monitor.Snapshot()
	require.Equal(t, stats.In-stats.Out, stats.Dropped)
	require.Equal(t, time.Duration(stats.Dropped)*testBufferDuration, stats.DroppedDuration)
}

// A jump in timestamps does not age the item ahead of it: the queue still holds that item, and pushes it.
func TestLeakyQueueMonitorKeepsItemAheadOfTimestampGap(t *testing.T) {
	const maxTime = 5 * testBufferDuration
	pipeline, queue, src := newLeakyQueuePipeline(t, fmt.Sprintf("max-size-buffers=0 max-size-bytes=0 max-size-time=%d", maxTime.Nanoseconds()))
	monitor := NewLeakyQueueMonitor("q", queue)

	// the second buffer waits in the queue behind the first, which the sink holds
	release := stallSink(t, pipeline, queue, src, 2)

	const gap = 100 * maxTime
	require.Equal(t, gst.FlowOK, src.PushBuffer(newTestBuffer(1+int(gap/testBufferDuration))))
	require.Eventually(t, func() bool { return monitor.Snapshot().In == 3 }, time.Second, time.Millisecond)

	release()
	require.Equal(t, gst.FlowOK, src.EndStream())
	waitForLeakyQueueStats(t, pipeline.GetPipelineBus())

	require.Equal(t, QueueStats{In: 3, Out: 3}, monitor.Snapshot())
}

// A buffer list is one item on both sides of the queue.
func TestLeakyQueueMonitorCountsBufferLists(t *testing.T) {
	pipeline, queue, src := newLeakyQueuePipeline(t, "")
	monitor := NewLeakyQueueMonitor("q", queue)

	const listCount = 3
	for i := 0; i < listCount; i++ {
		list := gst.NewBufferList([]*gst.Buffer{newTestBuffer(2 * i), newTestBuffer(2*i + 1)})
		require.Equal(t, gst.FlowOK, src.PushBufferList(list))
	}
	require.Equal(t, gst.FlowOK, src.EndStream())
	waitForLeakyQueueStats(t, pipeline.GetPipelineBus())

	stats := monitor.Snapshot()
	require.Equal(t, uint64(listCount), stats.In)
	require.Equal(t, uint64(listCount), stats.Out)
	require.Zero(t, stats.Dropped)
}

// A monitor that is still held does not keep its queue allocated.
func TestLeakyQueueMonitorReleasesQueue(t *testing.T) {
	gst.Init(nil)

	monitor, padDestroyed := newMonitoredQueue(t)
	require.Eventually(t, func() bool {
		runtime.GC()
		select {
		case <-padDestroyed:
			return true
		default:
			return false
		}
	}, 10*time.Second, 20*time.Millisecond)
	require.Zero(t, monitor.Snapshot().In)
}

// newMonitoredQueue returns the monitor of a queue nothing else holds, and a channel closed once the queue's pad is destroyed.
func newMonitoredQueue(t *testing.T) (*LeakyQueueMonitor, <-chan struct{}) {
	t.Helper()

	queue, err := gst.NewElement("queue")
	require.NoError(t, err)
	monitor := NewLeakyQueueMonitor("q", queue)

	// the probe holds the marker until GStreamer destroys the pad
	marker := new([64]byte)
	padDestroyed := make(chan struct{})
	runtime.SetFinalizer(marker, func(*[64]byte) { close(padDestroyed) })
	queue.GetStaticPad("src").AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		runtime.KeepAlive(marker)
		return gst.PadProbeOK
	})

	return monitor, padDestroyed
}

// stallSink pushes count buffers into a queue whose sink stalls on the first of them, after it has left the queue,
// as a blocked network write does. It returns once all of them have reached the queue, with the stall's release.
func stallSink(t *testing.T, pipeline *gst.Pipeline, queue *gst.Element, src *app.Source, count int) (release func()) {
	t.Helper()

	sink, err := pipeline.GetElementByName("sink")
	require.NoError(t, err)

	inputSeen := make(chan struct{}, count)
	queue.GetStaticPad("sink").AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		inputSeen <- struct{}{}
		return gst.PadProbeOK
	})

	sinkPad := sink.GetStaticPad("sink")
	blocked := make(chan struct{})
	var blockedOnce sync.Once
	blockID := sinkPad.AddProbe(gst.PadProbeTypeBlock|gst.PadProbeTypeBuffer, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		blockedOnce.Do(func() { close(blocked) })
		return gst.PadProbeOK
	})

	require.Equal(t, gst.FlowOK, src.PushBuffer(newTestBuffer(0)))
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("first buffer did not reach the sink")
	}
	for i := 1; i < count; i++ {
		require.Equal(t, gst.FlowOK, src.PushBuffer(newTestBuffer(i)))
	}
	for i := 0; i < count; i++ {
		select {
		case <-inputSeen:
		case <-time.After(time.Second):
			t.Fatal("buffer did not reach queue")
		}
	}

	return func() { sinkPad.RemoveProbe(blockID) }
}

func newLeakyQueuePipeline(t *testing.T, queueProps string) (*gst.Pipeline, *gst.Element, *app.Source) {
	t.Helper()
	gst.Init(nil)

	pipeline, err := gst.NewPipelineFromString(
		"appsrc name=src is-live=true format=time ! " +
			"queue name=q leaky=downstream " + queueProps + " ! " +
			"fakesink name=sink sync=false",
	)
	require.NoError(t, err)
	require.NoError(t, pipeline.SetState(gst.StatePlaying))
	t.Cleanup(func() {
		require.NoError(t, pipeline.SetState(gst.StateNull))
	})

	queue, err := pipeline.GetElementByName("q")
	require.NoError(t, err)
	srcElement, err := pipeline.GetElementByName("src")
	require.NoError(t, err)
	src := app.SrcFromElement(srcElement)
	require.NotNil(t, src)

	return pipeline, queue, src
}

func newTestBuffer(index int) *gst.Buffer {
	buffer := gst.NewEmptyBuffer()
	buffer.SetPresentationTimestamp(gst.ClockTime(time.Duration(index) * testBufferDuration))
	buffer.SetDuration(gst.ClockTime(testBufferDuration))
	return buffer
}

func waitForLeakyQueueStats(t *testing.T, bus *gst.Bus) *gst.Message {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		msg := bus.TimedPopFiltered(
			gst.ClockTime(100*time.Millisecond),
			gst.MessageElement|gst.MessageError|gst.MessageEOS,
		)
		if msg == nil {
			continue
		}
		if msg.Type() == gst.MessageError {
			t.Fatalf("pipeline error: %v", msg.ParseError())
		}
		if structure := msg.GetStructure(); structure != nil && structure.Name() == LeakyQueueStatsMessage {
			return msg
		}
	}
	t.Fatal("did not receive leaky queue stats")
	return nil
}

func requireUint64Field(t *testing.T, structure *gst.Structure, key string) uint64 {
	t.Helper()

	value, err := structure.GetValue(key)
	require.NoError(t, err)
	normalized, ok := value.(uint64)
	require.Truef(t, ok, "field %q has type %T", key, value)
	return normalized
}
