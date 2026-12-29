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

package pipeline

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/ipc"
	"github.com/livekit/egress/pkg/pipeline/source"
	"github.com/livekit/egress/pkg/stats"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
)

type nopIPCClient struct{}

func (nopIPCClient) HandlerReady(context.Context, *ipc.HandlerReadyRequest, ...grpc.CallOption) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (nopIPCClient) HandlerUpdate(context.Context, *livekit.EgressInfo, ...grpc.CallOption) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (nopIPCClient) HandlerFinished(context.Context, *ipc.HandlerFinishedRequest, ...grpc.CallOption) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (nopIPCClient) ReplayReady(context.Context, *rpc.EgressReadyRequest, ...grpc.CallOption) (*rpc.EgressReadyResponse, error) {
	return &rpc.EgressReadyResponse{}, nil
}
func (nopIPCClient) StorageEvent(context.Context, *ipc.StorageEventRequest, ...grpc.CallOption) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

// staticSource satisfies source.Source without connecting to a room. The
// pipeline input is the audio bin's silence generator (audiotestsrc).
type staticSource struct {
	startedAt    int64
	endRecording chan struct{}
}

func (s *staticSource) StartRecording() <-chan struct{} { return nil }
func (s *staticSource) EndRecording() <-chan struct{}   { return s.endRecording }
func (s *staticSource) GetStartedAt() int64             { return s.startedAt }
func (s *staticSource) GetEndedAt() int64               { return time.Now().UnixNano() }
func (s *staticSource) Close()                          {}

// TestUnsolicitedEOSBeforeSendEOS reproduces the shutdown race where EOS
// reaches the sinks before the controller requests it — e.g. a source erroring
// at end of stream pushes EOS downstream (see the not-negotiated caps
// rejection on end-of-track placeholder frames). SendEOS arriving after the
// bus EOS must not arm the frozen-pipeline watchdog: the EOS probes it would
// install can never fire, the timer can never be stopped, and a healthy
// shutdown would be reported as "pipeline frozen" after eosTimeout.
func TestUnsolicitedEOSBeforeSendEOS(t *testing.T) {
	prevTimeout := eosTimeout
	eosTimeout = 2 * time.Second
	t.Cleanup(func() { eosTimeout = prevTimeout })

	tmpDir := t.TempDir()
	outputPath := filepath.Join(tmpDir, "out.ogg")

	const requestAge = 5 * time.Second

	// audio-only room composite: SDK source type, silence generator input
	req := &rpc.StartEgressRequest{
		EgressId:    "EG_controllerTest",
		RequestedAt: time.Now().Add(-requestAge).UnixNano(),
		Token:       "token",
		WsUrl:       "wss://test",
		Request: &rpc.StartEgressRequest_RoomComposite{
			RoomComposite: &livekit.RoomCompositeEgressRequest{
				RoomName:  "controller-test",
				AudioOnly: true,
				FileOutputs: []*livekit.EncodedFileOutput{{
					Filepath: outputPath,
				}},
			},
		},
	}
	confString := fmt.Sprintf("tmp_dir: %s\ntemplate_base: http://localhost", tmpDir)
	conf, err := config.NewPipelineConfig(confString, req)
	if err != nil {
		t.Fatalf("failed to build pipeline config: %v", err)
	}

	// the destination counters are shared by the whole process, so the run is measured as a difference
	before := readDestinationCounts(t, "file")
	activeCountBefore, activeSumBefore := readTimeToActive(t)

	src := &staticSource{startedAt: time.Now().UnixNano()}
	c, err := NewWithSource(context.Background(), conf, nopIPCClient{}, func(*gstreamer.Callbacks) (source.Source, error) {
		return src, nil
	})
	if err != nil {
		t.Fatalf("failed to build controller: %v", err)
	}

	// building the pipeline links the audio bin into the file sink, which registers it as the destination's input
	require.Equal(t, map[string][]string{string(c.GetFileConfig().OutputType): {"audio"}}, c.watchdog.Inputs())

	infoCh := make(chan *livekit.EgressInfo, 1)
	go func() {
		infoCh <- c.Run(context.Background())
	}()

	select {
	case <-c.playing.Watch():
	case <-time.After(10 * time.Second):
		t.Fatal("pipeline did not reach PLAYING")
	}

	// As soon as the bus EOS is processed (before Close marks the egress
	// complete), invoke the normal end path — mirroring the source-side
	// shutdown path.
	sendEOSDone := make(chan struct{})
	go func() {
		defer close(sendEOSDone)
		<-c.eosReceived.Watch()
		c.SendEOS(context.Background(), "test end")
	}()

	// let some media reach the sink, then send EOS through the pipeline,
	// bypassing the controller
	time.Sleep(500 * time.Millisecond)
	c.p.SendEOS()

	select {
	case <-sendEOSDone:
	case <-time.After(10 * time.Second):
		t.Fatal("bus EOS not received")
	}

	var info *livekit.EgressInfo
	select {
	case info = <-infoCh:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}

	// a mistakenly armed watchdog would misfire within eosTimeout and mark
	// the egress failed with "pipeline frozen"
	time.Sleep(eosTimeout + time.Second)

	if info.Status != livekit.EgressStatus_EGRESS_COMPLETE {
		t.Fatalf("expected status %s, got %s (error: %q)",
			livekit.EgressStatus_EGRESS_COMPLETE, info.Status, info.Error)
	}
	if info.Error != "" {
		t.Fatalf("expected no error, got %q", info.Error)
	}

	stat, err := os.Stat(outputPath)
	if err != nil {
		t.Fatalf("output file missing: %v", err)
	}
	if stat.Size() == 0 {
		t.Fatal("output file is empty")
	}

	// the file destination counts as active from PLAYING and is released at EOS, with no stall in between
	after := readDestinationCounts(t, "file")
	require.Equal(t, 1.0, after.attached-before.attached)
	require.Equal(t, 1.0, after.detached-before.detached)
	require.Zero(t, after.stalls-before.stalls)

	// becoming ACTIVE observes the time since the request, which is older than the pipeline by requestAge
	activeCount, activeSum := readTimeToActive(t)
	require.EqualValues(t, 1, activeCount-activeCountBefore)
	require.GreaterOrEqual(t, activeSum-activeSumBefore, requestAge.Seconds())
	require.Less(t, activeSum-activeSumBefore, (requestAge + time.Minute).Seconds())
}

