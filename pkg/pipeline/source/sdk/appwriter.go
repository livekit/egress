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

package sdk

import (
	"io"
	"net"
	"sync"
	"time"

	"github.com/frostbyte73/core"
	"github.com/go-gst/go-gst/gst"
	"github.com/go-gst/go-gst/gst/app"
	"github.com/linkdata/deadlock"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/logging"
	"github.com/livekit/egress/pkg/pipeline/tempo"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/media-sdk/jitter"
	"github.com/livekit/mediatransportutil/pkg/codec"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/server-sdk-go/v2/pkg/synchronizer"
)

const (
	errBufferTooSmall       = "buffer too small"
	discontinuityTolerance  = 500 * time.Millisecond
	pipelineCheckInterval   = 5 * time.Second
	cSamplesQueueDepth      = 100
	audioSampleDuration     = 20 * time.Millisecond
	drainingTimeout         = time.Second * 3
	unsubscribedGracePeriod = time.Second * 2
	// ends the tail silence fill before drainingTimeout lets start() send EOS mid-push
	tailFillBudget = time.Second * 2

	// Threshold of consecutive FlowFlushing returns before the writer gives up
	// and drains. ~2 seconds of 20ms audio packets.
	flushingThreshold = 100

	// mp4mux and webmmux refuse video narrower or shorter than this
	minMuxedVideoDimension = 16
)

var (
	errFlowFlushingThreshold = errors.New("persistent FlowFlushing detected")
	errTailFillBudget        = errors.New("tail fill budget exceeded")
)

type sampleItem struct {
	sample []jitter.ExtPacket
	next   *sampleItem
}

type AppWriter struct {
	conf *config.PipelineConfig

	logger    logger.Logger
	csvLogger *logging.CSVLogger[logging.TrackStats]
	drift     atomic.Duration
	maxDrift  atomic.Duration

	pub         lksdk.TrackPublication
	track       *webrtc.TrackRemote
	codec       types.MimeType
	src         *app.Source
	startTime   time.Time
	trackSource *config.TrackSource

	buffer *jitter.Buffer

	samplesHead *sampleItem
	samplesTail *sampleItem
	samplesLen  int
	samplesLock deadlock.Mutex
	samplesCond *sync.Cond

	translator Translator
	callbacks  *gstreamer.Callbacks
	sendPLI    func()
	keyframes  *keyframeRequester

	// a/v sync
	sync            synchronizer.Sync
	trackSync       synchronizer.TrackSync
	driftHandler    DriftHandler
	driftReanchorer synchronizer.DriftBaselineReanchorer
	resetRequested  atomic.Bool

	opusPassthrough  bool
	videoPassthrough bool // set once the pipeline is playing
	gapFiller        OpusGapFiller
	rtpFiller        *RTPGapFiller // set when the tempo pacer resamples this track

	lastPTS              time.Duration
	lastPipelineCheckPTS time.Duration
	initialized          bool

	// state
	buildReady               core.Fuse
	active                   atomic.Bool
	lastReceived             atomic.Time
	lastPushed               atomic.Time
	playing                  core.Fuse
	addedToPipeline          core.Fuse
	draining                 core.Fuse
	unsubscribed             core.Fuse
	endStreamSignaled        core.Fuse
	endStreamSourceProcessed core.Fuse
	endStreamProcessed       core.Fuse
	finished                 core.Fuse
	statsDone                core.Fuse // broken when logStats returns
	stats                    appWriterStats

	// consecutive FlowFlushing returns from PushBuffer
	flushingCount int

	// diagnostics, set on unexpected flushing when pushing packets to the pipeline
	flushDotRequested atomic.Bool

	// ensure selector/bin removal is only triggered once on terminal read errors
	removalRequested atomic.Bool

	tpLock       deadlock.RWMutex
	timeProvider gstreamer.TimeProvider
}

type appWriterStats struct {
	packetsDropped atomic.Uint64
}

type DriftHandler interface {
	SetDrift(t time.Duration)
	Processed() time.Duration
	OnReset(cb func())
	Stats() tempo.Stats
}

