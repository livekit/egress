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
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/pipeline/sink/m3u8"
	"github.com/livekit/egress/pkg/pipeline/sink/uploader"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/storage"
)

func box(boxType string, payload []byte) []byte {
	b := make([]byte, 8, 8+len(payload))
	binary.BigEndian.PutUint32(b, uint32(8+len(payload)))
	copy(b[4:], boxType)
	return append(b, payload...)
}

func concat(parts ...[]byte) []byte {
	var b []byte
	for _, part := range parts {
		b = append(b, part...)
	}
	return b
}

func writeSegment(t *testing.T, parts ...[]byte) string {
	t.Helper()

	filename := path.Join(t.TempDir(), "segment.m4s")
	require.NoError(t, os.WriteFile(filename, concat(parts...), 0644))
	return filename
}

func readFile(t *testing.T, filename string) []byte {
	t.Helper()

	b, err := os.ReadFile(filename)
	require.NoError(t, err)
	return b
}

func TestStripInitSegment(t *testing.T) {
	ftyp := box("ftyp", []byte("isom"))
	moov := box("moov", make([]byte, 64))
	init := append(append([]byte{}, ftyp...), moov...)

	t.Run("splits before the first fragment", func(t *testing.T) {
		fragment := concat(box("styp", []byte("msdh")), box("moof", make([]byte, 32)), box("mdat", make([]byte, 128)))
		filename := writeSegment(t, init, fragment)
		initPath := path.Join(path.Dir(filename), "init.mp4")

		require.NoError(t, stripInitSegment(filename, initPath))

		require.Equal(t, fragment, readFile(t, filename))
		require.Equal(t, init, readFile(t, initPath))
	})

	t.Run("segment without styp", func(t *testing.T) {
		fragment := concat(box("moof", make([]byte, 32)), box("mdat", make([]byte, 128)))
		filename := writeSegment(t, init, fragment)

		require.NoError(t, stripInitSegment(filename, ""))
		require.Equal(t, fragment, readFile(t, filename))
	})

	t.Run("fragment longer than the shift buffer", func(t *testing.T) {
		fragment := concat(box("styp", []byte("msdh")), box("mdat", make([]byte, 3*segmentShiftSize)))
		filename := writeSegment(t, init, fragment)

		require.NoError(t, stripInitSegment(filename, ""))
		require.Equal(t, fragment, readFile(t, filename))
	})

	t.Run("no init segment leaves the file alone", func(t *testing.T) {
		fragment := concat(box("styp", []byte("msdh")), box("moof", make([]byte, 32)))
		filename := writeSegment(t, fragment)

		require.Error(t, stripInitSegment(filename, ""))
		require.Equal(t, fragment, readFile(t, filename))
	})

	t.Run("segment without a fragment", func(t *testing.T) {
		filename := writeSegment(t, init)

		require.Error(t, stripInitSegment(filename, ""))
	})

	t.Run("truncated box", func(t *testing.T) {
		filename := writeSegment(t, ftyp, box("moov", make([]byte, 8))[:12])

		require.Error(t, stripInitSegment(filename, ""))
	})
}

