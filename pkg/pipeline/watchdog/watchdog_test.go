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

	"github.com/linkdata/deadlock"
	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/types"
)

type recording struct {
	mu                                 deadlock.Mutex
	attached, detached, started, ended int
	durations                          []time.Duration
}

func (r *recording) DestinationAttached(string, string) {
	r.mu.Lock()
	r.attached++
	r.mu.Unlock()
}

func (r *recording) DestinationDetached(string, string) {
	r.mu.Lock()
	r.detached++
	r.mu.Unlock()
}

func (r *recording) ProductionStallStarted(string, string) {
	r.mu.Lock()
	r.started++
	r.mu.Unlock()
}

func (r *recording) ProductionStallEnded(_, _ string, d time.Duration) {
	r.mu.Lock()
	r.ended++
	r.durations = append(r.durations, d)
	r.mu.Unlock()
}

func (r *recording) counts() (attached, detached, started, ended int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attached, r.detached, r.started, r.ended
}

// harness drives a watchdog on a clock the test moves by hand.
type harness struct {
	*Watchdog
	r   *recording
	now time.Time
}

func newHarness(requestType types.RequestType) *harness {
	h := &harness{r: &recording{}, now: time.Unix(1_000, 0)}
	h.Watchdog = New(requestType, h.r)
	h.Watchdog.now = func() time.Time { return h.now }
	return h
}

func (h *harness) advance(seconds int) {
	h.now = h.now.Add(time.Duration(seconds) * time.Second)
}

func TestWatchdog(t *testing.T) {
	t.Run("a stall is reported once and recovery closes it with the quiet duration", func(t *testing.T) {
		h := newHarness(types.RequestTypeRoomComposite)
		d := h.Attach(types.EgressTypeStream, "rtmp")
		h.start()

		for s := 0; s < 5; s++ {
			h.advance(1)
			d.Touch()
			require.Empty(t, h.check())
		}
		h.advance(9)
		require.Empty(t, h.check())

		h.advance(1)
		events := h.check()
		require.Len(t, events, 1)
		require.True(t, events[0].started)
		require.Equal(t, 10*time.Second, events[0].stalledFor)

		h.advance(25)
		require.Empty(t, h.check(), "an open stall is reported once")

		d.Touch()
		h.advance(1)
		events = h.check()
		require.Len(t, events, 1)
		require.False(t, events[0].started)
		require.Equal(t, 35*time.Second, events[0].stalledFor, "measured from the last media before the stall")
		require.Equal(t, []time.Duration{35 * time.Second}, h.r.durations)
	})

	t.Run("a destination counts as active and its clock runs from playing, not from attach", func(t *testing.T) {
		h := newHarness(types.RequestTypeTrack)
		h.Attach(types.EgressTypeFile, "file")
		h.advance(30)
		require.Equal(t, 0, h.r.attached, "built but not playing")
		require.Empty(t, h.check())

		h.start()
		require.Equal(t, 1, h.r.attached)
		h.advance(9)
		require.Empty(t, h.check())
		h.advance(1)
		require.Len(t, h.check(), 1, "measured from playing")
	})

	t.Run("a destination that never played is neither attached nor detached", func(t *testing.T) {
		h := newHarness(types.RequestTypeTrack)
		h.Attach(types.EgressTypeStream, "rtmp")
		h.Close()
		require.Equal(t, 0, h.r.attached)
		require.Equal(t, 0, h.r.detached)
	})

	t.Run("a destination attached while playing counts and runs from its attach time", func(t *testing.T) {
		h := newHarness(types.RequestTypeRoomComposite)
		h.start()
		h.advance(50)
		h.Attach(types.EgressTypeStream, "late")
		require.Equal(t, 1, h.r.attached)
		h.advance(9)
		require.Empty(t, h.check())
		h.advance(1)
		require.Len(t, h.check(), 1)
	})

	t.Run("a destination attached after the stop is not counted", func(t *testing.T) {
		h := newHarness(types.RequestTypeRoomComposite)
		h.start()
		h.stop()
		d := h.Attach(types.EgressTypeStream, "after eos")
		d.Touch()
		h.Detach(d)
		require.Equal(t, 0, h.r.attached)
		require.Equal(t, 0, h.r.detached)
	})

	t.Run("detaching a stalled destination ends the stall", func(t *testing.T) {
		h := newHarness(types.RequestTypeRoomComposite)
		d := h.Attach(types.EgressTypeStream, "rtmp")
		h.start()
		h.advance(10)
		require.Len(t, h.check(), 1)

		h.advance(15)
		h.Detach(d)
		require.Equal(t, []time.Duration{25 * time.Second}, h.r.durations)
		require.Equal(t, 1, h.r.detached)

		h.Detach(d)
		require.Equal(t, 1, h.r.detached, "a second detach is ignored")
	})

	t.Run("the stop ends every open stall and detaches everything", func(t *testing.T) {
		h := newHarness(types.RequestTypeRoomComposite)
		h.Attach(types.EgressTypeStream, "a")
		b := h.Attach(types.EgressTypeFile, "b")
		h.start()
		h.advance(5)
		b.Touch()
		h.advance(5)
		require.Len(t, h.check(), 1, "only a stalls")

		h.advance(2)
		h.stop()
		attached, detached, started, ended := h.r.counts()
		require.Equal(t, 2, attached)
		require.Equal(t, 2, detached)
		require.Equal(t, started, ended, "every stall started is ended")
		require.Equal(t, []time.Duration{12 * time.Second}, h.r.durations)

		h.advance(100)
		require.Empty(t, h.check())
	})

	t.Run("quiet input is not a stall while every reported track is inactive", func(t *testing.T) {
		h := newHarness(types.RequestTypeTrack)
		d := h.Attach(types.EgressTypeWebsocket, "ws")
		h.TrackAdded("TR_a")
		h.start()
		h.advance(1)
		d.Touch()

		h.SetTrackActive("TR_a", false)
		h.advance(60)
		require.Empty(t, h.check(), "paused")

		h.SetTrackActive("TR_a", true)
		h.advance(9)
		require.Empty(t, h.check(), "the clock restarts when the track resumes")
		h.advance(1)
		require.Len(t, h.check(), 1)
	})

	t.Run("a stall open when the last track goes quiet ends there and excludes the quiet time", func(t *testing.T) {
		h := newHarness(types.RequestTypeTrack)
		d := h.Attach(types.EgressTypeFile, "file")
		h.TrackAdded("TR_a")
		h.start()
		h.advance(10)
		require.Len(t, h.check(), 1)

		h.advance(5)
		h.SetTrackActive("TR_a", false)
		_, _, started, ended := h.r.counts()
		require.Equal(t, 1, started)
		require.Equal(t, 1, ended, "the stall ends when the input goes quiet")
		require.Equal(t, []time.Duration{15 * time.Second}, h.r.durations)

		h.advance(300)
		require.Empty(t, h.check())
		h.SetTrackActive("TR_a", true)
		d.Touch()
		require.Empty(t, h.check(), "the closed stall has no second end")

		h.advance(10)
		require.Len(t, h.check(), 1, "a new stall is measured from the resume")
		_, _, started, ended = h.r.counts()
		require.Equal(t, 2, started)
		require.Equal(t, 1, ended)
	})

	t.Run("one inactive track does not hide a stall while another is active", func(t *testing.T) {
		h := newHarness(types.RequestTypeMedia)
		h.Attach(types.EgressTypeFile, "mcap")
		h.TrackAdded("TR_a")
		h.TrackAdded("TR_b")
		h.start()

		h.SetTrackActive("TR_a", false)
		h.advance(10)
		require.Len(t, h.check(), 1, "TR_b is active, so quiet output is a stall")
	})

	t.Run("the clocks pause when the last track leaves", func(t *testing.T) {
		h := newHarness(types.RequestTypeMedia)
		h.Attach(types.EgressTypeFile, "mcap")
		h.TrackAdded("TR_a")
		h.start()
		h.TrackRemoved("TR_a")
		h.advance(60)
		require.Empty(t, h.check())
	})
}

