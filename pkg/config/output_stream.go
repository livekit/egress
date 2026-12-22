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
	stderrors "errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

type StreamConfig struct {
	outputConfig

	// url -> Stream
	Streams sync.Map

	// ids of every destination ever added, so a removed stream's id is never reused
	destinationIDs sync.Map

	twitchTemplate string

	blockPrivateAddresses bool

	// streams from the start request whose host lookup failed; they are never connected
	failed     []*livekit.StreamInfo
	failedUrls map[string]struct{}
	lookupErr  error
}

func (o *StreamConfig) BlocksPrivateAddresses() bool {
	return o.blockPrivateAddresses
}

// addRequestStream adds a stream from the start request. A stream whose host lookup
// fails is kept as failed, so the request's other outputs can still start. A stream listed
// in StreamLookupFailures is marked failed without being looked up again.
func (p *PipelineConfig) addRequestStream(ctx context.Context, o *StreamConfig, id, rawUrl string, outputType types.OutputType) error {
	if _, ok := o.failedUrls[rawUrl]; ok {
		return errors.ErrInvalidInput("duplicate stream url")
	}
	if msg, ok := p.StreamLookupFailures[rawUrl]; ok {
		parsed, redacted, _, err := o.ValidateUrl(rawUrl, outputType)
		if err != nil {
			return err
		}
		return o.addFailedStream(rawUrl, failedStream(id, parsed, redacted, msg))
	}

	_, err := o.AddStream(ctx, id, rawUrl, outputType)
	if err == nil {
		return nil
	}
	var lookupErr *StreamLookupError
	if !stderrors.As(err, &lookupErr) || ctx.Err() != nil {
		return err
	}
	if addErr := o.addFailedStream(rawUrl, lookupErr.Stream); addErr != nil {
		return addErr
	}
	if o.lookupErr == nil {
		o.lookupErr = err
	}
	if p.StreamLookupFailures == nil {
		p.StreamLookupFailures = make(map[string]string)
	}
	p.StreamLookupFailures[rawUrl] = lookupErr.Stream.StreamInfo.Error
	return nil
}

func (o *StreamConfig) addFailedStream(rawUrl string, stream *Stream) error {
	if id := stream.StreamInfo.Id; id != "" {
		if _, loaded := o.destinationIDs.LoadOrStore(id, struct{}{}); loaded {
			return errors.ErrInvalidInput("duplicate stream destination id")
		}
	}
	if o.failedUrls == nil {
		o.failedUrls = make(map[string]struct{})
	}
	o.failedUrls[rawUrl] = struct{}{}
	o.failed = append(o.failed, stream.StreamInfo)
	return nil
}

// allFailed reports whether the start request listed streams and every one failed its host lookup.
func (o *StreamConfig) allFailed() bool {
	return len(o.failed) > 0 && o.streamCount() == 0
}

// streamCount returns the number of streams that will be connected.
func (o *StreamConfig) streamCount() int {
	n := 0
	o.Streams.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

// streamInfos returns the info of every stream, including those that failed their host lookup.
func (o *StreamConfig) streamInfos() []*livekit.StreamInfo {
	infos := make([]*livekit.StreamInfo, 0, len(o.failed))
	o.Streams.Range(func(_, s any) bool {
		infos = append(infos, s.(*Stream).StreamInfo)
		return true
	})
	return append(infos, o.failed...)
}

type Stream struct {
	Name        string // gstreamer stream ID
	ParsedUrl   string // parsed/validated url
	DialUrl     string // url the sink connects to
	RedactedUrl string // url with stream key removed
	StreamID    string // stream ID used by rtmpconnection
	StreamInfo  *livekit.StreamInfo

	lastRetryUpdate atomic.Int64
}

func (p *PipelineConfig) GetStreamConfig() *StreamConfig {
	o, ok := p.Outputs[types.EgressTypeStream]
	if !ok || len(o) == 0 {
		return nil
	}
	return o[0].(*StreamConfig)
}

func (p *PipelineConfig) GetWebsocketConfig() *StreamConfig {
	o, ok := p.Outputs[types.EgressTypeWebsocket]
	if !ok || len(o) == 0 {
		return nil
	}
	return o[0].(*StreamConfig)
}

func (p *PipelineConfig) getStreamConfig(
	ctx context.Context,
	outputType types.OutputType,
	urls []string,
	destinations []*livekit.StreamDestination,
) (*StreamConfig, error) {
	conf := &StreamConfig{
		outputConfig:          outputConfig{OutputType: outputType},
		blockPrivateAddresses: p.BlockPrivateStreamAddresses,
	}

	for _, rawUrl := range urls {
		if err := p.addRequestStream(ctx, conf, "", rawUrl, outputType); err != nil {
			return nil, err
		}
	}
	for _, d := range destinations {
		if d.Id == "" {
			return nil, errors.ErrInvalidInput("stream destination id")
		}
		if err := p.addRequestStream(ctx, conf, d.Id, d.Url, outputType); err != nil {
			return nil, err
		}
	}
	if conf.allFailed() {
		return conf, nil
	}

	switch outputType {
	case types.OutputTypeRTMP, types.OutputTypeSRT:
		p.AudioOutCodec = types.MimeTypeAAC
		p.VideoOutCodec = types.MimeTypeH264

	case types.OutputTypeRaw:
		p.AudioOutCodec = types.MimeTypeRawAudio
	}

	return conf, nil
}

func (s *Stream) UpdateEndTime(endedAt int64) {
	s.StreamInfo.EndedAt = endedAt
	if s.StreamInfo.StartedAt == 0 {
		if s.StreamInfo.Status != livekit.StreamInfo_FAILED {
			logger.Warnw("stream missing start time", nil, "url", s.RedactedUrl)
		}
		s.StreamInfo.StartedAt = endedAt
	} else {
		s.StreamInfo.Duration = endedAt - s.StreamInfo.StartedAt
	}
}

func (s *Stream) ShouldSendRetryUpdate(now time.Time, minInterval time.Duration) bool {
	last := s.lastRetryUpdate.Load()
	if last == 0 || now.UnixNano()-last >= int64(minInterval) {
		s.lastRetryUpdate.Store(now.UnixNano())
		return true
	}
	return false
}
