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

package builder

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/types"
)

func TestSRTSinkConnectsToDialUrl(t *testing.T) {
	initGStreamer(t)

	p, err := gstreamer.NewPipeline("srt_dial_url", 0, true, &gstreamer.Callbacks{})
	require.NoError(t, err)
	sb := &StreamBin{Bin: p.NewBin("stream"), OutputType: types.OutputTypeSRT}

	ss, err := sb.BuildStream(&config.Stream{
		ParsedUrl: "srt://ingest.example.com:9000?streamid=abc",
		DialUrl:   "srt://203.0.113.5:9000?streamid=abc",
	}, 30)
	require.NoError(t, err)

	uri, err := ss.sink.GetProperty("uri")
	require.NoError(t, err)
	require.Equal(t, "srt://203.0.113.5:9000?streamid=abc", uri)
}

// A stream whose first error comes before it has delivered anything, as with a bad URL or key, is not reset and
// is never delivery-stalled: it is a failed start.
func TestFirstErrorIsNotADeliveryStall(t *testing.T) {
	initGStreamer(t)

	p, err := gstreamer.NewPipeline("rtmp_bad_url", 0, true, &gstreamer.Callbacks{})
	require.NoError(t, err)
	sb := &StreamBin{Bin: p.NewBin("stream"), OutputType: types.OutputTypeRTMP}

	ss, err := sb.BuildStream(&config.Stream{ParsedUrl: "rtmp://ingest.example.com/live/wrong-key"}, 30)
	require.NoError(t, err)

	reset, err := ss.Reset(errors.New("could not connect"))
	require.NoError(t, err)
	require.False(t, reset)

	since, reason := ss.DeliveryStalled(time.Now().Add(time.Hour))
	require.True(t, since.IsZero())
	require.Empty(t, reason)
}
