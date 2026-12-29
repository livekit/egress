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

package config

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/go-gst/go-gst/gst/app"
	"github.com/linkdata/deadlock"
	"github.com/pion/webrtc/v4"
	"go.opentelemetry.io/otel"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/livekit/protocol/egress"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/pipeline/tempo"
	"github.com/livekit/egress/pkg/types"
)

type PipelineConfig struct {
	BaseConfig `yaml:",inline"`

	HandlerID string `yaml:"handler_id"`
	TmpDir    string `yaml:"tmp_dir"`

	// raw stream url -> error, for streams whose host lookup failed when the request was validated
	StreamLookupFailures map[string]string `yaml:"stream_lookup_failures,omitempty"`

	types.RequestType `yaml:"-"`
	SourceConfig      `yaml:"-"`
	AudioConfig       `yaml:"-"`
	VideoConfig       `yaml:"-"`

	Outputs              map[types.EgressType][]OutputConfig `yaml:"-"`
	OutputCount          atomic.Int32                        `yaml:"-"`
	FinalizationRequired bool                                `yaml:"-"`

	Info            *livekit.EgressInfo `yaml:"-"`
	RequestedAt     int64               `yaml:"-"`
	infoMu          deadlock.Mutex      `yaml:"-"`
	Manifest        *Manifest           `yaml:"-"`
	Live            bool                `yaml:"-"`
	IsReplay        bool                `yaml:"-"`
	Passthrough     bool                `yaml:"-"`
	StorageObserver StorageObserver     `yaml:"-"`
}

type StorageObserver interface {
	OnStorageEvent(egressID, operation, path string, size, lifetimeDays int64)
}

var (
	tracer = otel.Tracer("github.com/livekit/egress/pkg/config")
)

type SourceConfig struct {
	SourceType types.SourceType
	WebSourceParams
	SDKSourceParams
}

type WebSourceParams struct {
	AwaitStartSignal bool
	Display          string
	Layout           string
	Token            string
	BaseUrl          string
	WebUrl           string
}

type SDKSourceParams struct {
	TrackID         string
	AudioTrackID    string
	VideoTrackID    string
	Identity        string
	TrackSource     string
	TrackKind       string
	ScreenShare     bool
	Compositing     bool
	VideoInCodec    types.MimeType
	AudioTracks     []*TrackSource
	VideoTracks     []*TrackSource
	AudioRoutes     []AudioRouteConfig
	CaptureAudioAll bool
	VideoSelection  *TrackSelection
	DataSelection   *TrackSelection
	// VideoFillerSrc, when set, is a non-live pipeline's filler in place of videotestsrc: the source sends it a GAP
	// event for each span to show as black, the spans with no video track for a selector and the whole output for a
	// compositor, which draws the tracks over it
	VideoFillerSrc *app.Source
	// AudioFillerSrc, when set, is a non-live mixing pipeline's silence in place of audiotestsrc: the source sends it a
	// GAP event for each span of the output it covers, so the mixer runs to the end of the output with or without tracks
	AudioFillerSrc *app.Source
}

type AudioRouteConfig struct {
	Match   TrackMatch
	Channel livekit.AudioChannel
	Exclude bool
}

type TrackSource struct {
	TrackID             string
	TrackName           string
	TrackKind           lksdk.TrackKind
	ParticipantIdentity string
	PublicationSource   livekit.TrackSource
	ParticipantKind     lksdk.ParticipantKind
	AudioChannel        *livekit.AudioChannel
	AppSrc              *app.Source
	MimeType            types.MimeType
	PayloadType         webrtc.PayloadType
	ClockRate           uint32
	Stereo              bool
	TempoController     *tempo.Controller
	// OnKeyframeRequired repeats PLIs until OnKeyframeReceived is called
	OnKeyframeRequired func()
	// OnKeyframeRequested sends a single throttled PLI
	OnKeyframeRequested func()
	OnKeyframeReceived  func()
}

type AudioConfig struct {
	AudioEnabled     bool
	AudioTranscoding bool
	AudioOutCodec    types.MimeType
	AudioBitrate     int32
	AudioFrequency   int32
	AudioMixing      livekit.AudioMixing
}

type VideoConfig struct {
	VideoEnabled     bool
	VideoDecoding    bool
	VideoEncoding    bool
	VideoOutCodec    types.MimeType
	VideoProfile     types.Profile
	Width            int32
	Height           int32
	Depth            int32
	Framerate        int32
	VideoBitrate     int32
	KeyFrameInterval float64
}

// NewHandlerConfig returns the config passed to the handler process for a validated request.
func NewHandlerConfig(base BaseConfig, handlerID, tmpDir string, validated *PipelineConfig) *PipelineConfig {
	return &PipelineConfig{
		BaseConfig:           base,
		HandlerID:            handlerID,
		TmpDir:               tmpDir,
		StreamLookupFailures: validated.StreamLookupFailures,
	}
}

