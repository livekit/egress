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

package gstreamer

import (
	"testing"
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

// inputHookFixture plays a live audio source through a tee into one sink bin per entry of sinks. Each value is the
// elements placed in front of that bin's fakesink.
type inputHookFixture struct {
	pipeline *Pipeline
	inputs   map[string]*atomic.Int64
	srcBins  map[string]*atomic.String
}

func newInputHookFixture(t *testing.T, sinks map[string][]*gst.Element) *inputHookFixture {
	t.Helper()
	gst.Init(nil)

	callbacks := &Callbacks{}
	callbacks.SetOnError(func(error) {})
	p, err := NewPipeline("input-hook-test", 0, true, callbacks)
	require.NoError(t, err)

	src := p.NewBin("source")
	testSrc, err := gst.NewElement("audiotestsrc")
	require.NoError(t, err)
	require.NoError(t, testSrc.SetProperty("is-live", true))
	tee, err := gst.NewElement("tee")
	require.NoError(t, err)
	require.NoError(t, src.AddElements(testSrc, tee))
	require.NoError(t, p.AddSourceBin(src))

	f := &inputHookFixture{
		pipeline: p,
		inputs:   make(map[string]*atomic.Int64),
		srcBins:  make(map[string]*atomic.String),
	}
	for name, elements := range sinks {
		count, srcBin := atomic.NewInt64(0), atomic.NewString("")
		f.inputs[name], f.srcBins[name] = count, srcBin

		sink := p.NewBin(name)
		fakeSink, err := gst.NewElement("fakesink")
		require.NoError(t, err)
		require.NoError(t, sink.AddElements(append(elements, fakeSink)...))
		sink.AddOnInput(func(upstream string) BufferFunc {
			srcBin.Store(upstream)
			return func() { count.Inc() }
		})
		require.NoError(t, p.AddSinkBin(sink))
	}

	require.NoError(t, p.Link())
	require.NoError(t, p.SetState(gst.StatePlaying))
	t.Cleanup(func() { _ = p.SetState(gst.StateNull) })
	return f
}

// The InputFunc is called once per link, with the bin the link comes from, and the BufferFunc it returns runs for
// every buffer entering the sink bin, with and without the queue the link adds when there is more than one sink.
func TestAddOnInput(t *testing.T) {
	for name, sinks := range map[string]map[string][]*gst.Element{
		"single sink, linked directly": {"only": nil},
		"two sinks, linked by queues":  {"first": nil, "second": nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newInputHookFixture(t, sinks)
			for sink, count := range f.inputs {
				require.Eventually(t, func() bool { return count.Load() > 0 }, 5*time.Second, 10*time.Millisecond,
					"no input seen on %s", sink)
				require.Equal(t, "source", f.srcBins[sink].Load())
			}
		})
	}
}

// On a live pipeline with more than one sink, a sink that stops consuming does not stop its bin's input hook: the
// hook sits upstream of the leaky queue the link adds, which drops what the sink cannot take. The slow sink here
// takes one buffer every two seconds.
func TestAddOnInputUpstreamOfBlockedSink(t *testing.T) {
	slow, err := gst.NewElement("identity")
	require.NoError(t, err)
	require.NoError(t, slow.SetProperty("sleep-time", uint(2_000_000)))

	f := newInputHookFixture(t, map[string][]*gst.Element{
		"blocked": {slow},
		"healthy": nil,
	})

	require.Eventually(t, func() bool { return f.inputs["blocked"].Load() >= 20 }, 5*time.Second, 10*time.Millisecond,
		"input hook stalled with its sink")
	require.GreaterOrEqual(t, f.inputs["healthy"].Load(), int64(20))
}

// With a single sink the link has no queue, so a sink that stops consuming holds back its bin's input hook. The slow
// sink here takes one buffer every two seconds, far fewer than the twenty a queued link passes in the same time.
func TestAddOnInputHeldBackByDirectlyLinkedSink(t *testing.T) {
	slow, err := gst.NewElement("identity")
	require.NoError(t, err)
	require.NoError(t, slow.SetProperty("sleep-time", uint(2_000_000)))

	f := newInputHookFixture(t, map[string][]*gst.Element{"blocked": {slow}})
	count := f.inputs["blocked"]

	require.Eventually(t, func() bool { return count.Load() > 0 }, 5*time.Second, 10*time.Millisecond,
		"no input seen")
	require.Never(t, func() bool { return count.Load() >= 20 }, 5*time.Second, 50*time.Millisecond,
		"input hook ran ahead of its sink")
}
