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

package sink

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/frostbyte73/core"
	"github.com/linkdata/deadlock"
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/pipeline/builder"
	"github.com/livekit/egress/pkg/pipeline/sink/m3u8"
	"github.com/livekit/egress/pkg/pipeline/sink/uploader"
	"github.com/livekit/egress/pkg/pipeline/watchdog"
	"github.com/livekit/egress/pkg/stats"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

const (
	defaultLivePlaylistWindow = 5

	// an fmp4 initialization segment is a ftyp and a moov box, a few kB at most
	maxInitSegmentSize = 1 << 20

	// chunk size used to shift a segment over the initialization boxes it starts with
	segmentShiftSize = 1 << 20

	// uploadsBehindAfter is how many segment durations may pass, while segments keep closing, without an upload
	// landing on primary storage before the destination is delivery-stalled
	uploadsBehindAfter = 3

	// minUploadBudget is the least time without a primary upload before the destination is delivery-stalled
	minUploadBudget = 10 * time.Second

	// firstUploadAllowance is how many segment durations the first upload is given on top of the first output timeout
	firstUploadAllowance = 2
)

type SegmentSink struct {
	*base
	*uploader.Uploader
	*config.SegmentConfig

	conf             *config.PipelineConfig
	manifestPlaylist *config.Playlist
	callbacks        *gstreamer.Callbacks

	segmentCount int
	playlist     m3u8.PlaylistWriter
	livePlaylist m3u8.PlaylistWriter

	segmentLock  deadlock.Mutex
	playlistLock deadlock.Mutex

	initialized           bool
	initSegmentWritten    bool
	initSegmentBackedUp   atomic.Bool
	startTime             time.Time
	lastUpload            time.Time
	outputType            types.OutputType
	startRunningTime      uint64
	openSegmentsStartTime map[string]uint64

	closedSegments  chan SegmentUpdate
	playlistUpdates chan SegmentUpdate
	done            core.Fuse

	// read by the delivery check
	firstSegmentClosed     atomic.Time
	lastSegmentClosed      atomic.Time
	lastPrimaryUpload      atomic.Time
	lastLivePlaylistUpload atomic.Time

	watch *watchdog.Destination
}

type SegmentUpdate struct {
	endTime        uint64
	filename       string
	uploadComplete chan struct{}
}

func newSegmentSink(
	p *gstreamer.Pipeline,
	conf *config.PipelineConfig,
	o *config.SegmentConfig,
	callbacks *gstreamer.Callbacks,
	monitor *stats.HandlerMonitor,
	wd *watchdog.Watchdog,
) (*SegmentSink, error) {
	u, err := uploader.New(o.StorageConfig, conf.BackupConfig, monitor, conf.StorageObserver, conf)
	if err != nil {
		return nil, err
	}

	playlistName := path.Join(o.LocalDir, o.PlaylistFilename)
	playlist, err := m3u8.NewEventPlaylistWriter(playlistName, o.SegmentDuration, o.InitSegmentFilename)
	if err != nil {
		return nil, err
	}

	var livePlaylist m3u8.PlaylistWriter
	if o.LivePlaylistFilename != "" {
		playlistName = path.Join(o.LocalDir, o.LivePlaylistFilename)
		livePlaylist, err = m3u8.NewLivePlaylistWriter(playlistName, o.SegmentDuration, defaultLivePlaylistWindow, o.InitSegmentFilename)
		if err != nil {
			return nil, err
		}
	}

	segmentBin, err := builder.BuildSegmentBin(p, conf)
	if err != nil {
		return nil, err
	}
	watch := watchInput(wd, segmentBin, types.EgressTypeSegments, string(o.SegmentOutputType))
	if err = p.AddSinkBin(segmentBin); err != nil {
		return nil, err
	}

	maxPendingUploads := (conf.MaxUploadQueue * 60) / o.SegmentDuration
	segmentSink := &SegmentSink{
		base: &base{
			bin: segmentBin,
		},
		Uploader:              u,
		SegmentConfig:         o,
		conf:                  conf,
		callbacks:             callbacks,
		playlist:              playlist,
		livePlaylist:          livePlaylist,
		outputType:            o.SegmentOutputType,
		openSegmentsStartTime: make(map[string]uint64),
		closedSegments:        make(chan SegmentUpdate, maxPendingUploads),
		playlistUpdates:       make(chan SegmentUpdate, maxPendingUploads),
		watch:                 watch,
	}

	watch.WatchDelivery(segmentSink.deliveryStalled)
	watch.TrackFirstOutput(watchdog.FirstOutput{
		Allowance: firstUploadAllowance * time.Duration(o.SegmentDuration) * time.Second,
	})

	if conf.Manifest != nil {
		segmentSink.manifestPlaylist = conf.Manifest.AddPlaylist()
	}

	// Register gauges that track the number of segments and playlist updates pending upload
	monitor.RegisterPlaylistChannelSizeGauge(segmentSink.conf.NodeID, segmentSink.conf.ClusterID, segmentSink.conf.Info.EgressId,
		func() float64 {
			return float64(len(segmentSink.playlistUpdates))
		})
	monitor.RegisterSegmentsChannelSizeGauge(segmentSink.conf.NodeID, segmentSink.conf.ClusterID, segmentSink.conf.Info.EgressId,
		func() float64 {
			return float64(len(segmentSink.closedSegments))
		})

	return segmentSink, nil
}

