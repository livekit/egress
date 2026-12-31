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

package pipeline

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/frostbyte73/core"
	"github.com/go-gst/go-gst/gst"
	"github.com/linkdata/deadlock"
	"go.uber.org/atomic"
	"go.uber.org/zap"

	"go.opentelemetry.io/otel"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/ipc"
	"github.com/livekit/egress/pkg/pipeline/builder"
	"github.com/livekit/egress/pkg/pipeline/sink"
	"github.com/livekit/egress/pkg/pipeline/source"
	"github.com/livekit/egress/pkg/pipeline/watchdog"
	"github.com/livekit/egress/pkg/stats"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/psrpc"
)

const (
	pipelineName = "pipeline"

	streamRetryUpdateInterval = time.Minute
)

// vars to allow tests to shorten them
var (
	eosTimeout     = time.Second * 30
	prerollTimeout = time.Second * 30
)

type Controller struct {
	*config.PipelineConfig
	ipcServiceClient ipc.EgressServiceClient
	updateMu         deadlock.Mutex // held while copying and sending Info, so a stale status can't arrive last

	// gstreamer
	gstLogger *zap.SugaredLogger
	src       source.Source
	callbacks *gstreamer.Callbacks
	p         *gstreamer.Pipeline
	sinks     map[types.EgressType][]sink.Sink

	// replay timing
	replayStartAt  int64 // wallclock unix nanos
	replayDuration int64 // milliseconds

	// internal
	monitor              *stats.HandlerMonitor
	watchdog             *watchdog.Watchdog
	activeTracks         *activeTracks
	limitTimer           *time.Timer
	storageMonitorCancel context.CancelFunc
	lossRecorder         lossRecorder
	paused               core.Fuse
	playing              core.Fuse
	eosSent              core.Fuse
	eosTimer             *time.Timer
	eosReceived          core.Fuse
	stopped              core.Fuse
	storageLimitOnce     sync.Once
	endingAt             time.Time
	pipelineEndedAt      int64
	stats                controllerStats
	pipelineCreatedAt    time.Time
}

type controllerStats struct {
	mixerDroppedAudioBuffers atomic.Uint64
	droppedVideoBuffers      atomic.Uint64

	mixerDroppedAudioDuration atomic.Duration

	queuesDroppedAudioBuffers atomic.Uint64

	droppedAudioBuffersByQueue map[string]uint64
	droppedVideoBuffersByQueue map[string]uint64
	mixerDropsByPad            map[string]*padDrops
}

// SourceBuilder constructs a pipeline source. It receives the controller's
// callbacks so the source can synchronize on GstReady; custom sources that
// don't need gst synchronization can ignore the argument.
type SourceBuilder func(callbacks *gstreamer.Callbacks) (source.Source, error)

var (
	tracer = otel.Tracer("github.com/livekit/egress/pkg/pipeline")
)

func New(ctx context.Context, conf *config.PipelineConfig, ipcServiceClient ipc.EgressServiceClient) (*Controller, error) {
	ctx, span := tracer.Start(ctx, "Pipeline.New")
	defer span.End()

	return NewWithSource(ctx, conf, ipcServiceClient, func(callbacks *gstreamer.Callbacks) (source.Source, error) {
		return source.New(ctx, conf, callbacks)
	})
}

// NewWithSource creates a Controller using the given SourceBuilder. The builder
// runs after the controller has been constructed and receives the controller's
// Callbacks, so the source can share GstReady with the pipeline. Use this when
// the source isn't the standard source.New (testfeeder, replay export, etc.).
func NewWithSource(
	ctx context.Context,
	conf *config.PipelineConfig,
	ipcServiceClient ipc.EgressServiceClient,
	srcBuilder SourceBuilder,
) (*Controller, error) {
	c := newController(conf, ipcServiceClient)

	// initialize gst
	go func() {
		_, span := tracer.Start(ctx, "gst.Init")
		defer span.End()
		gst.Init(nil)
		gst.SetLogFunction(c.gstLog)
		close(c.callbacks.GstReady)
	}()

	src, err := srcBuilder(c.callbacks)
	if err != nil {
		return nil, err
	}
	c.src = src

	// create pipeline
	<-c.callbacks.GstReady
	if err := c.BuildPipeline(); err != nil {
		c.src.Close()
		return nil, err
	}

	return c, nil
}

// Callbacks returns the pipeline callbacks. Sources that need to wait for
// GstReady before creating appsrc elements can use this.
func (c *Controller) Callbacks() *gstreamer.Callbacks {
	return c.callbacks
}

