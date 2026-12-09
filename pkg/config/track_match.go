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

package config

import (
	"strings"

	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
)

type TrackMatch struct {
	TrackID             string
	ParticipantIdentity string
	ParticipantKind     *lksdk.ParticipantKind
	TrackName           string
}

type TrackSelection struct {
	CaptureAll bool
	Selectors  []TrackSelector
}

type TrackSelector struct {
	Match   TrackMatch
	Exclude bool
}

// Matches reports whether every set field equals the publication's value; an empty match matches nothing
func (m TrackMatch) Matches(trackID, trackName, identity string, kind lksdk.ParticipantKind) bool {
	if m == (TrackMatch{}) {
		return false
	}
	return (m.TrackID == "" || m.TrackID == trackID) &&
		(m.ParticipantIdentity == "" || m.ParticipantIdentity == identity) &&
		(m.ParticipantKind == nil || *m.ParticipantKind == kind) &&
		(m.TrackName == "" || m.TrackName == trackName)
}

// Includes reports whether the selection captures a publication; any matching exclude wins
func (s *TrackSelection) Includes(trackID, trackName, identity string, kind lksdk.ParticipantKind) bool {
	included := s.CaptureAll
	for _, sel := range s.Selectors {
		if !sel.Match.Matches(trackID, trackName, identity, kind) {
			continue
		}
		if sel.Exclude {
			return false
		}
		included = true
	}
	return included
}

// MatchAudioRoute returns nil for an excluded publication, else the first positive route that matches, else BOTH when captureAll
func MatchAudioRoute(routes []AudioRouteConfig, captureAll bool, trackID, trackName, identity string, kind lksdk.ParticipantKind) *AudioRouteConfig {
	var matched *AudioRouteConfig
	for i := range routes {
		route := &routes[i]
		if !route.Match.Matches(trackID, trackName, identity, kind) {
			continue
		}
		if route.Exclude {
			return nil
		}
		if matched == nil {
			matched = route
		}
	}
	if matched == nil && captureAll {
		return &AudioRouteConfig{}
	}
	return matched
}

// MatchesMedia reports whether a media request takes a track published by a participant with identity and kind
func (p *PipelineConfig) MatchesMedia(ti *livekit.TrackInfo, identity string, kind lksdk.ParticipantKind) bool {
	if ti == nil {
		return false
	}
	switch ti.Type {
	case livekit.TrackType_AUDIO:
		return p.MatchMediaAudio(ti, identity, kind) != nil
	case livekit.TrackType_VIDEO:
		return p.MatchesMediaVideo(ti, identity, kind)
	default:
		logger.Warnw("unknown track kind", nil, "trackID", ti.Sid, "type", ti.Type)
		return false
	}
}

// MatchMediaAudio returns the route a media request applies to an audio track; nil when it does not take it
func (p *PipelineConfig) MatchMediaAudio(ti *livekit.TrackInfo, identity string, kind lksdk.ParticipantKind) *AudioRouteConfig {
	if ti == nil {
		return nil
	}
	return MatchAudioRoute(p.AudioRoutes, p.CaptureAudioAll, ti.Sid, ti.Name, identity, kind)
}

// MatchesMediaVideo reports whether a media request takes a video track published by a participant with identity and kind
func (p *PipelineConfig) MatchesMediaVideo(ti *livekit.TrackInfo, identity string, kind lksdk.ParticipantKind) bool {
	if ti == nil || !p.selectsMediaVideo(ti, identity, kind) {
		return false
	}
	if p.TrackPreserving() && types.MimeType(strings.ToLower(trackMimeType(ti))) == types.MimeTypeVP8 {
		logger.Warnw("skipping vp8 track, mcap has no vp8 format", nil, "trackID", ti.Sid)
		return false
	}
	return true
}

// MatchesMediaData reports whether a media request takes a data track published by identity
func (p *PipelineConfig) MatchesMediaData(trackID, trackName, identity string) bool {
	return p.DataSelection != nil && p.DataSelection.Includes(trackID, trackName, identity, lksdk.ParticipantStandard)
}

// SingleTrackID is the ID of the only track a media request selects, or "" when it selects any other set
func (p *PipelineConfig) SingleTrackID() string {
	if p.RequestType != types.RequestTypeMedia || p.DataSelection != nil || p.VideoSelection != nil || p.CaptureAudioAll {
		return ""
	}
	if p.VideoTrackID != "" {
		if len(p.AudioRoutes) > 0 {
			return ""
		}
		return p.VideoTrackID
	}
	if p.Identity != "" || len(p.AudioRoutes) != 1 {
		return ""
	}
	return p.AudioRoutes[0].Match.TrackID
}

// SourceIdentity is the participant a media request selects by identity alone, or "" when it selects anything else
func (p *PipelineConfig) SourceIdentity() string {
	if p.RequestType != types.RequestTypeMedia || p.DataSelection != nil || p.VideoSelection != nil || p.VideoTrackID != "" || p.CaptureAudioAll {
		return ""
	}
	identity := p.Identity
	for _, route := range p.AudioRoutes {
		routeIdentity := route.Match.ParticipantIdentity
		if route.Exclude || routeIdentity == "" || route.Match != (TrackMatch{ParticipantIdentity: routeIdentity}) {
			return ""
		}
		if identity == "" {
			identity = routeIdentity
		} else if identity != routeIdentity {
			return ""
		}
	}
	return identity
}

func (p *PipelineConfig) selectsMediaVideo(ti *livekit.TrackInfo, identity string, kind lksdk.ParticipantKind) bool {
	if p.VideoSelection != nil {
		return p.VideoSelection.Includes(ti.Sid, ti.Name, identity, kind)
	}
	if p.VideoTrackID != "" {
		return ti.Sid == p.VideoTrackID
	}
	// passthrough sets Identity for {publisher_identity}, which must not widen the match
	if p.Passthrough {
		return false
	}
	if p.Identity != "" {
		if identity != p.Identity {
			return false
		}
		if p.ScreenShare {
			return ti.Source == livekit.TrackSource_SCREEN_SHARE
		}
		return ti.Source == livekit.TrackSource_CAMERA
	}
	return false
}

// trackMimeType is the track's mime type, else its first codec's, which is all a track has before it is published
func trackMimeType(ti *livekit.TrackInfo) string {
	if ti.MimeType != "" {
		return ti.MimeType
	}
	for _, c := range ti.Codecs {
		if c.MimeType != "" {
			return c.MimeType
		}
	}
	return ""
}