func NewAppWriter(
	conf *config.PipelineConfig,
	track *webrtc.TrackRemote,
	pub lksdk.TrackPublication,
	rp *lksdk.RemoteParticipant,
	ts *config.TrackSource,
	syncEngine synchronizer.Sync,
	driftHandler DriftHandler,
	callbacks *gstreamer.Callbacks,
) (*AppWriter, error) {
	w := &AppWriter{
		conf:         conf,
		logger:       logger.GetLogger().WithValues("trackID", track.ID(), "kind", track.Kind().String()),
		track:        track,
		pub:          pub,
		codec:        ts.MimeType,
		src:          ts.AppSrc,
		trackSource:  ts,
		callbacks:    callbacks,
		sync:         syncEngine,
		trackSync:    syncEngine.AddTrack(track, rp.SID()),
		driftHandler: driftHandler,
		timeProvider: gstreamer.NopTimeProvider(),
	}
	w.samplesCond = sync.NewCond(&w.samplesLock)
	w.opusPassthrough = conf.OpusPassthrough(ts.MimeType)

	ts.OnKeyframeRequired = w.onKeyframeRequired
	ts.OnKeyframeRequested = w.onKeyframeRequested
	ts.OnKeyframeReceived = w.onKeyframeReceived

	if conf.Debug.EnableTrackLogging {
		csvLogger, err := logging.NewCSVLogger[logging.TrackStats](track.ID())
		if err != nil {
			logger.Errorw("failed to create csv logger", err)
		} else {
			w.csvLogger = csvLogger
		}
	}

	// Wire OnSenderReport whenever any consumer needs it: the sync engine, the
	// tempo controller's drift handler, or track logging. Registering it
	// unconditionally for the legacy synchronizer is what routes drift to the
	// tempo controller instead of letting the synchronizer rebase audio PTS.
	if conf.EnableSyncEngine || w.driftHandler != nil || w.csvLogger != nil {
		w.trackSync.OnSenderReport(func(drift time.Duration) {
			w.updateDrift(drift)
			if w.driftHandler != nil {
				// the controller takes the legacy synchronizer's sign; the sync engine reports the opposite difference
				if conf.EnableSyncEngine {
					drift = -drift
				}
				w.driftHandler.SetDrift(drift)
			}
		})
	}
	if r, ok := w.trackSync.(synchronizer.DriftBaselineReanchorer); ok && w.driftHandler != nil {
		w.driftReanchorer = r
		w.driftHandler.OnReset(func() { w.resetRequested.Store(true) })
	}

	var depacketizer rtp.Depacketizer
	switch ts.MimeType {
	case types.MimeTypeOpus:
		depacketizer = &codecs.OpusPacket{}
		w.translator = NewNullTranslator()
		if w.shouldHandleDiscontinuity() {
			w.rtpFiller = NewRTPGapFiller(ts.MimeType, ts.ClockRate)
		}

	case types.MimeTypePCMU, types.MimeTypePCMA:
		depacketizer = &G711Packet{}
		w.translator = NewNullTranslator()
		if w.shouldHandleDiscontinuity() {
			w.rtpFiller = NewRTPGapFiller(ts.MimeType, ts.ClockRate)
		}

	case types.MimeTypeH264:
		depacketizer = &codecs.H264Packet{}
		w.translator = NewNullTranslator()

	case types.MimeTypeH265:
		depacketizer = &h265Packet{}
		w.translator = NewNullTranslator()

	case types.MimeTypeVP8:
		depacketizer = &codecs.VP8Packet{}
		w.translator = NewVP8Translator(w.logger)

	case types.MimeTypeVP9:
		depacketizer = &codecs.VP9Packet{}
		w.translator = NewNullTranslator()

	case types.MimeTypeAV1:
		depacketizer = &codecs.AV1Depacketizer{}
		w.translator = NewNullTranslator()

	default:
		return nil, errors.ErrNotSupported(string(ts.MimeType))
	}

	opts := []jitter.Option{jitter.WithLogger(w.logger)}

	// Audio tracks have no keyframe concept; sendPLI is a no-op for them so
	// every call site can invoke it unconditionally.
	w.sendPLI = func() {}
	if track.Kind() == webrtc.RTPCodecTypeVideo {
		w.keyframes = newKeyframeRequester(time.Second, func() { rp.WritePLI(track.SSRC()) })
		w.sendPLI = w.keyframes.RequestPLI
		opts = append(opts, jitter.WithPacketLossHandler(func(uint64, uint64) { w.sendPLI() }))
	}

	w.buffer = jitter.NewBuffer(
		depacketizer,
		conf.Latency.JitterBufferLatency,
		w.onPacket,
		opts...,
	)
	go w.start()
	return w, nil
}