func newController(conf *config.PipelineConfig, ipcServiceClient ipc.EgressServiceClient) *Controller {
	monitor := stats.NewHandlerMonitor(conf.NodeID, conf.ClusterID)
	c := &Controller{
		PipelineConfig:   conf,
		ipcServiceClient: ipcServiceClient,
		gstLogger:        logger.GetLogger().(logger.ZapLogger).ToZap().WithOptions(zap.WithCaller(false)),
		callbacks: &gstreamer.Callbacks{
			GstReady:   make(chan struct{}),
			BuildReady: make(chan struct{}),
		},
		sinks:   make(map[types.EgressType][]sink.Sink),
		monitor: monitor,
		stats: controllerStats{
			droppedVideoBuffersByQueue: make(map[string]uint64),
			droppedAudioBuffersByQueue: make(map[string]uint64),
			mixerDropsByPad:            make(map[string]*padDrops),
		},
	}
	c.watchdog = watchdog.New(conf.RequestType, monitor, watchdog.Options{
		Position:    c.playheadPosition,
		RequestedAt: time.Unix(0, conf.RequestedAt),
	})
	c.activeTracks = newActiveTracks(conf.RequestType, monitor)
	c.callbacks.AddOnTrackAdded(c.activeTracks.added)
	c.callbacks.AddOnTrackMuted(func(trackID string) { c.activeTracks.setMuted(trackID, true) })
	c.callbacks.AddOnTrackUnmuted(func(trackID string) { c.activeTracks.setMuted(trackID, false) })
	c.callbacks.AddOnTrackRemoved(c.activeTracks.removed)
	c.callbacks.SetOnError(c.OnError)
	c.callbacks.SetOnEOSSent(c.onEOSSent)
	if c.copiesInput() {
		c.callbacks.AddOnTrackAdded(c.reportTrack)
		c.callbacks.AddOnTrackMuted(func(trackID string) { c.watchdog.SetTrackActive(trackID, false) })
		c.callbacks.AddOnTrackUnmuted(func(trackID string) { c.watchdog.SetTrackActive(trackID, true) })
		c.callbacks.AddOnTrackRemoved(c.watchdog.TrackRemoved)
	}
	c.callbacks.SetOnDebugDotRequest(func(reason string) {
		if !c.Debug.EnableProfiling {
			return
		}
		logger.Debugw("debug dot requested", "reason", reason)
		c.generateDotFile(reason)
	})
	return c
}

// copiesInput reports whether the outputs are a copy of the source tracks, with nothing synthesized while a track
// is quiet. For such a pipeline quiet input is quiet output, so the watchdog follows the tracks.
func (c *Controller) copiesInput() bool {
	return c.Passthrough || c.TrackPreserving()
}

// reportTrack tells the watchdog which destination input carries a track: the track's own branch in a
// track-preserving pipeline, the bin of its kind otherwise.
func (c *Controller) reportTrack(ts *config.TrackSource) {
	input := builder.SourceBinName(ts.TrackKind)
	if c.TrackPreserving() {
		input = ts.TrackID
	}
	c.watchdog.TrackAdded(ts.TrackID, input)
}

// playheadPosition is the pipeline's position, once the pipeline is built.
func (c *Controller) playheadPosition() (time.Duration, bool) {
	if c.p == nil {
		return 0, false
	}
	return c.p.PlayheadPosition()
}

func (c *Controller) BuildPipeline() error {
	p, err := gstreamer.NewPipeline(pipelineName, c.Latency.PipelineLatency, c.Live, c.callbacks)
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	c.pipelineCreatedAt = time.Now()

	p.SetWatch(c.messageWatch)
	p.AddOnStop(func() error {
		c.stopped.Break()
		return nil
	})
	if sdkSrc, ok := c.src.(*source.SDKSource); ok {
		p.SetEOSFunc(func() bool {
			sdkSrc.CloseWriters()
			return true
		})
	}

	trackPreserving := c.TrackPreserving()
	if c.AudioEnabled && !trackPreserving {
		if err = builder.BuildAudioBin(p, c.PipelineConfig); err != nil {
			return err
		}
	}
	if c.VideoEnabled && !trackPreserving {
		var setDims func(string, int, int)
		if c.Compositing {
			if sdkSrc, ok := c.src.(*source.SDKSource); ok {
				setDims = sdkSrc.UpdateTrackDimensions
			}
		}
		if err = builder.BuildVideoBin(p, c.PipelineConfig, setDims); err != nil {
			return err
		}
	}

	for _, ts := range slices.Concat(c.AudioTracks, c.VideoTracks) {
		c.activeTracks.added(ts)
		if c.copiesInput() {
			c.reportTrack(ts)
		}
	}
	if c.SourceType == types.SourceTypeWeb {
		c.activeTracks.addCapture(c.AudioEnabled, c.VideoEnabled)
	}

	for egressType, outputs := range c.Outputs {
		for _, o := range outputs {
			s, err := sink.NewSink(p, c.PipelineConfig, egressType, o, c.callbacks, c.monitor, c.watchdog, c.src.GetStartedAt)
			if err != nil {
				return err
			}
			c.sinks[egressType] = append(c.sinks[egressType], s)
		}
	}

	if err = p.Link(); err != nil {
		return err
	}

	// initial graph is fully wired; from now on, dynamic additions must be linked immediately
	p.UpgradeState(gstreamer.StateStarted)

	if c.SourceType == types.SourceTypeWeb && c.Logging != nil && logger.ParseZapLevel(c.Logging.Level) == zap.DebugLevel {
		builder.WatchCaptureContinuity(p)
	}

	c.p = p
	close(c.callbacks.BuildReady)
	return nil
}

