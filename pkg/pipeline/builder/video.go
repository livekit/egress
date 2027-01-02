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
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/linkdata/deadlock"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
)

const (
	videoTestSrcName  = "video_test_src"
	videoTestSrcDelay = 2 * time.Second

	hiddenCellSize = 2
)

type VideoBin struct {
	bin  *gstreamer.Bin
	conf *config.PipelineConfig

	mu                 deadlock.Mutex
	nextID             int
	pads               map[string]*gst.Pad
	names              map[string]string
	muted              map[string]bool    // pad name -> muted; layout recalcs must not un-mute
	layoutAlpha        map[string]float64 // pad name -> alpha the layout wants; un-muting must not exceed it
	srcDims            map[string]videoDimensions
	cellDims           map[string]videoDimensions
	crops              map[string]*gst.Element
	inputCaps          map[string]*gst.Element
	screenShares       map[string]bool
	lastDimensions     map[string]videoDimensions
	selector           *gst.Element
	rawVideoTee        *gst.Element
	layout             *LayoutManager // nil when not compositing
	setVideoDimensions func(trackID string, width, height int)

	// input-selector state (only used when !Compositing)
	selectedPad string
	// pendingPad is the track awaiting handover. Mute and removal clear it so a
	// later frame cannot hand the selector to a track that left.
	pendingPad string
	lastPTS    uint64
	// fillerReady is set once the test src queue has reached
	// fillerThreshold. Latched one way, and read on the filler's streaming
	// thread, so it is not guarded by mu.
	fillerReady atomic.Bool
	// fillerThreshold is the queue level that opens the gate, resolved from
	// the queue when the test src bin is built.
	fillerThreshold uint64
	// ending is set before the filler is sent EOS. After it, no handover is
	// taken and only the selected pad feeds the selector.
	ending bool
	// coordinatedFiller is set when the filler is VideoFillerSrc rather than videotestsrc: it is timed by the
	// source's GAPs, so a track takes the selector on its first frame instead of on subscribe, and a compositor's
	// background ends where the source does
	coordinatedFiller bool

	probesMu deadlock.Mutex
	probes   map[string]*keyframeProbe
}

type videoDimensions struct {
	width  int
	height int
}

func BuildVideoBin(pipeline *gstreamer.Pipeline, p *config.PipelineConfig, setVideoDimensions func(string, int, int)) error {
	b := &VideoBin{
		bin:                pipeline.NewBin(videoBinName),
		conf:               p,
		setVideoDimensions: setVideoDimensions,
		probes:             make(map[string]*keyframeProbe),
	}

	switch p.SourceType {
	case types.SourceTypeWeb:
		if err := b.buildWebInput(); err != nil {
			return err
		}

	case types.SourceTypeSDK:
		if err := b.buildSDKInput(); err != nil {
			return err
		}

		pipeline.AddOnTrackAdded(b.onTrackAdded)
		pipeline.AddOnTrackRemoved(b.onTrackRemoved)
		pipeline.AddOnTrackMuted(b.onTrackMuted)
		pipeline.AddOnTrackUnmuted(b.onTrackUnmuted)
		pipeline.AddOnActiveSpeakersChanged(b.onActiveSpeakersChanged)
	}

	var getPad func() *gst.Pad
	if len(p.GetEncodedOutputs()) > 1 {
		tee, err := gst.NewElementWithName("tee", "video_tee")
		if err != nil {
			return errors.ErrGstPipelineError(err)
		}

		if err = b.bin.AddElement(tee); err != nil {
			return err
		}

		getPad = func() *gst.Pad {
			return tee.GetRequestPad("src_%u")
		}
	} else if len(p.GetEncodedOutputs()) > 0 {
		queue, err := b.buildVideoQueue(b.bin, "video_queue", gstreamer.QueueTag{
			Point: gstreamer.LossPointShared,
			Kind:  videoBinName,
		})
		if err != nil {
			return err
		}
		if err = b.bin.AddElement(queue); err != nil {
			return err
		}

		getPad = func() *gst.Pad {
			return queue.GetStaticPad("src")
		}
	}

	b.bin.SetGetSinkPad(func(name string) *gst.Pad {
		if TakesRawVideo(name) {
			return b.rawVideoTee.GetRequestPad("src_%u")
		} else if getPad != nil {
			return getPad()
		}

		return nil
	})

	return pipeline.AddSourceBin(b.bin)
}

// sink bin names
const (
	fileBinName      = "file"
	segmentBinName   = "segment"
	streamBinName    = "stream"
	websocketBinName = "websocket"
	imageBinPrefix   = "image"
)

// TakesRawVideo reports whether the named sink bin takes video ahead of the encoder, and no audio.
func TakesRawVideo(sinkName string) bool {
	return strings.HasPrefix(sinkName, imageBinPrefix)
}

// OutputKind is the kind of output the named sink bin writes, empty for a bin that is not an output.
func OutputKind(sinkName string) types.EgressType {
	switch {
	case TakesRawVideo(sinkName):
		return types.EgressTypeImages
	case sinkName == segmentBinName:
		return types.EgressTypeSegments
	case sinkName == fileBinName, sinkName == mcapBinName:
		return types.EgressTypeFile
	case sinkName == streamBinName:
		return types.EgressTypeStream
	case sinkName == websocketBinName:
		return types.EgressTypeWebsocket
	default:
		return ""
	}
}

// trackQueueTag tags an input queue as a loss point ahead of the mix, named after the bin it is built in:
// one track's bin, or the web source's audio or video bin.
func trackQueueTag(kind string, bin *gstreamer.Bin) gstreamer.QueueTag {
	return gstreamer.QueueTag{
		Point: gstreamer.LossPointTrack,
		Kind:  kind,
		Track: bin.GetName(),
	}
}

// SourceBinName is the name of the bin that carries tracks of a kind to the outputs.
func SourceBinName(kind lksdk.TrackKind) string {
	if kind == lksdk.TrackKindAudio {
		return audioBinName
	}
	return videoBinName
}

func (b *VideoBin) onTrackAdded(ts *config.TrackSource) {
	if b.bin.GetState() > gstreamer.StateRunning {
		return
	}

	if ts.TrackKind == lksdk.TrackKindVideo {
		logger.Debugw("adding video app src bin", "trackID", ts.TrackID)
		if err := b.addAppSrcBin(ts); err != nil {
			logger.Errorw("failed to add video app src bin", err, "trackID", ts.TrackID)
			b.bin.OnError(err)
			return
		}

		if b.layout != nil {
			source := TrackSourceCamera
			if ts.PublicationSource == livekit.TrackSource_SCREEN_SHARE {
				source = TrackSourceScreenShare
			}
			pads := b.layout.AddTrack(ts.TrackID, ts.ParticipantIdentity, source)
			if err := b.applyLayout(pads); err != nil {
				b.bin.OnError(err)
				return
			}
		}
	}
}