func NewPipelineConfig(confString string, req *rpc.StartEgressRequest) (*PipelineConfig, error) {
	p := &PipelineConfig{
		BaseConfig: BaseConfig{
			Logging: &logger.Config{
				Level: logLevelInfo,
			},
		},
		Outputs: make(map[types.EgressType][]OutputConfig),
		Live:    true,
	}

	if err := yaml.Unmarshal([]byte(confString), p); err != nil {
		return nil, errors.ErrCouldNotParseConfig(err)
	}

	if err := p.InitLogger("egress",
		"nodeID", p.NodeID,
		"handlerID", p.HandlerID,
		"clusterID", p.ClusterID,
		"egressID", req.EgressId,
	); err != nil {
		return nil, err
	}

	return p, p.Update(context.Background(), req)
}

func GetValidatedPipelineConfig(ctx context.Context, conf *ServiceConfig, req *rpc.StartEgressRequest) (*PipelineConfig, error) {
	ctx, span := tracer.Start(ctx, "config.GetValidatedPipelineConfig")
	defer span.End()

	p := &PipelineConfig{
		BaseConfig: conf.BaseConfig,
		TmpDir:     path.Join(TmpDir, req.EgressId),
		Outputs:    make(map[types.EgressType][]OutputConfig),
		Live:       true,
	}

	return p, p.Update(ctx, req)
}