// A stream whose destination refuses the connection fails on its own: the egress becomes active and completes its file.
func TestStreamFailureKeepsOtherOutputs(t *testing.T) {
	for _, test := range []struct {
		protocol livekit.StreamProtocol
		network  string
		url      string
	}{
		{livekit.StreamProtocol_RTMP, "tcp", "rtmp://%s/live/key"},
		{livekit.StreamProtocol_SRT, "udp", "srt://%s"},
	} {
		t.Run(test.protocol.String(), func(t *testing.T) {
			tmpDir := t.TempDir()
			outputPath := filepath.Join(tmpDir, "out.mp4")
			conf, err := config.NewPipelineConfig(
				fmt.Sprintf("tmp_dir: %s\ntemplate_base: http://localhost", tmpDir),
				&rpc.StartEgressRequest{
					EgressId: "EG_streamFailureTest",
					Token:    "token",
					WsUrl:    "wss://test",
					Request: &rpc.StartEgressRequest_RoomComposite{
						RoomComposite: &livekit.RoomCompositeEgressRequest{
							RoomName:    "controller-test",
							AudioOnly:   true,
							FileOutputs: []*livekit.EncodedFileOutput{{Filepath: outputPath}},
							StreamOutputs: []*livekit.StreamOutput{{
								Protocol: test.protocol,
								Urls:     []string{fmt.Sprintf(test.url, closedAddr(t, test.network))},
							}},
						},
					},
				},
			)
			require.NoError(t, err)

			src := &staticSource{startedAt: time.Now().UnixNano()}
			c, err := NewWithSource(context.Background(), conf, nopIPCClient{}, func(*gstreamer.Callbacks) (source.Source, error) {
				return src, nil
			})
			require.NoError(t, err)

			infoCh := make(chan *livekit.EgressInfo, 1)
			go func() { infoCh <- c.Run(context.Background()) }()

			select {
			case <-c.playing.Watch():
			case info := <-infoCh:
				t.Fatalf("egress ended with %s: %s", info.Status, info.Error)
			case <-time.After(10 * time.Second):
				t.Fatal("pipeline did not reach PLAYING")
			}
			require.Eventually(t, func() bool { return c.OutputCount.Load() == 1 }, 10*time.Second, 10*time.Millisecond,
				"the failed stream is still counted as an output")
			c.SendEOS(context.Background(), "test end")

			select {
			case info := <-infoCh:
				require.Equal(t, livekit.EgressStatus_EGRESS_COMPLETE, info.Status, info.Error)
				require.Len(t, info.StreamResults, 1)
				require.Equal(t, livekit.StreamInfo_FAILED, info.StreamResults[0].Status)
			case <-time.After(10 * time.Second):
				t.Fatal("Run did not return")
			}
			stat, err := os.Stat(outputPath)
			require.NoError(t, err)
			require.NotZero(t, stat.Size())
		})
	}
}