func (b *VideoBin) onTrackRemoved(trackID string) {
	if b.bin.GetState() > gstreamer.StateRunning {
		return
	}

	b.mu.Lock()
	name, ok := b.names[trackID]
	if !ok {
		b.mu.Unlock()
		return
	}
	departed := b.pads[name]
	crop := b.crops[name]
	delete(b.names, trackID)
	delete(b.pads, name)
	delete(b.muted, name)
	delete(b.layoutAlpha, name)
	delete(b.srcDims, name)
	delete(b.cellDims, name)
	delete(b.crops, name)
	delete(b.inputCaps, name)
	delete(b.screenShares, name)
	delete(b.lastDimensions, trackID)
	b.closeProbe(name)

	if b.pendingPad == name {
		b.pendingPad = ""
	}

	if !b.conf.Compositing && b.selectedPad == name {
		if err := b.setSelectorPadLocked(videoTestSrcName); err != nil {
			b.mu.Unlock()
			b.bin.OnError(err)
			return
		}
	}
	b.mu.Unlock()

	// the pad detaches asynchronously, so hide it before the survivors reflow
	// into the cell it still occupies
	if departed != nil && b.conf.Compositing {
		if err := departed.SetProperty("alpha", 0.0); err != nil {
			logger.Warnw("failed to hide departed pad", err, "name", name)
		}
	}

	// the bin carries frames until its EOS, and a crop measured against the last source size rejects a smaller one
	if crop != nil {
		if err := setCrop(crop, 0, 0, 0, 0); err != nil {
			logger.Warnw("failed to reset departed crop", err, "name", name)
		}
	}

	if b.layout != nil {
		pads := b.layout.RemoveTrack(trackID)
		if err := b.applyLayout(pads); err != nil {
			b.bin.OnError(err)
			return
		}
	}

	if err := b.bin.RemoveSourceBin(name); err != nil {
		b.bin.OnError(err)
	}
}

func (b *VideoBin) buildVideoQueue(bin *gstreamer.Bin, name string, tag gstreamer.QueueTag) (*gst.Element, error) {
	queue, err := bin.BuildQueue(name, b.conf.Latency.PipelineLatency, b.conf.Live, tag)
	if err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}
	return queue, nil
}

// onTrackMuted hides a live track; a non-live source shows a mute with the track's own GAP, at its media time
func (b *VideoBin) onTrackMuted(trackID string) {
	if !b.conf.Live || b.bin.GetState() > gstreamer.StateRunning {
		return
	}

	b.mu.Lock()
	name, ok := b.names[trackID]
	b.mu.Unlock()
	if !ok {
		return
	}

	if err := b.setTrackVisible(name, false); err != nil {
		b.bin.OnError(err)
	}
}

// onTrackUnmuted shows a live track again; a non-live track's next frame does that on its own
func (b *VideoBin) onTrackUnmuted(trackID string) {
	if !b.conf.Live || b.bin.GetState() > gstreamer.StateRunning {
		return
	}

	b.mu.Lock()
	name, ok := b.names[trackID]
	b.mu.Unlock()
	if !ok {
		return
	}

	if err := b.setTrackVisible(name, true); err != nil {
		b.bin.OnError(err)
	}
}

func (b *VideoBin) onActiveSpeakersChanged(speakers []lksdk.Participant) {
	if b.bin.GetState() > gstreamer.StateRunning {
		return
	}

	if b.layout == nil {
		return
	}

	speakerInfos := make([]SpeakerInfo, len(speakers))
	for i, s := range speakers {
		speakerInfos[i] = SpeakerInfo{
			Identity:   s.Identity(),
			AudioLevel: s.AudioLevel(),
			IsSpeaking: s.IsSpeaking(),
		}
	}

	pads := b.layout.UpdateSpeakers(speakerInfos)
	if pads != nil {
		if err := b.applyLayout(pads); err != nil {
			b.bin.OnError(err)
		}
	}
}

func (b *VideoBin) applyLayout(pads []PadLayout) error {
	b.mu.Lock()
	pending, err := b.applyLayoutLocked(pads)
	b.mu.Unlock()
	if err != nil {
		return err
	}

	// UpdateTrackDimensions signals the publisher, so it must not run under b.mu
	for _, d := range pending {
		b.setVideoDimensions(d.trackID, d.width, d.height)
	}
	return nil
}

type pendingDimensions struct {
	trackID string
	width   int
	height  int
}

// applyLayoutLocked writes the layout onto each pad and returns the dimension
// updates the caller must send after releasing b.mu.
func (b *VideoBin) applyLayoutLocked(pads []PadLayout) ([]pendingDimensions, error) {
	var pending []pendingDimensions

	for _, pl := range pads {
		name, ok := b.names[pl.TrackID]
		if !ok {
			continue
		}
		pad, ok := b.pads[name]
		if !ok {
			continue
		}

		// the layout calculators are unaware of mute state - it lives only as the
		// pad's alpha - so a muted track must stay hidden across a recalc
		b.layoutAlpha[name] = pl.Alpha
		alpha := pl.Alpha
		if b.muted[name] {
			alpha = 0
		}

		// a zero-sized pad composites at full input size
		w, h := pl.W, pl.H
		if w <= 0 || h <= 0 {
			w, h = hiddenCellSize, hiddenCellSize
		}

		if err := pad.SetProperty("xpos", pl.X); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err := pad.SetProperty("ypos", pl.Y); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err := pad.SetProperty("width", w); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err := pad.SetProperty("height", h); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err := pad.SetProperty("alpha", alpha); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err := pad.SetProperty("zorder", pl.ZOrder); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}

		b.cellDims[name] = videoDimensions{width: pl.W, height: pl.H}
		if err := b.setCellTargetLocked(name); err != nil {
			return nil, err
		}

		if b.setVideoDimensions != nil && pl.W > 0 && pl.H > 0 {
			d := videoDimensions{width: pl.W, height: pl.H}
			if b.lastDimensions[pl.TrackID] != d {
				b.lastDimensions[pl.TrackID] = d
				pending = append(pending, pendingDimensions{trackID: pl.TrackID, width: pl.W, height: pl.H})
			}
		}
	}

	return pending, nil
}

