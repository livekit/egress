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

package builder

import (
	"runtime"
	"testing"
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/linkdata/deadlock"
	"github.com/stretchr/testify/require"
)

// A stream removed from a running pipeline has its sink element and its bin freed while the pipeline keeps running.
func TestRemovedStreamIsFreed(t *testing.T) {
	initGStreamer(t)
	disableLockOrderTracking(t)

	sinkFreed, binFreed := removeRunningStream(t)

	freed := func(c <-chan struct{}) bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (!freed(sinkFreed) || !freed(binFreed)) {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
	}
	require.True(t, freed(sinkFreed), "the sink element of the removed stream is still allocated")
	require.True(t, freed(binFreed), "the bin of the removed stream is still allocated")
}

// removeRunningStream removes a delivering stream from a pipeline that has another output, and keeps no reference to it.
func removeRunningStream(t *testing.T) (sinkFreed, binFreed <-chan struct{}) {
	t.Helper()

	server := startRTMPTestServer(t)
	p, sb, ss := newAudioStream(t, server.url(), false)
	sibling := sb.Bin.NewBin("sibling")
	fakeSink, err := gst.NewElement("fakesink")
	require.NoError(t, err)
	require.NoError(t, fakeSink.SetProperty("async", false))
	require.NoError(t, sibling.AddElements(fakeSink))
	require.NoError(t, sb.Bin.AddSinkBin(sibling))
	runStream(t, p, sb, func(*gst.Message) {})
	server.requireAudio(t, 0)

	sinkPad := ss.sink.GetStaticPad("sink")
	proxies, err := sinkPad.GetPeer().GetInternalLinks()
	require.NoError(t, err)
	require.Len(t, proxies, 1)
	queue := proxies[0].GetPeer().GetParentElement()
	require.NotNil(t, queue)
	binPad := queue.GetStaticPad("sink").GetPeer()
	require.NotNil(t, binPad)

	sinkFreed, binFreed = padFreed(sinkPad), padFreed(binPad)
	require.NoError(t, sb.Bin.RemoveSinkBin(ss.Bin.GetName()))
	return sinkFreed, binFreed
}

// padFreed returns a channel that is closed after the pad is destroyed: the pad's probe holds the only reference to a marker.
func padFreed(pad *gst.Pad) <-chan struct{} {
	marker := new([64]byte)
	freed := make(chan struct{})
	runtime.SetFinalizer(marker, func(*[64]byte) { close(freed) })
	pad.AddProbe(gst.PadProbeTypeEventFlush, func(*gst.Pad, *gst.PadProbeInfo) gst.PadProbeReturn {
		runtime.KeepAlive(marker)
		return gst.PadProbeOK
	})
	return freed
}

// disableLockOrderTracking stops the deadlock detector recording lock order during the test.
// Its record keeps every bin whose lock it has ordered reachable.
func disableLockOrderTracking(t *testing.T) {
	t.Helper()

	var size int
	deadlock.Opts.WriteLocked(func() {
		size, deadlock.Opts.MaxMapSize = deadlock.Opts.MaxMapSize, 0
	})
	t.Cleanup(func() {
		deadlock.Opts.WriteLocked(func() { deadlock.Opts.MaxMapSize = size })
	})
}