func (w *AppWriter) start() {
	w.startTime = time.Now()
	w.active.Store(true)
	if w.csvLogger != nil {
		go w.logStats()
	}

	go func() {
		<-w.callbacks.BuildReady
		w.buildReady.Once(func() {
			if !w.active.Load() {
				w.callbacks.OnTrackMuted(w.track.ID())
			}
		})
	}()

	go w.pushSamples()
	for !w.endStreamSignaled.IsBroken() {
		w.readNext()
	}
	w.drainJitterBuffer()

	select {
	case <-w.endStreamProcessed.Watch():
		w.logger.Debugw("endStreamProcessed fuse broken")
	case <-time.After(drainingTimeout):
		w.logger.Errorw("endStreamProcessed not broken after 3 seconds, bug in the draining logic!", nil,
			"endStreamSourceProcessed", w.endStreamSourceProcessed.IsBroken(),
			"playing", w.playing.IsBroken(),
			"addedToPipeline", w.addedToPipeline.IsBroken(),
			"active", w.active.Load(),
			"lastReceived", w.lastReceived.Load(),
			"lastPushed", w.lastPushed.Load(),
			"lastPTS", w.lastPTS,
		)
	}

	// clean up
	if w.shouldSendEOS() {
		if !w.playing.IsBroken() {
			// Linked into the pipeline but never reported PLAYING. Expect this to be
			// rare and confined to shutdown.
			w.logger.Warnw("appsrc never reported PLAYING, sending EOS anyway", nil,
				"active", w.active.Load(),
				"draining", w.draining.IsBroken(),
				"unsubscribed", w.unsubscribed.IsBroken(),
				"lastReceived", w.lastReceived.Load(),
			)
		}
		w.callbacks.OnEOSSent()
		flow := w.src.EndStream()
		if flow == gst.FlowFlushing {
			// a stuck appsrc refuses EOS, blocking EOS aggregation in the
			// mixer and freezing the shutdown - recover it and retry
			w.recoverFromFlushing()
			flow = w.src.EndStream()
		}
		if flow != gst.FlowOK {
			w.logger.Warnw("appsrc rejected EOS, pipeline may not reach EOS", nil, "flowReturn", flow.String())
		}
		if w.driftHandler != nil {
			w.logger.Debugw("processed drift", "drift", w.driftHandler.Processed())
		}
	}

	w.logger.Infow("writer finished", "stats", w.getStats(), "requestType", w.conf.RequestType)
	if w.csvLogger != nil {
		// the stats file is complete and closed before finished breaks
		<-w.statsDone.Watch()
		w.csvLogger.Write(w.getStats())
		w.csvLogger.Close()
	}

	if w.trackSource != nil {
		w.trackSource.OnKeyframeRequired = nil
		w.trackSource.OnKeyframeRequested = nil
		w.trackSource.OnKeyframeReceived = nil
	}
	if w.keyframes != nil {
		w.keyframes.Close()
	}

	w.finished.Break()
}

func (w *AppWriter) readNext() {
	_ = w.track.SetReadDeadline(time.Now().Add(time.Millisecond * 500))
	pkt, _, err := w.track.ReadRTP()
	if err != nil {
		w.handleReadError(err)
		return
	}

	receivedAt := time.Now()
	var packets []jitter.ExtPacket
	if !w.initialized {
		ready, dropped, done := w.trackSync.PrimeForStart(jitter.ExtPacket{ReceivedAt: receivedAt, Packet: pkt})
		if dropped > 0 {
			w.stats.packetsDropped.Add(uint64(dropped))
			w.sendPLI()
		}
		if !done || len(ready) == 0 {
			// done with no packets means the track was closed during priming
			return
		}
		w.initialized = true
		packets = ready
		w.lastReceived.Store(ready[len(ready)-1].ReceivedAt)
	} else {
		w.lastReceived.Store(receivedAt)
	}

	if !w.active.Swap(true) {
		// set track active
		w.logTrackState("track active")
		if w.buildReady.IsBroken() {
			w.callbacks.OnTrackUnmuted(w.track.ID())
		}
		w.sendPLI()
	}
	if len(packets) > 0 {
		w.buffer.PushExtPacketBatch(packets)
	} else {
		w.buffer.Push(pkt)
	}
}