func (b *VideoBin) buildWebInput() error {
	xImageSrc, err := gst.NewElement("ximagesrc")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = xImageSrc.SetProperty("display-name", b.conf.Display); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = xImageSrc.SetProperty("use-damage", false); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = xImageSrc.SetProperty("show-pointer", false); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	// the display is a pixel larger than the output in each dimension, see launchXvfb
	if err = xImageSrc.SetProperty("endx", uint(b.conf.Width-1)); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = xImageSrc.SetProperty("endy", uint(b.conf.Height-1)); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	videoQueue, err := b.buildVideoQueue(b.bin, "video_input_queue", trackQueueTag(videoBinName, b.bin))
	if err != nil {
		return err
	}

	videoConvert, err := gst.NewElement("videoconvert")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	videoRate, err := gst.NewElement("videorate")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = videoRate.SetProperty("skip-to-first", true); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	caps, err := gst.NewElement("capsfilter")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = caps.SetProperty("caps", gst.NewCapsFromString(fmt.Sprintf(
		"video/x-raw,framerate=%d/1",
		b.conf.Framerate,
	),
	)); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	if err = b.bin.AddElements(xImageSrc, videoQueue, videoConvert, videoRate, caps); err != nil {
		return err
	}

	return b.addDecodedVideoSink()
}

func (b *VideoBin) buildSDKInput() error {
	b.pads = make(map[string]*gst.Pad)
	b.names = make(map[string]string)
	b.muted = make(map[string]bool)
	b.layoutAlpha = make(map[string]float64)
	b.srcDims = make(map[string]videoDimensions)
	b.cellDims = make(map[string]videoDimensions)
	b.crops = make(map[string]*gst.Element)
	b.inputCaps = make(map[string]*gst.Element)
	b.screenShares = make(map[string]bool)
	b.lastDimensions = make(map[string]videoDimensions)

	if b.conf.VideoDecoding {
		// a non-live pipeline would run videotestsrc unpaced, ahead of every track
		if !b.conf.Live && b.conf.VideoFillerSrc == nil {
			return errors.New("non-live video decoding requires VideoFillerSrc")
		}
		if b.conf.Compositing {
			if err := b.addCompositor(); err != nil {
				return err
			}
		} else {
			if err := b.addSelector(); err != nil {
				return err
			}
			b.bin.SetEOSFunc(b.markEnding)
		}
		b.coordinatedFiller = b.conf.VideoFillerSrc != nil && !b.conf.Live
		if b.coordinatedFiller {
			if err := b.addVideoFillerSrcBin(); err != nil {
				return err
			}
		} else if err := b.addVideoTestSrcBin(); err != nil {
			return err
		}
	}

	if b.conf.Compositing {
		b.layout = NewLayoutManager(b.conf.Layout, int(b.conf.Width), int(b.conf.Height))
	}

	for _, vt := range b.conf.VideoTracks {
		if err := b.addAppSrcBin(vt); err != nil {
			return err
		}
		if b.layout != nil {
			source := TrackSourceCamera
			if vt.PublicationSource == livekit.TrackSource_SCREEN_SHARE {
				source = TrackSourceScreenShare
			}
			pads := b.layout.AddTrack(vt.TrackID, vt.ParticipantIdentity, source)
			if err := b.applyLayout(pads); err != nil {
				return err
			}
		}
	}

	if b.conf.VideoDecoding {
		b.bin.SetGetSrcPad(b.getSrcPad)
		if err := b.addDecodedVideoSink(); err != nil {
			return err
		}
		if !b.conf.Compositing && len(b.conf.VideoTracks) == 0 {
			if err := b.setSelectorPad(videoTestSrcName); err != nil {
				return err
			}
		}
	}

	return nil
}

func (b *VideoBin) addAppSrcBin(ts *config.TrackSource) error {
	name := fmt.Sprintf("%s_%d", ts.TrackID, b.nextID)
	b.nextID++

	appSrcBin, err := b.buildAppSrcBin(ts, name)
	if err != nil {
		return err
	}

	if b.conf.VideoDecoding {
		if err = b.createSrcPad(ts.TrackID, name); err != nil {
			return err
		}
	}

	if err = b.bin.AddSourceBin(appSrcBin); err != nil {
		return err
	}

	if b.conf.VideoDecoding {
		return b.setTrackVisible(name, true)
	}

	return nil
}

func (b *VideoBin) closeProbe(name string) {
	b.probesMu.Lock()
	probe, ok := b.probes[name]
	if ok {
		delete(b.probes, name)
	}
	b.probesMu.Unlock()
	if ok {
		probe.Close()
	}
}

func (b *VideoBin) buildAppSrcBin(ts *config.TrackSource, name string) (*gstreamer.Bin, error) {
	appSrcBin, probe, err := buildVideoAppSrcBin(b.bin, b.conf, ts, name, b.conf.VideoDecoding)
	if err != nil {
		return nil, err
	}
	b.probesMu.Lock()
	b.probes[name] = probe
	b.probesMu.Unlock()

	if !b.conf.VideoDecoding {
		return appSrcBin, nil
	}
	if err = b.addVideoConverter(appSrcBin, name, ts.PublicationSource == livekit.TrackSource_SCREEN_SHARE); err != nil {
		return nil, err
	}
	return appSrcBin, nil
}