// closedAddr returns a local address that nothing listens on.
func closedAddr(t *testing.T, network string) string {
	t.Helper()

	if network == "udp" {
		conn, err := net.ListenPacket(network, "127.0.0.1:0")
		require.NoError(t, err)
		defer conn.Close()
		return conn.LocalAddr().String()
	}
	l, err := net.Listen(network, "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().String()
}

// readTimeToActive sums the time-to-active histogram's sample count and sum over every series in the default registry.
func readTimeToActive(t *testing.T) (uint64, float64) {
	t.Helper()

	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	var count uint64
	var sum float64
	for _, f := range families {
		if f.GetName() != "livekit_egress_time_to_active_seconds" {
			continue
		}
		for _, m := range f.Metric {
			count += m.Histogram.GetSampleCount()
			sum += m.Histogram.GetSampleSum()
		}
	}
	return count, sum
}

type destinationCounts struct {
	attached, detached, stalls float64
}

func readDestinationCounts(t *testing.T, outputKind string) destinationCounts {
	t.Helper()

	return destinationCounts{
		attached: destinationCounter(t, "livekit_egress_destinations_attached_total", outputKind),
		detached: destinationCounter(t, "livekit_egress_destinations_detached_total", outputKind),
		stalls:   destinationCounter(t, "livekit_egress_production_stalls_total", outputKind),
	}
}

// destinationCounter sums a handler counter over every series of one output kind in the default registry.
func destinationCounter(t *testing.T, name, outputKind string) float64 {
	t.Helper()

	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	var total float64
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.Metric {
			for _, l := range m.Label {
				if l.GetName() == "output_kind" && l.GetValue() == outputKind {
					total += m.Counter.GetValue()
				}
			}
		}
	}
	return total
}

// TestOnEOSSentBeforePipelineBuilt: a writer whose track EOFs during the build
// phase reaches onEOSSent() before BuildPipeline() has assigned c.p. It must
// neither dereference the pipeline nor start the EOS sequence.
//
// The config is the one combination that makes onEOSSent() forward to SendEOS():
// passthrough / track composite with no audio.
func TestOnEOSSentBeforePipelineBuilt(t *testing.T) {
	c := &Controller{
		PipelineConfig: &config.PipelineConfig{
			RequestType: types.RequestTypeTrackComposite,
			Passthrough: true,
			AudioConfig: config.AudioConfig{AudioEnabled: false},
		},
		// BuildReady still open and p still nil: the pipeline is mid-build
		callbacks: &gstreamer.Callbacks{BuildReady: make(chan struct{})},
	}

	require.NotPanics(t, c.onEOSSent,
		"cleanup running during the build phase must not dereference the pipeline")
	require.False(t, c.eosSent.IsBroken(),
		"onEOSSent must not start the EOS sequence before the pipeline exists")
	require.Nil(t, c.p, "sanity: the test covers the pre-build window")
}