func (w *AppWriter) handleReadError(err error) {
	var netErr net.Error
	switch {
	case w.draining.IsBroken():
		if !w.endStreamSignaled.IsBroken() {
			// Delayed drain in progress (Drain(false) was called, timer pending)
			if (errors.As(err, &netErr) && netErr.Timeout()) || err.Error() == errBufferTooSmall {
				// Keep reading until timer fires to preserve pipeline latency timeout
				return
			}
		}
		w.logger.Debugw("handleReadError, breaking endStreamSignaled", "error", err)
		// connection closed or EOF - no point in trying to read anymore
		w.endStreamSignaled.Break()
		w.notifyPushSamples()

	case errors.As(err, &netErr) && netErr.Timeout():
		lastRecv := w.lastReceived.Load()
		if lastRecv.IsZero() {
			lastRecv = w.startTime
		}

		// If track was unsubscribed and grace period elapsed, end the stream
		if w.unsubscribed.IsBroken() && time.Since(lastRecv) > unsubscribedGracePeriod {
			w.logger.Debugw("unsubscribed grace period elapsed, ending stream")
			w.ensureRemovedBeforeDrain()
			w.draining.Break()
			w.endStreamSignaled.Break()
			w.notifyPushSamples()
			return
		}

		if !w.active.Load() {
			return
		}
		if w.pub.IsMuted() || time.Since(lastRecv) > w.conf.Latency.JitterBufferLatency {
			// set track inactive
			w.logTrackState("track inactive")
			w.active.Store(false)
			if w.buildReady.IsBroken() {
				w.callbacks.OnTrackMuted(w.track.ID())
			}
		}

	case err.Error() == errBufferTooSmall:
		w.logger.Warnw("read error", err)

	default:
		// ensure selector switches before EOS propagation to avoid encoder errors
		w.ensureRemovedBeforeDrain()

		if !errors.Is(err, io.EOF) {
			w.logger.Errorw("could not read packet", err)
		} else {
			w.logger.Debugw("read EOF, signaling end of stream")
		}
		w.draining.Break()
		w.endStreamSignaled.Break()
		w.notifyPushSamples()
	}
}

func (w *AppWriter) SetTimeProvider(tp gstreamer.TimeProvider) {
	w.tpLock.Lock()
	if tp == nil {
		tp = gstreamer.NopTimeProvider()
	}
	w.timeProvider = tp
	w.tpLock.Unlock()
}

func (w *AppWriter) waitFor(ch <-chan struct{}) bool {
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	case <-w.draining.Watch():
		return false
	}
}

func (w *AppWriter) pipelineRunningTime() (time.Duration, bool) {
	w.tpLock.RLock()
	provider := w.timeProvider
	w.tpLock.RUnlock()
	return provider.RunningTime()
}

func (w *AppWriter) pipelinePlayhead() (time.Duration, bool) {
	w.tpLock.RLock()
	provider := w.timeProvider
	w.tpLock.RUnlock()
	return provider.PlayheadPosition()
}

func (w *AppWriter) logTrackState(event string) {
	fields := []any{"timestamp", time.Since(w.startTime)}
	if pipelineTime, ok := w.pipelineRunningTime(); ok {
		fields = append(fields, "pipeline_time", pipelineTime)
	}
	if playhead, ok := w.pipelinePlayhead(); ok {
		fields = append(fields, "playhead", playhead)
	}
	w.logger.Debugw(event, fields...)
}

func (w *AppWriter) onKeyframeRequired() {
	if w.finished.IsBroken() || w.keyframes == nil {
		return
	}
	w.keyframes.RequirePLI()
}

func (w *AppWriter) onKeyframeRequested() {
	if w.finished.IsBroken() || w.keyframes == nil {
		return
	}
	w.keyframes.RequestPLI()
}

func (w *AppWriter) onKeyframeReceived() {
	if w.keyframes != nil {
		w.keyframes.KeyframeReceived()
	}
}

func (w *AppWriter) notifyPushSamples() {
	w.samplesLock.Lock()
	w.samplesCond.Broadcast()
	w.samplesLock.Unlock()
}

func (w *AppWriter) onPacket(sample []jitter.ExtPacket) {
	w.samplesLock.Lock()
	item := &sampleItem{sample, nil}
	if w.samplesHead == nil {
		w.samplesHead = item
		w.samplesTail = w.samplesHead
		w.samplesLen = 1
	} else {
		w.samplesTail.next = item
		w.samplesTail = item
		w.samplesLen++
	}
	// drop old samples if queue is overflowing
	dropped := false
	maxQueueDepth := w.samplesQueueDepth()
	for w.samplesLen > maxQueueDepth {
		if w.samplesHead != nil {
			itemToDrop := w.samplesHead
			w.samplesHead = w.samplesHead.next
			w.samplesLen--
			w.stats.packetsDropped.Add(uint64(len(itemToDrop.sample)))
			w.logger.Warnw("buffer full, dropping sample", nil, "numPackets", len(itemToDrop.sample))
			dropped = true
		}
		if w.samplesHead == nil {
			w.samplesTail = nil
			w.samplesLen = 0
		}
	}
	w.samplesCond.Broadcast()
	w.samplesLock.Unlock()

	if dropped {
		w.sendPLI()
	}
}