func (c *Controller) SetReplayTiming(startAt, durationMs int64) {
	c.replayStartAt = startAt
	c.replayDuration = durationMs
}

func (c *Controller) Run(ctx context.Context) *livekit.EgressInfo {
	ctx, span := tracer.Start(ctx, "Pipeline.Run")
	defer span.End()

	c.run(ctx)
	c.Close()
	return c.InfoSnapshot()
}

func (c *Controller) run(ctx context.Context) {
	defer func() {
		if c.VideoEnabled {
			logger.Infow(
				"video input queue stats",
				"videoBuffersDropped", c.stats.droppedVideoBuffers.Load(),
				"requestType", c.RequestType,
				"sourceType", c.SourceType,
				"droppedByQueue", c.stats.droppedVideoBuffersByQueue,
			)
		}
		if c.SourceType == types.SourceTypeSDK {
			logger.Infow(
				"audio qos stats",
				"audioBuffersDropped", c.stats.mixerDroppedAudioBuffers.Load(),
				"totalAudioDurationDropped", c.stats.mixerDroppedAudioDuration.Load(),
				"queueDroppedAudioBuffers", c.stats.queuesDroppedAudioBuffers.Load(),
				"droppedByQueue", c.stats.droppedAudioBuffersByQueue,
				"requestType", c.RequestType,
			)
		}
		c.recordMediaLoss()
		c.logMediaLoss()
	}()

	// session limit timer
	c.startSessionLimitTimer(ctx)

	// close when room ends
	go c.watchEndRecording(ctx)

	// wait until room is ready
	start := c.src.StartRecording()
	if start != nil {
		logger.Debugw("waiting for start signal")
		select {
		case <-c.stopped.Watch():
			c.src.Close()
			c.UpdateInfo(func(info *livekit.EgressInfo) { info.SetAborted(livekit.MsgStartNotReceived) })
			return
		case <-start:
			// continue
		}
	}

	// Replay timing gate: wait until start_at
	if c.replayStartAt > 0 {
		waitDuration := time.Until(time.Unix(0, c.replayStartAt))
		if waitDuration > 0 {
			logger.Debugw("waiting for replay start time", "waitDuration", waitDuration)
			select {
			case <-c.stopped.Watch():
				c.src.Close()
				c.UpdateInfo(func(info *livekit.EgressInfo) { info.SetAborted(livekit.MsgStartNotReceived) })
				return
			case <-time.After(waitDuration):
				// continue
			}
		}
	}

	for _, si := range c.sinks {
		for _, s := range si {
			if err := s.Start(); err != nil {
				c.src.Close()
				c.UpdateInfo(func(info *livekit.EgressInfo) { info.SetFailed(err) })
				// nothing else stops the pipeline here, and a non-live watchEndRecording parks on stopped
				go c.p.Stop()
				return
			}
		}
	}

	c.startOutputSizeMonitor()
	lossWatchDone := make(chan struct{})
	defer close(lossWatchDone)
	go c.watchMediaLoss(lossWatchDone)
	c.watchdog.Watch(c.playing.Watch(), c.eosSent.Watch(), c.stopped.Watch())

	// Replay duration timer
	if c.replayDuration > 0 {
		time.AfterFunc(time.Duration(c.replayDuration)*time.Millisecond, func() {
			c.SendEOS(ctx, livekit.EndReasonSrcClosed)
		})
	}

	err := c.p.Run()
	if err != nil {
		c.src.Close()
		c.UpdateInfo(func(info *livekit.EgressInfo) { info.SetFailed(err) })
		go c.p.Stop()
		return
	}

	if ss := c.getStreamSink(); ss != nil {
		ss.LogStreamStats()
	}

	logger.Debugw("closing source")
	c.src.Close()

	// Another egress instance is presumed to still be writing to the same
	// output — don't race uploads with it.
	if c.IsDuplicateIdentity() {
		// an upload that is skipped reports success, and is no first output
		c.watchdog.Close()
		for _, si := range c.sinks {
			for _, s := range si {
				s.DisableUploads()
			}
		}
	}

	if c.playing.IsBroken() {
		logger.Debugw("closing sinks")
		for _, si := range c.sinks {
			for _, s := range si {
				if c.eosReceived.IsBroken() || s.EOSReceived() {
					if err := s.Close(); err != nil {
						c.UpdateInfo(func(info *livekit.EgressInfo) {
							if info.Status != livekit.EgressStatus_EGRESS_FAILED {
								info.SetFailed(err)
							}
						})
					}
				}
			}
		}
	}
}