// a non-live writer finishes before PLAYING, where this path would abort the egress
func TestOnEOSSentNonLive(t *testing.T) {
	// EGRESS_COMPLETE matches no arm of SendEOS's switch, so it never touches the nil pipeline
	newTestController := func(live bool) *Controller {
		c := &Controller{
			PipelineConfig: &config.PipelineConfig{
				Passthrough: true,
				Live:        live,
				AudioConfig: config.AudioConfig{AudioEnabled: false},
				Info:        &livekit.EgressInfo{Status: livekit.EgressStatus_EGRESS_COMPLETE},
			},
			callbacks: &gstreamer.Callbacks{BuildReady: make(chan struct{})},
		}
		close(c.callbacks.BuildReady)
		return c
	}

	t.Run("defers to the end recording watcher before playing", func(t *testing.T) {
		c := newTestController(false)
		c.onEOSSent()
		require.False(t, c.eosSent.IsBroken())
	})

	t.Run("sends once playing", func(t *testing.T) {
		c := newTestController(false)
		c.playing.Break()
		c.onEOSSent()
		require.True(t, c.eosSent.IsBroken())
	})

	t.Run("live sends without waiting", func(t *testing.T) {
		c := newTestController(true)
		c.onEOSSent()
		require.True(t, c.eosSent.IsBroken())
	})
}

// a replay small enough to fit the appsrc queues closes before the pipeline plays
func TestWatchEndRecording(t *testing.T) {
	// EGRESS_COMPLETE matches no arm of SendEOS's switch, so it never touches the nil pipeline
	newTestController := func(live bool) (*Controller, chan struct{}) {
		ended := make(chan struct{})
		c := &Controller{
			PipelineConfig: &config.PipelineConfig{
				Live: live,
				Info: &livekit.EgressInfo{Status: livekit.EgressStatus_EGRESS_COMPLETE},
			},
			src: &staticSource{endRecording: ended},
		}
		return c, ended
	}

	watch := func(c *Controller) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.watchEndRecording(context.Background())
		}()
		return done
	}

	// an unbuffered send completes only once the watcher has received
	release := func(t *testing.T, ended chan struct{}) {
		select {
		case ended <- struct{}{}:
		case <-time.After(10 * time.Second):
			t.Fatal("watcher never read EndRecording")
		}
	}

	t.Run("live sends EOS without waiting for playing", func(t *testing.T) {
		c, ended := newTestController(true)
		done := watch(c)
		release(t, ended)

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("live pipeline blocked instead of sending EOS")
		}
		require.True(t, c.eosSent.IsBroken())
	})

	t.Run("non-live waits for playing", func(t *testing.T) {
		c, ended := newTestController(false)
		done := watch(c)
		release(t, ended)

		time.Sleep(100 * time.Millisecond)
		require.False(t, c.eosSent.IsBroken(), "EOS before playing aborts the egress")

		c.playing.Break()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("playing did not release the EOS")
		}
		require.True(t, c.eosSent.IsBroken())
	})

	t.Run("non-live returns without EOS when stopped first", func(t *testing.T) {
		c, ended := newTestController(false)
		c.stopped.Break()
		done := watch(c)
		release(t, ended)

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("stopped pipeline left the watcher blocked")
		}
		require.False(t, c.eosSent.IsBroken())
	})

	t.Run("non-live aborts when the pipeline never plays", func(t *testing.T) {
		prev := prerollTimeout
		prerollTimeout = 50 * time.Millisecond
		t.Cleanup(func() { prerollTimeout = prev })

		c, ended := newTestController(false)
		done := watch(c)
		release(t, ended)

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("preroll timeout did not release the watcher")
		}
		require.True(t, c.eosSent.IsBroken())
	})
}

