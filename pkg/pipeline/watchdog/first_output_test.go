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

package watchdog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/types"
)

// firstOutputHarness drives the watchdog of an egress requested at the harness clock's start.
type firstOutputHarness struct {
	*harness
	t *testing.T
}

func newFirstOutputHarness(t *testing.T) *firstOutputHarness {
	h := newHarness(types.RequestTypeRoomComposite)
	h.opts.RequestedAt = h.now
	return &firstOutputHarness{harness: h, t: t}
}

// track attaches a destination whose first output is tracked.
func (h *firstOutputHarness) track(kind types.EgressType, name string, o FirstOutput) *Destination {
	d := h.Attach(kind, name)
	d.TrackFirstOutput(o)
	return d
}

// requireFirstOutput checks the times to first output observed so far, and the number of timeouts counted.
func (h *firstOutputHarness) requireFirstOutput(timeouts int, observed ...time.Duration) {
	h.t.Helper()
	gotObserved, gotTimeouts := h.r.firstOutput()
	require.ElementsMatch(h.t, observed, gotObserved)
	require.Equal(h.t, timeouts, gotTimeouts)
}

func seconds(d time.Duration) int {
	return int(d / time.Second)
}

func TestFirstOutput(t *testing.T) {
	const kind = types.EgressTypeStream
	timeout := seconds(firstOutputTimeout)

	t.Run("a destination that delivers is observed once, measured from the request", func(t *testing.T) {
		h := newFirstOutputHarness(t)
		d := h.track(kind, "rtmp", FirstOutput{})
		h.advance(3)
		h.start()
		h.advance(2)
		d.MarkFirstOutput()
		d.MarkFirstOutput()

		h.advance(10 * timeout)
		h.check()
		d.MarkFirstOutput()
		h.requireFirstOutput(0, 5*time.Second)
	})

	t.Run("a destination that never delivers is counted once, a timeout after it became active", func(t *testing.T) {
		h := newFirstOutputHarness(t)
		h.track(kind, "rtmp", FirstOutput{})
		h.advance(10 * timeout)
		h.check()
		h.requireFirstOutput(0)

		h.start()
		h.advance(timeout - 1)
		h.check()
		h.requireFirstOutput(0)

		h.advance(1)
		h.check()
		h.advance(10 * timeout)
		h.check()
		h.requireFirstOutput(1)
	})

	t.Run("a first output after the timeout is still observed", func(t *testing.T) {
		h := newFirstOutputHarness(t)
		d := h.track(kind, "rtmp", FirstOutput{})
		h.start()
		h.advance(timeout)
		h.check()
		h.advance(1)
		d.MarkFirstOutput()

		h.check()
		h.requireFirstOutput(1, time.Duration(timeout+1)*time.Second)
	})

	t.Run("a destination added to a running egress is measured from its own request", func(t *testing.T) {
		h := newFirstOutputHarness(t)
		h.start()
		h.advance(600)

		requestedAt := h.now
		h.advance(1)
		delivers := h.track(kind, "delivers", FirstOutput{RequestedAt: requestedAt})
		h.track(kind, "silent", FirstOutput{RequestedAt: requestedAt})
		h.advance(1)
		delivers.MarkFirstOutput()
		h.requireFirstOutput(0, 2*time.Second)

		h.advance(timeout - 2)
		h.check()
		h.requireFirstOutput(0, 2*time.Second)

		h.advance(1)
		h.check()
		h.requireFirstOutput(1, 2*time.Second)
	})

	t.Run("every kind has the same timeout, and an allowance extends it", func(t *testing.T) {
		for kind, allowance := range map[types.EgressType]time.Duration{
			types.EgressTypeStream:    0,
			types.EgressTypeWebsocket: 0,
			types.EgressTypeImages:    10 * time.Second,
			types.EgressTypeSegments:  12 * time.Second,
		} {
			h := newFirstOutputHarness(t)
			h.track(kind, string(kind), FirstOutput{Allowance: allowance})
			h.start()
			h.advance(seconds(firstOutputTimeout+allowance) - 1)
			h.check()
			h.requireFirstOutput(0)

			h.advance(1)
			h.check()
			h.requireFirstOutput(1)
		}
	})

	t.Run("a destination that is not tracked is neither observed nor counted", func(t *testing.T) {
		h := newFirstOutputHarness(t)
		d := h.Attach(kind, "rtmp")
		h.start()
		h.advance(10 * timeout)
		h.check()
		d.MarkFirstOutput()
		h.requireFirstOutput(0)
	})

	t.Run("a detached destination is neither observed nor counted", func(t *testing.T) {
		h := newFirstOutputHarness(t)
		d := h.track(kind, "rtmp", FirstOutput{})
		h.start()
		h.Detach(d)

		h.advance(10 * timeout)
		h.check()
		d.MarkFirstOutput()
		h.requireFirstOutput(0)
	})

	t.Run("a destination that is owed nothing is counted once output has been owed for a whole timeout", func(t *testing.T) {
		const kind = types.EgressTypeWebsocket

		h := newFirstOutputHarness(t)
		h.TrackAdded("TR_alice", "TR_alice")
		d := h.Attach(kind, "websocket")
		d.Input("TR_alice")
		d.TrackFirstOutput(FirstOutput{})
		h.start()

		h.SetTrackActive("TR_alice", false)
		h.advance(10 * timeout)
		h.check()
		h.requireFirstOutput(0)

		h.SetTrackActive("TR_alice", true)
		h.advance(timeout - 1)
		h.check()
		h.requireFirstOutput(0)

		h.advance(1)
		h.check()
		h.requireFirstOutput(1)
	})

	t.Run("an egress that ends first counts no timeout, and output delivered while it ends is observed", func(t *testing.T) {
		const kind = types.EgressTypeSegments

		h := newFirstOutputHarness(t)
		d := h.track(kind, "ts", FirstOutput{})
		h.start()
		h.advance(4)
		h.stop()

		h.advance(10 * timeout)
		h.check()
		h.requireFirstOutput(0)

		d.MarkFirstOutput()
		h.requireFirstOutput(0, time.Duration(4+10*timeout)*time.Second)
	})

	t.Run("a request time ahead of the clock is observed as zero", func(t *testing.T) {
		h := newFirstOutputHarness(t)
		d := h.track(kind, "rtmp", FirstOutput{RequestedAt: h.now.Add(time.Minute)})
		d.MarkFirstOutput()
		h.requireFirstOutput(0, 0)
	})

	t.Run("nothing is observed or counted once the watchdog is closed", func(t *testing.T) {
		h := newFirstOutputHarness(t)
		before := h.track(kind, "before", FirstOutput{})
		h.start()
		h.Close()
		after := h.track(kind, "after", FirstOutput{})

		before.MarkFirstOutput()
		after.MarkFirstOutput()
		h.advance(10 * timeout)
		h.check()
		h.requireFirstOutput(0)
	})
}
