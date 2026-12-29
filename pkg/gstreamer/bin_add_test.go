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
	"testing"
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

// The tee pushes through a request pad from the moment the pad is linked, and a sink bin added to a running pipeline
// must take those buffers without failing the stream for its siblings.
func TestAddSinkBinWhileStreaming(t *testing.T) {
	gst.Init(nil)
	f := newResetFixture(t, newTestSink(t, "fakesink"))

	// hold the caller that links the tee's new pad until buffers have crossed it
	var pushes atomic.Int64
	var crossed atomic.Bool
	tee := f.parent.elements[len(f.parent.elements)-1]
	_, err := tee.Connect("pad-added", func(_ *gst.Element, pad *gst.Pad) {
		pad.AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
			pushes.Inc()
			return gst.PadProbeOK
		})
		_, _ = pad.Connect("linked", func() {
			// the second push from here starts after the link
			seen := pushes.Load()
			for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if pushes.Load() >= seen+2 {
					crossed.Store(true)
					return
				}
			}
		})
	})
	require.NoError(t, err)

	added := f.parent.NewBin("added")
	queue, err := BuildQueue("added_queue", 0, true)
	require.NoError(t, err)
	require.NoError(t, added.AddElements(queue, newTestSink(t, "fakesink")))
	var received atomic.Int64
	added.AddOnInput(func(string) BufferFunc {
		return func() { received.Inc() }
	})
	require.NoError(t, f.parent.AddSinkBin(added))

	f.requireFlow(t)
	require.Eventually(t, func() bool { return received.Load() > 10 }, 5*time.Second, time.Millisecond,
		"added sink bin receives no data")
	require.True(t, crossed.Load(), "precondition: buffers cross the tee's new pad while it is linked")
}
