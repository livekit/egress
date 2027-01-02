package builder

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/gstreamer"
)

func TestVideoHoldRepeatsLastFrame(t *testing.T) {
	// a paused camera: its source sends held GAPs and nothing more until its next frame, and the non-live compositor
	// keeps drawing the camera's last frame through them. With no frame to repeat, a held GAP draws nothing
	initGStreamer(t)
	codec := gapTestCodecs[0]
	packets := gapTestRTPPackets(t, codec, 2*gapTestFPS)
	firstSecond, secondSecond := splitAt(packets, time.Second)

	t.Run("HeldMidStream", func(t *testing.T) {
		h := newCompositorGapHarness(t, codec, true)
		h.push(firstSecond, 0)
		h.heldGap(time.Second, time.Second)
		h.requireOutputThrough(2*time.Second - 2*gapTestFrame)
		h.push(secondSecond, 2*time.Second)
		out := h.finish()

		requireColor(t, out, 0, 3*time.Second-gapTestFrame, true)
	})

	t.Run("ResizedWhileHeld", func(t *testing.T) {
		// the input's cell shrinks between two held GAPs, and the repeated frame is scaled to the new size
		h := newCompositorGapHarness(t, codec, true)
		h.push(firstSecond, 0)
		h.heldGap(time.Second, time.Second/2)
		h.requireOutputThrough(1500*time.Millisecond - 2*gapTestFrame)
		h.resize(32, 32)
		h.heldGap(1500*time.Millisecond, time.Second/2)
		h.requireOutputThrough(2*time.Second - 2*gapTestFrame)
		h.push(secondSecond, 2*time.Second)
		out := h.finish()

		requireColor(t, out, 0, 3*time.Second-gapTestFrame, true)
	})

	t.Run("StartsHeld", func(t *testing.T) {
		h := newCompositorGapHarness(t, codec, true)
		h.heldGap(0, time.Second)
		h.requireOutputThrough(time.Second - 2*gapTestFrame)
		h.push(firstSecond, time.Second)
		out := h.finish()

		requireColor(t, out, 0, time.Second-gapTestFrame, false)
		requireColor(t, out, time.Second+gapTestFrame, 2*time.Second-gapTestFrame, true)
	})

	t.Run("HeldAfterMute", func(t *testing.T) {
		// a plain GAP leaves nothing to repeat, so the held GAP after it draws nothing either
		h := newCompositorGapHarness(t, codec, true)
		h.push(firstSecond, 0)
		h.gap(time.Second, time.Second/2)
		h.heldGap(1500*time.Millisecond, time.Second/2)
		h.requireOutputThrough(2*time.Second - 2*gapTestFrame)
		h.push(secondSecond, 2*time.Second)
		out := h.finish()

		requireColor(t, out, 0, time.Second-gapTestFrame, true)
		requireColor(t, out, time.Second+gapTestFrame, 2*time.Second-gapTestFrame, false)
		requireColor(t, out, 2*time.Second+gapTestFrame, 3*time.Second-gapTestFrame, true)
	})
}