// a non-live source can finish before PLAYING, where SendEOS aborts a healthy egress
func (c *Controller) watchEndRecording(ctx context.Context) {
	<-c.src.EndRecording()

	if !c.Live {
		select {
		// the fuse releases only after the status has left STARTING, so SendEOS can't abort
		case <-c.playing.Watch():
		// Close still sets the aborted status, and SendEOS has nothing left to stop
		case <-c.stopped.Watch():
			return
		case <-time.After(prerollTimeout):
			logger.Warnw("non-live pipeline did not reach playing", nil, "timeout", prerollTimeout)
		}
	}

	c.SendEOS(ctx, livekit.EndReasonSrcClosed)
}

func (c *Controller) UpdateStream(ctx context.Context, req *livekit.UpdateStreamRequest) error {
	ctx, span := tracer.Start(ctx, "Pipeline.UpdateStream")
	defer span.End()

	requestedAt := time.Now()

	o := c.GetStreamConfig()
	if o == nil {
		return errors.ErrNonStreamingPipeline
	}

	errs := errors.ErrArray{}

	// the request deadline must not stop a lookup partway through the update
	lookupCtx := context.WithoutCancel(ctx)

	// add stream outputs first
	for _, rawUrl := range req.AddOutputUrls {
		stream, err := o.AddStream(lookupCtx, "", rawUrl, o.OutputType)
		if err != nil {
			errs.AppendErr(err)
			continue
		}
		c.addStream(stream, requestedAt, &errs)
	}
	for _, d := range req.AddDestinations {
		stream, err := o.AddDestination(lookupCtx, d, o.OutputType)
		if err != nil {
			errs.AppendErr(err)
			continue
		}
		c.addStream(stream, requestedAt, &errs)
	}

	// remove stream outputs
	for _, rawUrl := range req.RemoveOutputUrls {
		stream, err := o.GetStream(rawUrl)
		if err != nil {
			errs.AppendErr(err)
			continue
		}

		if err = c.streamFinished(ctx, stream); err != nil {
			errs.AppendErr(err)
		}
	}

	c.streamUpdated(ctx)
	return errs.ToError()
}

func (c *Controller) addStream(stream *config.Stream, requestedAt time.Time, errs *errors.ErrArray) {
	c.UpdateInfo(func(info *livekit.EgressInfo) {
		info.StreamResults = append(info.StreamResults, stream.StreamInfo)
		if list := info.GetStream(); list != nil { //nolint:staticcheck // keep deprecated field for older clients
			list.Info = append(list.Info, stream.StreamInfo)
		}
	})

	if err := c.getStreamSink().AddStream(stream, requestedAt); err != nil {
		c.UpdateInfo(func(_ *livekit.EgressInfo) {
			stream.StreamInfo.Status = livekit.StreamInfo_FAILED
			stream.StreamInfo.Error = err.Error()
			stream.UpdateEndTime(time.Now().UnixNano())
		})
		c.GetStreamConfig().Streams.Delete(stream.ParsedUrl)
		errs.AppendErr(err)
		return
	}

	c.OutputCount.Inc()
}

func (c *Controller) streamFinished(ctx context.Context, stream *config.Stream) error {
	c.UpdateInfo(func(_ *livekit.EgressInfo) {
		stream.StreamInfo.Status = livekit.StreamInfo_FINISHED
		stream.UpdateEndTime(time.Now().UnixNano())
	})

	// remove output
	o := c.GetStreamConfig()
	o.Streams.Delete(stream.ParsedUrl)
	c.OutputCount.Dec()

	// end egress if no outputs remaining
	if c.OutputCount.Load() == 0 {
		c.SendEOS(ctx, livekit.EndReasonStreamsStopped)
		return nil
	}

	logger.Infow("stream finished",
		"url", stream.RedactedUrl,
		"status", stream.StreamInfo.Status,
		"duration", stream.StreamInfo.Duration,
	)

	return c.getStreamSink().RemoveStream(stream)
}

func (c *Controller) streamFailed(ctx context.Context, stream *config.Stream, streamErr error) error {
	c.UpdateInfo(func(_ *livekit.EgressInfo) {
		stream.StreamInfo.Status = livekit.StreamInfo_FAILED
		stream.StreamInfo.Error = streamErr.Error()
		stream.UpdateEndTime(time.Now().UnixNano())
	})

	// remove output
	o := c.GetStreamConfig()
	o.Streams.Delete(stream.ParsedUrl)
	c.OutputCount.Dec()

	// fail egress if no outputs remaining
	if c.OutputCount.Load() == 0 {
		return psrpc.NewError(psrpc.Unavailable, errors.MarkDestinationError(streamErr))
	}

	logger.Infow("stream failed",
		"url", stream.RedactedUrl,
		"status", stream.StreamInfo.Status,
		"duration", stream.StreamInfo.Duration,
		"error", streamErr)

	c.streamUpdated(ctx)
	return c.getStreamSink().RemoveStream(stream)
}

