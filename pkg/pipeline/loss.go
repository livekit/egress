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
	"slices"
	"sort"
	"time"

	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/pipeline/builder"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
)

// outputLoss is the media dropped on the way to one output, by how far each drop reaches.
// The three layers overlap in time, so they are not summed.
type outputLoss struct {
	output      string
	destination string

	// ahead of the mix, where a drop takes one track's media: input queues and the audio mixer
	trackAudio time.Duration
	trackVideo time.Duration
	// past the mix and ahead of the split, where a drop takes it from every output fed there
	sharedAudio time.Duration
	sharedVideo time.Duration
	// past the split, on the way to this output alone
	branch time.Duration
}

func (l outputLoss) any() bool {
	return l.trackAudio+l.trackVideo+l.sharedAudio+l.sharedVideo+l.branch > 0
}

var (
	audioSource = builder.SourceBinName(lksdk.TrackKindAudio)
	videoSource = builder.SourceBinName(lksdk.TrackKindVideo)
)

// layerTotals is what the leaky queues and the audio mixer dropped, summed by how far each drop reaches.
type layerTotals struct {
	// single tracks' media lost ahead of the mix, summed over every track of a kind: {"audio": 2s, "video": 500ms}
	track map[string]time.Duration
	// mixed audio and composed video lost past the mix, ahead of the split: {"audio": 1s, "video": 4s}
	shared map[string]time.Duration
	// on the link queues into a sink bin: {"stream": 300ms, "image_<id>": 30s}
	output map[string]time.Duration
	// on a stream destination's own queue, by sink bin then stream name: {"stream": {"<stream name>": 10s}}
	destination map[string]map[string]time.Duration
}

func sumByLayer(queueLosses []gstreamer.QueueLoss, mixerAudio time.Duration) layerTotals {
	t := layerTotals{
		track:       map[string]time.Duration{audioSource: mixerAudio},
		shared:      make(map[string]time.Duration),
		output:      make(map[string]time.Duration),
		destination: make(map[string]map[string]time.Duration),
	}
	for _, q := range queueLosses {
		switch {
		case q.Point == gstreamer.LossPointTrack:
			t.track[q.Kind] += q.DroppedDuration
		case q.Point == gstreamer.LossPointShared:
			t.shared[q.Kind] += q.DroppedDuration
		case q.Point == gstreamer.LossPointOutput && q.Destination == "":
			t.output[q.Output] += q.DroppedDuration
		case q.Point == gstreamer.LossPointOutput:
			if t.destination[q.Output] == nil {
				t.destination[q.Output] = make(map[string]time.Duration)
			}
			t.destination[q.Output][q.Destination] += q.DroppedDuration
		}
	}
	return t
}

// lossTo is one sink bin's row: the track and shared loss of the media linked to it, plus the loss on its own
// link queues. A stream destination's own queue is added by the caller.
func (t layerTotals) lossTo(sink gstreamer.SinkLinks) outputLoss {
	loss := outputLoss{output: sink.Sink, branch: t.output[sink.Sink]}

	takesVideo := slices.Contains(sink.Sources, videoSource)
	if takesVideo {
		loss.trackVideo = t.track[videoSource]
	}
	if builder.TakesRawVideo(sink.Sink) {
		// raw video leaves ahead of the encoder: no audio, and no shared queue
		return loss
	}
	if takesVideo {
		loss.sharedVideo = t.shared[videoSource]
	}
	if slices.Contains(sink.Sources, audioSource) {
		loss.trackAudio, loss.sharedAudio = t.track[audioSource], t.shared[audioSource]
	}
	return loss
}

// outputLosses returns what each output went without: one entry per sink bin, or per destination of a sink with several.
// queueLosses is what each leaky queue dropped and mixerAudio what the audio mixer discarded. sinks lists the sink bins
// with the source bins (audio, video) linked to each: an output takes the loss of the media it is linked to.
func outputLosses(queueLosses []gstreamer.QueueLoss, mixerAudio time.Duration, sinks []gstreamer.SinkLinks) []outputLoss {
	totals := sumByLayer(queueLosses, mixerAudio)

	var losses []outputLoss
	for _, sink := range sinks {
		loss := totals.lossTo(sink)
		if len(totals.destination[sink.Sink]) == 0 {
			losses = append(losses, loss)
			continue
		}
		for destination, dropped := range totals.destination[sink.Sink] {
			to := loss
			to.destination = destination
			to.branch += dropped
			losses = append(losses, to)
		}
	}

	sort.Slice(losses, func(i, j int) bool {
		if losses[i].output != losses[j].output {
			return losses[i].output < losses[j].output
		}
		return losses[i].destination < losses[j].destination
	})
	return losses
}

// logMediaLoss logs each leaky queue that dropped media, then each output that went without some.
func (c *Controller) logMediaLoss() {
	if c.p == nil {
		return
	}

	queueLosses := c.p.QueueLosses()
	for _, q := range queueLosses {
		if q.Dropped == 0 {
			continue
		}
		logger.Infow("leaky queue dropped media",
			"queue", q.Queue,
			"point", q.Point,
			"kind", q.Kind,
			"track", q.Track,
			"output", q.Output,
			"destination", q.Destination,
			"in", q.In,
			"out", q.Out,
			"dropped", q.Dropped,
			"droppedDuration", q.DroppedDuration,
		)
	}

	for _, loss := range outputLosses(queueLosses, c.stats.mixerDroppedAudioDuration.Load(), c.p.SinkLinks()) {
		if !loss.any() {
			continue
		}
		logger.Infow("output media loss",
			"output", loss.output,
			"destination", loss.destination,
			"trackAudio", loss.trackAudio,
			"trackVideo", loss.trackVideo,
			"sharedAudio", loss.sharedAudio,
			"sharedVideo", loss.sharedVideo,
			"branch", loss.branch,
			"requestType", c.RequestType,
			"sourceType", c.SourceType,
		)
	}
}