func (p *PipelineConfig) Update(ctx context.Context, request *rpc.StartEgressRequest) error {
	if request.EgressId == "" {
		return errors.ErrInvalidInput("egressID")
	}

	now := time.Now().UnixNano()

	// an unset request time is filled in the request, which the handler process receives
	if request.RequestedAt == 0 {
		request.RequestedAt = now
	}
	p.RequestedAt = request.RequestedAt

	// start with defaults
	p.Info = &livekit.EgressInfo{
		EgressId:   request.EgressId,
		RoomId:     request.RoomId,
		RoomName:   request.RoomName,
		Status:     livekit.EgressStatus_EGRESS_STARTING,
		StartedAt:  now,
		UpdatedAt:  now,
		RetryCount: request.RetryCount,
	}

	p.AudioConfig = AudioConfig{
		AudioBitrate:   128,
		AudioFrequency: 44100,
	}
	p.VideoConfig = VideoConfig{
		VideoProfile: types.ProfileMain,
		Width:        1280,
		Height:       720,
		Depth:        24,
		Framerate:    30,
		VideoBitrate: 3000,
	}

	connectionInfoRequired := true
	switch req := request.Request.(type) {
	case *rpc.StartEgressRequest_RoomComposite:
		p.RequestType = types.RequestTypeRoomComposite
		clone := proto.Clone(req.RoomComposite).(*livekit.RoomCompositeEgressRequest)
		p.Info.Request = &livekit.EgressInfo_RoomComposite{
			RoomComposite: clone,
		}
		egress.RedactEncodedOutputs(clone)

		if p.UsesTemplateSDKCompositing(req.RoomComposite.CustomBaseUrl) {
			p.AudioMixing = req.RoomComposite.AudioMixing
			p.SourceType = types.SourceTypeSDK
			p.Compositing = !req.RoomComposite.AudioOnly
		} else if ShouldUseSDKSource(req.RoomComposite) {
			p.AudioMixing = req.RoomComposite.AudioMixing
			p.SourceType = types.SourceTypeSDK
		} else {
			p.SourceType = types.SourceTypeWeb
		}

		p.AwaitStartSignal = true

		p.Info.RoomName = req.RoomComposite.RoomName
		p.Layout = req.RoomComposite.Layout
		if req.RoomComposite.CustomBaseUrl != "" {
			p.BaseUrl = req.RoomComposite.CustomBaseUrl
		} else {
			p.BaseUrl = p.TemplateBase
		}
		if p.SourceType == types.SourceTypeWeb {
			baseUrl, err := url.Parse(p.BaseUrl)
			if err != nil || !isHttp(baseUrl) {
				return errors.ErrInvalidInput("template base url")
			}
		}

		if !req.RoomComposite.VideoOnly {
			p.AudioEnabled = true
			p.AudioTranscoding = true
		}
		if !req.RoomComposite.AudioOnly {
			p.VideoEnabled = true
			p.VideoInCodec = types.MimeTypeRawVideo
			p.VideoDecoding = true
		}
		if !p.AudioEnabled && !p.VideoEnabled {
			return errors.ErrInvalidInput("audio_only and video_only")
		}

		// encoding options
		switch opts := req.RoomComposite.Options.(type) {
		case *livekit.RoomCompositeEgressRequest_Preset:
			p.applyPreset(opts.Preset)

		case *livekit.RoomCompositeEgressRequest_Advanced:
			if err := p.applyAdvanced(opts.Advanced); err != nil {
				return err
			}
		}

		// output params
		if err := p.updateEncodedOutputs(ctx, req.RoomComposite); err != nil {
			return err
		}

	case *rpc.StartEgressRequest_Web:
		p.RequestType = types.RequestTypeWeb
		clone := proto.Clone(req.Web).(*livekit.WebEgressRequest)
		p.Info.Request = &livekit.EgressInfo_Web{
			Web: clone,
		}
		egress.RedactEncodedOutputs(clone)

		connectionInfoRequired = false
		p.SourceType = types.SourceTypeWeb
		p.AwaitStartSignal = req.Web.AwaitStartSignal

		p.WebUrl = req.Web.Url
		webUrl, err := url.Parse(p.WebUrl)
		if err != nil || !isHttp(webUrl) {
			return errors.ErrInvalidInput("web url")
		}

		if !req.Web.VideoOnly {
			p.AudioEnabled = true
			p.AudioTranscoding = true
		}
		if !req.Web.AudioOnly {
			p.VideoEnabled = true
			p.VideoInCodec = types.MimeTypeRawVideo
			p.VideoDecoding = true
		}
		if !p.AudioEnabled && !p.VideoEnabled {
			return errors.ErrInvalidInput("audio_only and video_only")
		}

		// encoding options
		switch opts := req.Web.Options.(type) {
		case *livekit.WebEgressRequest_Preset:
			p.applyPreset(opts.Preset)

		case *livekit.WebEgressRequest_Advanced:
			if err = p.applyAdvanced(opts.Advanced); err != nil {
				return err
			}
		}

		// output params
		if err = p.updateEncodedOutputs(ctx, req.Web); err != nil {
			return err
		}

	case *rpc.StartEgressRequest_Participant:
		p.RequestType = types.RequestTypeParticipant
		clone := proto.Clone(req.Participant).(*livekit.ParticipantEgressRequest)
		p.Info.Request = &livekit.EgressInfo_Participant{
			Participant: clone,
		}
		egress.RedactEncodedOutputs(clone)

		p.SourceType = types.SourceTypeSDK

		p.Info.RoomName = req.Participant.RoomName
		p.AudioEnabled = true
		p.AudioTranscoding = true
		p.VideoEnabled = true
		p.VideoDecoding = true
		p.Identity = req.Participant.Identity
		p.ScreenShare = req.Participant.ScreenShare
		if p.Identity == "" {
			return errors.ErrInvalidInput("identity")
		}

		// encoding options
		switch opts := req.Participant.Options.(type) {
		case *livekit.ParticipantEgressRequest_Preset:
			p.applyPreset(opts.Preset)

		case *livekit.ParticipantEgressRequest_Advanced:
			if err := p.applyAdvanced(opts.Advanced); err != nil {
				return err
			}
		}

		// output params
		if err := p.updateEncodedOutputs(ctx, req.Participant); err != nil {
			return err
		}

	case *rpc.StartEgressRequest_TrackComposite:
		p.RequestType = types.RequestTypeTrackComposite
		clone := proto.Clone(req.TrackComposite).(*livekit.TrackCompositeEgressRequest)
		p.Info.Request = &livekit.EgressInfo_TrackComposite{
			TrackComposite: clone,
		}
		egress.RedactEncodedOutputs(clone)

		p.SourceType = types.SourceTypeSDK

		p.Info.RoomName = req.TrackComposite.RoomName
		if audioTrackID := req.TrackComposite.AudioTrackId; audioTrackID != "" {
			p.AudioEnabled = true
			p.AudioTrackID = audioTrackID
			p.AudioTranscoding = true
		}
		if videoTrackID := req.TrackComposite.VideoTrackId; videoTrackID != "" {
			p.VideoEnabled = true
			p.VideoTrackID = videoTrackID
			p.VideoDecoding = true
		}
		if !p.AudioEnabled && !p.VideoEnabled {
			return errors.ErrInvalidInput("audio_track_id or video_track_id")
		}

		// encoding options
		switch opts := req.TrackComposite.Options.(type) {
		case *livekit.TrackCompositeEgressRequest_Preset:
			p.applyPreset(opts.Preset)

		case *livekit.TrackCompositeEgressRequest_Advanced:
			if err := p.applyAdvanced(opts.Advanced); err != nil {
				return err
			}
		}

		// output params
		if err := p.updateEncodedOutputs(ctx, req.TrackComposite); err != nil {
			return err
		}

	case *rpc.StartEgressRequest_Track:
		p.RequestType = types.RequestTypeTrack
		p.Passthrough = true
		clone := proto.Clone(req.Track).(*livekit.TrackEgressRequest)
		p.Info.Request = &livekit.EgressInfo_Track{
			Track: clone,
		}
		egress.RedactDirectOutputs(clone)

		p.SourceType = types.SourceTypeSDK

		p.Info.RoomName = req.Track.RoomName
		p.TrackID = req.Track.TrackId
		if p.TrackID == "" {
			return errors.ErrInvalidInput("track_id")
		}

		if err := p.updateDirectOutput(ctx, req.Track); err != nil {
			return err
		}

	case *rpc.StartEgressRequest_Replay:
		replayReq := req.Replay
		clone := proto.Clone(replayReq).(*livekit.ExportReplayRequest)
		p.Info.Request = &livekit.EgressInfo_Replay{
			Replay: clone,
		}
		egress.RedactStartEgressRequest(clone)
		p.IsReplay = true

		// encoding options
		switch opts := replayReq.Encoding.(type) {
		case *livekit.ExportReplayRequest_Preset:
			p.applyPreset(opts.Preset)
		case *livekit.ExportReplayRequest_Advanced:
			if err := p.applyAdvanced(opts.Advanced); err != nil {
				return err
			}
		}

		if err := p.applyPassthrough(replayReq); err != nil {
			return err
		}

		ci, err := p.applyV2Source(replayReq)
		if err != nil {
			return err
		}
		connectionInfoRequired = ci

		// output params
		if err := p.updateOutputs(ctx, replayReq); err != nil {
			return err
		}

	case *rpc.StartEgressRequest_Egress:
		egressReq := req.Egress
		clone := proto.Clone(egressReq).(*livekit.StartEgressRequest)
		p.Info.Request = &livekit.EgressInfo_Egress{
			Egress: clone,
		}
		egress.RedactStartEgressRequest(clone)

		if egressReq.RoomName != "" {
			p.Info.RoomName = egressReq.RoomName
		}

		// encoding options
		switch opts := egressReq.Encoding.(type) {
		case *livekit.StartEgressRequest_Preset:
			p.applyPreset(opts.Preset)
		case *livekit.StartEgressRequest_Advanced:
			if err := p.applyAdvanced(opts.Advanced); err != nil {
				return err
			}
		}

		if err := p.applyPassthrough(egressReq); err != nil {
			return err
		}

		ci, err := p.applyV2Source(egressReq)
		if err != nil {
			return err
		}
		connectionInfoRequired = ci

		// output params
		if err := p.updateOutputs(ctx, egressReq); err != nil {
			return err
		}

	default:
		return errors.ErrInvalidInput("request")
	}

	if err := p.validateTrackPreserving(); err != nil {
		return err
	}

	// the passthrough preset is shared with request types that always transcode
	if p.Passthrough && p.RequestType != types.RequestTypeTrack && p.RequestType != types.RequestTypeMedia {
		return errors.ErrInvalidInput("preset")
	}

	switch p.SourceType {
	case types.SourceTypeWeb:
		p.Info.SourceType = livekit.EgressSourceType_EGRESS_SOURCE_TYPE_WEB
	case types.SourceTypeSDK:
		p.Info.SourceType = livekit.EgressSourceType_EGRESS_SOURCE_TYPE_SDK
	}

	// connection info
	if connectionInfoRequired {
		// token
		if request.Token != "" {
			p.Token = request.Token
		} else if p.ApiKey != "" && p.ApiSecret != "" && p.Info.RoomName != "" {
			token, err := egress.BuildEgressToken(p.Info.EgressId, p.ApiKey, p.ApiSecret, p.Info.RoomName)
			if err != nil {
				return err
			}
			p.Token = token
		} else {
			return errors.ErrInvalidInput("token or api key/secret")
		}

		// url
		if request.WsUrl != "" {
			p.WsUrl = request.WsUrl
		} else if p.WsUrl == "" {
			return errors.ErrInvalidInput("ws_url")
		}
	}

	p.Latency = p.getLatencyConfig(p.RequestType)
	applyLatencyDefaults(&p.Latency)

	if !p.Passthrough {
		err := p.validateAndUpdateOutputParams()
		if err != nil {
			return err
		}
	}

	p.initManifest()
	return nil
}

