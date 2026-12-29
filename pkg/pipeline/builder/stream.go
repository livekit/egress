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

package builder

import (
	"fmt"
	"runtime"
	"time"

	"github.com/frostbyte73/core"
	"github.com/go-gst/go-gst/gst"
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/logging"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils"
)

const (
	livenessPollInterval = 5 * time.Second
	livenessIdleTimeout  = 30 * time.Second
	// Minimum OutBytesTotal growth between two polls to count as real streaming
	// progress. This filters RTMP chunk and control-message traffic that a single
	// connect/publish/reconnect attempt produces (a few hundred to ~1 KB of
	// WindowAckSize, SetPeerBandwidth, connect, releaseStream, FCPublish,
	// createStream, publish chunks) — without it, a rapid publish-reject loop
	// could occasionally cross the threshold across a poll boundary and falsely
	// reset disconnectedAt. Note that rtmp2sink's OutBytesTotal does not count
	// the raw RTMP handshake (C0/C1/C2), so the noise we filter here is the
	// chunk-control floor of an attempt, not the handshake itself.
	//
	// 4 KiB sits comfortably above typical per-attempt control bytes (~500B–1.5KB)
	// and well below even a 32 kbps audio-only stream's per-poll growth (~20 KB),
	// keeping margin on both sides without eating into low-bitrate headroom.
	livenessProgressThreshold = 4 * 1024

	// silentAfter is how long a stream that has delivered may write nothing before it is delivery-stalled
	silentAfter = 10 * time.Second

	// firstBytesPollInterval is how often an SRT stream that has sent nothing is asked for its sent bytes
	firstBytesPollInterval = 500 * time.Millisecond
)

type StreamBin struct {
	Bin        *gstreamer.Bin
	OutputType types.OutputType

	latency time.Duration
}

type Stream struct {
	Conf *config.Stream
	Bin  *gstreamer.Bin

	parent         *gstreamer.Bin
	outputType     types.OutputType
	queueMonitor   *gstreamer.LeakyQueueMonitor
	sink           *gst.Element
	keyframes      *atomic.Uint64
	firstMedia     *core.Fuse
	reconnections  atomic.Int32
	disconnectedAt atomic.Time

	// liveness monitor — detects silently-wedged sinks that stop emitting both data and errors.
	//
	// We track OutBytesTotal (not OutBytesAcked) because the latter only advances when
	// the peer sends RTMP Acknowledgement messages, which is peer-dependent: a server
	// with a large ack window (e.g. some CDNs) may not ack for many seconds even when
	// streaming is healthy. OutBytesTotal grows whenever rtmp2sink writes chunks to
	// the socket; TCP backpressure ensures it stalls under the same failure modes we
	// care about (TCP wedge, internal sink wedge, remote close).
	lastOutBytesTotal int64
	lastProgressAt    atomic.Time
	// monitorObservedProgress flips to true the first time the monitor sees byte
	// growth above livenessProgressThreshold between two ticks — i.e. real
	// streaming progress, not just RTMP chunk/control traffic from a single
	// connect/publish/reconnect attempt. It is the historical signal used in
	// Reset's bad-URL fast-fail check; once set, it stays set.
	monitorObservedProgress atomic.Bool
	livenessFailed          atomic.Bool
	monitorStarted          core.Fuse
	monitorStop             core.Fuse
}

func BuildStreamBin(pipeline *gstreamer.Pipeline, p *config.PipelineConfig, o *config.StreamConfig) (*StreamBin, error) {
	b := pipeline.NewBin(streamBinName)

	var mux *gst.Element
	var err error
	switch o.OutputType {
	case types.OutputTypeRTMP:
		mux, err = gst.NewElement("flvmux")
		if err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err = mux.SetProperty("streamable", true); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err = mux.SetProperty("skip-backwards-streams", true); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		// add latency to give time for flvmux to receive and order packets from both streams
		if err = mux.SetProperty("latency", uint64(p.Latency.PipelineLatency)); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}

		b.SetGetSrcPad(func(name string) *gst.Pad {
			return mux.GetRequestPad(name)
		})

	case types.OutputTypeSRT:
		mux, err = gst.NewElement("mpegtsmux")
		if err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err = mux.SetProperty("latency", uint64(p.Latency.PipelineLatency)); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}

	default:
		err = errors.ErrInvalidInput("output type")
	}
	if err != nil {
		return nil, err
	}

	tee, err := gst.NewElement("tee")
	if err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}
	if err = tee.SetProperty("allow-not-linked", true); err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}

	if err = b.AddElements(mux, tee); err != nil {
		return nil, err
	}

	sb := &StreamBin{
		Bin:        b,
		OutputType: o.OutputType,
		latency:    p.Latency.PipelineLatency,
	}

	return sb, nil
}