// buildVideoAppSrcBin builds appsrc → depay → parse for one track, decoding when decode is set, with a keyframe probe on the parsed stream
func buildVideoAppSrcBin(parent *gstreamer.Bin, conf *config.PipelineConfig, ts *config.TrackSource, name string, decode bool) (*gstreamer.Bin, *keyframeProbe, error) {
	appSrcBin := parent.NewBin(name)
	appSrcBin.SetEOSFunc(func() bool {
		return false
	})
	ts.AppSrc.SetArg("format", "time")
	if err := ts.AppSrc.SetProperty("is-live", conf.Live); err != nil {
		return nil, nil, errors.ErrGstPipelineError(err)
	}
	if !conf.Live {
		if err := ts.AppSrc.SetProperty("block", true); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
	}
	if err := appSrcBin.AddElement(ts.AppSrc.Element); err != nil {
		return nil, nil, err
	}

	var probeElement *gst.Element
	switch ts.MimeType {
	case types.MimeTypeH264:
		if err := ts.AppSrc.SetProperty("caps", gst.NewCapsFromString(fmt.Sprintf(
			"application/x-rtp,media=video,payload=%d,encoding-name=H264,clock-rate=%d",
			ts.PayloadType, ts.ClockRate,
		))); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		rtpH264Depay, err := gst.NewElement("rtph264depay")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		caps, err := gst.NewElement("capsfilter")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if err = caps.SetProperty("caps", gst.NewCapsFromString(
			"video/x-h264,stream-format=byte-stream",
		)); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		if err = appSrcBin.AddElements(rtpH264Depay, caps); err != nil {
			return nil, nil, err
		}

		h264Parse, err := gst.NewElement("h264parse")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if conf.TrackPreserving() {
			// SPS/PPS on every IDR lets playback start at any keyframe
			if err = h264Parse.SetProperty("config-interval", -1); err != nil {
				return nil, nil, errors.ErrGstPipelineError(err)
			}
		}
		if err = appSrcBin.AddElement(h264Parse); err != nil {
			return nil, nil, err
		}
		probeElement = h264Parse

		if decode {
			avDecH264, err := gst.NewElement("avdec_h264")
			if err != nil {
				return nil, nil, errors.ErrGstPipelineError(err)
			}
			if !conf.Live {
				// frame threading holds decoded frames, and a GAP behind them, until the next input
				avDecH264.SetArg("thread-type", "slice")
			}
			if err = appSrcBin.AddElement(avDecH264); err != nil {
				return nil, nil, err
			}
		} else {
			pixelAspectLock, err := newPixelAspectLock(h264Parse)
			if err != nil {
				return nil, nil, err
			}
			if err = appSrcBin.AddElement(pixelAspectLock); err != nil {
				return nil, nil, err
			}
		}

	case types.MimeTypeH265:
		if err := ts.AppSrc.SetProperty("caps", gst.NewCapsFromString(fmt.Sprintf(
			"application/x-rtp,media=video,payload=%d,encoding-name=H265,clock-rate=%d",
			ts.PayloadType, ts.ClockRate,
		))); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		rtpH265Depay, err := gst.NewElement("rtph265depay")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		caps, err := gst.NewElement("capsfilter")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if err = caps.SetProperty("caps", gst.NewCapsFromString(
			"video/x-h265,stream-format=byte-stream",
		)); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		h265Parse, err := gst.NewElement("h265parse")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if conf.TrackPreserving() {
			if err = h265Parse.SetProperty("config-interval", -1); err != nil {
				return nil, nil, errors.ErrGstPipelineError(err)
			}
		}

		if err = appSrcBin.AddElements(rtpH265Depay, caps, h265Parse); err != nil {
			return nil, nil, err
		}
		probeElement = h265Parse

	case types.MimeTypeVP8:
		if err := ts.AppSrc.SetProperty("caps", gst.NewCapsFromString(fmt.Sprintf(
			"application/x-rtp,media=video,payload=%d,encoding-name=VP8,clock-rate=%d",
			ts.PayloadType, ts.ClockRate,
		))); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		rtpVP8Depay, err := gst.NewElement("rtpvp8depay")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if err = appSrcBin.AddElement(rtpVP8Depay); err != nil {
			return nil, nil, err
		}
		probeElement = rtpVP8Depay

		if decode {
			vp8Dec, err := gst.NewElement("vp8dec")
			if err != nil {
				return nil, nil, errors.ErrGstPipelineError(err)
			}
			if err = appSrcBin.AddElement(vp8Dec); err != nil {
				return nil, nil, err
			}
		}

	case types.MimeTypeVP9:
		if err := ts.AppSrc.SetProperty("caps", gst.NewCapsFromString(fmt.Sprintf(
			"application/x-rtp,media=video,payload=%d,encoding-name=VP9,clock-rate=%d",
			ts.PayloadType, ts.ClockRate,
		))); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		rtpVP9Depay, err := gst.NewElement("rtpvp9depay")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if err = appSrcBin.AddElement(rtpVP9Depay); err != nil {
			return nil, nil, err
		}

		vp9Parse, err := gst.NewElement("vp9parse")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if err = appSrcBin.AddElement(vp9Parse); err != nil {
			return nil, nil, err
		}
		probeElement = vp9Parse

		if decode {
			vp9Dec, err := gst.NewElement("vp9dec")
			if err != nil {
				return nil, nil, errors.ErrGstPipelineError(err)
			}
			if err = appSrcBin.AddElement(vp9Dec); err != nil {
				return nil, nil, err
			}
		} else {
			vp9Caps, err := gst.NewElement("capsfilter")
			if err != nil {
				return nil, nil, errors.ErrGstPipelineError(err)
			}
			if err = vp9Caps.SetProperty("caps", gst.NewCapsFromString(
				"video/x-vp9,width=[16,2147483647],height=[16,2147483647]",
			)); err != nil {
				return nil, nil, errors.ErrGstPipelineError(err)
			}
			if err = appSrcBin.AddElement(vp9Caps); err != nil {
				return nil, nil, err
			}
		}

	case types.MimeTypeAV1:
		if err := ts.AppSrc.SetProperty("caps", gst.NewCapsFromString(fmt.Sprintf(
			"application/x-rtp,media=video,payload=%d,encoding-name=AV1,clock-rate=%d",
			ts.PayloadType, ts.ClockRate,
		))); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		rtpAV1Depay, err := gst.NewElement("rtpav1depay")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		// rtpav1depay emits OBU-aligned buffers; av1parse regroups them into
		// temporal units, the alignment av1dec and the muxers accept.
		av1Parse, err := gst.NewElement("av1parse")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		av1Caps, err := gst.NewElement("capsfilter")
		if err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if err = av1Caps.SetProperty("caps", gst.NewCapsFromString(
			"video/x-av1,stream-format=obu-stream,alignment=tu",
		)); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}

		if err = appSrcBin.AddElements(rtpAV1Depay, av1Parse, av1Caps); err != nil {
			return nil, nil, err
		}
		probeElement = av1Parse

		if decode {
			// dav1d decodes several times faster than libaom; images without the plugin use av1dec.
			av1Decoder := "dav1ddec"
			if gst.Find(av1Decoder) == nil {
				av1Decoder = "av1dec"
				logger.Warnw("dav1ddec not available, decoding AV1 with libaom av1dec", nil, "trackID", ts.TrackID)
			}
			av1Dec, err := gst.NewElement(av1Decoder)
			if err != nil {
				return nil, nil, errors.ErrGstPipelineError(err)
			}
			if av1Decoder == "dav1ddec" {
				// One frame in flight (a live pipeline resolves it, a non-live input sets it so a GAP
				// is not held behind decoded frames), so threads beyond tile parallelism add
				// CPU without throughput; the default spawns one per logical core.
				if err = av1Dec.SetProperty("n-threads", uint(2)); err != nil {
					return nil, nil, errors.ErrGstPipelineError(err)
				}
				if !conf.Live {
					av1Dec.SetArg("max-frame-delay", "1")
				}
			}
			if err = appSrcBin.AddElement(av1Dec); err != nil {
				return nil, nil, err
			}
		}

	default:
		return nil, nil, errors.ErrNotSupported(string(ts.MimeType))
	}

	probe, err := newKeyframeProbe(ts.TrackID, ts.MimeType, probeElement, ts.OnKeyframeRequired, ts.OnKeyframeReceived)
	if err != nil {
		return nil, nil, err
	}
	return appSrcBin, probe, nil
}

