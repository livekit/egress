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

package source

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/frostbyte73/core"
	"github.com/linkdata/deadlock"
	"github.com/pion/webrtc/v4"
	"go.uber.org/atomic"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/server-sdk-go/v2/pkg/synchronizer"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/pipeline/source/sdk"
	"github.com/livekit/egress/pkg/types"
)

const (
	subscriptionTimeout = time.Second * 30
	writerFinishTimeout = time.Second * 5
)

type SDKSource struct {
	*config.PipelineConfig
	callbacks *gstreamer.Callbacks

	room atomic.Pointer[lksdk.Room]
	sync synchronizer.Sync

	mu                   deadlock.Mutex
	initialized          core.Fuse
	filenameReplacements map[string]string

	workersMu deadlock.RWMutex
	workers   map[string]*trackWorker

	writersMu       deadlock.Mutex
	writers         map[*sdk.AppWriter]struct{} // writers that have not finished
	writersFinished bool                        // set by FinishWriters: no writer is created after it

	// subLock prevents a race where a subscription starts during init completion.
	// Without it, the subscription could see "not yet initialized", then init completes,
	// leaving the track orphaned (missed by both pipeline build and dynamic add).
	subLock deadlock.RWMutex

	closing           atomic.Bool
	active            atomic.Int32
	closed            core.Fuse
	duplicateIdentity atomic.Bool
	connectionFailed  atomic.Bool

	startRecording core.Fuse
	endRecording   core.Fuse

	timeProvider   atomic.Pointer[gstreamer.TimeProvider]
	initResultChan atomic.Pointer[chan subscriptionResult]

	events         *roomEventEmitter
	reconnecting   atomic.Bool
	sourceIdentity string
	singleTrackID  string

	dataMu              deadlock.Mutex
	publishedDataTracks map[string]error // non-nil when a required track_id can never be recorded
	dataCtx             context.Context
	dataCancel          context.CancelFunc
	dataWG              sync.WaitGroup
	dataStartedAt       atomic.Int64
}

type subscriptionResult struct {
	trackID string
	err     error
}

func NewSDKSource(ctx context.Context, p *config.PipelineConfig, callbacks *gstreamer.Callbacks) (*SDKSource, error) {
	_, span := tracer.Start(ctx, "SDKInput.New")
	defer span.End()

	s := &SDKSource{
		PipelineConfig:       p,
		callbacks:            callbacks,
		filenameReplacements: make(map[string]string),
		workers:              make(map[string]*trackWorker),
	}
	s.initDataTracks()
	if p.RequestType == types.RequestTypeMedia && p.TrackPreserving() {
		s.events = newRoomEventEmitter(callbacks.OnRoomEvent)
	}
	logger.Debugw("latency config", "latency", p.Latency)

	opts := []synchronizer.SynchronizerOption{
		synchronizer.WithMaxTsDiff(p.Latency.RTPMaxAllowedTsDiff),
		synchronizer.WithMaxDriftAdjustment(p.Latency.RTPMaxDriftAdjustment),
		synchronizer.WithDriftAdjustmentWindowPercent(p.Latency.RTPDriftAdjustmentWindowPercent),
		synchronizer.WithOldPacketThreshold(p.Latency.OldPacketThreshold),
		synchronizer.WithOnStarted(func() {
			s.startRecording.Break()
		}),
	}

	if shouldEnableStartGate(p) {
		opts = append(opts, synchronizer.WithStartGate())
	}

	// time provider is not available yet, will be set later
	// add some leeway to the mixer latency
	opts = append(opts, synchronizer.WithMediaRunningTime(nil, p.Latency.AudioMixerLatency+200*time.Millisecond))

	if s.shouldEnableOneShotSenderReportSync() {
		opts = append(opts, synchronizer.WithSenderReportSyncMode(synchronizer.SenderReportSyncModeOneShot))
		opts = append(opts, synchronizer.WithOneShotDriftCorrectionThreshold(
			time.Duration(float64(p.Latency.AudioMixerLatency)*0.8),
		))
	} else if s.shouldDisableAudioPTSAdjustment() {
		opts = append(opts, synchronizer.WithSenderReportSyncMode(synchronizer.SenderReportSyncModeWithoutRebase))
		opts = append(opts, synchronizer.WithAudioPTSAdjustmentDisabled())
	} else {
		opts = append(opts, synchronizer.WithSenderReportSyncMode(synchronizer.SenderReportSyncModeRebase))
	}

	if p.AudioTempoController.Enabled {
		logger.Debugw("audio tempo controller enabled", "adjustmentRate", p.AudioTempoController.AdjustmentRate)
	}

	if p.EnableSyncEngine {
		syncEngineOpts := []synchronizer.SyncEngineOption{
			synchronizer.WithSyncEngineLogger(logger.GetLogger()),
			synchronizer.WithSyncEngineOnStarted(func() {
				s.startRecording.Break()
			}),
			synchronizer.WithSyncEngineMediaRunningTime(nil, p.Latency.AudioMixerLatency+200*time.Millisecond),
		}
		if shouldEnableStartGate(p) {
			syncEngineOpts = append(syncEngineOpts, synchronizer.WithSyncEngineStartGate())
		}
		if p.Latency.OldPacketThreshold > 0 {
			syncEngineOpts = append(syncEngineOpts, synchronizer.WithSyncEngineOldPacketThreshold(p.Latency.OldPacketThreshold))
		}
		if p.AudioTempoController.Enabled {
			syncEngineOpts = append(syncEngineOpts, synchronizer.WithSyncEngineAudioDriftCompensated())
		}
		s.sync = synchronizer.NewSyncEngine(syncEngineOpts...)
	} else {
		s.sync = synchronizer.NewSynchronizerWithOptions(opts...).AsSyncInterface()
	}

	if err := s.joinRoom(); err != nil {
		s.disconnectRoom()
		return nil, err
	}

	if room := s.TestOverrides.DisconnectInjectionRoom; room != "" && strings.Contains(s.Info.RoomName, room) {
		go s.injectDisconnectForTest()
	}

	return s, nil
}

