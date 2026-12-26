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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/gstreamer"
)

func queueLoss(tag gstreamer.QueueTag, dropped time.Duration) gstreamer.QueueLoss {
	return gstreamer.QueueLoss{
		QueueTag:   tag,
		QueueStats: gstreamer.QueueStats{Dropped: 1, DroppedDuration: dropped},
	}
}

// A drop ahead of the mix reaches every output that takes its kind, and a drop past the split only its own output.
func TestOutputLossesWithSeveralOutputs(t *testing.T) {
	queueLosses := []gstreamer.QueueLoss{
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointTrack, Kind: "video", Track: "TR_a_0"}, 2*time.Second),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointTrack, Kind: "video", Track: "TR_b_0"}, time.Second),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Kind: "audio", Output: "stream"}, 100*time.Millisecond),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Kind: "video", Output: "stream"}, 200*time.Millisecond),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Output: "stream", Destination: "slow"}, 10*time.Second),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Output: "stream", Destination: "healthy"}, 0),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Kind: "video", Output: "image_1"}, 30*time.Second),
	}
	sinks := []gstreamer.SinkLinks{
		{Sink: "file", Sources: []string{"audio", "video"}},
		{Sink: "stream", Sources: []string{"audio", "video"}},
		{Sink: "image_1", Sources: []string{"audio", "video"}},
	}
	const mixerAudio = 500 * time.Millisecond

	require.Equal(t, []outputLoss{
		{output: "file", trackAudio: mixerAudio, trackVideo: 3 * time.Second},
		{output: "image_1", trackVideo: 3 * time.Second, branch: 30 * time.Second},
		{output: "stream", destination: "healthy", trackAudio: mixerAudio, trackVideo: 3 * time.Second, branch: 300 * time.Millisecond},
		{output: "stream", destination: "slow", trackAudio: mixerAudio, trackVideo: 3 * time.Second, branch: 10*time.Second + 300*time.Millisecond},
	}, outputLosses(queueLosses, mixerAudio, sinks))
}

// The queue at the tail of a source bin is ahead of the only encoded output, and not of an output that takes raw video.
func TestOutputLossesWithOneEncodedOutput(t *testing.T) {
	queueLosses := []gstreamer.QueueLoss{
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointTrack, Kind: "audio", Track: "audio"}, time.Second),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointShared, Kind: "audio"}, 2*time.Second),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointShared, Kind: "video"}, 4*time.Second),
	}
	sinks := []gstreamer.SinkLinks{
		{Sink: "segment", Sources: []string{"audio", "video"}},
		{Sink: "image_1", Sources: []string{"video"}},
	}

	require.Equal(t, []outputLoss{
		{output: "image_1"},
		{output: "segment", trackAudio: time.Second, sharedAudio: 2 * time.Second, sharedVideo: 4 * time.Second},
	}, outputLosses(queueLosses, 0, sinks))
}

// A queue's loss lands in the series of its place in the pipeline, and a later recording adds only what was gained.
func TestLossRecorderAddsWhatEachSeriesGained(t *testing.T) {
	queueLosses := []gstreamer.QueueLoss{
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointTrack, Kind: "video", Track: "TR_a_0"}, 2*time.Second),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointTrack, Kind: "video", Track: "TR_b_0"}, time.Second),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointShared, Kind: "audio"}, 2*time.Second),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Kind: "audio", Output: "stream"}, 100*time.Millisecond),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Kind: "video", Output: "segment"}, 200*time.Millisecond),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Output: "stream", Destination: "slow"}, 10*time.Second),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Output: "stream", Destination: "healthy"}, 0),
		queueLoss(gstreamer.QueueTag{Point: gstreamer.LossPointOutput, Kind: "video", Output: "image_1"}, 30*time.Second),
	}

	var recorder lossRecorder
	added := make(map[lossKey]time.Duration)
	add := func(key lossKey, dropped time.Duration) { added[key] += dropped }

	recorder.record(lossTotals(queueLosses, 500*time.Millisecond), add)
	require.Equal(t, map[lossKey]time.Duration{
		{mediaKind: "video", point: "track_queue"}:                    3 * time.Second,
		{mediaKind: "audio", point: "mixer"}:                          500 * time.Millisecond,
		{mediaKind: "audio", point: "post_mixer"}:                     2 * time.Second,
		{mediaKind: "audio", point: "output", outputKind: "stream"}:   100 * time.Millisecond,
		{mediaKind: "video", point: "output", outputKind: "segments"}: 200 * time.Millisecond,
		{mediaKind: "muxed", point: "output", outputKind: "stream"}:   10 * time.Second,
		{mediaKind: "video", point: "output", outputKind: "images"}:   30 * time.Second,
	}, added)

	clear(added)
	queueLosses[5].DroppedDuration += time.Second
	recorder.record(lossTotals(queueLosses, 750*time.Millisecond), add)
	require.Equal(t, map[lossKey]time.Duration{
		{mediaKind: "muxed", point: "output", outputKind: "stream"}: time.Second,
		{mediaKind: "audio", point: "mixer"}:                        250 * time.Millisecond,
	}, added)
}