func (s *SegmentSink) Start() error {
	go func() {
		defer close(s.playlistUpdates)
		for update := range s.closedSegments {
			s.handleClosedSegment(update)
		}
	}()

	go func() {
		defer s.done.Break()
		for update := range s.playlistUpdates {
			if err := s.handlePlaylistUpdates(update); err != nil {
				s.callbacks.OnError(err)
				return
			}
		}
	}()

	return nil
}

func (s *SegmentSink) handleClosedSegment(update SegmentUpdate) {
	// keep playlist updates in order
	s.playlistUpdates <- update

	segmentLocalPath := path.Join(s.LocalDir, update.filename)
	segmentStoragePath := path.Join(s.StorageDir, update.filename)

	// this runs on a single goroutine, so only the first segment keeps its init boxes
	writeInitSegment := s.InitSegmentFilename != "" && !s.initSegmentWritten
	s.initSegmentWritten = s.initSegmentWritten || writeInitSegment

	// upload in parallel
	go func() {
		defer close(update.uploadComplete)

		// playlist updates wait on uploadComplete, so the init segment is in storage
		// before any playlist referencing it is uploaded
		if s.InitSegmentFilename != "" {
			if err := s.splitInitSegment(segmentLocalPath, writeInitSegment); err != nil {
				s.callbacks.OnError(err)
				return
			}
		}

		location, size, backup, err := s.UploadWithDestination(segmentLocalPath, segmentStoragePath, s.outputType, true)
		if err != nil {
			s.callbacks.OnError(err)
			return
		}
		if !backup {
			s.lastPrimaryUpload.Store(time.Now())
			s.watch.MarkFirstOutput()
		}

		// lock segment info updates
		s.conf.UpdateInfo(func(_ *livekit.EgressInfo) {
			s.SegmentsInfo.SegmentCount++
			s.SegmentsInfo.Size += size
			if s.manifestPlaylist != nil {
				s.manifestPlaylist.AddSegment(segmentStoragePath, location)
			}
		})
	}()
}

// splitInitSegment removes the initialization boxes an fmp4 segment starts with, and on
// the first segment keeps them as the initialization segment the playlist's EXT-X-MAP
// points at. splitmuxsink resets the muxer on every fragment, so every segment repeats
// them; only the first copy is worth keeping.
func (s *SegmentSink) splitInitSegment(segmentPath string, writeInit bool) error {
	var initPath string
	if writeInit {
		initPath = s.initSegmentPath()
	}

	if err := stripInitSegment(segmentPath, initPath); err != nil {
		return err
	}
	if !writeInit {
		return nil
	}

	return s.uploadInitSegment()
}

func (s *SegmentSink) initSegmentPath() string {
	return path.Join(s.LocalDir, s.InitSegmentFilename)
}

// uploadInitSegment uploads the initialization segment and records it in the manifest.
// The local copy is kept: the uploader sends everything to backup storage once primary
// fails, and a playlist that lands there needs the init segment beside it.
func (s *SegmentSink) uploadInitSegment() error {
	storagePath := path.Join(s.StorageDir, s.InitSegmentFilename)

	location, size, backup, err := s.UploadWithDestination(s.initSegmentPath(), storagePath, types.OutputTypeMP4, false)
	if err != nil {
		return err
	}

	s.conf.UpdateInfo(func(_ *livekit.EgressInfo) {
		s.SegmentsInfo.Size += size
		if s.manifestPlaylist != nil {
			s.manifestPlaylist.SetInitSegment(storagePath, location)
		}
	})
	s.initSegmentBackedUp.Store(backup)

	return nil
}