func (s *SDKSource) StartRecording() <-chan struct{} {
	return s.startRecording.Watch()
}

func (s *SDKSource) EndRecording() <-chan struct{} {
	return s.endRecording.Watch()
}

func (s *SDKSource) Playing(trackID string) {
	s.workersMu.RLock()
	w := s.workers[trackID]
	s.workersMu.RUnlock()

	if w == nil {
		return
	}

	gen := w.generation.Load()
	s.submitOp(trackID, Operation{Type: OpPlaying, Generation: gen})
}

func (s *SDKSource) GetStartedAt() int64 {
	if startedAt := s.sync.GetStartedAt(); startedAt != 0 {
		return startedAt
	}
	return s.dataStartedAt.Load()
}

func (s *SDKSource) GetEndedAt() int64 {
	return s.sync.GetEndedAt()
}

func (s *SDKSource) CloseWriters() {
	s.closed.Once(func() {
		s.closing.Store(true)
		s.sync.End()
		s.closeDataTracks()

		s.workersMu.RLock()
		workers := make([]*trackWorker, 0, len(s.workers))
		for _, w := range s.workers {
			workers = append(workers, w)
		}
		s.workersMu.RUnlock()

		for _, w := range workers {
			select {
			case w.opChan <- Operation{Type: OpClose}:
			case <-w.done.Watch():
				// already exited
			}
		}
	})
}

func (s *SDKSource) StreamStopped(elementName string) {
	trackID := strings.TrimPrefix(elementName, "app_")

	// Only send finished if we have a worker for this track
	s.workersMu.RLock()
	_, exists := s.workers[trackID]
	s.workersMu.RUnlock()

	if !exists {
		return // No worker for this track, nothing to clean up
	}

	s.submitOp(trackID, Operation{Type: OpFinished})
}

func (s *SDKSource) Close() {
	s.closeDataTracks()
	s.disconnectRoom()
}

func (s *SDKSource) SetTimeProvider(tp gstreamer.TimeProvider) {
	s.timeProvider.Store(&tp)

	if tp != nil {
		s.sync.SetMediaRunningTime(tp.RunningTime)
	} else {
		s.sync.SetMediaRunningTime(nil)
	}

	s.workersMu.RLock()
	for _, w := range s.workers {
		select {
		case w.opChan <- Operation{Type: OpSetTimeProvider, TimeProvider: tp}:
		default:
			logger.Warnw("failed to send SetTimeProvider, channel full", nil, "trackID", w.trackID)
		}
	}
	s.workersMu.RUnlock()
}

// ----- Subscriptions -----

