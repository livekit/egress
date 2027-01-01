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

package sdk

import (
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/media-sdk/jitter"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils/mono"
)

// a pause up to the mixer latency is concealed; the discontinuity flush covers longer ones
func TestPauseFillBudget(t *testing.T) {
	require.Equal(t, 2750*time.Millisecond, pauseFillBudget(2750*time.Millisecond))
	require.Equal(t, discontinuityTolerance, pauseFillBudget(0), "never below the discontinuity flush threshold")
	require.Equal(t, discontinuityTolerance, pauseFillBudget(200*time.Millisecond))
}

func TestSamplesQueueDepth(t *testing.T) {
	require.Equal(t, cSamplesQueueDepth, samplesQueueDepth(0), "unset latency falls back to cSamplesQueueDepth")
	require.Equal(t, cSamplesQueueDepth, samplesQueueDepth(500*time.Millisecond), "never below cSamplesQueueDepth")
	require.Equal(t, 200, samplesQueueDepth(2*time.Second), "2s jitter buffer holds 100 20ms packets and gets 2x queue capacity")
	require.Equal(t, 300, samplesQueueDepth(3*time.Second), "scales linearly with larger jitter buffer latency")
}

// After an unrecovered loss, jitter.Buffer holds 20ms Opus packets for its full
// latency (100 packets at 2s) and releases them in one burst; the sample queue
// must absorb that burst plus additional queued samples without dropping audio.
func TestOnPacketQueueDepthAbsorbsJitterBufferBurst(t *testing.T) {
	const jbLatency = 2 * time.Second
	w := &AppWriter{
		conf: &config.PipelineConfig{
			BaseConfig: config.BaseConfig{
				Latency: config.LatencyConfig{
					JitterBufferLatency: jbLatency,
				},
			},
		},
		logger:  logger.GetLogger(),
		sendPLI: func() {},
	}
	w.samplesCond = sync.NewCond(&w.samplesLock)

	jb := jitter.NewBuffer(&codecs.OpusPacket{}, jbLatency, w.onPacket)
	t.Cleanup(jb.Close)

	pushOpusAt := func(seq uint16, receivedAt time.Time) {
		jb.PushAt(&rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    111,
				SequenceNumber: seq,
				Timestamp:      uint32(seq) * 960, // 20ms at 48kHz
			},
			Payload: []byte{0xf8, 0xff, 0xfe},
		}, receivedAt)
	}

	queuedSamples := func() int {
		w.samplesLock.Lock()
		defer w.samplesLock.Unlock()
		return w.samplesLen
	}

	now := mono.Now()
	// Packet 1 initializes the jitter buffer; packet 2 is lost (unrecovered).
	pushOpusAt(1, now.Add(-2020*time.Millisecond))
	require.Equal(t, 1, queuedSamples())

	// Packets 3..102 (100 * 20ms = 2s) sit just under the 2s latency threshold
	// while waiting for lost packet 2, so the jitter buffer holds all 100.
	start := now.Add(-1980 * time.Millisecond)
	for i := uint16(0); i < 100; i++ {
		pushOpusAt(3+i, start.Add(time.Duration(i)*20*time.Millisecond))
	}
	require.Equal(t, 1, queuedSamples(), "jitter buffer holds the 100 packets until its 2s latency expires")

	// Let packet 3 cross the 2s latency boundary, then push 25 more packets
	// (500ms of stall backlog before pushSamples drains): all 125 release at once
	// on top of packet 1 (126 queued samples > old cSamplesQueueDepth of 100).
	time.Sleep(40 * time.Millisecond)
	afterBurst := mono.Now()
	for i := uint16(0); i < 25; i++ {
		pushOpusAt(103+i, afterBurst)
	}

	require.Zero(t, w.stats.packetsDropped.Load(), "samples queue must not drop audio across a 2s jitter buffer burst + 500ms stall")
	require.Equal(t, 126, queuedSamples())
}

// TestShouldSendEOS pins the cleanup decision in AppWriter.start(): EOS is owed
// by any appsrc linked into the pipeline, reported PLAYING or not. The two differ
// during shutdown, when the PLAYING notification is dropped.
func TestShouldSendEOS(t *testing.T) {
	t.Run("never added to the pipeline", func(t *testing.T) {
		w := &AppWriter{}

		require.False(t, w.shouldSendEOS(),
			"no appsrc in the pipeline means nothing downstream is waiting for EOS")
	})

	t.Run("added to the pipeline but PLAYING never delivered", func(t *testing.T) {
		w := &AppWriter{}
		w.MarkAddedToPipeline()

		require.False(t, w.playing.IsBroken(), "precondition: the notification was dropped")
		require.True(t, w.shouldSendEOS(),
			"the appsrc is linked into the pipeline, so cleanup must send EOS even "+
				"though it was never reported PLAYING")

		// this state is what AppWriter.start() logs as
		// "appsrc never reported PLAYING, sending EOS anyway"
	})

	t.Run("PLAYING implies added to the pipeline", func(t *testing.T) {
		w := &AppWriter{}
		w.Playing()

		require.True(t, w.addedToPipeline.IsBroken(),
			"an appsrc cannot reach PLAYING without being linked into the pipeline")
		require.True(t, w.shouldSendEOS(), "the normal path must still send EOS")
	})
}