func (sb *StreamBin) BuildStream(stream *config.Stream, framerate int32) (*Stream, error) {
	stream.Name = utils.NewGuid("")
	b, err := sb.Bin.NewIsolatedBin(stream.Name)
	if err != nil {
		return nil, err
	}

	queue, queueMonitor, err := b.BuildLeakyQueue(fmt.Sprintf("queue_%s", stream.Name), sb.latency, gstreamer.QueueTag{
		Point:       gstreamer.LossPointOutput,
		Output:      sb.Bin.GetName(),
		Destination: stream.Name,
	})
	if err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}

	// the proxy pad's chain functions are never released, so they hold these and nothing else of the stream
	keyframes, failed, firstMedia := &atomic.Uint64{}, &atomic.Bool{}, &core.Fuse{}

	ss := &Stream{
		Conf:         stream,
		Bin:          b,
		parent:       sb.Bin,
		outputType:   sb.OutputType,
		queueMonitor: queueMonitor,
		keyframes:    keyframes,
		firstMedia:   firstMedia,
	}

	var sink *gst.Element
	switch sb.OutputType {
	case types.OutputTypeRTMP:
		sink, err = gst.NewElementWithName("rtmp2sink", fmt.Sprintf("rtmp2sink_%s", stream.Name))
		if err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err = sink.Set("location", stream.ParsedUrl); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err = sink.SetProperty("async-connect", false); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}

	case types.OutputTypeSRT:
		sink, err = gst.NewElementWithName("srtsink", fmt.Sprintf("srtsink_%s", stream.Name))
		if err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err = sink.SetProperty("uri", stream.DialUrl); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err = sink.SetProperty("wait-for-connection", false); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}

	default:
		return nil, errors.ErrInvalidInput("output type")
	}

	// GstBaseSink properties
	if err = sink.SetProperty("async", false); err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}
	if err = sink.SetProperty("sync", false); err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}
	if err = b.AddElements(queue, sink); err != nil {
		return nil, err
	}
	ss.sink = sink

	// add a proxy pad between the queue and sink to prevent errors from propagating upstream
	b.SetLinkFunc(func(_ []*gst.Element) error {
		proxy := gst.NewGhostPad(fmt.Sprintf("proxy_%s", stream.Name), sink.GetStaticPad("sink"))
		proxy.Ref()
		proxy.ActivateMode(gst.PadModePush, true)

		switch sb.OutputType {
		case types.OutputTypeRTMP:
			videoFrameDuration := uint64(1000000000 / framerate)
			proxy.SetChainFunction(func(self *gst.Pad, _ *gst.Object, buffer *gst.Buffer) gst.FlowReturn {
				buffer.Ref()

				if uint64(buffer.Duration())-videoFrameDuration < 2 && !buffer.HasFlags(gst.BufferFlagDeltaUnit) {
					// non-delta video frame
					keyframes.Inc()
				}
				awaited := !firstMedia.IsBroken() && !buffer.HasFlags(gst.BufferFlagHeader)

				links, _ := self.GetInternalLinks()
				if len(links) != 1 {
					return gst.FlowNotLinked
				}
				flow := links[0].Push(buffer)
				if awaited && flow == gst.FlowOK {
					// rtmp2sink takes media only once the peer has accepted the publish
					firstMedia.Break()
				}
				if flow == gst.FlowEOS {
					return gst.FlowEOS
				}
				return gst.FlowOK
			})

			// flvmux pushes its codec data and end-of-stream tags as buffer lists
			proxy.SetChainListFunction(func(self *gst.Pad, _ *gst.Object, list *gst.BufferList) gst.FlowReturn {
				list.Ref()

				links, _ := self.GetInternalLinks()
				switch {
				case len(links) != 1:
					return gst.FlowNotLinked
				case links[0].PushList(list) == gst.FlowEOS:
					return gst.FlowEOS
				default:
					return gst.FlowOK
				}
			})

		case types.OutputTypeSRT:
			proxy.SetChainListFunction(func(self *gst.Pad, _ *gst.Object, list *gst.BufferList) gst.FlowReturn {
				list.Ref()
				if failed.Load() {
					return gst.FlowOK
				}

				links, _ := self.GetInternalLinks()
				if len(links) != 1 {
					return gst.FlowNotLinked
				}

				switch links[0].PushList(list) {
				case gst.FlowEOS:
					return gst.FlowEOS
				case gst.FlowError:
					failed.Store(true)
					return gst.FlowOK
				default:
					return gst.FlowOK
				}
			})
		}

		// link queue to sink
		if padReturn := queue.GetStaticPad("src").Link(proxy.Pad); padReturn != gst.PadLinkOK {
			return errors.ErrPadLinkFailed(queue.GetName(), "proxy", padReturn.String())
		}
		return nil
	})

	return ss, nil
}