func (p *PipelineConfig) validateTrackPreserving() error {
	hasMCAP := false
	outputs := 0
	for _, o := range p.Outputs {
		outputs += len(o)
	}
	for _, o := range p.Outputs[types.EgressTypeFile] {
		hasMCAP = hasMCAP || o.GetOutputType() == types.OutputTypeMCAP
	}

	switch {
	case p.DataSelection != nil && !hasMCAP:
		return errors.ErrInvalidInput("media.data requires an MCAP file output")
	case p.VideoSelection != nil && !hasMCAP:
		return errors.ErrInvalidInput("media.videos requires an MCAP file output")
	case !hasMCAP:
		return nil
	case p.RequestType != types.RequestTypeMedia:
		return errors.ErrInvalidInput("MCAP requires a media source")
	case outputs != 1:
		return errors.ErrInvalidInput("MCAP must be the only output")
	}
	for _, r := range p.AudioRoutes {
		if r.Channel != livekit.AudioChannel_AUDIO_CHANNEL_BOTH {
			return errors.ErrInvalidInput("MCAP audio route channel")
		}
	}
	return nil
}

func ShouldUseSDKSource(req interface {
	GetLayout() string
	GetAudioOnly() bool
	GetCustomBaseUrl() string
}) bool {
	return req.GetAudioOnly() && req.GetLayout() == "" && req.GetCustomBaseUrl() == ""
}

// UsesTemplateSDKCompositing reports whether a request takes the SDK compositor instead of Chrome
func (c *BaseConfig) UsesTemplateSDKCompositing(customBaseUrl string) bool {
	return c.EnableTemplateSDK && customBaseUrl == ""
}

// TemplateSourceIsSDK reports whether a request runs on the SDK source; routing and admission must agree or capacity is misbooked
func (c *BaseConfig) TemplateSourceIsSDK(req interface {
	GetLayout() string
	GetAudioOnly() bool
	GetCustomBaseUrl() string
}) bool {
	return egress.UsesSDKSource(req, egress.CostOptions{TemplateSDK: c.EnableTemplateSDK})
}