func (b *VideoBin) setCellTargetLocked(name string) error {
	caps, ok := b.inputCaps[name]
	cell, haveCell := b.cellDims[name]
	if !ok || !haveCell {
		return nil
	}

	if cell.width <= 0 || cell.height <= 0 {
		// a crop measured against a larger source would reject the next smaller one
		if err := b.setCropLocked(name, 0, 0, 0, 0); err != nil {
			return err
		}
		return b.setInputSize(caps, hiddenCellSize, hiddenCellSize)
	}

	src, haveSrc := b.srcDims[name]
	if !haveSrc || src.width <= 0 || src.height <= 0 {
		return nil
	}

	if b.screenShares[name] || src.height > src.width {
		return b.fitInsideCellLocked(name, caps, src, cell)
	}
	return b.fillCellLocked(name, caps, src, cell)
}

func (b *VideoBin) fitInsideCellLocked(name string, caps *gst.Element, src, cell videoDimensions) error {
	if err := b.setCropLocked(name, 0, 0, 0, 0); err != nil {
		return err
	}
	b.setSizingPolicyLocked(name, "keep-aspect-ratio")

	width, height := cell.width, cell.height
	if src.width*cell.height > src.height*cell.width {
		height = max(1, src.height*cell.width/src.width)
	} else {
		width = max(1, src.width*cell.height/src.height)
	}
	return b.setInputSize(caps, width, height)
}

func (b *VideoBin) fillCellLocked(name string, caps *gst.Element, src, cell videoDimensions) error {
	if err := b.setCoverCropLocked(name, src, cell); err != nil {
		return err
	}
	b.setSizingPolicyLocked(name, "none")

	return b.setInputSize(caps, cell.width, cell.height)
}

func (b *VideoBin) setSizingPolicyLocked(name, policy string) {
	if pad, ok := b.pads[name]; ok {
		pad.SetArg("sizing-policy", policy)
	}
}

func (b *VideoBin) setInputSize(caps *gst.Element, width, height int) error {
	if err := caps.SetProperty("caps", gst.NewCapsFromString(fmt.Sprintf(
		"video/x-raw,framerate=%d/1,format=I420,width=%d,height=%d,colorimetry=bt709,chroma-site=mpeg2,pixel-aspect-ratio=1/1",
		b.conf.Framerate, width, height,
	))); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	return nil
}

func (b *VideoBin) setCoverCropLocked(name string, src, cell videoDimensions) error {
	var left, right, top, bottom int
	if cell.width*src.height > cell.height*src.width {
		keep := src.width * cell.height / cell.width
		top = (src.height - keep) / 2
		bottom = src.height - keep - top
	} else {
		keep := src.height * cell.width / cell.height
		left = (src.width - keep) / 2
		right = src.width - keep - left
	}

	return b.setCropLocked(name, left, right, top, bottom)
}

func (b *VideoBin) setCropLocked(name string, left, right, top, bottom int) error {
	crop, ok := b.crops[name]
	if !ok {
		return nil
	}
	return setCrop(crop, left, right, top, bottom)
}

func setCrop(crop *gst.Element, left, right, top, bottom int) error {
	if err := crop.SetProperty("left", left); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err := crop.SetProperty("right", right); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err := crop.SetProperty("top", top); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err := crop.SetProperty("bottom", bottom); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	return nil
}

func (b *VideoBin) addCompositor() error {
	compositor, err := gst.NewElement("compositor")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	// the gaps between tiles are the template's background, not the compositor's own
	background := "black"
	if isLightLayout(b.conf.Layout) {
		background = "white"
	}
	compositor.SetArg("background", background)
	// below the mixer latency to leave headroom for x264 frame delay at low fps, never below the jitter buffer latency;
	// match the mixer once encoder threads are reduced
	compositorLatency := max(b.conf.Latency.JitterBufferLatency, b.conf.Latency.AudioMixerLatency*3/4)
	if err = compositor.SetProperty("latency", uint64(compositorLatency)); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	videoRate, err := gst.NewElement("videorate")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = videoRate.SetProperty("skip-to-first", true); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	caps, err := b.newVideoCapsFilter(true)
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	if err = b.bin.AddElements(compositor, videoRate, caps); err != nil {
		return err
	}

	b.selector = compositor
	return nil
}

func (b *VideoBin) addSelector() error {
	inputSelector, err := gst.NewElement("input-selector")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	videoRate, err := gst.NewElement("videorate")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = videoRate.SetProperty("skip-to-first", true); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	caps, err := b.newVideoCapsFilter(true)
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	if err = b.bin.AddElements(inputSelector, videoRate, caps); err != nil {
		return err
	}

	b.selector = inputSelector
	return nil
}

// fillerGateThreshold is the queue level that opens the filler's gate. A full
// queue stops honoring min-threshold-time, so its level plateaus at
// max-size-time and never reaches anything above it. A max-size-time of zero
// means no limit, so nothing caps the wait.
func fillerGateThreshold(maxSizeTime uint64) uint64 {
	if maxSizeTime > 0 && maxSizeTime < uint64(videoTestSrcDelay) {
		return maxSizeTime
	}
	return uint64(videoTestSrcDelay)
}

// onFillerQueueLevel opens the filler's gate once its queue has filled.
func (b *VideoBin) onFillerQueueLevel(level uint64) {
	if level < b.fillerThreshold {
		return
	}
	b.fillerReady.Store(true)
}