func (s *SDKSource) joinRoom() error {
	cb := &lksdk.RoomCallback{
		ParticipantCallback: lksdk.ParticipantCallback{
			OnTrackSubscribed:   s.onTrackSubscribed,
			OnTrackMuted:        s.onTrackMuted,
			OnTrackUnmuted:      s.onTrackUnmuted,
			OnTrackUnsubscribed: s.onTrackUnsubscribed,
		},
		OnDisconnectedWithReason: s.onDisconnectedWithReason,
	}

	if s.Compositing {
		cb.OnActiveSpeakersChanged = s.onActiveSpeakersChanged
	}

	switch s.RequestType {
	case types.RequestTypeRoomComposite, types.RequestTypeTemplate:
		cb.OnTrackPublished = s.onTrackPublished
	case types.RequestTypeMedia:
		cb.OnTrackPublished = s.onTrackPublished
		if s.DataSelection != nil {
			cb.OnDataTrackPublished = s.onDataTrackPublished
		}
		s.sourceIdentity = s.SourceIdentity()
		s.singleTrackID = s.SingleTrackID()
		if s.events != nil || s.singleTrackID != "" {
			cb.OnTrackUnpublished = s.onTrackUnpublished
		}
		if s.events != nil || s.sourceIdentity != "" || s.singleTrackID != "" {
			cb.OnParticipantDisconnected = s.onMediaParticipantDisconnected
			cb.OnReconnecting = s.onReconnecting
			cb.OnReconnected = s.onReconnected
		}
		if s.events != nil {
			cb.OnParticipantConnected = s.onParticipantConnected
		}
	case types.RequestTypeParticipant:
		cb.OnTrackPublished = s.onTrackPublished
		cb.OnParticipantDisconnected = s.onParticipantDisconnected
	}

	logger.Debugw("connecting to room")
	room, err := lksdk.ConnectToRoomWithToken(s.WsUrl, s.Token, cb, lksdk.WithAutoSubscribe(false))
	if err != nil {
		return err
	}
	s.room.Store(room)
	if s.events != nil {
		s.snapshotRoomEvents(room)
	}

	var fileIdentifier string
	var w, h uint32
	switch s.RequestType {
	case types.RequestTypeRoomComposite:
		fileIdentifier = room.Name()
		// room_name and room_id are already handled as replacements
		err = s.awaitRoomTracks()

	case types.RequestTypeTemplate:
		if s.Info.RoomName != "" {
			fileIdentifier = s.Info.RoomName
		} else {
			fileIdentifier = room.Name()
			s.filenameReplacements["{room_name}"] = room.Name()
		}

		err = s.awaitRoomTracks()

	case types.RequestTypeParticipant:
		fileIdentifier = s.Identity
		s.filenameReplacements["{publisher_identity}"] = s.Identity
		w, h, err = s.awaitParticipantTracks(s.Identity)

	case types.RequestTypeTrackComposite:
		fileIdentifier = s.Info.RoomName
		tracks := make(map[string]struct{})
		if s.AudioEnabled {
			tracks[s.AudioTrackID] = struct{}{}
		}
		if s.VideoEnabled {
			tracks[s.VideoTrackID] = struct{}{}
		}
		w, h, err = s.awaitTracks(tracks)

	case types.RequestTypeTrack:
		fileIdentifier = s.TrackID
		w, h, err = s.awaitTracks(map[string]struct{}{s.TrackID: {}})

	case types.RequestTypeMedia:
		if s.Info.RoomName == "" {
			s.mu.Lock()
			s.filenameReplacements["{room_name}"] = room.Name()
			s.mu.Unlock()
		}
		if s.sourceIdentity != "" {
			s.mu.Lock()
			s.filenameReplacements["{publisher_identity}"] = s.sourceIdentity
			s.mu.Unlock()
		}
		roomName := s.Info.RoomName
		if roomName == "" {
			roomName = room.Name()
		}
		s.mu.Lock()
		fileIdentifier = s.MediaFileIdentifier(roomName)
		s.mu.Unlock()
		w, h, err = s.awaitMediaTracks()
	}
	if err != nil {
		return err
	}

	s.mu.Lock()
	replacements := make(map[string]string, len(s.filenameReplacements))
	for k, v := range s.filenameReplacements {
		replacements[k] = v
	}
	s.mu.Unlock()

	if err = s.UpdateInfoFromSDK(fileIdentifier, replacements, w, h); err != nil {
		logger.Errorw("could not update file params", err)
		return err
	}

	return nil
}