func (w *AppWriter) pushSamples() {
	defer func() {
		w.endStreamSignaled.Break()
		w.endStreamProcessed.Break()
		w.logger.Debugw("pushSamples finished")
	}()
	if !w.waitFor(w.callbacks.PipelinePaused()) {
		return
	}

	if !w.waitFor(w.playing.Watch()) {
		return
	}
	w.videoPassthrough = !w.conf.VideoDecoding && (w.codec == types.MimeTypeH264 || w.codec == types.MimeTypeVP8)

	for {
		w.samplesLock.Lock()
		for w.samplesHead == nil && !w.endStreamSourceProcessed.IsBroken() {
			w.samplesCond.Wait()
		}
		if w.endStreamSourceProcessed.IsBroken() && w.samplesHead == nil {
			w.samplesLock.Unlock()
			w.fillOpusToEnd()
			return
		}

		item := w.samplesHead
		w.samplesHead = item.next
		w.samplesLen--
		if w.samplesHead == nil {
			w.samplesTail = nil
		}
		w.samplesLock.Unlock()

		// Drop undersized keyframes which may otherwise stop the muxer
		if w.videoPassthrough && isUndersizedKeyframe(w.codec, item.sample) {
			w.stats.packetsDropped.Add(uint64(len(item.sample)))
			w.logger.Debugw("dropping keyframe below the muxer's minimum size")
			continue
		}

		for _, pkt := range item.sample {
			if err := w.pushPacket(pkt); err != nil {
				if errors.Is(err, errFlowFlushingThreshold) {
					if w.callbacks.PipelineStopping() {
						w.logger.Infow("appsrc rejected the remaining backlog during pipeline stop",
							"flushingCount", w.flushingCount)
					} else {
						w.callbacks.OnError(errors.ErrPersistentFlushing)
					}
					w.draining.Break()
					w.notifyPushSamples()
					return
				}
				if !utils.ErrorIsOneOf(err, synchronizer.ErrPacketOutOfOrder, synchronizer.ErrPacketTooOld) {
					w.draining.Break()
					w.notifyPushSamples()
					return
				}
			}
		}
	}
}

// isUndersizedKeyframe reports whether sample is a keyframe whose declared size the muxers refuse
func isUndersizedKeyframe(mimeType types.MimeType, sample []jitter.ExtPacket) bool {
	if len(sample) == 0 {
		return false
	}

	var size codec.VideoSize
	switch mimeType {
	case types.MimeTypeH264:
		// the SPS can follow other NAL units, such as an access unit delimiter
		for _, pkt := range sample {
			if codec.IsH264KeyFrame(pkt.Payload) {
				size = codec.ExtractH264VideoSize(pkt.Payload)
				break
			}
		}
	case types.MimeTypeVP8:
		payload := sample[0].Payload
		var vp8 codec.VP8
		if err := vp8.Unmarshal(payload); err != nil {
			return false
		}
		size = codec.ExtractVP8VideoSize(&vp8, payload)
	default:
		return false
	}

	if size.Width == 0 && size.Height == 0 {
		return false
	}
	return size.Width < minMuxedVideoDimension || size.Height < minMuxedVideoDimension
}

// fillOpusToEnd extends a live passthrough track with silence up to the stop time
func (w *AppWriter) fillOpusToEnd() {
	if !w.opusPassthrough || !w.conf.Live {
		return
	}
	end, ok := w.pipelineRunningTime()
	if !ok {
		return
	}
	deadline := time.Now().Add(tailFillBudget)
	err := w.gapFiller.Fill(end, func(data []byte, pts, duration time.Duration) error {
		if time.Now().After(deadline) {
			return errTailFillBudget
		}
		return w.pushBuffer(data, pts, duration)
	})
	if errors.Is(err, errTailFillBudget) {
		w.logger.Warnw("silence fill truncated at drain deadline", err, "end", end)
	}
}