func (b *VideoBin) addVideoTestSrcBin() error {
	testSrcBin := b.bin.NewBin(videoTestSrcName)
	if err := b.bin.AddSourceBin(testSrcBin); err != nil {
		return err
	}

	videoTestSrc, err := gst.NewElement("videotestsrc")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = videoTestSrc.SetProperty("is-live", b.conf.Live); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	videoTestSrc.SetArg("pattern", "black")

	queue, err := gstreamer.BuildQueue("video_test_src_queue", b.conf.Latency.PipelineLatency, false)
	if err != nil {
		return err
	}
	if !b.conf.Compositing {
		// hold the test src behind a late-arriving real track so the monotonic PTS
		// probe below doesn't drop the track's first frames. The compositor path
		// doesn't need it - videotestsrc runs continuously underneath the stack.
		if err = queue.SetProperty("min-threshold-time", uint64(videoTestSrcDelay)); err != nil {
			return errors.ErrGstPipelineError(err)
		}

		maxSizeTime, err := queue.GetProperty("max-size-time")
		if err != nil {
			return errors.ErrGstPipelineError(err)
		}
		mst, ok := maxSizeTime.(uint64)
		if !ok {
			return errors.ErrGstPipelineError(fmt.Errorf("queue max-size-time is %T, not uint64", maxSizeTime))
		}
		b.fillerThreshold = fillerGateThreshold(mst)
	}

	caps, err := b.newVideoCapsFilter(true)
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	if err = testSrcBin.AddElements(videoTestSrc, queue, caps); err != nil {
		return err
	}

	pad := b.selector.GetRequestPad("sink_%u")
	if b.conf.Compositing {
		if err = b.setBackgroundPad(pad); err != nil {
			return err
		}
	} else {
		pad.AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			buf := info.GetBuffer()
			pts := uint64(buf.PresentationTimestamp())
			// A serialized query at the tail counts as data, so the queue can
			// start pushing below min-threshold-time. The level excludes this
			// buffer, already dequeued, so add it back to see what the queue
			// held. An unset duration reads as ClockTimeNone and would wrap
			// the sum.
			if !b.fillerReady.Load() && buf.Duration() != gst.ClockTimeNone {
				if level, levelErr := queue.GetProperty("current-level-time"); levelErr == nil {
					if t, ok := level.(uint64); ok {
						b.onFillerQueueLevel(t + uint64(buf.Duration()))
					}
				}
			}
			b.mu.Lock()
			if !b.fillerReady.Load() || pts < b.lastPTS || b.selectedPad != videoTestSrcName {
				b.mu.Unlock()
				return gst.PadProbeDrop
			}
			b.lastPTS = pts
			b.mu.Unlock()
			return gst.PadProbeOK
		})

		// An empty selectedPad closes every gate, so the filler starts selected.
		if b.selectedPad == "" {
			b.selectedPad = videoTestSrcName
		}
	}
	b.pads[videoTestSrcName] = pad
	return nil
}

// setBackgroundPad places a compositor input over the whole frame, under every track
func (b *VideoBin) setBackgroundPad(pad *gst.Pad) error {
	for _, p := range []struct {
		name  string
		value any
	}{
		{"xpos", 0}, {"ypos", 0}, {"width", int(b.conf.Width)}, {"height", int(b.conf.Height)},
		{"zorder", uint(0)}, {"alpha", 1.0},
	} {
		if err := pad.SetProperty(p.name, p.value); err != nil {
			return errors.ErrGstPipelineError(err)
		}
	}
	return nil
}

// addVideoFillerSrcBin adds the non-live filler: the source's appsrc, whose GAP events become black frames,
// for the spans with no video track in a selector and as the background of a compositor
func (b *VideoBin) addVideoFillerSrcBin() error {
	fillerBin := b.bin.NewBin(videoTestSrcName)
	if err := b.bin.AddSourceBin(fillerBin); err != nil {
		return err
	}

	src := b.conf.VideoFillerSrc
	// an EOS event sent to the appsrc flushes its queue, dropping GAPs still in it; end_of_stream drains it first
	fillerBin.SetEOSFunc(func() bool {
		src.EndStream()
		return false
	})
	src.SetArg("format", "time")
	if err := src.SetProperty("is-live", false); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err := src.SetProperty("caps", b.newVideoCaps(true)); err != nil {
		return errors.ErrGstPipelineError(err)
	}
	caps, err := b.newVideoCapsFilter(true)
	if err != nil {
		return err
	}

	if b.conf.Compositing {
		// as on a track input, videorate repeats each mark up to the next, so the compositor gets a frame per slot
		videoRate, err := gst.NewElement("videorate")
		if err != nil {
			return errors.ErrGstPipelineError(err)
		}
		installVideoGapFill(videoRate.GetStaticPad("sink"), newBlackFrame, false)
		if err = fillerBin.AddElements(src.Element, videoRate, caps); err != nil {
			return err
		}
		pad := b.selector.GetRequestPad("sink_%u")
		if err = b.setBackgroundPad(pad); err != nil {
			return err
		}
		b.pads[videoTestSrcName] = pad
		return nil
	}

	if err = fillerBin.AddElements(src.Element, caps); err != nil {
		return err
	}
	pad := b.selector.GetRequestPad("sink_%u")
	// the pad's first buffer probe, so the probe below sees the fills it chains
	installVideoGapFill(pad, newBlackFrame, false)
	// only stale marks are dropped here; an unselected mark waits in the selector, which pushes it if the switch
	// comes while it waits and drops it once the active pad's running time passes it
	pad.AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
		pts := uint64(info.GetBuffer().PresentationTimestamp())
		b.mu.Lock()
		drop := pts < b.lastPTS
		b.mu.Unlock()
		if drop {
			return gst.PadProbeDrop
		}
		return gst.PadProbeOK
	})
	// marks advance lastPTS as they leave the selector, so one held through a switch does not run ahead of it
	b.selector.GetStaticPad("src").AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
		pts := uint64(info.GetBuffer().PresentationTimestamp())
		b.mu.Lock()
		if pts > b.lastPTS {
			b.lastPTS = pts
		}
		b.mu.Unlock()
		return gst.PadProbeOK
	})

	// An empty selectedPad closes every gate, so the filler starts selected.
	if b.selectedPad == "" {
		b.selectedPad = videoTestSrcName
	}
	b.pads[videoTestSrcName] = pad
	return nil
}