func (c *Controller) trackStreamRetry(ctx context.Context, stream *config.Stream) {
	now := time.Now()
	c.UpdateInfo(func(_ *livekit.EgressInfo) {
		stream.StreamInfo.LastRetryAt = now.UnixNano()
		stream.StreamInfo.Retries++
	})
	c.monitor.IncStreamReconnects(string(c.RequestType))
	if !stream.ShouldSendRetryUpdate(now, streamRetryUpdateInterval) {
		return
	}
	logger.Infow("retrying stream update",
		"url", stream.RedactedUrl,
		"retries", stream.StreamInfo.Retries,
	)

	c.streamUpdated(ctx)
}

func (c *Controller) onEOSSent() {
	// A track ending mid-build reaches this before BuildPipeline() assigns c.p:
	// reading it would panic and would race with that write. BuildReady closes
	// once c.p is set, so an open channel means there is no pipeline to stop.
	select {
	case <-c.callbacks.BuildReady:
	default:
		return
	}

	// for video-only track/track composite, EOS might have already
	// made it through the pipeline by the time endRecording is closed
	if (c.Passthrough || c.RequestType == types.RequestTypeTrackComposite) && !c.AudioEnabled {
		// watchEndRecording sends it once playing; sending here would abort a STARTING egress
		if !c.Live && !c.playing.IsBroken() {
			return
		}
		// this will not actually send a second EOS, but will make sure everything is in the correct state
		c.SendEOS(context.Background(), livekit.EndReasonSrcClosed)
	}
}

func (c *Controller) onStorageLimitReached() {
	c.storageLimitOnce.Do(func() {
		c.UpdateInfo(func(info *livekit.EgressInfo) { info.SetLimitReached() })
		c.SendEOS(context.Background(), livekit.EndReasonLimitReached)
	})
}

func (c *Controller) SendEOS(ctx context.Context, reason string) {
	ctx, span := tracer.Start(ctx, "Pipeline.SendEOS")
	defer span.End()

	c.eosSent.Once(func() {
		if c.limitTimer != nil {
			c.limitTimer.Stop()
		}

		var status livekit.EgressStatus
		c.UpdateInfo(func(info *livekit.EgressInfo) {
			info.SetEndReason(reason)
			status = info.Status
			switch status {
			case livekit.EgressStatus_EGRESS_STARTING:
				info.SetAborted(livekit.MsgStoppedBeforeStarted)
			case livekit.EgressStatus_EGRESS_ACTIVE:
				c.endingAt = time.Now()
				info.UpdateStatus(livekit.EgressStatus_EGRESS_ENDING)
			}
		})
		logger.Debugw("stopping pipeline", "reason", reason)

		switch status {
		case livekit.EgressStatus_EGRESS_STARTING,
			livekit.EgressStatus_EGRESS_ABORTED,
			livekit.EgressStatus_EGRESS_FAILED:
			c.p.Stop()

		case livekit.EgressStatus_EGRESS_ACTIVE,
			livekit.EgressStatus_EGRESS_ENDING:
			c.sendHandlerUpdate(ctx)
			c.sendEOS()

		case livekit.EgressStatus_EGRESS_LIMIT_REACHED:
			c.sendEOS()
		}

		if c.SourceType == types.SourceTypeWeb {
			// web source uses the current time
			c.updateEndTime()
		}
	})
}

func (c *Controller) sendEOS() {
	if c.eosReceived.IsBroken() {
		return
	}

	for _, sinks := range c.sinks {
		for _, s := range sinks {
			s.AddEOSProbe()
		}
	}

	c.eosTimer = time.AfterFunc(eosTimeout, func() {
		logger.Debugw("eos timer firing")
		for egressType, si := range c.sinks {
			switch egressType {
			case types.EgressTypeFile, types.EgressTypeSegments, types.EgressTypeImages:
				for _, s := range si {
					if !c.eosReceived.IsBroken() && !s.EOSReceived() {
						c.OnError(errors.ErrPipelineFrozen)
						return
					}
				}
			default:
				// finalization not required
			}
		}
		c.p.Stop()
	})

	go func() {
		c.p.SendEOS()
		logger.Debugw("eos sent")
	}()
}

func (c *Controller) OnError(err error) {
	if errors.IsDestinationError(err) {
		logger.Warnw("controller onError invoked", err)
	} else {
		logger.Errorw("controller onError invoked", err)
	}
	if errors.Is(err, errors.ErrPipelineFrozen) && c.Debug.EnableProfiling {
		c.generateDotFile("error")
		c.generatePProf()
	}

	c.UpdateInfo(func(info *livekit.EgressInfo) {
		if info.Status != livekit.EgressStatus_EGRESS_FAILED && (!c.eosSent.IsBroken() || c.FinalizationRequired) {
			info.SetFailed(err)
		}
	})

	go c.p.Stop()
}

