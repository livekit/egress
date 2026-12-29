// Copyright 2023 LiveKit, Inc.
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
	"time"

	"github.com/go-gst/go-gst/gst"

	"github.com/livekit/egress/pkg/errors"
)

// BuildQueue builds a queue whose monitor, if it is leaky, is not kept. Bin.BuildQueue keeps it.
func BuildQueue(name string, latency time.Duration, leaky bool) (*gst.Element, error) {
	queue, _, err := buildQueue(name, latency, leaky)
	return queue, err
}

// BuildQueue builds a queue and, if it is leaky, keeps its monitor under tag for the life of the pipeline.
func (b *Bin) BuildQueue(name string, latency time.Duration, leaky bool, tag QueueTag) (*gst.Element, error) {
	queue, monitor, err := buildQueue(name, latency, leaky)
	if err != nil {
		return nil, err
	}
	b.monitors.add(tag, monitor)
	return queue, nil
}

// BuildLeakyQueue builds a queue that leaks downstream and returns its monitor, kept under tag, with it.
func (b *Bin) BuildLeakyQueue(name string, latency time.Duration, tag QueueTag) (*gst.Element, *LeakyQueueMonitor, error) {
	queue, monitor, err := buildQueue(name, latency, true)
	if err != nil {
		return nil, nil, err
	}
	b.monitors.add(tag, monitor)
	return queue, monitor, nil
}

func buildQueue(name string, latency time.Duration, leaky bool) (*gst.Element, *LeakyQueueMonitor, error) {
	queue, err := gst.NewElementWithName("queue", name)
	if err != nil {
		return nil, nil, errors.ErrGstPipelineError(err)
	}
	if latency > 0 {
		if err = queue.SetProperty("max-size-time", uint64(latency)); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if err = queue.SetProperty("max-size-bytes", uint(0)); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
		if err = queue.SetProperty("max-size-buffers", uint(0)); err != nil {
			return nil, nil, errors.ErrGstPipelineError(err)
		}
	}

	var monitor *LeakyQueueMonitor
	if leaky {
		queue.SetArg("leaky", "downstream")
		monitor = NewLeakyQueueMonitor(name, queue)
	}

	return queue, monitor, nil
}

func BuildAudioRate(name string, tolerance time.Duration) (*gst.Element, error) {
	audioRate, err := gst.NewElementWithName("audiorate", name)
	if err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}

	if err = audioRate.SetProperty("skip-to-first", true); err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}

	if err = audioRate.SetProperty("tolerance", uint64(tolerance)); err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}

	return audioRate, nil
}