func TestVideoHoldOnSelectorInput(t *testing.T) {
	// a paused camera on a non-live input-selector: held GAPs show its last frame again, and black when it has none
	initGStreamer(t)
	codec := gapTestCodecs[0]
	packets := gapTestRTPPackets(t, codec, 2*gapTestFPS)
	firstSecond, secondSecond := splitAt(packets, time.Second)
	// a decoder may hold the last frame until its next input, and videorate the last frame it got
	held := 3 * gapTestFrame

	t.Run("HeldMidStream", func(t *testing.T) {
		h := newSelectorGapHarness(t, codec)
		h.push(firstSecond, 0)
		h.heldGap(time.Second, time.Second)
		h.requireOutputThrough(2*time.Second - held)
		h.push(secondSecond, 2*time.Second)
		h.requireOutputThrough(3*time.Second - held)

		requireColor(t, h.out, 0, 3*time.Second-held, true)
	})

	t.Run("StartsHeld", func(t *testing.T) {
		h := newSelectorGapHarness(t, codec)
		h.heldGap(0, time.Second)
		h.requireOutputThrough(time.Second - held)
		h.push(firstSecond, time.Second)
		h.requireOutputThrough(2*time.Second - held)

		requireColor(t, h.out, 0, time.Second-gapTestFrame, false)
		requireColor(t, h.out, time.Second, 2*time.Second-held, true)
	})

	t.Run("HeldAfterMute", func(t *testing.T) {
		// a plain GAP leaves nothing to repeat, so the held GAP after it stays black
		h := newSelectorGapHarness(t, codec)
		h.push(firstSecond, 0)
		h.gap(time.Second, time.Second/2)
		h.heldGap(1500*time.Millisecond, time.Second/2)
		h.requireOutputThrough(2*time.Second - held)
		h.push(secondSecond, 2*time.Second)
		h.requireOutputThrough(3*time.Second - held)

		requireColor(t, h.out, 0, time.Second-gapTestFrame, true)
		requireColor(t, h.out, time.Second+gapTestFrame, 2*time.Second-gapTestFrame, false)
		requireColor(t, h.out, 2*time.Second+gapTestFrame, 3*time.Second-held, true)
	})

	t.Run("MutedAfterHeld", func(t *testing.T) {
		h := newSelectorGapHarness(t, codec)
		h.push(firstSecond, 0)
		h.heldGap(time.Second, time.Second/2)
		h.gap(1500*time.Millisecond, time.Second/2)
		h.requireOutputThrough(2*time.Second - held)
		h.push(secondSecond, 2*time.Second)
		h.requireOutputThrough(3*time.Second - held)

		requireColor(t, h.out, 0, 1500*time.Millisecond-2*gapTestFrame, true)
		requireColor(t, h.out, 1500*time.Millisecond+gapTestFrame, 2*time.Second-gapTestFrame, false)
		requireColor(t, h.out, 2*time.Second+gapTestFrame, 3*time.Second-held, true)
	})
}

func TestVideoGapFillAcrossResize(t *testing.T) {
	// a muted camera whose cell shrinks between two GAPs: the output keeps going and draws nothing for it
	initGStreamer(t)
	codec := gapTestCodecs[0]
	packets := gapTestRTPPackets(t, codec, 2*gapTestFPS)
	firstSecond, secondSecond := splitAt(packets, time.Second)

	h := newCompositorGapHarness(t, codec, true)
	h.push(firstSecond, 0)
	h.gap(time.Second, time.Second/2)
	h.requireOutputThrough(1500*time.Millisecond - 2*gapTestFrame)
	h.resize(32, 32)
	h.gap(1500*time.Millisecond, time.Second/2)
	h.requireOutputThrough(2*time.Second - 2*gapTestFrame)
	h.push(secondSecond, 2*time.Second)
	out := h.finish()

	requireColor(t, out, 0, time.Second-gapTestFrame, true)
	requireColor(t, out, time.Second+gapTestFrame, 2*time.Second-gapTestFrame, false)
	requireColor(t, out, 2*time.Second+gapTestFrame, 3*time.Second-gapTestFrame, true)
}

func TestHeldGapEventIsMarked(t *testing.T) {
	initGStreamer(t)
	held := gstreamer.NewHeldGapEvent(time.Second, 500*time.Millisecond)
	start, duration := held.ParseGap()
	require.Equal(t, time.Second, start)
	require.Equal(t, 500*time.Millisecond, duration)
	require.True(t, gstreamer.IsHeldGap(held))
	require.False(t, gstreamer.IsHeldGap(gst.NewGapEvent(gst.ClockTime(time.Second), gst.ClockTime(time.Second))))
}

func (h *videoGapHarness) heldGap(start, duration time.Duration) {
	require.True(h.t, h.src.SendEvent(gstreamer.NewHeldGapEvent(start, duration)))
}

// resize gives the compositor input a new cell size, as a layout change does
func (h *videoGapHarness) resize(width, height int) {
	caps := gst.NewCapsFromString(fmt.Sprintf("video/x-raw,format=I420,width=%d,height=%d,framerate=30/1", width, height))
	require.NoError(h.t, h.cell.SetProperty("caps", caps))
}
