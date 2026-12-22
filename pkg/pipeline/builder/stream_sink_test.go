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
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/frostbyte73/core"
	"github.com/go-gst/go-gst/gst"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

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

// Resetting one stream while the muxer is pushing leaves the other outputs running, and EOS still ends the pipeline.
// The source is not synced to the clock, so a push lands in practically every reset.
func TestResetKeepsOtherOutputsRunning(t *testing.T) {
	initGStreamer(t)

	p, err := gstreamer.NewPipeline("stream_reset", 0, true, &gstreamer.Callbacks{})
	require.NoError(t, err)

	audio := p.NewBin("audio")
	src, err := gst.NewElement("audiotestsrc")
	require.NoError(t, err)
	require.NoError(t, src.SetProperty("samplesperbuffer", 64))
	caps, err := gst.NewElement("capsfilter")
	require.NoError(t, err)
	require.NoError(t, caps.SetProperty("caps", gst.NewCapsFromString(
		"audio/x-raw,format=S16LE,layout=interleaved,rate=44100,channels=1",
	)))
	require.NoError(t, audio.AddElements(src, caps))
	require.NoError(t, p.AddSourceBin(audio))

	conf := &config.PipelineConfig{}
	conf.Latency.PipelineLatency = time.Second
	o := &config.StreamConfig{}
	o.OutputType = types.OutputTypeRTMP
	sb, err := BuildStreamBin(p, conf, o)
	require.NoError(t, err)

	ss, err := sb.BuildStream(&config.Stream{ParsedUrl: closedRTMPUrl(t)}, 30)
	require.NoError(t, err)
	require.NoError(t, sb.Bin.AddSinkBin(ss.Bin))

	var received atomic.Int64
	sibling := sb.Bin.NewBin("sibling")
	fakeSink, err := gst.NewElement("fakesink")
	require.NoError(t, err)
	require.NoError(t, fakeSink.SetProperty("async", false))
	require.NoError(t, sibling.AddElements(fakeSink))
	sibling.AddOnInput(func(string) gstreamer.BufferFunc {
		return func() { received.Inc() }
	})
	require.NoError(t, sb.Bin.AddSinkBin(sibling))
	require.NoError(t, p.AddSinkBin(sb.Bin))
	require.NoError(t, p.Link())

	var eos core.Fuse
	p.SetWatch(func(msg *gst.Message) bool {
		if msg.Type() == gst.MessageEOS {
			eos.Break()
		}
		return true
	})
	go func() { _ = p.Run() }()
	t.Cleanup(p.Stop)
	require.Eventually(t, func() bool { return p.GetState() == gstreamer.StateRunning }, 5*time.Second, time.Millisecond)

	requireFlow := func(msg string, args ...any) {
		t.Helper()
		seen := received.Load()
		require.Eventually(t, func() bool { return received.Load() > seen+10 }, 5*time.Second, time.Millisecond,
			fmt.Sprintf(msg, args...))
	}
	requireFlow("no data before the first reset")

	for i := range 100 {
		// a stream that has delivered and has retry budget left
		ss.monitorObservedProgress.Store(true)
		ss.disconnectedAt.Store(time.Time{})

		reset, err := ss.Reset(errors.New("connection closed remotely"))
		require.NoError(t, err)
		require.True(t, reset)
		requireFlow("sibling starved after reset %d", i+1)
	}

	p.SendEOS()
	select {
	case <-eos.Watch():
	case <-time.After(10 * time.Second):
		t.Fatal("pipeline did not reach EOS")
	}
}

// closedRTMPUrl returns a URL that refuses connections.
func closedRTMPUrl(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return fmt.Sprintf("rtmp://%s/live/key", l.Addr())
}