func (w *AppWriter) pushPacket(pkt jitter.ExtPacket) error {
	w.translator.Translate(pkt.Packet)

	// get PTS
	pts, err := w.trackSync.GetPTS(pkt)
	if err != nil {
		w.stats.packetsDropped.Inc()
		w.sendPLI()
		return err
	}

	if pts < 0 {
		// TODO: handle it by sending new gst segment that will reflect the offset
		w.logger.Debugw("negative packet pts, dropping", "pts", pts)
		w.stats.packetsDropped.Inc()
		w.sendPLI()
		return nil
	}

	if w.opusPassthrough {
		return w.pushOpus(pkt.Payload, pts)
	}

	reset := w.driftReanchorer != nil && w.resetRequested.Load()
	discont := isDiscontinuity(w.lastPTS, pts)
	if w.rtpFiller != nil {
		if reset || w.exceedsFillBudget(pts) {
			// the flush below re-anchors pitch, so there is nothing to conceal
			w.rtpFiller.Reset()
		}
		if err := w.rtpFiller.Fill(pkt.Packet, pts, w.pushConcealment); err != nil {
			// drop the packet too; the filler keeps its position and the next fill covers both
			w.stats.packetsDropped.Inc()
			if errors.Is(err, errFlowFlushingThreshold) {
				return err
			}
			w.logger.Warnw("could not fill audio gap, dropping packet", err)
			return nil
		}
		// a bridged pause is continuous audio; an unbridged one re-anchors pitch
		discont = discont && !w.rtpFiller.Bridged()
	}

	p, err := pkt.Marshal()
	if err != nil {
		w.stats.packetsDropped.Inc()
		w.logger.Errorw("could not marshal packet", err)
		w.sendPLI()
		return err
	}

	b := gst.NewBufferFromBytes(p)
	b.SetPresentationTimestamp(gst.ClockTime(uint64(pts)))
	if reset {
		w.resetRequested.Store(false)
		discont = true
		// only here: ordinary discontinuity flushes keep corrected, so re-anchoring would counter-correct it
		w.driftReanchorer.ReanchorDriftBaseline()
	}
	pushed, err := w.push(b, pts, discont)
	if err != nil {
		return err
	}
	if pushed && w.rtpFiller != nil {
		w.rtpFiller.Advance(pkt.Packet, pts)
	}
	return nil
}

// pushConcealment pushes a synthetic packet for audio the publisher never sent
func (w *AppWriter) pushConcealment(pkt *rtp.Packet, pts time.Duration) error {
	p, err := pkt.Marshal()
	if err != nil {
		return err
	}
	b := gst.NewBufferFromBytes(p)
	b.SetPresentationTimestamp(gst.ClockTime(uint64(pts)))
	pushed, err := w.pushToSource(b)
	if err != nil {
		return err
	}
	if !pushed {
		return errors.New("concealment packet not accepted")
	}
	return nil
}

func (w *AppWriter) pushOpus(payload []byte, pts time.Duration) error {
	if len(payload) == 0 {
		return nil
	}

	if err := w.gapFiller.Fill(pts, w.pushBuffer); err != nil {
		return err
	}
	return w.pushBuffer(payload, pts, w.gapFiller.Advance(pts, payload))
}

func (w *AppWriter) pushBuffer(data []byte, pts, duration time.Duration) error {
	b := gst.NewBufferFromBytes(data)
	b.SetPresentationTimestamp(gst.ClockTime(uint64(pts)))
	if duration > 0 {
		b.SetDuration(gst.ClockTime(uint64(duration)))
	}
	_, err := w.push(b, pts, isDiscontinuity(w.lastPTS, pts))
	return err
}

// push sends b into appsrc; a discontinuous buffer is flagged and, on a tempo-corrected
// track, flushes the pipeline first so pitch re-anchors on it. Returns false when appsrc
// did not accept the buffer.
func (w *AppWriter) push(b *gst.Buffer, pts time.Duration, discont bool) (bool, error) {
	if discont {
		if w.shouldHandleDiscontinuity() {
			w.logger.Debugw("discontinuity detected", "pts", pts, "lastPTS", w.lastPTS)
			ok := w.src.SendEvent(gst.NewFlushStartEvent())
			if !ok {
				w.logger.Errorw("failed to send flush start event", nil)
			}
			ok = w.src.SendEvent(gst.NewFlushStopEvent(false))
			if !ok {
				w.logger.Errorw("failed to send flush stop event", nil)
			}
		}
		b.SetFlags(b.GetFlags() | gst.BufferFlagDiscont)
	}

	pushed, err := w.pushToSource(b)
	if err != nil {
		return false, err
	}

	w.lastPushed.Store(time.Now())
	w.lastPTS = pts
	w.maybeCheckPipelineLag(pts)
	return pushed, nil
}

