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
	"github.com/linkdata/deadlock"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/types"
)

// trackRecorder counts source tracks becoming active and inactive.
type trackRecorder interface {
	TrackActivated(requestType, mediaKind string)
	TrackDeactivated(requestType, mediaKind string)
}

// activeTracks reports each source track becoming active or inactive. A track is active from
// being added until a mute or silence is detected, so one that joins muted is active briefly.
type activeTracks struct {
	requestType string
	recorder    trackRecorder

	mu     deadlock.Mutex
	closed bool
	tracks map[string]*sourceTrack
}

// sourceTrack is a source track by ID. Its kind is empty until the track is added.
type sourceTrack struct {
	kind  string
	muted bool
}

func (t *sourceTrack) active() bool {
	return t.kind != "" && !t.muted
}

func newActiveTracks(requestType types.RequestType, recorder trackRecorder) *activeTracks {
	return &activeTracks{
		requestType: string(requestType),
		recorder:    recorder,
		tracks:      make(map[string]*sourceTrack),
	}
}

func (a *activeTracks) added(ts *config.TrackSource) {
	a.update(ts.TrackID, func(t *sourceTrack) { t.kind = string(ts.TrackKind) })
}

// setMuted reports a mute or silence detected on a track, or its media resuming.
func (a *activeTracks) setMuted(trackID string, muted bool) {
	a.update(trackID, func(t *sourceTrack) { t.muted = muted })
}

func (a *activeTracks) removed(trackID string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if t, ok := a.tracks[trackID]; ok && !a.closed {
		a.record(t.kind, t.active(), false)
		delete(a.tracks, trackID)
	}
}

// close counts every active track as inactive; later changes are not counted.
func (a *activeTracks) close() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return
	}
	a.closed = true
	for _, t := range a.tracks {
		a.record(t.kind, t.active(), false)
	}
}

// update changes a track's state and counts it if the track became active or inactive.
func (a *activeTracks) update(trackID string, change func(*sourceTrack)) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return
	}
	t, ok := a.tracks[trackID]
	if !ok {
		t = &sourceTrack{}
		a.tracks[trackID] = t
	}
	wasActive := t.active()
	change(t)
	a.record(t.kind, wasActive, t.active())
}

func (a *activeTracks) record(kind string, wasActive, isActive bool) {
	switch {
	case isActive && !wasActive:
		a.recorder.TrackActivated(a.requestType, kind)
	case wasActive && !isActive:
		a.recorder.TrackDeactivated(a.requestType, kind)
	}
}