func (c *BaseConfig) IsSDKSourceRequest(req *rpc.StartEgressRequest) bool {
	switch r := req.Request.(type) {
	case *rpc.StartEgressRequest_RoomComposite:
		return c.TemplateSourceIsSDK(r.RoomComposite)
	case *rpc.StartEgressRequest_Web:
		return false
	case *rpc.StartEgressRequest_Egress:
		return c.isV2SDKSource(r.Egress)
	case *rpc.StartEgressRequest_Replay:
		return c.isV2SDKSource(r.Replay)
	}
	return true
}

func (c *BaseConfig) isV2SDKSource(req egress.EgressRequest) bool {
	if req == nil {
		return true
	}
	if req.GetWeb() != nil {
		return false
	}
	if t := req.GetTemplate(); t != nil {
		return c.TemplateSourceIsSDK(t)
	}
	return true
}

// applyV2Source handles the shared Template/Web/Media source switch for the v2
// request shape. Satisfied by both *livekit.StartEgressRequest and *livekit.ExportReplayRequest.
func (p *PipelineConfig) applyV2Source(req egress.EgressRequest) (connectionInfoRequired bool, err error) {
	connectionInfoRequired = true

	switch {
	case req.GetTemplate() != nil:
		tmpl := req.GetTemplate()
		p.RequestType = types.RequestTypeTemplate

		if p.UsesTemplateSDKCompositing(tmpl.CustomBaseUrl) {
			p.SourceType = types.SourceTypeSDK
			p.Compositing = !tmpl.AudioOnly
		} else if ShouldUseSDKSource(tmpl) {
			p.SourceType = types.SourceTypeSDK
		} else {
			p.SourceType = types.SourceTypeWeb
		}
		p.AwaitStartSignal = true

		p.Layout = tmpl.Layout
		if tmpl.CustomBaseUrl != "" {
			p.BaseUrl = tmpl.CustomBaseUrl
		} else {
			p.BaseUrl = p.TemplateBase
		}
		if p.SourceType == types.SourceTypeWeb {
			baseUrl, perr := url.Parse(p.BaseUrl)
			if perr != nil || !isHttp(baseUrl) {
				return connectionInfoRequired, errors.ErrInvalidInput("template base url")
			}
		}

		if !tmpl.VideoOnly {
			p.AudioEnabled = true
			p.AudioTranscoding = true
		}
		if !tmpl.AudioOnly {
			p.VideoEnabled = true
			p.VideoInCodec = types.MimeTypeRawVideo
			p.VideoDecoding = true
		}
		if !p.AudioEnabled && !p.VideoEnabled {
			return connectionInfoRequired, errors.ErrInvalidInput("audio_only and video_only")
		}

	case req.GetWeb() != nil:
		web := req.GetWeb()
		p.RequestType = types.RequestTypeWeb
		connectionInfoRequired = false
		p.SourceType = types.SourceTypeWeb
		p.AwaitStartSignal = web.AwaitStartSignal

		p.WebUrl = web.Url
		webUrl, perr := url.Parse(p.WebUrl)
		if perr != nil || !isHttp(webUrl) {
			return connectionInfoRequired, errors.ErrInvalidInput("web url")
		}

		if !web.VideoOnly {
			p.AudioEnabled = true
			p.AudioTranscoding = true
		}
		if !web.AudioOnly {
			p.VideoEnabled = true
			p.VideoInCodec = types.MimeTypeRawVideo
			p.VideoDecoding = true
		}
		if !p.AudioEnabled && !p.VideoEnabled {
			return connectionInfoRequired, errors.ErrInvalidInput("audio_only and video_only")
		}

	case req.GetMedia() != nil:
		media := req.GetMedia()
		p.RequestType = types.RequestTypeMedia
		p.SourceType = types.SourceTypeSDK

		if media.Data != nil {
			if p.IsReplay {
				return connectionInfoRequired, errors.ErrInvalidInput("media.data replay")
			}
			selection, err := parseDataSelection(media.Data)
			if err != nil {
				return connectionInfoRequired, err
			}
			p.DataSelection = selection
		}

		// video
		switch v := media.Video.(type) {
		case *livekit.MediaSource_VideoTrackId:
			p.VideoEnabled = true
			p.VideoDecoding = !p.Passthrough
			p.VideoTrackID = v.VideoTrackId
			if p.Passthrough {
				p.TrackID = v.VideoTrackId
			}
		case *livekit.MediaSource_ParticipantVideo:
			p.VideoEnabled = true
			p.VideoDecoding = true
			p.Identity = v.ParticipantVideo.Identity
			p.ScreenShare = v.ParticipantVideo.PreferScreenShare
		case *livekit.MediaSource_Videos:
			selection, err := parseVideoSelection(v.Videos)
			if err != nil {
				return connectionInfoRequired, err
			}
			p.VideoEnabled = true
			p.VideoSelection = selection
		}

		if err := p.applyMediaAudio(media.Audio); err != nil {
			return connectionInfoRequired, err
		}

		if !p.AudioEnabled && !p.VideoEnabled && p.DataSelection == nil {
			return connectionInfoRequired, errors.ErrInvalidInput("audio, video or data")
		}

	default:
		return connectionInfoRequired, errors.ErrInvalidInput("source")
	}

	return connectionInfoRequired, nil
}

