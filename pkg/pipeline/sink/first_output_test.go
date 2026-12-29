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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/pipeline/sink/uploader"
	"github.com/livekit/egress/pkg/pipeline/watchdog"
	"github.com/livekit/egress/pkg/stats"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/storage"
)

// firstOutputWatchdogs numbers the watchdogs, so that each one reads series of its own however often a test runs.
var firstOutputWatchdogs atomic.Int32

// trackFirstOutput returns a destination of the given kind whose first output is tracked, and the
// number of first outputs exported by the handler monitor its watchdog reports to.
func trackFirstOutput(t *testing.T, kind types.EgressType) (*watchdog.Destination, func() uint64) {
	t.Helper()

	nodeID := fmt.Sprintf("%s#%d", t.Name(), firstOutputWatchdogs.Inc())
	wd := watchdog.New(types.RequestTypeRoomComposite, stats.NewHandlerMonitor(nodeID, ""), watchdog.Options{
		RequestedAt: time.Now(),
	})
	t.Cleanup(wd.Close)
	watch := wd.Attach(kind, string(kind))
	watch.TrackFirstOutput(watchdog.FirstOutput{})

	return watch, func() uint64 {
		families, err := prometheus.DefaultGatherer.Gather()
		require.NoError(t, err)

		var observed uint64
		for _, f := range stats.FilterHandlerFamilies(families) {
			if f.GetName() != "livekit_egress_time_to_first_output_seconds" {
				continue
			}
			for _, m := range f.Metric {
				for _, l := range m.Label {
					if l.GetName() == "node_id" && l.GetValue() == nodeID {
						observed += m.Histogram.GetSampleCount()
					}
				}
			}
		}
		return observed
	}
}

// failingPrimary is primary storage that refuses every upload.
func failingPrimary(t *testing.T) *config.StorageConfig {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	return &config.StorageConfig{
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
}

// The first segment on primary storage is the destination's first output, and the segments after it are not.
func TestFirstSegmentOnPrimaryIsFirstOutput(t *testing.T) {
	s, _ := newUploadingSegmentSink(t, &config.StorageConfig{}, nil)
	watch, observed := trackFirstOutput(t, types.EgressTypeSegments)
	s.watch = watch

	closeSegments(t, s, 3)
	require.FileExists(t, path.Join("hls", "segment_2.ts"))
	require.EqualValues(t, 1, observed())
}

// Segments that only reach backup storage are uploaded, and are not a first output.
func TestSegmentsOnBackupOnlyAreNotFirstOutput(t *testing.T) {
	s, info := newUploadingSegmentSink(t, failingPrimary(t), &config.StorageConfig{})
	watch, observed := trackFirstOutput(t, types.EgressTypeSegments)
	s.watch = watch

	closeSegments(t, s, 3)
	require.True(t, info.BackupStorageUsed)
	require.FileExists(t, path.Join("hls", "segment_2.ts"), "to backup storage")
	require.Zero(t, observed())
}

// writeImages passes count captured images through the sink and waits for it to finish uploading them.
func writeImages(t *testing.T, s *ImageSink, count int) {
	t.Helper()

	require.NoError(t, s.Start())
	for i := range count {
		filename := path.Join(s.LocalDir, "img_0000"+string(rune('1'+i))+".jpg")
		require.NoError(t, os.WriteFile(filename, []byte("jpeg"), 0o644))
		requireNewImage(t, s, filename)
	}
	requireClose(t, s)
	require.EqualValues(t, count, s.ImagesInfo.ImageCount)
}

// The first image on primary storage is the destination's first output, and the images after it are not.
func TestFirstImageOnPrimaryIsFirstOutput(t *testing.T) {
	t.Chdir(t.TempDir())

	s, errCh := newTestImageSink(t, 4)
	s.StorageDir = "images-out"
	watch, observed := trackFirstOutput(t, types.EgressTypeImages)
	s.watch = watch

	writeImages(t, s, 3)
	require.Empty(t, errCh)
	require.FileExists(t, path.Join("images-out", "img_00003.jpg"))
	require.EqualValues(t, 1, observed())
}

// Images that only reach backup storage are uploaded, and are not a first output.
func TestImagesOnBackupOnlyAreNotFirstOutput(t *testing.T) {
	t.Chdir(t.TempDir())

	s, errCh := newTestImageSink(t, 4)
	s.StorageDir = "images-out"
	watch, observed := trackFirstOutput(t, types.EgressTypeImages)
	s.watch = watch

	info := &livekit.EgressInfo{}
	s.conf = &config.PipelineConfig{Info: info}
	u, err := uploader.New(failingPrimary(t), &config.StorageConfig{}, nil, nil, s.conf)
	require.NoError(t, err)
	s.Uploader = u

	writeImages(t, s, 3)
	require.Empty(t, errCh)
	require.True(t, info.BackupStorageUsed)
	require.FileExists(t, path.Join("images-out", "img_00003.jpg"), "to backup storage")
	require.Zero(t, observed())
}

// The first frames written to the peer are the websocket's first output; a mute message is not.
func TestFirstWebsocketFramesAreFirstOutput(t *testing.T) {
	received := make(chan int, 8)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			messageType, _, err := conn.ReadMessage()
			if err != nil {
				return
			}
			received <- messageType
		}
	}))
	t.Cleanup(server.Close)

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)

	watch, observed := trackFirstOutput(t, types.EgressTypeWebsocket)
	s := &WebsocketSink{conn: conn, watch: watch}
	t.Cleanup(func() { _ = s.Close() })

	requireReceived := func(messageType int) {
		t.Helper()
		select {
		case got := <-received:
			require.Equal(t, messageType, got)
		case <-time.After(5 * time.Second):
			t.Fatal("the peer received nothing")
		}
	}

	s.OnTrackMuted("track")
	requireReceived(websocket.TextMessage)
	require.Zero(t, observed())

	for range 2 {
		_, err = s.Write([]byte("frames"))
		require.NoError(t, err)
		requireReceived(websocket.BinaryMessage)
	}
	require.EqualValues(t, 1, observed())
}