func TestUpdateStreamAfterDeadline(t *testing.T) {
	const existing = "rtmp://93.184.216.34/live/a"
	newController := func(t *testing.T) *Controller {
		conf := &config.ServiceConfig{BaseConfig: config.BaseConfig{
			BlockPrivateStreamAddresses: true,
			TemplateBase:                "http://localhost:7980/",
		}}
		p, err := config.GetValidatedPipelineConfig(context.Background(), conf, &rpc.StartEgressRequest{
			EgressId: "EG_updateStreamTest",
			Token:    "token",
			WsUrl:    "wss://test.livekit.cloud",
			Request: &rpc.StartEgressRequest_RoomComposite{
				RoomComposite: &livekit.RoomCompositeEgressRequest{
					RoomName: "room",
					StreamOutputs: []*livekit.StreamOutput{{
						Protocol: livekit.StreamProtocol_RTMP,
						Urls:     []string{existing},
					}},
				},
			},
		})
		require.NoError(t, err)
		// EGRESS_COMPLETE matches no arm of SendEOS's switch, so it never touches the nil pipeline
		p.Info.Status = livekit.EgressStatus_EGRESS_COMPLETE
		return &Controller{PipelineConfig: p, src: &staticSource{}}
	}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	t.Run("removals still apply", func(t *testing.T) {
		c := newController(t)
		err := c.UpdateStream(expired, &livekit.UpdateStreamRequest{RemoveOutputUrls: []string{existing}})
		require.NoError(t, err)
		require.EqualValues(t, 0, c.OutputCount.Load())
		require.True(t, c.eosSent.IsBroken(), "removing the last output ends the egress")
	})

	t.Run("lookups ignore the deadline", func(t *testing.T) {
		c := newController(t)
		err := c.UpdateStream(expired, &livekit.UpdateStreamRequest{AddOutputUrls: []string{"rtmp://ingest.invalid/live/b"}})
		require.ErrorContains(t, err, "invalid url")
		require.NotContains(t, err.Error(), "timeout")
		require.NotContains(t, err.Error(), "canceled")
		require.EqualValues(t, 1, c.OutputCount.Load())
	})
}

// overtakingClient holds the first update until a later one has been delivered, or until none has arrived for a while.
type overtakingClient struct {
	nopIPCClient
	calls     atomic.Int32
	started   chan struct{}
	overtaken chan struct{}
	delivered chan livekit.EgressStatus
}

func (c *overtakingClient) HandlerUpdate(_ context.Context, info *livekit.EgressInfo, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	if c.calls.Inc() > 1 {
		c.delivered <- info.Status
		close(c.overtaken)
		return &emptypb.Empty{}, nil
	}

	close(c.started)
	select {
	case <-c.overtaken:
	case <-time.After(500 * time.Millisecond):
	}
	c.delivered <- info.Status
	return &emptypb.Empty{}, nil
}

// An RTMP stream starts on its sink's thread while the pipeline reaches PLAYING on the main loop. The
// service keeps the last update it receives, so the STARTING snapshot must not arrive after the ACTIVE one.
func TestConcurrentUpdatesStayInOrder(t *testing.T) {
	const streamID = "stream"
	streams := &config.StreamConfig{}
	streams.OutputType = types.OutputTypeRTMP
	streams.Streams.Store("rtmp://test", &config.Stream{
		StreamID:   streamID,
		StreamInfo: &livekit.StreamInfo{Status: livekit.StreamInfo_ACTIVE},
	})
	client := &overtakingClient{
		started:   make(chan struct{}),
		overtaken: make(chan struct{}),
		delivered: make(chan livekit.EgressStatus, 2),
	}
	c := &Controller{
		PipelineConfig: &config.PipelineConfig{
			Info:    &livekit.EgressInfo{Status: livekit.EgressStatus_EGRESS_STARTING},
			Outputs: map[types.EgressType][]config.OutputConfig{types.EgressTypeStream: {streams}},
		},
		ipcServiceClient: client,
		monitor:          stats.NewHandlerMonitor(t.Name(), ""),
	}

	go c.updateStreamStartTime(streamID)
	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream start sent no update")
	}
	go c.updateStartTime(time.Now().UnixNano())

	var got []livekit.EgressStatus
	for range 2 {
		select {
		case status := <-client.delivered:
			got = append(got, status)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for updates, got %v", got)
		}
	}
	require.Equal(t, []livekit.EgressStatus{
		livekit.EgressStatus_EGRESS_STARTING,
		livekit.EgressStatus_EGRESS_ACTIVE,
	}, got, "an older update was delivered last")
}