func (s *Stream) Reset(streamErr error) (bool, error) {
	if s.livenessFailed.Load() {
		return false, nil
	}

	var outBytesAcked uint64
	if stats, ok := s.Stats(); ok {
		outBytesAcked = stats.OutBytesAcked
	}

	// First-error fast-fail for bad URL / bad key. Requires *both* signals to
	// agree that no real communication happened: the peer hasn't acked anything,
	// and the liveness monitor has never observed a real-progress tick.
	//
	// Note: this still has a small blind spot — a stream that flows healthy
	// media but is disconnected *before* the monitor's first 5s tick will hit
	// this fast-fail path if the peer also hasn't acked yet. That's acceptable;
	// the alternative (use OutBytesTotal > threshold at reset time) would
	// misclassify bad-URL cases that get past handshake before the publish
	// command is rejected.
	if s.reconnections.Load() == 0 && outBytesAcked == 0 && !s.monitorObservedProgress.Load() {
		return false, nil
	}

	if s.disconnectedAt.Load().IsZero() {
		s.disconnectedAt.Store(time.Now())
	} else if time.Since(s.disconnectedAt.Load()) > livenessIdleTimeout {
		return false, nil
	}

	s.reconnections.Inc()
	logger.Warnw("resetting stream", streamErr, "url", s.Conf.RedactedUrl)

	if err := s.parent.ResetSinkBin(s.Bin.GetName()); err != nil {
		return false, err
	}

	return true, nil
}

const (
	outBytesTotal = "out-bytes-total"
	outBytesAcked = "out-bytes-acked"
	inBytesTotal  = "in-bytes-total"
	inBytesAcked  = "in-bytes-acked"
	srtBytesSent  = "bytes-sent-total"
)

func (s *Stream) Stats() (*logging.StreamStats, bool) {
	structure, err := s.sink.GetProperty("stats")
	if err != nil || structure == nil {
		return nil, false
	}

	stats := structure.(*gst.Structure).Values()
	if stats == nil {
		return nil, false
	}

	streamStats := &logging.StreamStats{
		Timestamp: time.Now().Format(time.DateTime),
	}

	switch s.outputType {
	case types.OutputTypeRTMP:
		streamStats.Keyframes = s.keyframes.Load()
		streamStats.OutBytesTotal = tryUInt64(stats, outBytesTotal)
		streamStats.OutBytesAcked = tryUInt64(stats, outBytesAcked)
		streamStats.InBytesTotal = tryUInt64(stats, inBytesTotal)
		streamStats.InBytesAcked = tryUInt64(stats, inBytesAcked)
	case types.OutputTypeSRT:
		streamStats.OutBytesTotal = tryUInt64(stats, srtBytesSent)
	default:
		return nil, false
	}

	return streamStats, true
}

// OnFirstOutput has f run once, when the destination first takes media: an RTMP sink accepting a media buffer on a
// publishing connection, or an SRT sink reporting bytes sent. It does not run once the stream's monitor is stopped.
func (s *Stream) OnFirstOutput(f func()) {
	switch s.outputType {
	case types.OutputTypeRTMP:
		go func() {
			select {
			case <-s.firstMedia.Watch():
				f()
			case <-s.monitorStop.Watch():
			}
		}()
	case types.OutputTypeSRT:
		go pollFirstBytes(firstBytesPollInterval, s.monitorStop.Watch(), s.srtBytesSent, f)
	}
}

// pollFirstBytes calls f once sent reports bytes, and gives up when stop closes.
func pollFirstBytes(interval time.Duration, stop <-chan struct{}, sent func() uint64, f func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if sent() > 0 {
				f()
				return
			}
		}
	}
}