func (c *Controller) Close() {
	const closeSlowThreshold = 1 * time.Hour
	closeStart := time.Now()
	closeDone := make(chan struct{})
	defer close(closeDone)

	go func() {
		select {
		case <-closeDone:
			return
		case <-time.After(closeSlowThreshold):
			logger.Warnw("Close() taking longer than expected", nil,
				"threshold", closeSlowThreshold,
				"elapsed", time.Since(closeStart),
				"egressID", c.Info.EgressId,
				"sourceType", c.SourceType,
			)
		}
	}()

	c.stopOutputSizeMonitor()
	c.watchdog.Close()
	c.activeTracks.close()

	if c.SourceType == types.SourceTypeSDK || !c.eosSent.IsBroken() {
		// sdk source will use the timestamp of the last packet pushed to the pipeline
		c.updateEndTime()
	}

	duplicateIdentity := c.IsDuplicateIdentity()

	// ensure egress ends with a final state
	var status livekit.EgressStatus
	c.UpdateInfo(func(info *livekit.EgressInfo) {
		status = info.Status
		switch status {
		case livekit.EgressStatus_EGRESS_FAILED:
			if o := c.GetStreamConfig(); o != nil {
				o.Streams.Range(func(_, stream any) bool {
					stream.(*config.Stream).StreamInfo.Status = livekit.StreamInfo_FAILED
					return true
				})
			}

		case livekit.EgressStatus_EGRESS_STARTING:
			info.SetAborted(livekit.MsgStoppedBeforeStarted)

		case livekit.EgressStatus_EGRESS_ACTIVE,
			livekit.EgressStatus_EGRESS_ENDING:
			if err := c.endError(); err != nil {
				info.SetFailed(err)
			} else {
				info.SetComplete()
			}
		}
	})

	switch status {
	case livekit.EgressStatus_EGRESS_ACTIVE,
		livekit.EgressStatus_EGRESS_ENDING,
		livekit.EgressStatus_EGRESS_LIMIT_REACHED,
		livekit.EgressStatus_EGRESS_COMPLETE:
		if !duplicateIdentity {
			// upload manifest and add location to egress info
			c.uploadManifest()
		}
	}

	if !duplicateIdentity {
		if sdkSrc, ok := c.src.(*source.SDKSource); ok {
			sdkSrc.FinishWriters()
		}
		// upload debug files
		c.uploadDebugFiles()
		c.observeFinalization()
	}
}

func (c *Controller) observeFinalization() {
	var endingAt time.Time
	var status livekit.EgressStatus
	c.UpdateInfo(func(info *livekit.EgressInfo) {
		endingAt = c.endingAt
		status = info.Status
	})

	if endingAt.IsZero() || status != livekit.EgressStatus_EGRESS_COMPLETE {
		return
	}
	c.monitor.ObserveFinalization(string(c.RequestType), c.outputsLabel(), time.Since(endingAt))
}

// outputsLabel is the sorted combination of the pipeline's output kinds,
// e.g. "file", "file+stream", "segments".
func (c *Controller) outputsLabel() string {
	kinds := make([]string, 0, len(c.Outputs))
	for egressType := range c.Outputs {
		kinds = append(kinds, string(egressType))
	}
	sort.Strings(kinds)
	return strings.Join(kinds, "+")
}

func (c *Controller) startSessionLimitTimer(ctx context.Context) {
	var timeout time.Duration
	for egressType := range c.Outputs {
		var t time.Duration
		switch egressType {
		case types.EgressTypeFile:
			t = c.FileOutputMaxDuration
		case types.EgressTypeStream, types.EgressTypeWebsocket:
			t = c.StreamOutputMaxDuration
		case types.EgressTypeSegments:
			t = c.SegmentOutputMaxDuration
		case types.EgressTypeImages:
			t = c.ImageOutputMaxDuration
		}
		if t > 0 && (timeout == 0 || t < timeout) {
			timeout = t
		}
	}

	if timeout > 0 {
		c.limitTimer = time.AfterFunc(timeout, func() {
			c.UpdateInfo(func(info *livekit.EgressInfo) {
				switch info.Status {
				case livekit.EgressStatus_EGRESS_STARTING:
					info.SetAborted(livekit.MsgLimitReachedWithoutStart)
				case livekit.EgressStatus_EGRESS_ACTIVE:
					info.SetLimitReached()
				}
			})

			if c.playing.IsBroken() {
				c.SendEOS(ctx, livekit.EndReasonLimitReached)
			} else {
				c.p.Stop()
			}
		})
	}
}

func (c *Controller) startOutputSizeMonitor() {
	ctx, cancel := context.WithCancel(context.Background())
	c.storageMonitorCancel = cancel

	c.p.AddOnStop(func() error {
		cancel()
		return nil
	})

	go c.monitorOutputDirSize(ctx)
}

func (c *Controller) stopOutputSizeMonitor() {
	if c.storageMonitorCancel != nil {
		c.storageMonitorCancel()
		c.storageMonitorCancel = nil
	}
}