func (b *VideoBin) addEncoder() error {
	videoQueue, err := gstreamer.BuildQueue("video_encoder_queue", b.conf.Latency.PipelineLatency, false)
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = b.bin.AddElement(videoQueue); err != nil {
		return err
	}

	switch b.conf.VideoOutCodec {
	// we only encode h264, the rest are too slow
	case types.MimeTypeH264:
		x264Enc, err := gst.NewElement("x264enc")
		if err != nil {
			return errors.ErrGstPipelineError(err)
		}

		x264Enc.SetArg("speed-preset", "veryfast")

		if b.conf.VideoEncoderThreads > 0 {
			if err = x264Enc.SetProperty("threads", b.conf.VideoEncoderThreads); err != nil {
				return errors.ErrGstPipelineError(err)
			}
		}

		var options []string
		disabledSceneCut := false
		// Streaming outputs always set KeyFrameInterval, so this effectively disables scenecut for RTMP/SRT.
		if b.conf.KeyFrameInterval != 0 {
			keyframeInterval := uint(b.conf.KeyFrameInterval * float64(b.conf.Framerate))
			if err = x264Enc.SetProperty("key-int-max", keyframeInterval); err != nil {
				return errors.ErrGstPipelineError(err)
			}
			options = append(options, "scenecut=0")
			disabledSceneCut = true
		}

		bufCapacity := uint(2000) // 2s
		if b.conf.GetSegmentConfig() != nil {
			// avoid key frames other than at segments boundaries as splitmuxsink can become inconsistent otherwise
			if !disabledSceneCut {
				options = append(options, "scenecut=0")
				disabledSceneCut = true
			}
			bufCapacity = uint(time.Duration(b.conf.GetSegmentConfig().SegmentDuration) * (time.Second / time.Millisecond))
		}
		if bufCapacity > 10000 {
			// Max value allowed by gstreamer
			bufCapacity = 10000
		}
		if err = x264Enc.SetProperty("vbv-buf-capacity", bufCapacity); err != nil {
			return errors.ErrGstPipelineError(err)
		}

		if err = x264Enc.SetProperty("bitrate", uint(b.conf.VideoBitrate)); err != nil {
			return errors.ErrGstPipelineError(err)
		}

		if sc := b.conf.GetStreamConfig(); sc != nil && sc.OutputType == types.OutputTypeRTMP {
			options = append(options, "nal-hrd=cbr")
		}
		if len(options) > 0 {
			optionString := strings.Join(options, ":")
			if err = x264Enc.SetProperty("option-string", optionString); err != nil {
				return errors.ErrGstPipelineError(err)
			}
		}

		caps, err := gst.NewElement("capsfilter")
		if err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err = caps.SetProperty("caps", gst.NewCapsFromString(fmt.Sprintf(
			"video/x-h264,profile=%s,multiview-mode=mono,multiview-flags=(GstVideoMultiviewFlagsSet)0:ffffffff:/right-view-first/left-flipped/left-flopped/right-flipped/right-flopped/half-aspect/mixed-mono",
			b.conf.VideoProfile,
		))); err != nil {
			return errors.ErrGstPipelineError(err)
		}

		if err = b.bin.AddElements(x264Enc, caps); err != nil {
			return err
		}
		return nil

	case types.MimeTypeVP9:
		vp9Enc, err := gst.NewElement("vp9enc")
		if err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err = vp9Enc.SetProperty("deadline", int64(1)); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err = vp9Enc.SetProperty("row-mt", true); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err = vp9Enc.SetProperty("tile-columns", 3); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err = vp9Enc.SetProperty("tile-rows", 1); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err = vp9Enc.SetProperty("frame-parallel", true); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err = vp9Enc.SetProperty("max-quantizer", 52); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err = vp9Enc.SetProperty("min-quantizer", 2); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err = b.bin.AddElement(vp9Enc); err != nil {
			return err
		}

		fallthrough

	default:
		return errors.ErrNotSupported(fmt.Sprintf("%s encoding", b.conf.VideoOutCodec))
	}
}

func (b *VideoBin) addDecodedVideoSink() error {
	var err error
	b.rawVideoTee, err = gst.NewElement("tee")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = b.bin.AddElement(b.rawVideoTee); err != nil {
		return err
	}

	if b.conf.VideoEncoding {
		err = b.addEncoder()
		if err != nil {
			return err
		}
	}

	return nil
}

func (b *VideoBin) addVideoConverter(bin *gstreamer.Bin, name string, screenShare bool) error {
	videoQueue, err := b.buildVideoQueue(bin, "video_input_queue", trackQueueTag(videoBinName, bin))
	if err != nil {
		return err
	}

	if b.conf.Compositing {
		return b.addCompositorInput(bin, videoQueue, name, screenShare)
	}

	videoConvert, err := gst.NewElement("videoconvert")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	videoScale, err := gst.NewElement("videoscale")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	caps, err := b.newVideoCapsFilter(false)
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	if !b.conf.Live {
		installVideoHold(videoConvert.GetStaticPad("sink"))
	}

	return bin.AddElements(videoQueue, videoConvert, videoScale, caps)
}

// addCompositorInput scales to the cell before converting - color conversion costs frame size
func (b *VideoBin) addCompositorInput(bin *gstreamer.Bin, videoQueue *gst.Element, name string, screenShare bool) error {
	crop, err := gst.NewElement("videocrop")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	videoScale, err := gst.NewElement("videoscale")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	// borders here would paint black over what the compositor background should show
	if err = videoScale.SetProperty("add-borders", false); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	videoConvert, err := gst.NewElement("videoconvert")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}

	videoRate, err := gst.NewElement("videorate")
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	if err = videoRate.SetProperty("skip-to-first", true); err != nil {
		return errors.ErrGstPipelineError(err)
	}

	caps, err := b.newVideoCapsFilter(true)
	if err != nil {
		return errors.ErrGstPipelineError(err)
	}
	// without the grace period, frames in flight when the layout moves fail to negotiate
	caps.SetArg("caps-change-mode", "delayed")

	b.mu.Lock()
	b.crops[name] = crop
	b.inputCaps[name] = caps
	b.screenShares[name] = screenShare
	b.mu.Unlock()

	// the crop's sink pad is the last place the frame is still at source resolution
	b.watchSrcDimensions(crop.GetStaticPad("sink"), name)

	if !b.conf.Live {
		installVideoHold(crop.GetStaticPad("sink"))
		installVideoGapFill(videoRate.GetStaticPad("sink"), newEmptyGapBuffer, false)
		installVideoRateResizeRepeat(videoRate.GetStaticPad("sink"))
	}

	return bin.AddElements(videoQueue, crop, videoScale, videoConvert, videoRate, caps)
}

func (b *VideoBin) newVideoCapsFilter(includeFramerate bool) (*gst.Element, error) {
	caps, err := gst.NewElement("capsfilter")
	if err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}
	if err = caps.SetProperty("caps", b.newVideoCaps(includeFramerate)); err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}
	return caps, nil
}

func (b *VideoBin) newVideoCaps(includeFramerate bool) *gst.Caps {
	if includeFramerate {
		return gst.NewCapsFromString(fmt.Sprintf(
			"video/x-raw,framerate=%d/1,format=I420,width=%d,height=%d,colorimetry=bt709,chroma-site=mpeg2,pixel-aspect-ratio=1/1",
			b.conf.Framerate, b.conf.Width, b.conf.Height,
		))
	}
	return gst.NewCapsFromString(fmt.Sprintf(
		"video/x-raw,format=I420,width=%d,height=%d,colorimetry=bt709,chroma-site=mpeg2,pixel-aspect-ratio=1/1",
		b.conf.Width, b.conf.Height,
	))
}

func (b *VideoBin) getSrcPad(name string) *gst.Pad {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.pads[name]
}

func (b *VideoBin) createSrcPad(trackID, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.createSrcPadLocked(trackID, name)
}

