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

// outputLosses maps what the leaky queues and the audio mixer dropped onto the outputs that went without it.
// outputs names the source bins linked to each sink bin.
func outputLosses(queues []gstreamer.QueueLoss, mixerAudio time.Duration, outputs map[string][]string) []outputLoss {
	audio := builder.SourceBinName(lksdk.TrackKindAudio)
	video := builder.SourceBinName(lksdk.TrackKindVideo)

	type branch struct{ output, destination string }
	track := map[string]time.Duration{audio: mixerAudio}
	shared := make(map[string]time.Duration)
	branches := make(map[branch]time.Duration)
	destinations := make(map[string][]string)

	for _, q := range queues {
		switch q.Point {
		case gstreamer.LossPointTrack:
			track[q.Kind] += q.DroppedDuration
		case gstreamer.LossPointShared:
			shared[q.Kind] += q.DroppedDuration
		case gstreamer.LossPointOutput:
			key := branch{q.Output, q.Destination}
			if _, ok := branches[key]; !ok && q.Destination != "" {
				destinations[q.Output] = append(destinations[q.Output], q.Destination)
			}
			branches[key] += q.DroppedDuration
		}
	}

	var losses []outputLoss
	for output, sources := range outputs {
		loss := outputLoss{
			output: output,
			branch: branches[branch{output: output}],
		}
		raw := builder.TakesRawVideo(output)
		for _, source := range sources {
			switch {
			case source == video:
				loss.trackVideo = track[video]
				if !raw {
					loss.sharedVideo = shared[video]
				}
			case source == audio && !raw:
				loss.trackAudio, loss.sharedAudio = track[audio], shared[audio]
			}
		}

		if len(destinations[output]) == 0 {
			losses = append(losses, loss)
			continue
		}
		for _, destination := range destinations[output] {
			to := loss
			to.destination = destination
			to.branch += branches[branch{output, destination}]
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

	queues := c.p.QueueLosses()
	for _, q := range queues {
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

	for _, loss := range outputLosses(queues, c.stats.mixerDroppedAudioDuration.Load(), c.p.Outputs()) {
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
