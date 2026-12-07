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

package sink

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linkdata/deadlock"
	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/pipeline/sink/uploader"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/storage"
)

type playlistUpload struct {
	name     string
	filename string
	upload   func(*SegmentSink) error
}

var playlistUploads = []playlistUpload{
	{"playlist", "playlist.m3u8", (*SegmentSink).uploadPlaylist},
	{"live playlist", "live.m3u8", (*SegmentSink).uploadLivePlaylist},
}

// primaryStub accepts uploads while healthy, except init segments while rejectInit is set,
// and records the paths it stored.
type primaryStub struct {
	healthy, rejectInit atomic.Bool
	mu                  deadlock.Mutex
	stored              []string
}

func (p *primaryStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !p.healthy.Load() || (p.rejectInit.Load() && strings.HasSuffix(r.URL.Path, "/init.mp4")) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	p.mu.Lock()
	p.stored = append(p.stored, r.URL.Path)
	p.mu.Unlock()
}

func (p *primaryStub) storedPaths() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.stored)
}

// newFailedOverSink returns a segment sink whose init segment went to backup because the primary failed.
func newFailedOverSink(t *testing.T, p playlistUpload, primary *primaryStub, cooldown time.Duration) *SegmentSink {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("local", 0755))
	require.NoError(t, os.WriteFile("local/init.mp4", []byte("init"), 0644))
	require.NoError(t, os.WriteFile("local/"+p.filename, []byte("#EXTM3U"), 0644))

	server := httptest.NewServer(primary)
	t.Cleanup(server.Close)

	conf := &config.StorageConfig{S3: &storage.S3Config{
		AccessKey:      "test",
		Secret:         "test",
		Region:         "us-east-1",
		Bucket:         "test-bucket",
		Endpoint:       server.URL,
		ForcePathStyle: true,
		MaxRetries:     1,
	}}
	u, err := uploader.New(conf, &config.StorageConfig{}, config.UploadConfig{BackupCooldown: cooldown}, nil, nil, nil)
	require.NoError(t, err)

	s := &SegmentSink{
		Uploader: u,
		SegmentConfig: &config.SegmentConfig{
			SegmentsInfo:         &livekit.SegmentsInfo{},
			LocalDir:             "local",
			StorageDir:           "out",
			PlaylistFilename:     "playlist.m3u8",
			LivePlaylistFilename: "live.m3u8",
			InitSegmentFilename:  "init.mp4",
		},
		initSegmentWritten: true,
	}

	require.NoError(t, s.uploadInitSegment())
	require.True(t, s.initSegmentInBackup)
	require.False(t, s.initSegmentInPrimary)
	return s
}

// A playlist that tries the primary after the cooldown brings the init segment with it.
func TestPlaylistUploadBringsInitSegment(t *testing.T) {
	for _, p := range playlistUploads {
		t.Run(p.name, func(t *testing.T) {
			primary := &primaryStub{}
			cooldown := 100 * time.Millisecond
			s := newFailedOverSink(t, p, primary, cooldown)

			primary.healthy.Store(true)
			time.Sleep(cooldown)
			require.NoError(t, p.upload(s))

			stored := primary.storedPaths()
			require.Equal(t, []string{"/test-bucket/out/init.mp4", "/test-bucket/out/" + p.filename}, stored,
				"init segment not uploaded before the playlist")
			require.True(t, s.initSegmentInPrimary)
		})
	}
}

// A primary that takes the playlist but rejects its init segment gets neither; both stay in backup.
func TestPlaylistFallsBackWhenInitSegmentRejected(t *testing.T) {
	for _, p := range playlistUploads {
		t.Run(p.name, func(t *testing.T) {
			primary := &primaryStub{}
			cooldown := 100 * time.Millisecond
			s := newFailedOverSink(t, p, primary, cooldown)

			primary.healthy.Store(true)
			primary.rejectInit.Store(true)
			time.Sleep(cooldown)
			require.NoError(t, p.upload(s))

			require.Empty(t, primary.storedPaths(), "playlist in primary without its init segment")
			require.FileExists(t, "out/"+p.filename)
			require.FileExists(t, "out/init.mp4")
			require.False(t, s.initSegmentInPrimary)
		})
	}
}