// The delivery check compares segments closing with uploads landing on primary storage. Segments have a duration
// of 4 seconds here, so an upload is overdue 12 seconds after the last one landed.
func TestSegmentDeliveryStalled(t *testing.T) {
	start := time.Date(2026, 5, 31, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	var never time.Time

	livePlaylist, err := m3u8.NewLivePlaylistWriter(path.Join(t.TempDir(), "live.m3u8"), 4, defaultLivePlaylistWindow, "")
	require.NoError(t, err)

	cases := []struct {
		name                    string
		segmentDuration         int
		firstClosed, lastClosed time.Time
		landed, playlistLanded  time.Time
		livePlaylist            bool
		now                     time.Time
		since                   time.Time
		reason                  string
	}{
		{
			name: "no segment has closed",
			now:  at(600),
		},
		{
			name:        "every closed segment has landed",
			firstClosed: at(4), lastClosed: at(40), landed: at(41),
			now: at(43),
		},
		{
			name:        "a segment has closed since the last landing, within three segment durations",
			firstClosed: at(4), lastClosed: at(52), landed: at(41),
			now: at(53),
		},
		{
			name:        "segments keep closing and nothing has landed for more than three segment durations",
			firstClosed: at(4), lastClosed: at(52), landed: at(41),
			now: at(54), since: at(41), reason: "uploads behind",
		},
		{
			name:        "no segment has closed since the last landing, however long ago",
			firstClosed: at(4), lastClosed: at(40), landed: at(41),
			now: at(600),
		},
		{
			name:        "nothing has landed yet and the second segment has just closed",
			firstClosed: at(4), lastClosed: at(8), landed: never,
			now: at(16),
		},
		{
			name:        "nothing has landed since the first close, three segment durations ago",
			firstClosed: at(4), lastClosed: at(16), landed: never,
			now: at(17), since: at(4), reason: "uploads behind",
		},
		{
			name:        "segments land and the live playlist does not",
			firstClosed: at(4), lastClosed: at(52), landed: at(53), playlistLanded: at(41),
			livePlaylist: true,
			now:          at(54), since: at(41), reason: "playlist stale",
		},
		{
			name:        "segments and the live playlist both land",
			firstClosed: at(4), lastClosed: at(52), landed: at(53), playlistLanded: at(53),
			livePlaylist: true,
			now:          at(600),
		},
		{
			name:        "a sink without a live playlist has none to go stale",
			firstClosed: at(4), lastClosed: at(52), landed: at(53), playlistLanded: never,
			now: at(600),
		},
		{
			name:        "segments behind outrank the playlist they hold back",
			firstClosed: at(4), lastClosed: at(52), landed: at(40), playlistLanded: at(41),
			livePlaylist: true,
			now:          at(54), since: at(40), reason: "uploads behind",
		},
		{
			name:            "short segments are given the minimum budget",
			segmentDuration: 2,
			firstClosed:     at(2), lastClosed: at(50), landed: at(41),
			now: at(51),
		},
		{
			name:            "short segments with nothing landed for more than the minimum budget",
			segmentDuration: 2,
			firstClosed:     at(2), lastClosed: at(50), landed: at(41),
			now: at(52), since: at(41), reason: "uploads behind",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			segmentDuration := 4
			if tc.segmentDuration != 0 {
				segmentDuration = tc.segmentDuration
			}
			s := &SegmentSink{SegmentConfig: &config.SegmentConfig{SegmentDuration: segmentDuration}}
			if tc.livePlaylist {
				s.livePlaylist = livePlaylist
			}
			s.firstSegmentClosed.Store(tc.firstClosed)
			s.lastSegmentClosed.Store(tc.lastClosed)
			s.lastPrimaryUpload.Store(tc.landed)
			s.lastLivePlaylistUpload.Store(tc.playlistLanded)

			since, reason := s.deliveryStalled(tc.now)
			require.Equal(t, tc.since, since)
			require.Equal(t, tc.reason, reason)
		})
	}
}

