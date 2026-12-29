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
	"sync"

	"github.com/go-gst/go-glib/glib"
	"github.com/go-gst/go-gst/gst"

	"github.com/livekit/egress/pkg/errors"
)

const isolatedBinFactory = "egressisolatedbin"

// gst.Init has to run before the first call
var registerIsolatedBin = sync.OnceValue(func() bool {
	return gst.RegisterElement(nil, isolatedBinFactory, gst.RankNone, &isolatedBin{}, gst.ExtendsBin)
})

// isolatedBin posts errors from its elements straight to the pipeline's bus. A plain GstBin also marks itself and every
// bin above it as failed. That is harmless once the pipeline is PLAYING, but keeps a starting pipeline from getting there.
type isolatedBin struct {
	bus *gst.Bus
}

func (*isolatedBin) New() glib.GoObjectSubclass { return &isolatedBin{} }

func (*isolatedBin) ClassInit(class *glib.ObjectClass) {
	gst.ToElementClass(class).SetMetadata(
		"Isolated bin", "Generic/Bin", "Keeps errors of its elements out of the pipeline state", "LiveKit",
	)
}

// HandleMessage owns msg.
func (i *isolatedBin) HandleMessage(self *gst.Bin, msg *gst.Message) {
	if msg.Type() == gst.MessageError {
		i.bus.Post(msg)
		msg.Unref()
		return
	}
	self.ParentHandleMessage(msg)
}

// NewIsolatedBin returns a bin whose errors reach the pipeline's watch without affecting the pipeline's state.
func (b *Bin) NewIsolatedBin(name string) (*Bin, error) {
	if !registerIsolatedBin() {
		return nil, errors.New("failed to register isolated bin")
	}
	element, err := gst.NewElementWithName(isolatedBinFactory, name)
	if err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}
	glib.FromObjectUnsafePrivate(element.Unsafe()).(*isolatedBin).bus = b.pipeline.GetPipelineBus()
	return b.newBin(gst.ToGstBin(element)), nil
}