// pushToSource pushes into appsrc and tracks FlowFlushing runs: false when not accepted,
// an error once flushing has persisted past the threshold
func (w *AppWriter) pushToSource(b *gst.Buffer) (bool, error) {
	flow := w.src.PushBuffer(b)
	if flow == gst.FlowOK {
		if w.flushingCount > 0 {
			w.logger.Infow("FlowFlushing cleared after successful push",
				"previousCount", w.flushingCount)
			w.flushingCount = 0
		}
		return true, nil
	}

	w.stats.packetsDropped.Inc()
	w.sendPLI()
	if flow == gst.FlowFlushing {
		w.flushingCount++
		if w.flushingCount == 1 {
			w.logger.Infow("FlowFlushing detected",
				"appsrcState", w.src.Element.GetCurrentState().String())
			if w.flushDotRequested.CompareAndSwap(false, true) {
				w.callbacks.OnDebugDotRequest("appsrc_flush_" + w.track.ID())
			}
		}
		if w.flushingCount == flushingThreshold/2 {
			w.recoverFromFlushing()
		}
		if w.flushingCount >= flushingThreshold {
			return false, errFlowFlushingThreshold
		}
	} else {
		w.logger.Infow("unexpected flow return", "flow", flow,
			"appsrcState", w.src.Element.GetCurrentState().String())
	}
	return false, nil
}

// recoverFromFlushing restarts an appsrc stranded with its internal flushing
func (w *AppWriter) recoverFromFlushing() {
	w.logger.Infow("attempting FlowFlushing recovery",
		"flushingCount", w.flushingCount,
		"appsrcState", w.src.Element.GetCurrentState().String())
	if !w.src.SendEvent(gst.NewFlushStartEvent()) {
		w.logger.Warnw("failed to send recovery flush start event", nil)
		return
	}
	if !w.src.SendEvent(gst.NewFlushStopEvent(false)) {
		w.logger.Warnw("failed to send recovery flush stop event", nil)
		return
	}
	w.logger.Infow("FlowFlushing recovery successful")
}

func (w *AppWriter) maybeCheckPipelineLag(pts time.Duration) {
	// Passthrough Opus is written straight to the file with no mixer, so no need to check for late packets.
	if w.opusPassthrough {
		return
	}
	if pts-w.lastPipelineCheckPTS < pipelineCheckInterval {
		return
	}
	pipelineTime, ok := w.pipelineRunningTime()
	if !ok {
		return
	}
	w.lastPipelineCheckPTS = pts
	if pipelineTime <= w.conf.Latency.AudioMixerLatency {
		return
	}

	if pts < pipelineTime-w.conf.Latency.AudioMixerLatency {
		w.logger.Warnw(
			"packet PTS too far in the past compared to the pipeline, mixer will drop the buffer!",
			nil,
			"pts", pts,
			"pipelineRunningTime", pipelineTime,
		)
	}
}

func (w *AppWriter) Playing() {
	// Reaching PLAYING implies the appsrc is linked.
	w.addedToPipeline.Break()
	w.playing.Break()
}

func (w *AppWriter) MarkAddedToPipeline() {
	w.addedToPipeline.Break()
}

// shouldSendEOS reports whether cleanup must push EOS into this writer's appsrc.
//
// The test is whether the pipeline links the appsrc, not whether it was reported
// PLAYING: that notification is not delivered during shutdown, while the pipeline
// still waits on the pad.
func (w *AppWriter) shouldSendEOS() bool {
	return w.addedToPipeline.IsBroken()
}

// Drain blocks until finished
func (w *AppWriter) Drain(force bool) {
	w.draining.Once(func() {
		w.logger.Debugw("draining", "force", force)

		endStream := func() {
			w.endStreamSignaled.Break()
			w.notifyPushSamples()
		}

		if force || !w.active.Load() {
			endStream()
		} else {
			time.AfterFunc(w.conf.Latency.PipelineLatency, endStream)
		}
	})

	<-w.finished.Watch()
	w.logger.Debugw("finished fuse broken")
	w.sync.RemoveTrack(w.track.ID())
}

// OnUnsubscribed signals that the track was unsubscribed but allows the reader
// to continue reading until an error occurs or grace period elapses.
// This allows any remaining buffers in flight from the SFU to be processed.
func (w *AppWriter) OnUnsubscribed() {
	w.unsubscribed.Break()
	w.logger.Debugw("track unsubscribed, continuing to read until error or grace period")
}

// Finished returns a channel that is closed when the writer has finished.
func (w *AppWriter) Finished() <-chan struct{} {
	return w.finished.Watch()
}

// logStats writes a stats row every 10 seconds until the stream ends. start writes the last row.
func (w *AppWriter) logStats() {
	defer w.statsDone.Break()

	ended := w.endStreamSignaled.Watch()
	ticker := time.NewTicker(time.Second * 10)
	defer ticker.Stop()

	for {
		select {
		case <-ended:
			return

		case <-ticker.C:
			stats := w.getStats()
			w.csvLogger.Write(stats)
		}
	}
}

