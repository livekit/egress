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
	return newHarnessWith(requestType, Options{})
}

func newHarnessWith(requestType types.RequestType, opts Options) *harness {
	h := &harness{r: &recording{}, now: time.Unix(1_000, 0)}
	h.Watchdog = New(requestType, h.r, opts)
	h.Watchdog.now = func() time.Time { return h.now }
	return h
}

func (h *harness) advance(seconds int) {
	h.now = h.now.Add(time.Duration(seconds) * time.Second)
}

func TestWatchdog(t *testing.T) {
	t.Run("a stall is reported once and recovery closes it with the quiet duration", func(t *testing.T) {
		h := newHarness(types.RequestTypeRoomComposite)
		touch := h.Attach(types.EgressTypeStream, "rtmp").Input("stream")
		h.start()

		for s := 0; s < 5; s++ {
			h.advance(1)
			touch()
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

		touch()
		h.advance(1)
		events = h.check()
		require.Len(t, events, 1)
		require.True(t, events[0].recovered)
		require.Equal(t, 35*time.Second, events[0].stalledFor, "measured from the last media before the stall")
		require.Equal(t, []time.Duration{35 * time.Second}, h.r.durations)
	})

	t.Run("a destination counts as active and its clock runs from playing, not from attach", func(t *testing.T) {
		h := newHarness(types.RequestTypeTrack)
		h.Attach(types.EgressTypeFile, "file").Input("audio")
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
		h.Attach(types.EgressTypeStream, "late").Input("stream")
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
		d.Input("stream")()
		h.Detach(d)
		require.Equal(t, 0, h.r.attached)
		require.Equal(t, 0, h.r.detached)
	})

	t.Run("detaching a stalled destination ends the stall", func(t *testing.T) {
		h := newHarness(types.RequestTypeRoomComposite)
		d := h.Attach(types.EgressTypeStream, "rtmp")
		d.Input("stream")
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
		h.Attach(types.EgressTypeStream, "a").Input("stream")
		touchB := h.Attach(types.EgressTypeFile, "b").Input("audio")
		h.start()
		h.advance(5)
		touchB()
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
}

// A destination is stalled as soon as one of its inputs goes quiet, however fresh the others are. The stall names
// that input and ends when it delivers again.
func TestOneQuietInputStallsTheDestination(t *testing.T) {
	h := newHarness(types.RequestTypeRoomComposite)
	d := h.Attach(types.EgressTypeFile, "mp4")
	audio, video := d.Input("audio"), d.Input("video")
	h.start()

	for s := 0; s < 5; s++ {
		h.advance(1)
		audio()
		video()
		require.Empty(t, h.check())
	}
	for s := 0; s < 9; s++ {
		h.advance(1)
		audio()
		require.Empty(t, h.check())
	}

	h.advance(1)
	audio()
	events := h.check()
	require.Len(t, events, 1)
	require.True(t, events[0].started)
	require.Equal(t, "video", events[0].input)
	require.Equal(t, 10*time.Second, events[0].stalledFor)

	h.advance(20)
	audio()
	require.Empty(t, h.check(), "audio alone does not end the stall")

	video()
	h.advance(1)
	audio()
	events = h.check()
	require.Len(t, events, 1)
	require.True(t, events[0].recovered)
	require.Equal(t, 30*time.Second, events[0].stalledFor, "measured on the input that went quiet")
}

// A stall stays open for as long as any input that has to be fed is overdue, whichever input that is. The input
// that started it delivering again does not end it while another one has gone quiet.
func TestStallOutlastsTheInputThatStartedIt(t *testing.T) {
	h := newHarness(types.RequestTypeRoomComposite)
	d := h.Attach(types.EgressTypeFile, "mp4")
	audio, video := d.Input("audio"), d.Input("video")
	h.start()

	h.advance(5)
	video()
	h.advance(5)
	events := h.check()
	require.Len(t, events, 1)
	require.True(t, events[0].started)
	require.Equal(t, "audio", events[0].input)

	h.advance(10)
	audio()
	require.Empty(t, h.check(), "video has been quiet for 15 seconds")

	h.advance(10)
	audio()
	video()
	events = h.check()
	require.Len(t, events, 1)
	require.True(t, events[0].recovered)
	require.Equal(t, 30*time.Second, events[0].stalledFor, "one stall from the first quiet input to the last")

	_, _, started, ended := h.r.counts()
	require.Equal(t, 1, started)
	require.Equal(t, 1, ended)
}

// A pipeline that copies its tracks reports them. The input of a track that is inactive does not have to be fed,
// while the input of an active track still does.
func TestInactiveTrackExemptsItsInput(t *testing.T) {
	newRecording := func() (h *harness, alice, bob func()) {
		h = newHarness(types.RequestTypeMedia)
		d := h.Attach(types.EgressTypeFile, "mcap")
		h.TrackAdded("TR_alice", "TR_alice")
		h.TrackAdded("TR_bob", "TR_bob")
		alice, bob = d.Input("TR_alice"), d.Input("TR_bob")
		h.start()
		return h, alice, bob
	}

	t.Run("a muted track's quiet input is not a stall while another track flows", func(t *testing.T) {
		h, alice, _ := newRecording()
		h.SetTrackActive("TR_bob", false)
		for s := 0; s < 60; s++ {
			h.advance(1)
			alice()
			require.Empty(t, h.check())
		}
	})

	t.Run("an active track that stops is a stall even while another track is muted", func(t *testing.T) {
		h, _, _ := newRecording()
		h.SetTrackActive("TR_bob", false)
		h.advance(10)
		events := h.check()
		require.Len(t, events, 1)
		require.True(t, events[0].started)
		require.Equal(t, "TR_alice", events[0].input)
	})

	t.Run("nothing is a stall while every track is inactive", func(t *testing.T) {
		h, _, _ := newRecording()
		h.SetTrackActive("TR_alice", false)
		h.SetTrackActive("TR_bob", false)
		h.advance(300)
		require.Empty(t, h.check())
	})

	t.Run("an input is measured from the moment its track resumes", func(t *testing.T) {
		h, alice, _ := newRecording()
		h.SetTrackActive("TR_bob", false)
		h.advance(60)
		alice()
		h.SetTrackActive("TR_bob", true)

		h.advance(9)
		alice()
		require.Empty(t, h.check(), "bob's clock restarted when he unmuted")
		h.advance(1)
		alice()
		events := h.check()
		require.Len(t, events, 1)
		require.Equal(t, "TR_bob", events[0].input)
	})

	t.Run("a stall ends when the track causing it goes quiet, without the quiet time", func(t *testing.T) {
		h, alice, _ := newRecording()
		for s := 0; s < 10; s++ {
			h.advance(1)
			alice()
		}
		require.Len(t, h.check(), 1, "bob is active and has delivered nothing")

		h.advance(5)
		alice()
		h.SetTrackActive("TR_bob", false)
		_, _, started, ended := h.r.counts()
		require.Equal(t, 1, started)
		require.Equal(t, 1, ended)
		require.Equal(t, []time.Duration{15 * time.Second}, h.r.durations)

		h.advance(300)
		alice()
		require.Empty(t, h.check(), "the closed stall has no second end")
	})

	t.Run("a stall outlasts its track going quiet while another active track is overdue", func(t *testing.T) {
		h, alice, _ := newRecording()
		h.advance(5)
		alice()
		h.advance(5)
		events := h.check()
		require.Len(t, events, 1)
		require.Equal(t, "TR_bob", events[0].input)

		h.advance(10)
		h.SetTrackActive("TR_bob", false)
		_, _, started, ended := h.r.counts()
		require.Equal(t, 1, started)
		require.Equal(t, 0, ended, "alice has been quiet for 15 seconds")
		require.Empty(t, h.check())

		h.advance(5)
		h.SetTrackActive("TR_alice", false)
		require.Equal(t, []time.Duration{25 * time.Second}, h.r.durations)
	})

	t.Run("a mute reported before the track is applied once the track is", func(t *testing.T) {
		h := newHarness(types.RequestTypeMedia)
		d := h.Attach(types.EgressTypeFile, "mcap")
		d.Input("TR_bob")
		h.SetTrackActive("TR_bob", false)
		h.TrackAdded("TR_bob", "TR_bob")
		h.start()
		h.advance(60)
		require.Empty(t, h.check())
	})

	t.Run("a track that leaves takes its own input with it", func(t *testing.T) {
		h, alice, _ := newRecording()
		h.TrackRemoved("TR_bob")
		for s := 0; s < 30; s++ {
			h.advance(1)
			alice()
			require.Empty(t, h.check())
		}

		h.TrackRemoved("TR_alice")
		h.advance(300)
		require.Empty(t, h.check(), "a recording with no tracks left has nothing to deliver")
	})
}

// An input linked while the pipeline is playing is measured from the moment it is linked, however long its
// destination has been running.
func TestInputLinkedWhilePlaying(t *testing.T) {
	h := newHarness(types.RequestTypeMedia)
	d := h.Attach(types.EgressTypeFile, "mcap")
	h.TrackAdded("TR_alice", "TR_alice")
	alice := d.Input("TR_alice")
	h.start()

	for s := 0; s < 60; s++ {
		h.advance(1)
		alice()
		require.Empty(t, h.check())
	}

	h.TrackAdded("TR_bob", "TR_bob")
	bob := d.Input("TR_bob")
	require.Empty(t, h.check(), "bob has the threshold to deliver his first buffer")

	h.advance(9)
	alice()
	require.Empty(t, h.check())

	h.advance(1)
	alice()
	events := h.check()
	require.Len(t, events, 1)
	require.True(t, events[0].started)
	require.Equal(t, "TR_bob", events[0].input)
	require.Equal(t, 10*time.Second, events[0].stalledFor)

	bob()
	h.advance(1)
	alice()
	events = h.check()
	require.Len(t, events, 1)
	require.True(t, events[0].recovered)
	require.Equal(t, 10*time.Second, events[0].stalledFor, "measured from the link")
}

// A passthrough pipeline carries a track through the bin of its kind, which stays when the track leaves.
func TestInactiveTrackExemptsItsKindsBin(t *testing.T) {
	h := newHarness(types.RequestTypeTrack)
	touch := h.Attach(types.EgressTypeWebsocket, "websocket").Input("audio")
	h.TrackAdded("TR_a", "audio")
	h.start()
	h.advance(1)
	touch()

	h.SetTrackActive("TR_a", false)
	h.advance(60)
	require.Empty(t, h.check(), "muted")

	h.SetTrackActive("TR_a", true)
	h.advance(9)
	require.Empty(t, h.check(), "measured from the unmute")
	h.advance(1)
	require.Len(t, h.check(), 1)

	h.TrackRemoved("TR_a")
	_, _, started, ended := h.r.counts()
	require.Equal(t, started, ended, "the stall ends with the track")
	h.advance(60)
	require.Empty(t, h.check())
}

// A destination with no inputs has nothing that has to be fed, so it is not stalled: a recording that waits for its
// first track, or one that only captures data. Its first input is measured from the moment it is linked.
func TestDestinationWithoutInputs(t *testing.T) {
	h := newHarness(types.RequestTypeMedia)
	d := h.Attach(types.EgressTypeFile, "mcap")
	h.start()

	h.advance(300)
	require.Empty(t, h.check(), "nothing is due before the first input")

	d.Input("TR_alice")
	h.advance(9)
	require.Empty(t, h.check())
	h.advance(1)
	events := h.check()
	require.Len(t, events, 1)
	require.True(t, events[0].started)
	require.Equal(t, 10*time.Second, events[0].stalledFor, "measured from the link")
}

// The stalls the periodic check finds carry the pipeline's playhead position.
func TestStallCarriesPlayheadPosition(t *testing.T) {
	position := 42 * time.Second
	h := newHarnessWith(types.RequestTypeMedia, Options{
		Position: func() (time.Duration, bool) { return position, true },
	})
	touch := h.Attach(types.EgressTypeFile, "mp4").Input("video")
	h.start()

	h.advance(10)
	events := h.check()
	require.Len(t, events, 1)
	require.True(t, events[0].hasPosition)
	require.Equal(t, 42*time.Second, events[0].position)

	position = 43 * time.Second
	touch()
	h.advance(1)
	events = h.check()
	require.Len(t, events, 1)
	require.Equal(t, 43*time.Second, events[0].position)
}

// Watch starts counting at playing and stops at EOS, and Close returns only after that stop, so nothing after EOS
// can reach the counts.
func TestWatchStopsAtEOS(t *testing.T) {
	r := &recording{}
	w := New(types.RequestTypeRoomComposite, r, Options{})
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
			w := New(types.RequestTypeRoomComposite, r, Options{})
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
	w := New(types.RequestTypeRoomComposite, r, Options{})
	w.Attach(types.EgressTypeFile, "file")
	w.Close()
	w.Watch(make(chan struct{}), make(chan struct{}), make(chan struct{}))
	w.Close()

	attached, detached, _, _ := r.counts()
	require.Equal(t, 0, attached)
	require.Equal(t, 0, detached)
}
