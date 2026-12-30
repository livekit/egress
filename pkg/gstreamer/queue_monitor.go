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
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/linkdata/deadlock"
	"go.uber.org/atomic"

	"github.com/livekit/protocol/logger"
)

const (
	// maxItemSpan caps the stream time one dropped item counts for, so a gap in the input is not taken for media.
	maxItemSpan = time.Second
	// maxPendingItems bounds what a monitor remembers of a queue that neither pushes its items nor ages them out.
	maxPendingItems = 4096
)

// LeakyQueueMonitor follows the items, each a buffer or a buffer list, through a leaky queue from probes on its pads.
// It holds no reference to the queue, so it outlives the queue without keeping it allocated.
type LeakyQueueMonitor struct {
	name    string
	maxTime time.Duration // the stream time the queue holds before it leaks, zero if it has no time limit
	eosSeen atomic.Bool

	mu      deadlock.Mutex
	stats   QueueStats
	pending []gst.ClockTime // times of the items in and neither out nor dropped, oldest first
}

// QueueStats is the flow through a leaky queue so far, counted in items.
type QueueStats struct {
	In  uint64
	Out uint64
	// Dropped counts the items known to be gone: overtaken by a later item, or older than the queue can hold.
	Dropped uint64
	// DroppedDuration is the stream time of the dropped items, each lasting until the item that came in after it.
	DroppedDuration time.Duration
}