// srtBytesSent is the buffer content srtsink has sent; SRT control traffic is not counted in it.
func (s *Stream) srtBytesSent() uint64 {
	stats, err := s.sink.GetProperty("stats")
	if err != nil {
		return 0
	}
	structure, ok := stats.(*gst.Structure)
	if !ok || structure == nil {
		return 0
	}
	value, err := structure.GetValue(srtBytesSent)
	// the value is read from memory that structure owns
	runtime.KeepAlive(structure)
	if err != nil {
		return 0
	}
	sent, _ := value.(uint64)
	return sent
}

// QueueMonitor returns the monitor of the stream's queue, which stays readable once the stream is gone.
func (s *Stream) QueueMonitor() *gstreamer.LeakyQueueMonitor {
	return s.queueMonitor
}

// StartMonitor begins polling the sink for outbound progress. If OutBytesTotal
// fails to grow beyond livenessProgressThreshold for livenessIdleTimeout, the
// monitor posts a synthetic error on the sink element so the existing error
// path tears the stream down.

func (s *Stream) StartMonitor() {
	s.monitorStarted.Once(func() {
		s.lastProgressAt.Store(time.Now())
		go s.runMonitor()
	})
}

// StopMonitor signals the monitor goroutine to exit. Idempotent and safe to
// call before StartMonitor — runMonitor's first select observes the broken
// fuse and returns.
func (s *Stream) StopMonitor() {
	s.monitorStop.Break()
}

func (s *Stream) runMonitor() {
	ticker := time.NewTicker(livenessPollInterval)
	defer ticker.Stop()

	stop := s.monitorStop.Watch()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if s.livenessFailed.Load() {
				return
			}
			s.checkLiveness()
		}
	}
}

type livenessAction int

const (
	livenessActionNone livenessAction = iota
	livenessActionRealProgress
	livenessActionFail
)

// evaluateLiveness returns the action a poll tick should take given the byte counters
// and the timestamp of the last observed real progress. Pure so it can be unit-tested
// without GStreamer.
func evaluateLiveness(current, last int64, lastProgressAt, now time.Time) livenessAction {
	if current-last > livenessProgressThreshold {
		return livenessActionRealProgress
	}
	if current == 0 {
		// rtmp2sink hasn't connected yet (or stats just got reset by a SetState(NULL));
		// leave the liveness clock alone so the error-driven path owns startup failures.
		return livenessActionNone
	}
	if now.Sub(lastProgressAt) > livenessIdleTimeout {
		return livenessActionFail
	}
	return livenessActionNone
}

func (s *Stream) checkLiveness() {
	stats, ok := s.Stats()
	if !ok {
		return
	}
	s.applyLiveness(int64(stats.OutBytesTotal), time.Now())
}

func (s *Stream) applyLiveness(current int64, now time.Time) {
	last := s.lastOutBytesTotal
	s.lastOutBytesTotal = current

	switch evaluateLiveness(current, last, s.lastProgressAt.Load(), now) {
	case livenessActionRealProgress:
		s.lastProgressAt.Store(now)
		s.monitorObservedProgress.Store(true)
		s.reconnections.Store(0)
		s.disconnectedAt.Store(time.Time{})
	case livenessActionFail:
		s.livenessFailed.Store(true)
		err := fmt.Errorf("no outbound progress for %s", livenessIdleTimeout)
		logger.Warnw("stream liveness check failed", err, "url", s.Conf.RedactedUrl)
		s.sink.Error("stream wedged", err)
	}
}

// DeliveryStalled reports since when the stream has not been delivering, and why. A stream that has not delivered
// yet is not stalled.
func (s *Stream) DeliveryStalled(now time.Time) (time.Time, string) {
	if t := s.disconnectedAt.Load(); !t.IsZero() {
		return t, "disconnected"
	}
	if s.monitorObservedProgress.Load() {
		if t := s.lastProgressAt.Load(); now.Sub(t) > silentAfter {
			return t, "silent"
		}
	}
	return time.Time{}, ""
}

// sink stats sometimes returns strings instead of uint64
func tryUInt64(stats map[string]interface{}, key string) uint64 {
	switch val := stats[key].(type) {
	case uint64:
		return val
	default:
		logger.Infow(fmt.Sprintf("unexpected type for %s", key),
			"type", fmt.Sprintf("%T", val),
			"value", val,
		)
		return 0
	}
}