// snapshotRoomEvents joins participants already in the room, which get no OnParticipantConnected
func (s *SDKSource) snapshotRoomEvents(room *lksdk.Room) {
	for _, rp := range room.GetRemoteParticipants() {
		s.events.participantJoined(participantOf(rp))
	}
}

func (s *SDKSource) startAwaitingTracks(expectedCount int) <-chan subscriptionResult {
	ch := make(chan subscriptionResult, expectedCount)
	s.initResultChan.Store(&ch)
	return ch
}

// StopAwaitingTracks - called after init complete or timeout
func (s *SDKSource) stopAwaitingTracks() {
	s.initResultChan.Store(nil) // just nil out, don't close
}

func (s *SDKSource) completeInit() {
	s.subLock.Lock()
	defer s.subLock.Unlock()
	s.initialized.Break()
}

// getInitResultChan returns the current init result channel (nil after init complete)
func (s *SDKSource) getInitResultChan() chan<- subscriptionResult {
	if ptr := s.initResultChan.Load(); ptr != nil {
		return *ptr
	}
	return nil
}

// sendInitResult sends result to the init channel if non-nil (non-blocking to avoid deadlock)
func (s *SDKSource) sendInitResult(ch chan<- subscriptionResult, trackID string, err error) {
	if ch == nil {
		return
	}
	select {
	case ch <- subscriptionResult{trackID: trackID, err: err}:
	default:
		logger.Warnw("failed to send init result, channel full", nil, "trackID", trackID)
	}
}

func (s *SDKSource) awaitRoomTracks() error {
	// await expected subscriptions
	expected := 0
	// init-time, single-goroutine: room is non-nil here (cleared only by Close, which runs after Start returns)
	for _, rp := range s.room.Load().GetRemoteParticipants() {
		pubs := rp.TrackPublications()
		for _, pub := range pubs {
			if s.shouldSubscribe(pub) {
				expected++
			}
		}
	}
	if err := s.awaitExpected(expected); err != nil {
		return err
	}

	s.completeInit()
	return nil
}

func (s *SDKSource) awaitMediaTracks() (uint32, uint32, error) {
	// Phase 1: Collect prerequisites from config
	requiredParticipants := make(map[string]struct{})
	requiredTracks := make(map[string]struct{})

	s.mu.Lock()
	identity := s.Identity
	s.mu.Unlock()

	if identity != "" {
		requiredParticipants[identity] = struct{}{}
	}
	// a reconnect reads the source's absence as departure, so it must have joined before init
	if s.sourceIdentity != "" {
		requiredParticipants[s.sourceIdentity] = struct{}{}
	}
	if s.VideoTrackID != "" {
		requiredTracks[s.VideoTrackID] = struct{}{}
	}
	// identity and kind routes also match late joiners in onTrackPublished, so only track routes gate the start
	for _, route := range s.AudioRoutes {
		if route.Match.TrackID != "" && !route.Exclude && !s.CaptureAudioAll {
			requiredTracks[route.Match.TrackID] = struct{}{}
		}
	}
	if s.VideoSelection != nil && !s.VideoSelection.CaptureAll {
		for _, sel := range s.VideoSelection.Selectors {
			if sel.Match.TrackID != "" && !sel.Exclude {
				requiredTracks[sel.Match.TrackID] = struct{}{}
			}
		}
	}
	requiredDataTracks := make(map[string]struct{})
	if s.DataSelection != nil && !s.DataSelection.CaptureAll {
		for _, sel := range s.DataSelection.Selectors {
			if sel.Match.TrackID != "" && !sel.Exclude {
				requiredDataTracks[sel.Match.TrackID] = struct{}{}
			}
		}
	}

	// Phase 2: Wait for prerequisites with shared deadline
	deadline := time.Now().Add(subscriptionTimeout)

	for identity := range requiredParticipants {
		if _, err := s.getParticipant(identity, deadline); err != nil {
			return 0, 0, err
		}
	}
	for trackID := range requiredTracks {
		if err := s.awaitTrackPublication(trackID, deadline); err != nil {
			return 0, 0, err
		}
	}
	for trackID := range requiredDataTracks {
		if err := s.awaitDataTrackPublication(trackID, deadline); err != nil {
			return 0, 0, err
		}
	}

	// Phase 3: Count all matching subscriptions and soft-wait
	expected := 0
	for _, rp := range s.room.Load().GetRemoteParticipants() {
		for _, pub := range rp.TrackPublications() {
			if s.shouldSubscribeMedia(pub, rp) {
				expected++
			}
		}
	}
	if err := s.awaitExpected(expected); err != nil {
		return 0, 0, err
	}

	// Phase 4: Get video dimensions from subscribed tracks
	var w, h uint32
	for _, rp := range s.room.Load().GetRemoteParticipants() {
		for _, pub := range rp.TrackPublications() {
			if pub.IsSubscribed() && pub.Kind() == lksdk.TrackKindVideo {
				if info := pub.TrackInfo(); info != nil {
					w = info.Width
					h = info.Height
				}
			}
		}
	}

	s.completeInit()
	return w, h, nil
}

