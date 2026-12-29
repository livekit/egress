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
	"io"
	"net"
	"testing"
	"time"

	"github.com/frostbyte73/core"
	"github.com/go-gst/go-gst/gst"
	"github.com/linkdata/deadlock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/types"
	rtmp "github.com/livekit/go-rtmp"
	rtmpmsg "github.com/livekit/go-rtmp/message"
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

// A stream that fails while another output is still waiting for data does not keep the pipeline from PLAYING.
func TestStreamFailureDuringStartup(t *testing.T) {
	initGStreamer(t)

	p, sb, ss := newAudioStream(t, closedRTMPUrl(t), true)

	sibling := sb.Bin.NewBin("sibling")
	queue, err := gst.NewElement("queue")
	require.NoError(t, err)
	fakeSink, err := gst.NewElement("fakesink")
	require.NoError(t, err)
	require.NoError(t, sibling.AddElements(queue, fakeSink))
	require.NoError(t, sb.Bin.AddSinkBin(sibling))

	var failed, playing core.Fuse
	queue.GetStaticPad("src").AddProbe(gst.PadProbeTypeBuffer, func(*gst.Pad, *gst.PadProbeInfo) gst.PadProbeReturn {
		<-failed.Watch()
		return gst.PadProbeRemove
	})
	t.Cleanup(func() { failed.Break() })

	runStream(t, p, sb, func(msg *gst.Message) {
		switch msg.Type() {
		case gst.MessageError:
			require.Contains(t, msg.Source(), ss.Conf.Name)
			require.False(t, playing.IsBroken(), "precondition: the stream fails during startup")
			require.NoError(t, sb.Bin.RemoveSinkBin(ss.Conf.Name))
			failed.Break()
		case gst.MessageStateChanged:
			if _, state := msg.ParseStateChanged(); msg.Source() == p.GetName() && state == gst.StatePlaying {
				playing.Break()
			}
		}
	})

	select {
	case <-playing.Watch():
	case <-time.After(5 * time.Second):
		require.True(t, failed.IsBroken(), "the stream error did not reach the watch")
		t.Fatal("pipeline did not reach PLAYING")
	}
}

// A stream's first output is the first media its sink accepts, which the peer accepting the publish comes before.
func TestRTMPFirstOutputFollowsPublish(t *testing.T) {
	initGStreamer(t)

	server := startRTMPTestServer(t)
	p, sb, ss := newAudioStream(t, server.url(), true)

	var first core.Fuse
	var published atomic.Bool
	ss.OnFirstOutput(func() {
		published.Store(server.publisher(0) != nil)
		first.Break()
	})
	runStream(t, p, sb, func(*gst.Message) {})

	select {
	case <-first.Watch():
	case <-time.After(10 * time.Second):
		t.Fatal("no first output")
	}
	require.True(t, published.Load(), "the first output came before the publish was accepted")
	server.requireAudio(t, 0)
}

// A stream whose publish the peer refuses has no first output, although media reached its sink and it connected.
func TestRTMPRefusedPublishIsNotFirstOutput(t *testing.T) {
	initGStreamer(t)

	server := startRTMPTestServer(t)
	server.refuse.Store(true)
	p, sb, ss := newAudioStream(t, server.url(), true)

	var failed core.Fuse
	runStream(t, p, sb, func(msg *gst.Message) {
		if msg.Type() == gst.MessageError {
			failed.Break()
		}
	})

	select {
	case <-failed.Watch():
	case <-time.After(10 * time.Second):
		t.Fatal("the refused publish did not fail the stream")
	}
	require.EqualValues(t, 1, server.refused.Load())
	require.False(t, ss.firstMedia.IsBroken())
}

// Resetting one stream while the muxer is pushing leaves the other outputs running, and EOS still ends the pipeline.
// The source is not synced to the clock, so a push lands in practically every reset.
func TestResetKeepsOtherOutputsRunning(t *testing.T) {
	initGStreamer(t)

	p, sb, ss := newAudioStream(t, closedRTMPUrl(t), false)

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

	var eos core.Fuse
	runStream(t, p, sb, func(msg *gst.Message) {
		if msg.Type() == gst.MessageEOS {
			eos.Break()
		}
	})

	requireFlow := func(msg string, args ...any) {
		t.Helper()
		seen := received.Load()
		require.Eventually(t, func() bool { return received.Load() > seen+10 }, 5*time.Second, time.Millisecond,
			fmt.Sprintf(msg, args...))
	}
	requireFlow("no data before the first reset")

	for i := range 100 {
		requireReset(t, ss)
		requireFlow("sibling starved after reset %d", i+1)
	}

	p.SendEOS()
	select {
	case <-eos.Watch():
	case <-time.After(10 * time.Second):
		t.Fatal("pipeline did not reach EOS")
	}
}

