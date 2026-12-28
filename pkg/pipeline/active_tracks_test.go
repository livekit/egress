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
	"testing"

	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/types"
)

// openTracks is a trackRecorder holding activations minus deactivations, by media kind.
type openTracks map[string]int

func (o openTracks) TrackActivated(_, mediaKind string)   { o[mediaKind]++ }
func (o openTracks) TrackDeactivated(_, mediaKind string) { o[mediaKind]-- }

// The open count of each kind follows the active tracks, and is zero once the egress has closed.
func TestActiveTracksFollowTracksSendingMedia(t *testing.T) {
	open := openTracks{}
	tracks := newActiveTracks(types.RequestTypeParticipant, open)

	audio := &config.TrackSource{TrackID: "TR_audio", TrackKind: lksdk.TrackKindAudio}
	camera := &config.TrackSource{TrackID: "TR_camera", TrackKind: lksdk.TrackKindVideo}
	screen := &config.TrackSource{TrackID: "TR_screen", TrackKind: lksdk.TrackKindVideo}

	tracks.added(audio)
	tracks.added(camera)
	require.Equal(t, openTracks{"audio": 1, "video": 1}, open)

	tracks.setMuted(audio.TrackID, true)
	tracks.setMuted(audio.TrackID, true)
	require.Equal(t, openTracks{"audio": 0, "video": 1}, open)

	// a mute reported ahead of the add keeps the track inactive
	tracks.setMuted(screen.TrackID, true)
	tracks.added(screen)
	require.Equal(t, openTracks{"audio": 0, "video": 1}, open)

	tracks.setMuted(screen.TrackID, false)
	tracks.setMuted(audio.TrackID, false)
	require.Equal(t, openTracks{"audio": 1, "video": 2}, open)

	tracks.removed(camera.TrackID)
	tracks.removed(camera.TrackID)
	require.Equal(t, openTracks{"audio": 1, "video": 1}, open)

	tracks.close()
	tracks.close()
	require.Equal(t, openTracks{"audio": 0, "video": 0}, open)

	tracks.setMuted(audio.TrackID, false)
	tracks.added(camera)
	require.Equal(t, openTracks{"audio": 0, "video": 0}, open)
}

// A web source's capture streams count as active tracks until the egress has closed.
func TestActiveTracksCountWebCaptureStreams(t *testing.T) {
	open := openTracks{}
	tracks := newActiveTracks(types.RequestTypeWeb, open)

	tracks.addCapture(true, true)
	require.Equal(t, openTracks{"audio": 1, "video": 1}, open)

	tracks.close()
	require.Equal(t, openTracks{"audio": 0, "video": 0}, open)

	audioOnly := openTracks{}
	newActiveTracks(types.RequestTypeRoomComposite, audioOnly).addCapture(true, false)
	require.Equal(t, openTracks{"audio": 1}, audioOnly)
}