func (s *SDKSource) awaitParticipantTracks(identity string) (uint32, uint32, error) {
	rp, err := s.getParticipant(identity, time.Now().Add(subscriptionTimeout))
	if err != nil {
		return 0, 0, err
	}

	// await expected subscriptions
	pubs := rp.TrackPublications()
	expected := 0
	for _, pub := range pubs {
		if s.shouldSubscribe(pub) {
			expected++
		}
	}
	if err = s.awaitExpected(expected); err != nil {
		return 0, 0, err
	}

	// get dimensions after subscribing so that track info exists
	var w, h uint32
	for _, t := range pubs {
		if t.TrackInfo().Type == livekit.TrackType_VIDEO && t.IsSubscribed() {
			w = t.TrackInfo().Width
			h = t.TrackInfo().Height
		}
	}

	s.completeInit()
	return w, h, nil
}

func (s *SDKSource) awaitExpected(expected int) error {
	if expected == 0 {
		return nil
	}

	resultChan := s.startAwaitingTracks(expected)
	defer s.stopAwaitingTracks()

	subscribed := 0
	deadline := time.After(time.Second * 3)

	for subscribed < expected {
		select {
		case sub := <-resultChan:
			if sub.err != nil {
				return sub.err
			}
			subscribed++
		case <-deadline:
			return nil
		}
	}
	return nil
}