// A stream that is reset after its server drops the connection connects again and delivers media.
func TestResetReconnectsStream(t *testing.T) {
	initGStreamer(t)

	server := startRTMPTestServer(t)
	p, sb, ss := newAudioStream(t, server.url(), false)

	var disconnects atomic.Int32
	runStream(t, p, sb, func(msg *gst.Message) {
		if msg.Type() == gst.MessageError {
			disconnects.Inc()
		}
	})

	for i := range 3 {
		server.requireAudio(t, i)

		seen := disconnects.Load()
		require.NoError(t, server.publisher(i).conn.Close())
		require.Eventually(t, func() bool { return disconnects.Load() > seen }, 10*time.Second, time.Millisecond,
			"stream did not report closed connection %d", i+1)
		requireReset(t, ss)
	}
	server.requireAudio(t, 3)
}

// newAudioStream returns a pipeline that sends test audio to an RTMP stream, unsynced unless live. runStream starts it.
func newAudioStream(t *testing.T, url string, live bool) (*gstreamer.Pipeline, *StreamBin, *Stream) {
	t.Helper()

	p, err := gstreamer.NewPipeline("stream_reset", 0, true, &gstreamer.Callbacks{})
	require.NoError(t, err)

	audio := p.NewBin("audio")
	src, err := gst.NewElement("audiotestsrc")
	require.NoError(t, err)
	require.NoError(t, src.SetProperty("samplesperbuffer", 64))
	require.NoError(t, src.SetProperty("is-live", live))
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

	ss, err := sb.BuildStream(&config.Stream{ParsedUrl: url}, 30)
	require.NoError(t, err)
	require.NoError(t, sb.Bin.AddSinkBin(ss.Bin))
	return p, sb, ss
}

// runStream links and runs a pipeline from newAudioStream, and passes its bus messages to watch.
func runStream(t *testing.T, p *gstreamer.Pipeline, sb *StreamBin, watch func(*gst.Message)) {
	t.Helper()

	require.NoError(t, p.AddSinkBin(sb.Bin))
	require.NoError(t, p.Link())
	p.SetWatch(func(msg *gst.Message) bool {
		watch(msg)
		return true
	})
	go func() { _ = p.Run() }()
	t.Cleanup(p.Stop)
	require.Eventually(t, func() bool { return p.GetState() == gstreamer.StateRunning }, 5*time.Second, time.Millisecond)
}

// requireReset resets a stream as one that has delivered and has retry budget left.
func requireReset(t *testing.T, ss *Stream) {
	t.Helper()

	ss.monitorObservedProgress.Store(true)
	ss.disconnectedAt.Store(time.Time{})

	reset, err := ss.Reset(errors.New("connection closed remotely"))
	require.NoError(t, err)
	require.True(t, reset)
}

// closedRTMPUrl returns a URL that refuses connections.
func closedRTMPUrl(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return fmt.Sprintf("rtmp://%s/live/key", l.Addr())
}

// rtmpTestServer accepts every publish unless told to refuse them, and counts the audio messages each publisher sends.
type rtmpTestServer struct {
	listener net.Listener
	refuse   atomic.Bool
	refused  atomic.Int32

	mu         deadlock.Mutex
	publishers []*rtmpTestPublisher
}

type rtmpTestPublisher struct {
	rtmp.DefaultHandler
	server *rtmpTestServer
	conn   net.Conn
	audio  atomic.Int64
}

func startRTMPTestServer(t *testing.T) *rtmpTestServer {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &rtmpTestServer{listener: listener}
	server := rtmp.NewServer(&rtmp.ServerConfig{
		OnConnect: func(conn net.Conn) (io.ReadWriteCloser, *rtmp.ConnConfig) {
			return conn, &rtmp.ConnConfig{Handler: &rtmpTestPublisher{server: s, conn: conn}}
		},
	})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return s
}

func (s *rtmpTestServer) url() string {
	return fmt.Sprintf("rtmp://%s/live/key", s.listener.Addr())
}

// publisher returns the connection that published after i others, or nil.
func (s *rtmpTestServer) publisher(i int) *rtmpTestPublisher {
	s.mu.Lock()
	defer s.mu.Unlock()

	if i >= len(s.publishers) {
		return nil
	}
	return s.publishers[i]
}

func (s *rtmpTestServer) requireAudio(t *testing.T, i int) {
	t.Helper()

	require.Eventually(t, func() bool {
		p := s.publisher(i)
		return p != nil && p.audio.Load() > 10
	}, 10*time.Second, time.Millisecond, "no audio on connection %d", i+1)
}

func (p *rtmpTestPublisher) OnPublish(_ *rtmp.StreamContext, _ uint32, _ *rtmpmsg.NetStreamPublish) error {
	if p.server.refuse.Load() {
		p.server.refused.Inc()
		return errors.New("publish refused")
	}

	p.server.mu.Lock()
	defer p.server.mu.Unlock()

	p.server.publishers = append(p.server.publishers, p)
	return nil
}

func (p *rtmpTestPublisher) OnAudio(_ uint32, payload io.Reader) error {
	if _, err := io.Copy(io.Discard, payload); err != nil {
		return err
	}
	p.audio.Inc()
	return nil
}