func (c *Controller) monitorOutputDirSize(ctx context.Context) {
	thresholds := []int64{
		1 << 30,  // 1GB
		3 << 30,  // 3GB
		5 << 30,  // 5GB
		10 << 30, // 10GB
		20 << 30, // 20GB
		50 << 30, // 50GB
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	nextThreshold := 0
	statErrorLogged := false

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		size, files, err := c.getOutputDirStats()
		if err != nil {
			if !statErrorLogged {
				logger.Debugw("failed to stat output directory", err, "dir", c.TmpDir)
				statErrorLogged = true
			}
			continue
		}
		statErrorLogged = false

		if c.FileOutputMaxSize > 0 && size >= c.FileOutputMaxSize {
			c.logOutputFileSizes(files, 10)
			logger.Warnw(
				"output storage limit reached",
				nil,
				"dir", c.TmpDir,
				"bytesWritten", size,
				"limitBytes", c.FileOutputMaxSize,
			)
			c.onStorageLimitReached()
			return
		}

		thresholdTriggered := false
		for nextThreshold < len(thresholds) && size >= thresholds[nextThreshold] {
			logger.Debugw(
				"output size threshold exceeded",
				"dir", c.TmpDir,
				"bytesWritten", size,
				"thresholdBytes", thresholds[nextThreshold],
			)
			thresholdTriggered = true
			nextThreshold++
		}
		if thresholdTriggered {
			c.logOutputFileSizes(files, 10)
		}
	}
}

type outputFileStat struct {
	path string
	size int64
}

func (c *Controller) getOutputDirStats() (int64, []outputFileStat, error) {
	if c.TmpDir == "" {
		return 0, nil, nil
	}

	var files []outputFileStat

	var total int64

	err := filepath.Walk(c.TmpDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}

		if info.IsDir() {
			return nil
		}

		total += info.Size()

		rel, relErr := filepath.Rel(c.TmpDir, p)
		if relErr != nil {
			rel = p
		}

		files = append(files, outputFileStat{
			path: rel,
			size: info.Size(),
		})

		return nil
	})
	if err != nil {
		return 0, nil, err
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].size > files[j].size
	})

	return total, files, nil
}

func (c *Controller) logOutputFileSizes(files []outputFileStat, limit int) {
	if files == nil {
		return
	}

	if limit > 0 && len(files) > limit {
		files = files[:limit]
	}

	for _, f := range files {
		logger.Infow("output file size", "file", f.path, "bytes", f.size)
	}
}

func (c *Controller) updateStartTime(startedAt int64) {
	activated := false
	c.UpdateInfo(func(info *livekit.EgressInfo) {
		for egressType, o := range c.Outputs {
			if len(o) == 0 {
				continue
			}

			switch egressType {
			case types.EgressTypeStream, types.EgressTypeWebsocket:
				streamConfig := o[0].(*config.StreamConfig)
				if streamConfig.OutputType == types.OutputTypeRTMP {
					// rtmp has special start time handling
					continue
				}
				streamConfig.Streams.Range(func(_, stream any) bool {
					stream.(*config.Stream).StreamInfo.StartedAt = startedAt
					return true
				})

			case types.EgressTypeFile:
				o[0].(*config.FileConfig).FileInfo.StartedAt = startedAt

			case types.EgressTypeSegments:
				o[0].(*config.SegmentConfig).SegmentsInfo.StartedAt = startedAt

			case types.EgressTypeImages:
				for _, c := range o {
					c.(*config.ImageConfig).ImagesInfo.StartedAt = startedAt
				}
			}
		}

		activated = info.Status == livekit.EgressStatus_EGRESS_STARTING
		if activated {
			info.UpdateStatus(livekit.EgressStatus_EGRESS_ACTIVE)
		}
	})

	if activated {
		timeToActive := max(time.Since(time.Unix(0, c.RequestedAt)), 0)
		logger.Debugw("egress active", "timeToActive", timeToActive)
		c.monitor.ObserveTimeToActive(string(c.RequestType), c.outputsLabel(), timeToActive)
		c.sendHandlerUpdate(context.Background())
	}
}

func (c *Controller) updateStreamStartTime(streamID string) {
	o := c.GetStreamConfig()
	if o == nil {
		return
	}

	started := false
	c.UpdateInfo(func(_ *livekit.EgressInfo) {
		o.Streams.Range(func(_, s any) bool {
			if stream := s.(*config.Stream); stream.StreamID == streamID && stream.StreamInfo.StartedAt == 0 {
				logger.Debugw("stream started", "url", stream.RedactedUrl)
				stream.StreamInfo.StartedAt = time.Now().UnixNano()
				started = true
				return false
			}
			return true
		})
	})

	if started {
		c.streamUpdated(context.Background())
	}
}

func (c *Controller) streamUpdated(ctx context.Context) {
	skipUpdate := false
	c.UpdateInfo(func(info *livekit.EgressInfo) {
		info.UpdatedAt = time.Now().UnixNano()

		if o := c.GetStreamConfig(); o != nil {
			// when adding streams, wait until they've all either started or failed before sending the update
			o.Streams.Range(func(_, stream any) bool {
				streamInfo := stream.(*config.Stream).StreamInfo
				if streamInfo.Status == livekit.StreamInfo_ACTIVE && streamInfo.StartedAt == 0 {
					skipUpdate = true
					return false
				}
				return true
			})
		}
	})
	if skipUpdate {
		return
	}

	c.sendHandlerUpdate(ctx)
}

