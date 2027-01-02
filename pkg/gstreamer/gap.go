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
)

const heldGapField = "hold-last-frame"

// NewHeldGapEvent returns a GAP event over which a video input shows its last frame again
func NewHeldGapEvent(pts, duration time.Duration) *gst.Event {
	event := gst.NewGapEvent(gst.ClockTime(pts), gst.ClockTime(duration))
	_ = event.WritableStructure().SetValue(heldGapField, true)
	return event
}

// IsHeldGap reports whether a GAP event is one NewHeldGapEvent made
func IsHeldGap(event *gst.Event) bool {
	structure := event.GetStructure()
	if structure == nil {
		return false
	}
	value, err := structure.GetValue(heldGapField)
	if err != nil {
		return false
	}
	held, ok := value.(bool)
	return ok && held
}
