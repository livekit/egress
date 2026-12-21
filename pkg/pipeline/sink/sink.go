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

package sink

import (
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/pipeline/watchdog"
	"github.com/livekit/egress/pkg/stats"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/logger"
)

type Sink interface {
	Start() error
	AddEOSProbe()
	EOSReceived() bool
	Close() error
	UploadManifest(string) (string, bool, error)
	DisableUploads()
	WaitForStorage() error
}

type base struct {
	bin         *gstreamer.Bin
	eosReceived atomic.Bool
}

func NewSink(
	p *gstreamer.Pipeline,
	conf *config.PipelineConfig,
	egressType types.EgressType,
	o config.OutputConfig,
	callbacks *gstreamer.Callbacks,
	monitor *stats.HandlerMonitor,
	wd *watchdog.Watchdog,
	startedAt func() int64,
) (Sink, error) {

	switch egressType {
	case types.EgressTypeFile:
		if o.GetOutputType() == types.OutputTypeMCAP {
			return newMCAPSink(p, conf, o.(*config.FileConfig), callbacks, monitor, wd, startedAt)
		}
		return newFileSink(p, conf, o.(*config.FileConfig), monitor, wd)

	case types.EgressTypeSegments:
		return newSegmentSink(p, conf, o.(*config.SegmentConfig), callbacks, monitor, wd)

	case types.EgressTypeStream:
		return newStreamSink(p, conf, o.(*config.StreamConfig), wd)

	case types.EgressTypeWebsocket:
		return newWebsocketSink(p, o.(*config.StreamConfig), types.MimeTypeRawAudio, callbacks, wd)

	case types.EgressTypeImages:
		return newImageSink(p, conf, o.(*config.ImageConfig), callbacks, monitor, wd)

	default:
		return nil, errors.ErrInvalidInput("output type")
	}
}

// watchInput attaches a destination whose production clocks are fed by the buffers entering bin, one clock per
// upstream bin. It is called before the bin is linked.
func watchInput(wd *watchdog.Watchdog, bin *gstreamer.Bin, kind types.EgressType, name string) *watchdog.Destination {
	d := wd.Attach(kind, name)
	bin.AddOnInput(d.Input)
	return d
}

func (s *base) AddEOSProbe() {
	if err := s.bin.AddOnEOSReceived(func() {
		logger.Debugw("eos received", "sink", s.bin.GetName())
		s.eosReceived.Store(true)
	}); err != nil {
		logger.Errorw("failed to add EOS probe", err)
	}
}

func (s *base) EOSReceived() bool {
	return s.eosReceived.Load()
}