func (s *SDKSource) getParticipant(identity string, deadline time.Time) (*lksdk.RemoteParticipant, error) {
	for time.Now().Before(deadline) {
		for _, p := range s.room.Load().GetRemoteParticipants() {
			if p.Identity() == identity {
				return p, nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, errors.ErrParticipantNotFound(identity)
}

func (s *SDKSource) awaitTrackPublication(trackID string, deadline time.Time) error {
	for time.Now().Before(deadline) {
		if isPublished(s.room.Load(), trackID) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.ErrTrackNotFound(trackID)
}

func (s *SDKSource) awaitTracks(expecting map[string]struct{}) (uint32, uint32, error) {
	trackCount := len(expecting)
	if trackCount == 0 {
		s.completeInit()
		return 0, 0, nil
	}

	waiting := make(map[string]struct{})
	for trackID := range expecting {
		waiting[trackID] = struct{}{}
	}

	// Set up init coordination - processIdleOp will send results here
	resultChan := s.startAwaitingTracks(trackCount)
	defer s.stopAwaitingTracks()

	deadline := time.After(subscriptionTimeout)
	tracks, err := s.subscribeToTracks(expecting, deadline)
	if err != nil {
		return 0, 0, err
	}

	for i := 0; i < trackCount; i++ {
		select {
		case result := <-resultChan:
			if result.err != nil {
				return 0, 0, result.err
			}
			delete(waiting, result.trackID)
		case <-deadline:
			for trackID := range waiting {
				return 0, 0, errors.ErrTrackNotFound(trackID)
			}
		}
	}

	var w, h uint32
	for _, t := range tracks {
		if t.TrackInfo().Type == livekit.TrackType_VIDEO {
			w = t.TrackInfo().Width
			h = t.TrackInfo().Height
		}
	}

	s.completeInit()
	return w, h, nil
}

func (s *SDKSource) subscribeToTracks(expecting map[string]struct{}, deadline <-chan time.Time) ([]lksdk.TrackPublication, error) {
	var tracks []lksdk.TrackPublication

	for {
		select {
		case <-deadline:
			for trackID := range expecting {
				return nil, errors.ErrTrackNotFound(trackID)
			}
		default:
			for _, p := range s.room.Load().GetRemoteParticipants() {
				for _, track := range p.TrackPublications() {
					trackID := track.SID()
					if _, ok := expecting[trackID]; ok {
						if trackID == s.AudioTrackID && track.Kind() == lksdk.TrackKindVideo {
							return nil, errors.ErrInvalidInput("audio_track_id")
						} else if trackID == s.VideoTrackID && track.Kind() == lksdk.TrackKindAudio {
							return nil, errors.ErrInvalidInput("video_track_id")
						}

						if err := s.subscribe(track); err != nil {
							return nil, err
						}

						tracks = append(tracks, track)

						delete(expecting, track.SID())
						if len(expecting) == 0 {
							return tracks, nil
						}
					}
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func (s *SDKSource) subscribe(track lksdk.TrackPublication) error {
	if pub, ok := track.(*lksdk.RemoteTrackPublication); ok {
		if pub.IsSubscribed() {
			return nil
		}

		logger.Infow("subscribing to track", "trackID", track.SID())

		pub.OnRTCP(s.sync.OnRTCP)

		return pub.SetSubscribed(true)
	}

	return errors.ErrSubscriptionFailed
}

// ----- Callbacks -----

func (s *SDKSource) onTrackSubscribed(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
	// After init, only participant and room composite requests accept new tracks
	if s.shouldSkipTrackSubscriptions() {
		return
	}

	trackID := pub.SID()

	// Capture result channel at submission time (nil after init complete)
	resultChan := s.getInitResultChan()

	s.submitOp(trackID, Operation{
		Type:              OpSubscribe,
		Track:             track,
		Pub:               pub,
		RemoteParticipant: rp,
		ResultChan:        resultChan,
	})
}

func (s *SDKSource) onTrackPublished(pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
	if s.RequestType != types.RequestTypeParticipant &&
		s.RequestType != types.RequestTypeRoomComposite &&
		s.RequestType != types.RequestTypeTemplate &&
		s.RequestType != types.RequestTypeMedia {
		return
	}

	if s.RequestType == types.RequestTypeParticipant && rp.Identity() != s.Identity {
		return
	}

	var shouldSub bool
	if s.RequestType == types.RequestTypeMedia {
		shouldSub = s.shouldSubscribeMedia(pub, rp)
	} else {
		shouldSub = s.shouldSubscribe(pub)
	}

	if shouldSub {
		if s.events != nil {
			s.events.trackPublished(participantOf(rp), pub.TrackInfo(), pub.IsMuted())
		}
		if err := s.subscribe(pub); err != nil {
			logger.Errorw("failed to subscribe to track", err, "trackID", pub.SID())
		}
	} else {
		logger.Infow("ignoring track", "reason", fmt.Sprintf("source %s", pub.Source()))
	}
}

func (s *SDKSource) shouldSubscribe(pub lksdk.TrackPublication) bool {
	switch s.RequestType {
	case types.RequestTypeParticipant:
		switch pub.Source() {
		case livekit.TrackSource_CAMERA, livekit.TrackSource_MICROPHONE:
			return !s.ScreenShare
		default:
			return s.ScreenShare
		}
	case types.RequestTypeRoomComposite, types.RequestTypeTemplate:
		switch pub.Kind() {
		case lksdk.TrackKindAudio:
			return s.AudioEnabled
		case lksdk.TrackKindVideo:
			return s.VideoEnabled
		}
	}

	return false
}

func (s *SDKSource) shouldSubscribeMedia(pub lksdk.TrackPublication, rp *lksdk.RemoteParticipant) bool {
	return s.MatchesMedia(pub.TrackInfo(), rp.Identity(), rp.Kind())
}

func (s *SDKSource) onTrackMuted(pub lksdk.TrackPublication, _ lksdk.Participant) {
	s.workersMu.RLock()
	_, exists := s.workers[pub.SID()]
	s.workersMu.RUnlock()
	if exists {
		logger.Debugw("track muted", "trackID", pub.SID())
	}
	if s.events != nil {
		s.events.trackMuted(pub.SID(), true)
	}
}

func (s *SDKSource) onTrackUnmuted(pub lksdk.TrackPublication, _ lksdk.Participant) {
	s.workersMu.RLock()
	_, exists := s.workers[pub.SID()]
	s.workersMu.RUnlock()
	if exists {
		logger.Debugw("track unmuted", "trackID", pub.SID())
	}
	if s.events != nil {
		s.events.trackMuted(pub.SID(), false)
	}
}

func (s *SDKSource) onTrackUnsubscribed(_ *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, _ *lksdk.RemoteParticipant) {
	trackID := pub.SID()

	// Only send unsubscribe if we have a worker (i.e., we subscribed to this track)
	s.workersMu.RLock()
	_, exists := s.workers[trackID]
	s.workersMu.RUnlock()

	if !exists {
		return // Never subscribed to this track, nothing to do
	}

	logger.Debugw("track unsubscribed", "trackID", trackID)
	s.submitOp(trackID, Operation{Type: OpUnsubscribe, Restarting: s.reconnecting.Load()})
}

func (s *SDKSource) onTrackUnpublished(pub *lksdk.RemoteTrackPublication, _ *lksdk.RemoteParticipant) {
	if s.events != nil {
		s.events.trackUnpublished(pub.SID())
	}
	if pub.SID() != s.singleTrackID {
		return
	}
	s.workersMu.RLock()
	_, hasWorker := s.workers[pub.SID()]
	s.workersMu.RUnlock()
	if hasWorker {
		// queued behind any unsubscribe, so the writer drains before the egress ends
		s.submitOp(pub.SID(), Operation{Type: OpUnpublished})
		return
	}
	logger.Debugw("track unpublished", "trackID", pub.SID())
	s.finished()
}

func (s *SDKSource) onParticipantDisconnected(rp *lksdk.RemoteParticipant) {
	if rp.Identity() == s.Identity {
		logger.Debugw("participant disconnected")
		s.finished()
	}
}

func (s *SDKSource) onParticipantConnected(rp *lksdk.RemoteParticipant) {
	room := s.room.Load()
	if room == nil {
		return
	}
	// the connect goroutine can run after the same identity has rejoined with a new SID
	if current := room.GetParticipantByIdentity(rp.Identity()); current == nil || current.SID() != rp.SID() {
		return
	}
	s.events.participantJoined(participantOf(rp))
}

func (s *SDKSource) onMediaParticipantDisconnected(rp *lksdk.RemoteParticipant) {
	// a restart disconnects every participant before restoring them, so reconcile once it completes instead
	if s.reconnecting.Load() {
		return
	}
	if s.events != nil {
		s.syncRoomEvents(rp.Identity(), rp.DisconnectReason())
	}
	room := s.room.Load()
	if room == nil {
		return
	}
	// this runs on its own goroutine, so the participant may already have rejoined or been restored by a restart
	if rp.Identity() == s.sourceIdentity && room.GetParticipantByIdentity(s.sourceIdentity) == nil {
		logger.Debugw("participant disconnected")
		s.finished()
	}
	// a target that never sent media has no writer to end the egress, and a disconnect fires no unpublish
	if s.singleTrackID != "" && s.initialized.IsBroken() && !isPublished(room, s.singleTrackID) {
		logger.Debugw("track publisher disconnected", "trackID", s.singleTrackID)
		s.finished()
	}
}

func (s *SDKSource) onReconnecting() {
	s.reconnecting.Store(true)
}

func (s *SDKSource) onReconnected() {
	s.reconnecting.Store(false)
	if s.events != nil {
		for _, identity := range s.events.identities() {
			s.syncRoomEvents(identity, livekit.DisconnectReason_UNKNOWN_REASON)
		}
	}
	room := s.room.Load()
	if room == nil || !s.initialized.IsBroken() {
		return
	}
	if s.sourceIdentity != "" && room.GetParticipantByIdentity(s.sourceIdentity) == nil {
		s.finished()
	}
	if s.singleTrackID != "" && !isPublished(room, s.singleTrackID) {
		s.finished()
	}
}

// syncRoomEvents compares the room's session for an identity, rather than the callback's, since SIDs can change in place
func (s *SDKSource) syncRoomEvents(identity string, reason livekit.DisconnectReason) {
	publishCount := s.events.publishCount()
	var current *roomParticipant
	var liveTracks map[string]struct{}
	if room := s.room.Load(); room != nil {
		if rp := room.GetParticipantByIdentity(identity); rp != nil {
			p := participantOf(rp)
			current = &p
			liveTracks = make(map[string]struct{})
			for _, pub := range rp.TrackPublications() {
				liveTracks[pub.SID()] = struct{}{}
			}
		}
	}
	s.events.sync(identity, current, liveTracks, publishCount, reason)
}

func (s *SDKSource) onDisconnectedWithReason(reason lksdk.DisconnectionReason) {
	if reason == lksdk.DuplicateIdentity {
		s.duplicateIdentity.Store(true)
	}

	protoReason := livekit.DisconnectReason_UNKNOWN_REASON
	if room := s.room.Load(); room != nil {
		protoReason = room.DisconnectReason()
	}

	if shouldWarnOnRoomDisconnect(reason, protoReason) {
		logger.Warnw("disconnected from room", nil, "reason", reason, "protoReason", protoReason)
	}

	if reason == lksdk.Failed {
		s.connectionFailed.Store(true)
	}

	s.finished()
}

func (s *SDKSource) IsDuplicateIdentity() bool {
	return s.duplicateIdentity.Load()
}

// GetEndError returns a non-nil error when recording ended because the room
// connection failed after the SDK exhausted its reconnect attempts. The partial
// output should still be finalized and uploaded; the egress is marked failed.
func (s *SDKSource) GetEndError() error {
	if !s.connectionFailed.Load() {
		return nil
	}
	return errors.ErrRoomConnectionFailed
}

func (s *SDKSource) finished() {
	s.endRecording.Break()
}

func (s *SDKSource) shouldSkipTrackSubscriptions() bool {
	return s.initialized.IsBroken() &&
		s.RequestType != types.RequestTypeParticipant &&
		s.RequestType != types.RequestTypeRoomComposite &&
		s.RequestType != types.RequestTypeTemplate &&
		s.RequestType != types.RequestTypeMedia
}

func (s *SDKSource) disconnectRoom() {
	if room := s.room.Swap(nil); room != nil {
		room.Disconnect()
	}
}

func shouldEnableStartGate(p *config.PipelineConfig) bool {
	if p.Passthrough {
		return false
	}

	switch p.RequestType {
	case types.RequestTypeRoomComposite,
		types.RequestTypeTemplate,
		types.RequestTypeTrackComposite,
		types.RequestTypeParticipant,
		types.RequestTypeMedia:
		return true
	default:
		return false
	}
}

func (s *SDKSource) shouldUseOneShotSenderReportSync() bool {
	// one-shot correction is only useful when the audio mixer can drop late audio
	return !s.Compositing &&
		(s.RequestType == types.RequestTypeRoomComposite || s.RequestType == types.RequestTypeTemplate)
}

func (s *SDKSource) shouldEnableOneShotSenderReportSync() bool {
	return s.EnableOneShotSenderReportSync && s.shouldUseOneShotSenderReportSync()
}

func (s *SDKSource) shouldDisableAudioPTSAdjustment() bool {
	return (s.RequestType == types.RequestTypeRoomComposite && !s.Compositing) || // SDK room composites are audio only unless compositing - no need to adjust audio timestamps
		(s.RequestType == types.RequestTypeTemplate && !s.Compositing) || // SDK templates are audio only - same as room composite
		s.Passthrough || // no A/V sync needed for single track requests
		s.AudioTempoController.Enabled
}

func (s *SDKSource) onActiveSpeakersChanged(speakers []lksdk.Participant) {
	s.callbacks.OnActiveSpeakersChanged(speakers)
}

// UpdateTrackDimensions sets the preferred video dimensions for a track's publication.
// Called when layout changes to request appropriate simulcast layers.
func (s *SDKSource) UpdateTrackDimensions(trackID string, width, height int) {
	room := s.room.Load()
	if room == nil {
		return
	}
	for _, rp := range room.GetRemoteParticipants() {
		for _, pub := range rp.TrackPublications() {
			if pub.SID() == trackID {
				if remotePub, ok := pub.(*lksdk.RemoteTrackPublication); ok {
					remotePub.SetVideoDimensions(uint32(width), uint32(height))
				}
				return
			}
		}
	}
}

func shouldWarnOnRoomDisconnect(reason lksdk.DisconnectionReason, protoReason livekit.DisconnectReason) bool {
	return reason != lksdk.RoomClosed &&
		reason != lksdk.LeaveRequested &&
		protoReason != livekit.DisconnectReason_ROOM_DELETED
}

func isPublished(room *lksdk.Room, trackID string) bool {
	for _, rp := range room.GetRemoteParticipants() {
		for _, pub := range rp.TrackPublications() {
			if pub.SID() == trackID {
				return true
			}
		}
	}
	return false
}