// newUploadingSegmentSink is a segment sink with a live playlist and a real uploader, without a pipeline. Local
// storage writes under the working directory, which is a temporary one for the test.
func newUploadingSegmentSink(t *testing.T, primary, backup *config.StorageConfig) (*SegmentSink, *livekit.EgressInfo) {
	t.Helper()
	t.Chdir(t.TempDir())

	info := &livekit.EgressInfo{}
	pipelineConf := &config.PipelineConfig{Info: info}
	u, err := uploader.New(primary, backup, nil, nil, pipelineConf)
	require.NoError(t, err)

	conf := &config.SegmentConfig{
		SegmentsInfo:         &livekit.SegmentsInfo{},
		LocalDir:             t.TempDir(),
		StorageDir:           "hls",
		PlaylistFilename:     "playlist.m3u8",
		LivePlaylistFilename: "live.m3u8",
		SegmentDuration:      4,
		SegmentOutputType:    types.OutputTypeTS,
	}
	conf.OutputType = types.OutputTypeHLS

	playlist, err := m3u8.NewEventPlaylistWriter(path.Join(conf.LocalDir, conf.PlaylistFilename), 4, "")
	require.NoError(t, err)
	livePlaylist, err := m3u8.NewLivePlaylistWriter(
		path.Join(conf.LocalDir, conf.LivePlaylistFilename), 4, defaultLivePlaylistWindow, "",
	)
	require.NoError(t, err)

	callbacks := &gstreamer.Callbacks{}
	callbacks.SetOnError(func(err error) { t.Errorf("segment sink failed: %v", err) })

	return &SegmentSink{
		Uploader:              u,
		SegmentConfig:         conf,
		conf:                  pipelineConf,
		callbacks:             callbacks,
		playlist:              playlist,
		livePlaylist:          livePlaylist,
		outputType:            conf.SegmentOutputType,
		openSegmentsStartTime: make(map[string]uint64),
		closedSegments:        make(chan SegmentUpdate, 8),
		playlistUpdates:       make(chan SegmentUpdate, 8),
	}, info
}

// closeSegments writes count segments through the sink as the pipeline does, each one after the segment before it
// and the playlists naming that segment are uploaded.
func closeSegments(t *testing.T, s *SegmentSink, count int) {
	t.Helper()

	require.NoError(t, s.Start())
	for i := range count {
		filename := path.Join(s.LocalDir, "segment_"+string(rune('0'+i))+".ts")
		require.NoError(t, os.WriteFile(filename, []byte("segment"), 0644))

		start := uint64(i) * uint64(4*time.Second)
		require.NoError(t, s.FragmentOpened(filename, start))
		require.NoError(t, s.FragmentClosed(filename, start+uint64(4*time.Second)))

		require.Eventually(t, func() bool {
			s.playlistLock.Lock()
			defer s.playlistLock.Unlock()
			return s.segmentCount == i+1
		}, 10*time.Second, 5*time.Millisecond)
	}
	require.NoError(t, s.Close())
}

// Segments that only reach backup storage have not been delivered: the uploader reports success, and the
// destination is delivery-stalled from its first segment once three segment durations pass.
func TestSegmentsOnBackupOnlyAreDeliveryStalled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	primary := &config.StorageConfig{
		S3: &storage.S3Config{
			AccessKey:      "test",
			Secret:         "test",
			Region:         "us-east-1",
			Bucket:         "test-bucket",
			Endpoint:       server.URL,
			ForcePathStyle: true,
			MaxRetries:     1,
		},
	}
	s, info := newUploadingSegmentSink(t, primary, &config.StorageConfig{})

	closeSegments(t, s, 3)
	require.True(t, info.BackupStorageUsed)
	require.Equal(t, int64(3), s.SegmentsInfo.SegmentCount, "every segment was uploaded")
	require.FileExists(t, path.Join("hls", "segment_2.ts"), "to backup storage")

	now := time.Now()
	since, reason := s.deliveryStalled(now)
	require.True(t, since.IsZero(), "three segment durations have not passed")
	require.Empty(t, reason)

	since, reason = s.deliveryStalled(now.Add(13 * time.Second))
	require.Equal(t, s.firstSegmentClosed.Load(), since)
	require.False(t, since.IsZero())
	require.Equal(t, "uploads behind", reason)
}

// Segments and a live playlist that reach primary storage are delivered, however long ago.
func TestSegmentsOnPrimaryAreDelivered(t *testing.T) {
	s, info := newUploadingSegmentSink(t, &config.StorageConfig{}, nil)

	closeSegments(t, s, 3)
	require.False(t, info.BackupStorageUsed)
	require.FileExists(t, path.Join("hls", "segment_2.ts"))
	require.FileExists(t, path.Join("hls", "live.m3u8"))

	since, reason := s.deliveryStalled(time.Now().Add(time.Hour))
	require.True(t, since.IsZero())
	require.Empty(t, reason)
}