func (w *AppWriter) getStats() *logging.TrackStats {
	stats := w.buffer.Stats()
	ts := &logging.TrackStats{
		Timestamp:       time.Now().Format(time.DateTime),
		PacketsReceived: stats.PacketsPushed,
		PaddingReceived: stats.PaddingPushed,
		LastReceived:    w.lastReceived.Load().Format(time.DateTime),
		PacketsDropped:  stats.PacketsDropped + w.stats.packetsDropped.Load(),
		PacketsPushed:   stats.PacketsPopped,
		SamplesPushed:   stats.SamplesPopped,
		LastPushed:      w.lastPushed.Load().Format(time.DateTime),
		Drift:           w.drift.Load(),
		MaxDrift:        w.maxDrift.Load(),
	}
	if w.driftHandler != nil {
		tempoStats := w.driftHandler.Stats()
		ts.TempoApplied = tempoStats.Applied
		ts.TempoCorrections = tempoStats.Corrections
		ts.TempoResets = tempoStats.Resets
	}
	return ts
}

func (w *AppWriter) updateDrift(drift time.Duration) {
	w.drift.Store(drift)
	for {
		maxDrift := w.maxDrift.Load()
		if drift.Abs() <= maxDrift.Abs() {
			break
		}
		if w.maxDrift.CompareAndSwap(maxDrift, drift) {
			break
		}
	}
}

func (w *AppWriter) shouldHandleDiscontinuity() bool {
	return w.track.Kind() == webrtc.RTPCodecTypeAudio && w.conf.AudioTempoController.Enabled && !w.opusPassthrough
}

func (w *AppWriter) TrackKind() webrtc.RTPCodecType {
	return w.track.Kind()
}

func (w *AppWriter) TrackID() string {
	return w.track.ID()
}

func (w *AppWriter) drainJitterBuffer() {
	w.logger.Debugw("draining jitter buffer")
	w.buffer.Close()
	w.buffer.Flush()
	w.logger.Debugw("jitter buffer flushed")

	w.endStreamSourceProcessed.Break()
	w.notifyPushSamples()
}

func isDiscontinuity(lastPTS time.Duration, pts time.Duration) bool {
	return pts > lastPTS+discontinuityTolerance
}

// exceedsFillBudget reports whether the pause before pts is too long to conceal: the
// fill arrives when the pause ends and must still land inside the mixer's latency
// window, so longer pauses flush and re-anchor pitch instead
func (w *AppWriter) exceedsFillBudget(pts time.Duration) bool {
	return pts > w.lastPTS+pauseFillBudget(w.conf.Latency.AudioMixerLatency)
}

func pauseFillBudget(mixerLatency time.Duration) time.Duration {
	return max(discontinuityTolerance, mixerLatency)
}

// samplesQueueDepth sizes the post-jitter sample queue to hold a full jitter
// buffer burst of 20 ms audio packets after an unrecovered loss plus an equal
// margin for transient pipeline or network stalls, never below cSamplesQueueDepth.
func samplesQueueDepth(jitterBufferLatency time.Duration) int {
	return max(cSamplesQueueDepth, int((2*jitterBufferLatency)/audioSampleDuration))
}

func (w *AppWriter) samplesQueueDepth() int {
	if w.conf == nil {
		return cSamplesQueueDepth
	}
	return samplesQueueDepth(w.conf.Latency.JitterBufferLatency)
}

func (w *AppWriter) shouldRemoveBeforeDrain() bool {
	return w.track.Kind() == webrtc.RTPCodecTypeVideo && !w.conf.Passthrough &&
		(w.conf.RequestType == types.RequestTypeParticipant || w.conf.RequestType == types.RequestTypeRoomComposite || w.conf.RequestType == types.RequestTypeTemplate || w.conf.RequestType == types.RequestTypeMedia)
}

func (w *AppWriter) ensureRemovedBeforeDrain() {
	if w.shouldRemoveBeforeDrain() && w.removalRequested.CompareAndSwap(false, true) {
		w.callbacks.OnTrackRemoved(w.track.ID())
	}
}

type G711Packet struct{}

func (p *G711Packet) Unmarshal(packet []byte) ([]byte, error) {
	// G.711 payload is just the raw samples, return as-is (same as OpusPacket)
	if packet == nil {
		return nil, errors.New("nil packet")
	}
	return packet, nil
}

func (p *G711Packet) IsPartitionHead(_ []byte) bool {
	return true
}

func (p *G711Packet) IsPartitionTail(_ bool, _ []byte) bool {
	return true
}

type h265Packet struct {
	codecs.H265Depacketizer
}

// pion ends a partition at every FU end bit, which would split a multi-slice picture into several samples
func (p *h265Packet) IsPartitionTail(marker bool, _ []byte) bool {
	return marker
}