func (p *PipelineConfig) applyMediaAudio(audio *livekit.AudioConfig) error {
	if audio == nil || (!audio.CaptureAll && len(audio.Routes) == 0) {
		return nil
	}
	if !audio.CaptureAll && !slices.ContainsFunc(audio.Routes, func(r *livekit.AudioRoute) bool { return !r.Exclude }) {
		return errors.ErrInvalidInput("media.audio")
	}

	p.AudioEnabled = true
	p.AudioTranscoding = !p.Passthrough
	p.CaptureAudioAll = audio.CaptureAll
	for _, route := range audio.Routes {
		p.AudioRoutes = append(p.AudioRoutes, AudioRouteConfig{
			Match:   newAudioTrackMatch(route),
			Channel: route.Channel,
			Exclude: route.Exclude,
		})
	}
	if p.Passthrough {
		p.TrackID = p.AudioRoutes[0].Match.TrackID
	}
	return nil
}

func newAudioTrackMatch(route *livekit.AudioRoute) TrackMatch {
	m := TrackMatch{TrackName: route.TrackName}
	switch v := route.Match.(type) {
	case *livekit.AudioRoute_TrackId:
		m.TrackID = v.TrackId
	case *livekit.AudioRoute_ParticipantIdentity:
		m.ParticipantIdentity = v.ParticipantIdentity
	case *livekit.AudioRoute_ParticipantKind:
		kind := lksdk.ParticipantKind(v.ParticipantKind)
		m.ParticipantKind = &kind
	}
	return m
}

func parseVideoSelection(videos *livekit.VideoConfig) (*TrackSelection, error) {
	if videos == nil {
		return nil, errors.ErrInvalidInput("media.videos")
	}
	selection := &TrackSelection{CaptureAll: videos.CaptureAll}
	capturesAny := videos.CaptureAll
	for _, s := range videos.Selectors {
		if s == nil {
			return nil, errors.ErrInvalidInput("media.videos.selectors")
		}
		m := TrackMatch{TrackName: s.TrackName}
		switch v := s.Match.(type) {
		case *livekit.VideoSelector_TrackId:
			m.TrackID = v.TrackId
		case *livekit.VideoSelector_ParticipantIdentity:
			m.ParticipantIdentity = v.ParticipantIdentity
		}
		if m == (TrackMatch{}) {
			return nil, errors.ErrInvalidInput("media.videos.selectors")
		}
		capturesAny = capturesAny || !s.Exclude
		selection.Selectors = append(selection.Selectors, TrackSelector{Match: m, Exclude: s.Exclude})
	}
	if !capturesAny {
		return nil, errors.ErrInvalidInput("media.videos")
	}
	return selection, nil
}

func parseDataSelection(data *livekit.DataConfig) (*TrackSelection, error) {
	selection := &TrackSelection{CaptureAll: data.CaptureAll}
	capturesAny := data.CaptureAll
	for _, s := range data.Selectors {
		if s == nil {
			return nil, errors.ErrInvalidInput("media.data.selectors")
		}
		m := TrackMatch{TrackName: s.TrackName}
		switch v := s.Match.(type) {
		case *livekit.DataSelector_TrackId:
			m.TrackID = v.TrackId
		case *livekit.DataSelector_ParticipantIdentity:
			m.ParticipantIdentity = v.ParticipantIdentity
		}
		if m == (TrackMatch{}) {
			return nil, errors.ErrInvalidInput("media.data.selectors")
		}
		capturesAny = capturesAny || !s.Exclude
		selection.Selectors = append(selection.Selectors, TrackSelector{Match: m, Exclude: s.Exclude})
	}
	if !capturesAny {
		return nil, errors.ErrInvalidInput("media.data")
	}
	return selection, nil
}

// MCAP is passthrough by construction, so the preset's single-track remux doesn't apply to it
func (p *PipelineConfig) applyPassthrough(req egress.EgressRequest) error {
	if !p.Passthrough {
		return nil
	}
	for _, o := range req.GetOutputs() {
		if f := o.GetFile(); f != nil && f.FileType == livekit.EncodedFileType_MCAP {
			p.Passthrough = false
			return nil
		}
	}
	return validatePassthrough(req)
}