// sendHandlerUpdate forwards a snapshot of the current egress state to the service.
func (c *Controller) sendHandlerUpdate(ctx context.Context) {
	c.updateMu.Lock()
	defer c.updateMu.Unlock()

	info := c.InfoSnapshot()
	// Once duplicate-identity eviction is detected, suppress all further
	// updates: another egress instance owns the recording.
	if c.IsDuplicateIdentity() {
		return
	}
	if c.ipcServiceClient != nil {
		_, _ = c.ipcServiceClient.HandlerUpdate(ctx, info)
	}
}

// IsDuplicateIdentity reports whether the pipeline's SDK source was evicted
// from the room because another participant joined with the same identity.
func (c *Controller) IsDuplicateIdentity() bool {
	sdkSrc, ok := c.src.(*source.SDKSource)
	if !ok {
		return false
	}
	return sdkSrc.IsDuplicateIdentity()
}

// endError returns a non-nil error if the SDK source ended on a retryable room
// disconnect, so the finalized partial output is reported failed.
func (c *Controller) endError() error {
	sdkSrc, ok := c.src.(*source.SDKSource)
	if !ok {
		return nil
	}
	return sdkSrc.GetEndError()
}

func (c *Controller) updateEndTime() {
	c.UpdateInfo(func(_ *livekit.EgressInfo) {
		endedAt := c.src.GetEndedAt()
		if c.pipelineEndedAt > endedAt {
			endedAt = c.pipelineEndedAt
		}

		for egressType, o := range c.Outputs {
			if len(o) == 0 {
				continue
			}
			switch egressType {
			case types.EgressTypeStream, types.EgressTypeWebsocket:
				streamConfig := o[0].(*config.StreamConfig)
				streamConfig.Streams.Range(func(_, s any) bool {
					stream := s.(*config.Stream)
					stream.StreamInfo.Status = livekit.StreamInfo_FINISHED
					stream.UpdateEndTime(endedAt)
					return true
				})

			case types.EgressTypeFile:
				fileInfo := o[0].(*config.FileConfig).FileInfo
				if fileInfo.StartedAt == 0 {
					fileInfo.StartedAt = endedAt
				}
				fileInfo.EndedAt = endedAt
				fileInfo.Duration = endedAt - fileInfo.StartedAt

			case types.EgressTypeSegments:
				segmentsInfo := o[0].(*config.SegmentConfig).SegmentsInfo
				if segmentsInfo.StartedAt == 0 {
					segmentsInfo.StartedAt = endedAt
				}
				segmentsInfo.EndedAt = endedAt
				segmentsInfo.Duration = endedAt - segmentsInfo.StartedAt

			case types.EgressTypeImages:
				for _, c := range o {
					imageInfo := c.(*config.ImageConfig).ImagesInfo
					if imageInfo.StartedAt == 0 {
						imageInfo.StartedAt = endedAt
					}
					imageInfo.EndedAt = endedAt
				}
			}
		}
	})
}

// uploadManifest happens last, after all sinks have finished
func (c *Controller) uploadManifest() {
	if c.Manifest == nil {
		return
	}

	b, err := c.Manifest.Close(c.Info.EndedAt)
	if err != nil {
		logger.Errorw("failed to close manifest", err)
		return
	}

	manifestPath := path.Join(c.TmpDir, fmt.Sprintf("%s.json", c.Info.EgressId))
	f, err := os.Create(manifestPath)
	if err != nil {
		logger.Errorw("failed to create manifest file", err)
		return
	}

	_, err = f.Write(b)
	if err != nil {
		logger.Errorw("failed to write to manifest file", err)
		return
	}
	_ = f.Close()

	infoUpdated := false
	for _, si := range c.sinks {
		for _, s := range si {
			location, uploaded, err := s.UploadManifest(manifestPath)
			if err != nil {
				if c.Info.BackupStorageUsed {
					logger.Errorw("failed to upload manifest", err)
				} else {
					logger.Warnw("failed to upload manifest", err)
				}
				continue
			}

			if !infoUpdated && uploaded {
				c.UpdateInfo(func(info *livekit.EgressInfo) { info.ManifestLocation = location })
				infoUpdated = true
			}
		}
	}
}

func (c *Controller) getStreamSink() *sink.StreamSink {
	s := c.sinks[types.EgressTypeStream]
	if len(s) == 0 {
		return nil
	}

	return s[0].(*sink.StreamSink)
}

func (c *Controller) getSegmentSink() *sink.SegmentSink {
	s := c.sinks[types.EgressTypeSegments]
	if len(s) == 0 {
		return nil
	}

	return s[0].(*sink.SegmentSink)
}

func (c *Controller) getImageSink(name string) *sink.ImageSink {
	id := name[len("multifilesink_"):]

	s := c.sinks[types.EgressTypeImages]
	if len(s) == 0 {
		return nil
	}

	// Use a map here?
	for _, si := range s {
		if i := si.(*sink.ImageSink); i.Id == id {
			return i
		}
	}

	return nil
}
