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
	"github.com/go-gst/go-gst/gst"
	"go.uber.org/atomic"

	"github.com/livekit/protocol/logger"
)

// LeakyQueueMonitor counts the buffers and buffer lists into and out of a leaky queue from probes on its pads.
// It holds no reference to the queue, so it outlives the queue without keeping it allocated.
type LeakyQueueMonitor struct {
	name     string
	inCount  atomic.Uint64
	outCount atomic.Uint64
	eosSeen  atomic.Bool
}

// QueueStats is the flow through a leaky queue so far, a buffer list counting as one item.
type QueueStats struct {
	In  uint64
	Out uint64
}

// Dropped is what the queue has taken in and not passed on, what it still holds included.
func (s QueueStats) Dropped() uint64 {
	return s.In - s.Out
}

// NewLeakyQueueMonitor creates a monitor for the given queue element and attaches
// pad probes to track buffer flow.
func NewLeakyQueueMonitor(name string, queue *gst.Element) *LeakyQueueMonitor {
	m := &LeakyQueueMonitor{
		name: name,
	}
	items := gst.PadProbeTypeBuffer | gst.PadProbeTypeBufferList

	sinkPad := queue.GetStaticPad("sink")
	if sinkPad != nil {
		sinkPad.AddProbe(items, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
			m.inCount.Inc()
			return gst.PadProbeOK
		})
	} else {
		logger.Warnw("failed to get sink pad for queue monitor", nil, "queue", name)
	}

	srcPad := queue.GetStaticPad("src")
	if srcPad != nil {
		srcPad.AddProbe(items, func(_ *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
			m.outCount.Inc()
			return gst.PadProbeOK
		})
		srcPad.AddProbe(gst.PadProbeTypeEventDownstream, func(pad *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			if event := info.GetEvent(); event != nil && event.Type() == gst.EventTypeEOS {
				if !m.eosSeen.Swap(true) {
					m.postEOSStats(pad.GetParentElement())
				}
				return gst.PadProbeRemove
			}
			return gst.PadProbeOK
		})
	} else {
		logger.Warnw("failed to get src pad for queue monitor", nil, "queue", name)
	}

	return m
}

// Snapshot returns the flow through the queue so far. It is safe to call from any goroutine.
func (m *LeakyQueueMonitor) Snapshot() QueueStats {
	// an item is counted in before it is counted out, so reading in this order keeps In at or above Out
	out := m.outCount.Load()
	return QueueStats{
		In:  m.inCount.Load(),
		Out: out,
	}
}

const LeakyQueueStatsMessage = "LeakyQueueStats"

func (m *LeakyQueueMonitor) postEOSStats(queue *gst.Element) {
	if queue == nil {
		return
	}
	inCount := m.inCount.Load()
	outCount := m.outCount.Load()
	dropped := uint64(0)
	if outCount <= inCount {
		dropped = inCount - outCount
	}

	st := gst.NewStructure(LeakyQueueStatsMessage)
	err := st.SetValue("queue", m.name)
	if err != nil {
		logger.Debugw("failed to set queue name", err, "queue", m.name)
		return
	}
	err = st.SetValue("in", inCount)
	if err != nil {
		logger.Debugw("failed to set in count", err, "queue", m.name)
		return
	}
	err = st.SetValue("out", outCount)
	if err != nil {
		logger.Debugw("failed to set out count", err, "queue", m.name)
		return
	}
	err = st.SetValue("dropped", dropped)
	if err != nil {
		logger.Debugw("failed to set dropped count", err, "queue", m.name)
		return
	}
	msg := gst.NewElementMessage(queue, st)
	if msg == nil {
		logger.Debugw("failed to build leaky queue stats message", nil, "queue", m.name)
		return
	}
	if ok := queue.PostMessage(msg); !ok {
		logger.Debugw("failed to post leaky queue stats message", nil, "queue", m.name)
	}
}

// Name returns the name of the monitored queue
func (m *LeakyQueueMonitor) Name() string {
	return m.name
}