// rejects shapes a remux cannot express — downgrading silently would return re-encoded media
func validatePassthrough(req egress.EgressRequest) error {
	media := req.GetMedia()
	if media == nil {
		return errors.ErrInvalidInput("passthrough source")
	}

	var videoTrackID string
	switch v := media.Video.(type) {
	case *livekit.MediaSource_VideoTrackId:
		if v.VideoTrackId == "" {
			return errors.ErrInvalidInput("passthrough video_track_id")
		}
		videoTrackID = v.VideoTrackId
	case *livekit.MediaSource_ParticipantVideo:
		return errors.ErrInvalidInput("passthrough participant_video")
	case *livekit.MediaSource_Videos:
		return errors.ErrInvalidInput("media.videos requires an MCAP file output")
	}
	if media.Data != nil {
		return errors.ErrInvalidInput("media.data requires an MCAP file output")
	}

	var audioTrackID string
	if media.Audio != nil {
		switch {
		case media.Audio.CaptureAll:
			return errors.ErrInvalidInput("passthrough capture_all")
		case len(media.Audio.Routes) > 1:
			return errors.ErrInvalidInput("passthrough audio routes")
		case len(media.Audio.Routes) == 1:
			if media.Audio.Routes[0].Exclude || media.Audio.Routes[0].TrackName != "" {
				return errors.ErrInvalidInput("passthrough audio route")
			}
			m, ok := media.Audio.Routes[0].Match.(*livekit.AudioRoute_TrackId)
			if !ok {
				return errors.ErrInvalidInput("passthrough audio route match")
			}
			if m.TrackId == "" {
				return errors.ErrInvalidInput("passthrough audio route track_id")
			}
			audioTrackID = m.TrackId
		}
	}

	if (videoTrackID == "") == (audioTrackID == "") {
		return errors.ErrInvalidInput("passthrough track_id")
	}

	outputs := req.GetOutputs()
	if len(outputs) != 1 {
		return errors.ErrInvalidInput("passthrough outputs")
	}
	switch o := outputs[0].Config.(type) {
	case *livekit.Output_File:
		if o.File.FileType != livekit.EncodedFileType_DEFAULT_FILETYPE {
			return errors.ErrInvalidInput("passthrough file_type")
		}
	default:
		return errors.ErrInvalidInput("passthrough output")
	}

	return nil
}

func (p *PipelineConfig) validateAndUpdateOutputParams() error {
	compatibleAudioCodecs, compatibleVideoCodecs, err := p.validateAndUpdateOutputCodecs()
	if err != nil {
		return err
	}

	// Find a compatible file format if not set
	err = p.updateOutputType(compatibleAudioCodecs, compatibleVideoCodecs)
	if err != nil {
		return err
	}

	// Select a codec compatible with all outputs
	if p.AudioEnabled {
		for _, o := range p.GetEncodedOutputs() {

			if compatibleAudioCodecs[types.DefaultAudioCodecs[o.GetOutputType()]] {
				p.AudioOutCodec = types.DefaultAudioCodecs[o.GetOutputType()]
				break
			}
		}
		if p.AudioOutCodec == "" {
			// No default codec found. Pick a random compatible one
			for k := range compatibleAudioCodecs {
				p.AudioOutCodec = k
			}
		}
	}

	if p.VideoEnabled {
		for _, o := range p.GetEncodedOutputs() {
			if compatibleVideoCodecs[types.DefaultVideoCodecs[o.GetOutputType()]] {
				p.VideoOutCodec = types.DefaultVideoCodecs[o.GetOutputType()]
				break
			}
		}
		if p.VideoOutCodec == "" {
			// No default codec found. Pick a random compatible one
			for k := range compatibleVideoCodecs {
				p.VideoOutCodec = k
			}
		}
	}

	return nil
}

func (p *PipelineConfig) validateAndUpdateOutputCodecs() (compatibleAudioCodecs map[types.MimeType]bool, compatibleVideoCodecs map[types.MimeType]bool, err error) {
	compatibleAudioCodecs = make(map[types.MimeType]bool)
	compatibleVideoCodecs = make(map[types.MimeType]bool)

	// Find video and audio codecs compatible with all outputs
	if p.AudioEnabled {
		if p.AudioOutCodec == "" {
			compatibleAudioCodecs = types.AllOutputAudioCodecs
		} else {
			compatibleAudioCodecs[p.AudioOutCodec] = true
		}

		for _, o := range p.GetEncodedOutputs() {
			compatibleAudioCodecs = types.GetMapIntersection(compatibleAudioCodecs, types.CodecCompatibility[o.GetOutputType()])
			if len(compatibleAudioCodecs) == 0 {
				if p.AudioOutCodec == "" {
					return nil, nil, errors.ErrNoCompatibleCodec
				}
				// Return a more specific error if a codec was provided
				return nil, nil, errors.ErrIncompatible(o.GetOutputType(), p.AudioOutCodec)

			}
		}
	}

	if p.VideoEnabled {
		if p.VideoOutCodec == "" {
			compatibleVideoCodecs = types.AllOutputVideoCodecs
		} else {
			compatibleVideoCodecs[p.VideoOutCodec] = true
		}

		for _, o := range p.GetEncodedOutputs() {
			compatibleVideoCodecs = types.GetMapIntersection(compatibleVideoCodecs, types.CodecCompatibility[o.GetOutputType()])
			if len(compatibleVideoCodecs) == 0 {
				if p.VideoOutCodec == "" {
					return nil, nil, errors.ErrNoCompatibleCodec
				}
				// Return a more specific error if a codec was provided
				return nil, nil, errors.ErrIncompatible(o.GetOutputType(), p.VideoOutCodec)

			}
		}
	}
	return compatibleAudioCodecs, compatibleVideoCodecs, nil
}

