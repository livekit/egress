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

// A playlist that lands in storage without the init segment brings the init segment with it.
func TestPlaylistUploadBringsInitSegment(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("local", 0755))
	require.NoError(t, os.WriteFile("local/init.mp4", []byte("init"), 0644))
	require.NoError(t, os.WriteFile("local/playlist.m3u8", []byte("#EXTM3U"), 0644))

	var healthy atomic.Bool
	var mu deadlock.Mutex
	var stored []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		stored = append(stored, r.URL.Path)
		mu.Unlock()
	}))
	t.Cleanup(server.Close)

	primary := &config.StorageConfig{S3: &storage.S3Config{
		AccessKey:      "test",
		Secret:         "test",
		Region:         "us-east-1",
		Bucket:         "test-bucket",
		Endpoint:       server.URL,
		ForcePathStyle: true,
		MaxRetries:     1,
	}}
	cooldown := 100 * time.Millisecond
	u, err := uploader.New(primary, &config.StorageConfig{}, config.UploadConfig{BackupCooldown: cooldown}, nil, nil, nil)
	require.NoError(t, err)

	s := &SegmentSink{
		Uploader: u,
		SegmentConfig: &config.SegmentConfig{
			SegmentsInfo:        &livekit.SegmentsInfo{},
			LocalDir:            "local",
			StorageDir:          "out",
			PlaylistFilename:    "playlist.m3u8",
			InitSegmentFilename: "init.mp4",
		},
		initSegmentWritten: true,
	}

	// The primary fails, so the init segment goes to backup and uploads stay there for the cooldown.
	require.NoError(t, s.uploadInitSegment())
	require.True(t, s.initSegmentInBackup)
	require.True(t, u.UsingBackup())

	// The playlist is the first upload after the cooldown, so it tries the primary and lands there.
	healthy.Store(true)
	time.Sleep(cooldown)
	require.NoError(t, s.uploadPlaylist())

	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, stored, "/test-bucket/out/playlist.m3u8")
	require.True(t, slices.Contains(stored, "/test-bucket/out/init.mp4"), "playlist in primary without its init segment: %v", stored)
	require.True(t, s.initSegmentInPrimary)
}