// stripInitSegment removes the initialization boxes at the head of an fmp4 segment,
// writing them to initPath first when it is set.
func stripInitSegment(filename string, initPath string) error {
	f, err := os.OpenFile(filename, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	head := make([]byte, maxInitSegmentSize)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.ErrUnexpectedEOF {
		return err
	}

	initLen, err := initSegmentLen(head[:n], filename)
	if err != nil {
		return err
	}

	if initPath != "" {
		if err = os.WriteFile(initPath, head[:initLen], 0644); err != nil {
			return err
		}
	}

	// shift the media fragment over the initialization boxes
	buf := make([]byte, segmentShiftSize)
	read, written := int64(initLen), int64(0)
	for {
		n, err := f.ReadAt(buf, read)
		if n > 0 {
			if _, err = f.WriteAt(buf[:n], written); err != nil {
				return err
			}
			read += int64(n)
			written += int64(n)
			continue
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}

	return f.Truncate(written)
}

// initSegmentLen returns the length of the initialization boxes at the head of an fmp4
// segment: every top level box up to the first one belonging to a media fragment.
func initSegmentLen(head []byte, filename string) (int, error) {
	for i := 0; i+8 <= len(head); {
		size := int(binary.BigEndian.Uint32(head[i : i+4]))
		switch string(head[i+4 : i+8]) {
		case "styp", "moof", "mdat":
			if i == 0 {
				return 0, fmt.Errorf("%s has no initialization segment", filename)
			}
			return i, nil
		}
		// sizes of 0 (box extends to EOF) and 1 (64 bit size) are not expected here
		if size < 8 || i+size > len(head) {
			return 0, fmt.Errorf("invalid box in %s", filename)
		}
		i += size
	}

	return 0, fmt.Errorf("no media fragment found in %s", filename)
}

func (s *SegmentSink) handlePlaylistUpdates(update SegmentUpdate) error {
	s.segmentLock.Lock()
	t, ok := s.openSegmentsStartTime[update.filename]
	if !ok {
		s.segmentLock.Unlock()
		return fmt.Errorf("no open segment with the name %s", update.filename)
	}
	delete(s.openSegmentsStartTime, update.filename)
	s.segmentLock.Unlock()

	duration := float64(time.Duration(update.endTime-t)) / float64(time.Second)
	segmentStartTime := s.startTime.Add(time.Duration(t - s.startRunningTime))

	// do not update playlist until upload is complete
	<-update.uploadComplete

	s.playlistLock.Lock()
	defer s.playlistLock.Unlock()

	if err := s.playlist.Append(segmentStartTime, duration, update.filename); err != nil {
		return err
	}

	s.segmentCount++
	if s.shouldUploadPlaylist() {
		// ignore playlist upload failures until close
		_ = s.uploadPlaylist()
	}

	if s.livePlaylist != nil {
		if err := s.livePlaylist.Append(segmentStartTime, duration, update.filename); err != nil {
			return err
		}
		// ignore playlist upload failures until close
		_ = s.uploadLivePlaylist()
	}

	return nil
}

// Each segment adds about 100 bytes in the playlist, and long playlists can get very large.
// Uploads every N segments, where N is the number of hours, with a minimum frequency of once per minute
func (s *SegmentSink) shouldUploadPlaylist() bool {
	return s.lastUpload.IsZero() ||
		s.segmentCount%(int(time.Since(s.startTime)/time.Hour)+1) == 0 ||
		time.Since(s.lastUpload) > time.Minute
}

func (s *SegmentSink) uploadPlaylist() error {
	if err := s.ensureInitSegmentInBackup(); err != nil {
		return err
	}

	playlistLocalPath := path.Join(s.LocalDir, s.PlaylistFilename)
	playlistStoragePath := path.Join(s.StorageDir, s.PlaylistFilename)
	playlistLocation, _, err := s.Upload(playlistLocalPath, playlistStoragePath, s.OutputType, false)
	if err != nil {
		return err
	}

	s.lastUpload = time.Now()
	s.conf.UpdateInfo(func(_ *livekit.EgressInfo) { s.SegmentsInfo.PlaylistLocation = playlistLocation })
	if s.manifestPlaylist != nil {
		s.manifestPlaylist.Location = playlistLocation
	}
	return nil
}

// ensureInitSegmentInBackup re-uploads the initialization segment once the uploader has
// fallen back to backup storage, so that a playlist uploaded there resolves its
// EXT-X-MAP. The path is relative to the playlist, so the two have to share a bucket.
// It is a no-op until the fallback happens, and once per fallback after that.
func (s *SegmentSink) ensureInitSegmentInBackup() error {
	if s.InitSegmentFilename == "" {
		return nil
	}

	pending := s.initSegmentWritten && !s.initSegmentBackedUp.Load() && s.PrimaryFailed()
	if !pending {
		return nil
	}
	return s.uploadInitSegment()
}

func (s *SegmentSink) uploadLivePlaylist() error {
	if err := s.ensureInitSegmentInBackup(); err != nil {
		return err
	}

	liveLocalPath := path.Join(s.LocalDir, s.LivePlaylistFilename)
	liveStoragePath := path.Join(s.StorageDir, s.LivePlaylistFilename)
	livePlaylistLocation, _, backup, err := s.UploadWithDestination(liveLocalPath, liveStoragePath, s.OutputType, false)
	if err != nil {
		return err
	}

	// SegmentsInfo is the message Info.SegmentResults points at
	s.conf.UpdateInfo(func(_ *livekit.EgressInfo) { s.SegmentsInfo.LivePlaylistLocation = livePlaylistLocation })
	if !backup {
		s.lastLivePlaylistUpload.Store(time.Now())
	}
	return nil
}

// deliveryStalled reports since when segments have kept closing without reaching primary storage, and why. An
// upload that lands on backup storage does not count.
func (s *SegmentSink) deliveryStalled(now time.Time) (time.Time, string) {
	budget := max(uploadsBehindAfter*time.Duration(s.SegmentDuration)*time.Second, minUploadBudget)
	first, last := s.firstSegmentClosed.Load(), s.lastSegmentClosed.Load()

	if since, ok := overdueSince(now, first, last, s.lastPrimaryUpload.Load(), budget); ok {
		return since, "uploads behind"
	}
	if s.livePlaylist != nil {
		if since, ok := overdueSince(now, first, last, s.lastLivePlaylistUpload.Load(), budget); ok {
			return since, "playlist stale"
		}
	}
	return time.Time{}, ""
}

// overdueSince reports since when an upload has been overdue: a segment has closed since the last landing, or
// since the first close when none has landed, and more than budget has passed since then.
func overdueSince(now, firstClosed, lastClosed, landed time.Time, budget time.Duration) (time.Time, bool) {
	if landed.IsZero() {
		landed = firstClosed
	}
	if landed.IsZero() || !lastClosed.After(landed) {
		return time.Time{}, false
	}
	if now.Sub(landed) > budget {
		return landed, true
	}
	return time.Time{}, false
}

func (s *SegmentSink) UpdateStartDate(t time.Time) {
	s.segmentLock.Lock()
	defer s.segmentLock.Unlock()

	s.startTime = t
}

func (s *SegmentSink) FragmentOpened(filepath string, startTime uint64) error {
	if !strings.HasPrefix(filepath, s.LocalDir) {
		return fmt.Errorf("invalid filepath")
	}

	filename := filepath[len(s.LocalDir)+1:]

	s.segmentLock.Lock()
	defer s.segmentLock.Unlock()

	if !s.initialized {
		s.initialized = true
		s.startRunningTime = startTime
	}

	if _, ok := s.openSegmentsStartTime[filename]; ok {
		return fmt.Errorf("segment with this name already started")
	}

	s.openSegmentsStartTime[filename] = startTime
	return nil
}

func (s *SegmentSink) FragmentClosed(filepath string, endTime uint64) error {
	if !strings.HasPrefix(filepath, s.LocalDir) {
		return fmt.Errorf("invalid filepath")
	}

	filename := filepath[len(s.LocalDir)+1:]

	// stamped before the segment is queued, so its upload always lands after its close
	now := time.Now()
	if s.firstSegmentClosed.Load().IsZero() {
		s.firstSegmentClosed.Store(now)
	}
	s.lastSegmentClosed.Store(now)

	select {
	case s.closedSegments <- SegmentUpdate{
		filename:       filename,
		endTime:        endTime,
		uploadComplete: make(chan struct{}),
	}:
		return nil

	default:
		err := errors.New("segment upload job queue is full")
		logger.Infow("failed to upload segment", "error", err)
		return errors.ErrUploadFailed(filename, err)
	}
}

func (s *SegmentSink) UploadManifest(filepath string) (string, bool, error) {
	if s.DisableManifest && !s.conf.Info.BackupStorageUsed {
		return "", false, nil
	}

	storagePath := path.Join(s.StorageDir, path.Base(filepath))
	location, _, err := s.Upload(filepath, storagePath, types.OutputTypeJSON, false)
	if err != nil {
		return "", false, err
	}

	return location, true, nil
}

func (s *SegmentSink) Close() error {
	// wait for pending jobs to finish
	close(s.closedSegments)
	<-s.done.Watch()

	s.playlistLock.Lock()
	defer s.playlistLock.Unlock()

	if err := s.playlist.Close(); err != nil {
		return err
	}
	if err := s.uploadPlaylist(); err != nil {
		return err
	}

	if s.livePlaylist != nil {
		if err := s.livePlaylist.Close(); err != nil {
			return err
		}
		if err := s.uploadLivePlaylist(); err != nil {
			return err
		}
	}

	return nil
}