func (p *PipelineConfig) updateOutputType(compatibleAudioCodecs map[types.MimeType]bool, compatibleVideoCodecs map[types.MimeType]bool) error {
	o := p.GetFileConfig()
	if o == nil || o.GetOutputType() != types.OutputTypeUnknownFile {
		return nil
	}

	if !p.VideoEnabled {
		ot := types.GetOutputTypeCompatibleWithCodecs(types.AudioOnlyFileOutputTypes, compatibleAudioCodecs, nil)
		if ot == types.OutputTypeUnknownFile {
			return errors.ErrNoCompatibleFileOutputType
		}
		o.OutputType = ot
	} else if !p.AudioEnabled {
		ot := types.GetOutputTypeCompatibleWithCodecs(types.VideoOnlyFileOutputTypes, nil, compatibleVideoCodecs)
		if ot == types.OutputTypeUnknownFile {
			return errors.ErrNoCompatibleFileOutputType
		}
		o.OutputType = ot
	} else {
		ot := types.GetOutputTypeCompatibleWithCodecs(types.AudioVideoFileOutputTypes, compatibleAudioCodecs, compatibleVideoCodecs)
		if ot == types.OutputTypeUnknownFile {
			return errors.ErrNoCompatibleFileOutputType
		}
		o.OutputType = ot
	}

	identifier, replacements := p.getFilenameInfo()
	err := o.updateFilepath(p, identifier, replacements)
	if err != nil {
		return err
	}

	return nil
}

// UpdateInfoFromSDK - updates the pipeline config with the identifier, replacements, width, and height
func (p *PipelineConfig) UpdateInfoFromSDK(identifier string, replacements map[string]string, w, h uint32) error {
	identifier = strings.ReplaceAll(identifier, "/", "_")
	if p.Info.RetryCount > 0 {
		replacements["{retry}"] = fmt.Sprintf("%d", p.Info.RetryCount)
	}
	var err error
	for egressType, c := range p.Outputs {
		if len(c) == 0 {
			continue
		}
		switch egressType {
		case types.EgressTypeFile:
			err = c[0].(*FileConfig).updateFilepath(p, identifier, replacements)

		case types.EgressTypeSegments:
			o := c[0].(*SegmentConfig)
			o.LocalDir = replaceAndClean(o.LocalDir, replacements)
			o.StorageDir = replaceAndClean(o.StorageDir, replacements)
			o.PlaylistFilename = replaceAndClean(o.PlaylistFilename, replacements)
			o.LivePlaylistFilename = replaceAndClean(o.LivePlaylistFilename, replacements)
			o.SegmentPrefix = replaceAndClean(o.SegmentPrefix, replacements)
			o.SegmentsInfo.PlaylistName = replaceAndClean(o.SegmentsInfo.PlaylistName, replacements)
			o.SegmentsInfo.LivePlaylistName = replaceAndClean(o.SegmentsInfo.LivePlaylistName, replacements)

		case types.EgressTypeImages:
			for _, ci := range c {
				o := ci.(*ImageConfig)
				o.LocalDir = replaceAndClean(o.LocalDir, replacements)
				o.StorageDir = replaceAndClean(o.StorageDir, replacements)
				o.ImagePrefix = replaceAndClean(o.ImagePrefix, replacements)
				o.ImagesInfo.FilenamePrefix = replaceAndClean(o.ImagesInfo.FilenamePrefix, replacements)
				if o.Width == 0 {
					if w != 0 {
						o.Width = int32(w)
					} else {
						o.Width = p.Width
					}
				}
				if o.Height == 0 {
					if h != 0 {
						o.Height = int32(h)
					} else {
						o.Height = p.Height
					}
				}
			}
		}
	}

	return err
}

func (p *PipelineConfig) GetEncodedOutputs() []OutputConfig {
	ret := make([]OutputConfig, 0)

	for _, k := range []types.EgressType{types.EgressTypeFile, types.EgressTypeSegments, types.EgressTypeStream, types.EgressTypeWebsocket} {
		ret = append(ret, p.Outputs[k]...)
	}

	return ret
}

// OpusPassthrough reports whether a track of this codec is written to the file without decoding
func (p *PipelineConfig) OpusPassthrough(mimeType types.MimeType) bool {
	if mimeType != types.MimeTypeOpus {
		return false
	}
	return p.TrackPreserving() || p.Passthrough && p.RequestType == types.RequestTypeMedia && p.GetFileConfig() != nil
}

// TrackPreserving reports whether each track is written to its own MCAP channel instead of being mixed
func (p *PipelineConfig) TrackPreserving() bool {
	fc := p.GetFileConfig()
	return fc != nil && fc.OutputType == types.OutputTypeMCAP
}

func isHttp(parsedUrl *url.URL) bool {
	return parsedUrl.Scheme == "http" || parsedUrl.Scheme == "https"
}

// replacement values come from room and participant names, so traversal is cleaned again after substituting
func replaceAndClean(s string, replacements map[string]string) string {
	for template, value := range replacements {
		s = strings.ReplaceAll(s, template, value)
	}
	return clean(s)
}

// UpdateInfo runs fn with exclusive access to Info and the nested result messages it references.
// fn must not block on IPC, GStreamer or uploads.
func (p *PipelineConfig) UpdateInfo(fn func(info *livekit.EgressInfo)) {
	p.infoMu.Lock()
	defer p.infoMu.Unlock()
	fn(p.Info)
}

// InfoSnapshot returns a copy of Info that is safe to read and marshal from any goroutine.
func (p *PipelineConfig) InfoSnapshot() *livekit.EgressInfo {
	p.infoMu.Lock()
	defer p.infoMu.Unlock()
	return proto.Clone(p.Info).(*livekit.EgressInfo)
}