func (b *VideoBin) createSrcPadLocked(trackID, name string) error {
	b.names[trackID] = name

	pad := b.selector.GetRequestPad("sink_%u")
	if b.conf.Compositing {
		if err := pad.SetProperty("xpos", 0); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err := pad.SetProperty("ypos", 0); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err := pad.SetProperty("width", int(b.conf.Width)); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err := pad.SetProperty("height", int(b.conf.Height)); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		if err := pad.SetProperty("zorder", uint(1)); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		// an unmute can arrive before the first layout, and the pad starts opaque
		b.layoutAlpha[name] = 1.0
	} else {
		if !b.conf.Live {
			// the pad's first buffer probe, so the probe below sees the fills it chains
			installVideoGapFill(pad, newBlackFrame, b.coordinatedFiller)
		}
		pad.AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			pts := uint64(info.GetBuffer().PresentationTimestamp())

			b.mu.Lock()
			// A pending handover is taken here rather than in a probe of its own,
			// which would sit behind this one and never see a buffer this one drops.
			// After ending, the filler's EOS may already be past the selector and a
			// handover would put this track behind it.
			switched := b.pendingPad == name && !b.ending
			if switched {
				if err := b.selector.SetProperty("active-pad", pad); err != nil {
					b.pendingPad = ""
					b.mu.Unlock()
					b.bin.OnError(errors.ErrGstPipelineError(err))
					return gst.PadProbeDrop
				}
				b.selectedPad = name
				b.pendingPad = ""
			}
			drop := pts < b.lastPTS || !b.trackFeedsSelectorLocked(name)
			if !drop {
				b.lastPTS = pts
			}
			b.mu.Unlock()

			if switched {
				logger.Debugw("active pad changed", "name", name)
			}
			if drop {
				return gst.PadProbeDrop
			}
			return gst.PadProbeOK
		})
		pad.AddProbe(gst.PadProbeTypeEventDownstream, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
			if info.GetEvent().Type() == gst.EventTypeEOS {
				b.onTrackEOS(name)
			}
			return gst.PadProbeOK
		})
	}

	b.pads[name] = pad
	return nil
}

// trackFeedsSelectorLocked reports whether frames from the named track may enter
// the selector: the selected track's always may, and the others only while the
// filler is selected and the egress is not ending.
func (b *VideoBin) trackFeedsSelectorLocked(name string) bool {
	if b.selectedPad == name {
		return true
	}
	return b.selectedPad == videoTestSrcName && !b.ending
}

func (b *VideoBin) watchSrcDimensions(pad *gst.Pad, name string) {
	pad.AddProbe(gst.PadProbeTypeEventDownstream, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
		event := info.GetEvent()
		if event == nil || event.Type() != gst.EventTypeCaps {
			return gst.PadProbeOK
		}

		dims, ok := dimensionsFromCaps(event.ParseCaps())
		if !ok {
			return gst.PadProbeOK
		}

		b.mu.Lock()
		defer b.mu.Unlock()

		if b.srcDims[name] == dims {
			return gst.PadProbeOK
		}
		b.srcDims[name] = dims
		if err := b.setCellTargetLocked(name); err != nil {
			logger.Warnw("failed to update scale target", err, "name", name)
		}
		return gst.PadProbeOK
	})
}

func dimensionsFromCaps(caps *gst.Caps) (videoDimensions, bool) {
	if caps == nil || caps.GetSize() == 0 {
		return videoDimensions{}, false
	}

	s := caps.GetStructureAt(0)
	if s == nil {
		return videoDimensions{}, false
	}

	width, err := s.GetValue("width")
	if err != nil {
		return videoDimensions{}, false
	}
	height, err := s.GetValue("height")
	if err != nil {
		return videoDimensions{}, false
	}

	w, wOK := width.(int)
	h, hOK := height.(int)
	if !wOK || !hOK {
		return videoDimensions{}, false
	}
	return videoDimensions{width: w, height: h}, true
}

// onTrackEOS runs before a track's EOS reaches the selector. The selector
// forwards the active pad's EOS, so while the egress runs the filler takes over
// first and the selector holds this EOS instead.
func (b *VideoBin) onTrackEOS(name string) {
	// shutdown EOS arrives only after the pipeline leaves StateRunning
	if b.bin.GetState() > gstreamer.StateRunning {
		return
	}

	b.mu.Lock()
	if b.pendingPad == name {
		b.pendingPad = ""
	}
	selected := b.selectedPad == name
	var err error
	if selected {
		err = b.setSelectorPadLocked(videoTestSrcName)
	}
	b.mu.Unlock()

	switch {
	case err != nil:
		b.bin.OnError(err)
	case selected:
		logger.Debugw("selected track ended, switched to filler", "name", name)
	}
}

func (b *VideoBin) setTrackVisible(name string, visible bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.setTrackVisibleLocked(name, visible)
}

func (b *VideoBin) setTrackVisibleLocked(name string, visible bool) error {
	if b.conf.Compositing {
		pad, ok := b.pads[name]
		if !ok {
			return errors.New("pad not found: " + name)
		}

		// a layout-hidden pad has width/height 0, which the compositor draws at full input size
		alpha := 0.0
		if visible {
			alpha = b.layoutAlpha[name]
		}
		if err := pad.SetProperty("alpha", alpha); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		// remembered so a later layout recalc doesn't un-mute the track
		b.muted[name] = !visible

		logger.Debugw("track visibility changed", "name", name, "visible", visible)
		return nil
	}

	if visible {
		return b.setSelectorPadLocked(name)
	}
	if b.pendingPad == name {
		b.pendingPad = ""
	}
	if b.selectedPad == name {
		return b.setSelectorPadLocked(videoTestSrcName)
	}
	return nil
}

// markEnding is the video bin's EOS function. sendEOS runs it before it pushes
// EOS into the filler, so a handover either completes before the filler's EOS
// exists or is not taken.
func (b *VideoBin) markEnding() bool {
	b.mu.Lock()
	b.ending = true
	b.mu.Unlock()
	return true
}

func (b *VideoBin) setSelectorPad(name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.setSelectorPadLocked(name)
}

func (b *VideoBin) setSelectorPadLocked(name string) error {
	pad, ok := b.pads[name]
	if !ok {
		return errors.New("pad not found: " + name)
	}

	// The filler takes over at once: its own gate drops every buffer until it is
	// selected. Non-live runs the test source unpaced, where it would outrun any track.
	if name == videoTestSrcName || (!b.conf.Live && !b.coordinatedFiller) {
		if err := b.selector.SetProperty("active-pad", pad); err != nil {
			return errors.ErrGstPipelineError(err)
		}
		b.selectedPad = name
		return nil
	}

	// Switching on subscribe silences what is on screen before the incoming track
	// produces, so that track's own gate takes the selector on its first buffer.
	b.pendingPad = name
	return nil
}