// NewLeakyQueueMonitor creates a monitor for the given queue element and attaches
// pad probes to track its flow.
func NewLeakyQueueMonitor(name string, queue *gst.Element) *LeakyQueueMonitor {
	m := &LeakyQueueMonitor{
		name:    name,
		maxTime: queueMaxTime(queue),
	}
	items := gst.PadProbeTypeBuffer | gst.PadProbeTypeBufferList

	sinkPad := queue.GetStaticPad("sink")
	if sinkPad != nil {
		sinkPad.AddProbe(items, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			m.itemIn(itemTime(info))
			return gst.PadProbeOK
		})
	} else {
		logger.Warnw("failed to get sink pad for queue monitor", nil, "queue", name)
	}

	srcPad := queue.GetStaticPad("src")
	if srcPad != nil {
		srcPad.AddProbe(items, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			m.itemOut(itemTime(info))
			return gst.PadProbeOK
		})
		srcPad.AddProbe(gst.PadProbeTypeEventDownstream, func(pad *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			if event := info.GetEvent(); event != nil && event.Type() == gst.EventTypeEOS {
				if !m.eosSeen.Swap(true) {
					m.settle()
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

func queueMaxTime(queue *gst.Element) time.Duration {
	value, err := queue.GetProperty("max-size-time")
	if err != nil {
		return 0
	}
	maxTime, _ := value.(uint64)
	return time.Duration(maxTime)
}

// itemTime returns the time of the probed item: the decode time of its first buffer, else its presentation time.
func itemTime(info *gst.PadProbeInfo) gst.ClockTime {
	if info.Type()&gst.PadProbeTypeBufferList == 0 {
		return bufferTime(info.GetBuffer())
	}

	t := gst.ClockTimeNone
	if list := info.GetBufferList(); list != nil {
		// ForEach lends the buffer, where GetBufferAt would hold a reference to it until collected
		list.ForEach(func(buffer *gst.Buffer, _ uint) bool {
			t = bufferTime(buffer)
			return false
		})
	}
	return t
}

func bufferTime(buffer *gst.Buffer) gst.ClockTime {
	if buffer == nil {
		return gst.ClockTimeNone
	}
	if t := buffer.DecodingTimestamp(); t != gst.ClockTimeNone {
		return t
	}
	return buffer.PresentationTimestamp()
}

func (m *LeakyQueueMonitor) itemIn(t gst.ClockTime) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.stats.In++
	// the queue leaks for what it holds before it takes an item, so the item's own time ages nothing
	m.dropLocked(m.agedLocked())
	m.pending = append(m.pending, t)

	m.discardLocked(len(m.pending) - maxPendingItems)
}

func (m *LeakyQueueMonitor) itemOut(t gst.ClockTime) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.stats.Out++
	for i, queued := range m.pending {
		if queued == t {
			// the queue is first in, first out, so what is ahead of the item it pushes is gone
			m.dropLocked(i)
			m.discardLocked(1)
			return
		}
	}
}

// agedLocked counts the oldest pending items that are too far behind the newest for the queue to still hold them.
func (m *LeakyQueueMonitor) agedLocked() int {
	if m.maxTime == 0 || len(m.pending) == 0 {
		return 0
	}
	newest := m.pending[len(m.pending)-1]
	if newest == gst.ClockTimeNone {
		return 0
	}

	aged := 0
	for i, t := range m.pending {
		if t == gst.ClockTimeNone {
			continue
		}
		if t > newest || time.Duration(newest-t) <= 2*m.maxTime {
			break
		}
		aged = i + 1
	}
	return aged
}

// dropLocked counts the n oldest pending items as dropped. An item after them is still pending.
func (m *LeakyQueueMonitor) dropLocked(n int) {
	for i := 0; i < n; i++ {
		m.stats.Dropped++
		m.stats.DroppedDuration += itemSpan(m.pending[i], m.pending[i+1])
	}
	m.discardLocked(n)
}

// discardLocked forgets the n oldest pending items and keeps the list's capacity.
func (m *LeakyQueueMonitor) discardLocked(n int) {
	if n > 0 {
		m.pending = m.pending[:copy(m.pending, m.pending[n:])]
	}
}

// itemSpan is the stream time from an item to the one after it, zero if either is untimed or they are out of order.
func itemSpan(t, next gst.ClockTime) time.Duration {
	if t == gst.ClockTimeNone || next == gst.ClockTimeNone || next <= t {
		return 0
	}
	return min(time.Duration(next-t), maxItemSpan)
}

// settle counts what is still pending as dropped: the queue pushes nothing more once it has passed EOS on.
func (m *LeakyQueueMonitor) settle() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if n := len(m.pending); n > 0 {
		m.dropLocked(n - 1)
		m.stats.Dropped++
		m.pending = nil
	}
}

// Snapshot returns the flow through the queue so far. It is safe to call from any goroutine.
func (m *LeakyQueueMonitor) Snapshot() QueueStats {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.stats
}

const LeakyQueueStatsMessage = "LeakyQueueStats"

func (m *LeakyQueueMonitor) postEOSStats(queue *gst.Element) {
	if queue == nil {
		return
	}
	stats := m.Snapshot()
	dropped := uint64(0)
	if stats.Out <= stats.In {
		dropped = stats.In - stats.Out
	}

	st := gst.NewStructure(LeakyQueueStatsMessage)
	err := st.SetValue("queue", m.name)
	if err != nil {
		logger.Debugw("failed to set queue name", err, "queue", m.name)
		return
	}
	err = st.SetValue("in", stats.In)
	if err != nil {
		logger.Debugw("failed to set in count", err, "queue", m.name)
		return
	}
	err = st.SetValue("out", stats.Out)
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

// LossPoint is where a leaky queue sits relative to the mix, which decides whose media its drops take.
type LossPoint string

const (
	// LossPointTrack is ahead of the mix, where a drop takes one track's media.
	LossPointTrack LossPoint = "track_queue"
	// LossPointShared is past the mix and ahead of the split, where a drop takes it from every output fed there.
	LossPointShared LossPoint = "post_mixer"
	// LossPointOutput is past the split, where a drop takes it from one output or one of its destinations.
	LossPointOutput LossPoint = "output"
)

// QueueTag records where a leaky queue sits in the pipeline and what it carries.
type QueueTag struct {
	Point LossPoint
	// Kind is the source bin the media comes from, audio or video. It is empty once the two are muxed.
	Kind string
	// Track is the bin a queue ahead of the mix is in, <trackID>_<n> for a track.
	Track string
	// Output is the sink bin a queue past the split feeds.
	Output string
	// Destination is the stream a queue past the split feeds, when its output has several.
	Destination string
}

// QueueLoss is what a leaky queue has dropped so far.
type QueueLoss struct {
	QueueTag
	QueueStats
	Queue string
}

// QueueMonitors holds the monitor of every leaky queue a pipeline has built, whether the queue is still there or not.
type QueueMonitors struct {
	mu     deadlock.Mutex
	queues []taggedMonitor
}

type taggedMonitor struct {
	tag     QueueTag
	monitor *LeakyQueueMonitor
}

func (q *QueueMonitors) add(tag QueueTag, monitor *LeakyQueueMonitor) {
	if q == nil || monitor == nil {
		return
	}

	q.mu.Lock()
	q.queues = append(q.queues, taggedMonitor{tag: tag, monitor: monitor})
	q.mu.Unlock()
}

// Losses returns what each queue has dropped so far.
func (q *QueueMonitors) Losses() []QueueLoss {
	if q == nil {
		return nil
	}

	q.mu.Lock()
	queues := q.queues
	q.mu.Unlock()

	losses := make([]QueueLoss, 0, len(queues))
	for _, tagged := range queues {
		losses = append(losses, QueueLoss{
			QueueTag:   tagged.tag,
			QueueStats: tagged.monitor.Snapshot(),
			Queue:      tagged.monitor.Name(),
		})
	}
	return losses
}