// Watch starts counting at playing and stops at EOS, and Close returns only after that stop, so nothing after EOS
// can reach the counts.
func TestWatchStopsAtEOS(t *testing.T) {
	r := &recording{}
	w := New(types.RequestTypeRoomComposite, r)
	w.interval = 10 * time.Millisecond
	w.Attach(types.EgressTypeFile, "file")

	playing, eos, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	w.Watch(playing, eos, stopped)

	attached, _, _, _ := r.counts()
	require.Equal(t, 0, attached, "not playing yet")

	close(playing)
	require.Eventually(t, func() bool {
		attached, _, _, _ := r.counts()
		return attached == 1
	}, time.Second, 5*time.Millisecond)

	close(eos)
	w.Close()
	attached, detached, _, _ := r.counts()
	require.Equal(t, 1, attached)
	require.Equal(t, 1, detached)

	late := w.Attach(types.EgressTypeStream, "added after eos")
	w.Detach(late)
	attached, detached, _, _ = r.counts()
	require.Equal(t, 1, attached)
	require.Equal(t, 1, detached)
}

// Close stops a watching watchdog whose pipeline signals neither EOS nor stop.
func TestCloseStopsWatch(t *testing.T) {
	for name, play := range map[string]bool{"before playing": false, "while playing": true} {
		t.Run(name, func(t *testing.T) {
			r := &recording{}
			w := New(types.RequestTypeRoomComposite, r)
			w.Attach(types.EgressTypeFile, "file")

			playing := make(chan struct{})
			w.Watch(playing, make(chan struct{}), make(chan struct{}))
			want := 0
			if play {
				want = 1
				close(playing)
				require.Eventually(t, func() bool {
					attached, _, _, _ := r.counts()
					return attached == 1
				}, time.Second, 5*time.Millisecond)
			}

			closed := make(chan struct{})
			go func() {
				w.Close()
				close(closed)
			}()
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("Close waited on the pipeline")
			}

			attached, detached, _, _ := r.counts()
			require.Equal(t, want, attached)
			require.Equal(t, want, detached)
		})
	}
}

func TestCloseWithoutWatch(t *testing.T) {
	r := &recording{}
	w := New(types.RequestTypeRoomComposite, r)
	w.Attach(types.EgressTypeFile, "file")
	w.Close()
	w.Watch(make(chan struct{}), make(chan struct{}), make(chan struct{}))
	w.Close()

	attached, detached, _, _ := r.counts()
	require.Equal(t, 0, attached)
	require.Equal(t, 0, detached)
}
