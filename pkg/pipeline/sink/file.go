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
	"path"
	"time"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/pipeline/builder"
	"github.com/livekit/egress/pkg/pipeline/sink/uploader"
	"github.com/livekit/egress/pkg/pipeline/watchdog"
	"github.com/livekit/egress/pkg/stats"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

type FileSink struct {
	*base
	*config.FileConfig
	*uploader.Uploader

	conf *config.PipelineConfig
}

func newFileSink(
	p *gstreamer.Pipeline,
	conf *config.PipelineConfig,
	o *config.FileConfig,
	monitor *stats.HandlerMonitor,
	wd *watchdog.Watchdog,
) (*FileSink, error) {
	u, err := uploader.New(o.StorageConfig, conf.BackupConfig, monitor, conf.StorageObserver, conf)
	if err != nil {
		return nil, err
	}

	fileBin, err := builder.BuildFileBin(p, conf)
	if err != nil {
		return nil, err
	}
	watchInput(wd, fileBin, types.EgressTypeFile, string(o.OutputType))
	if err = p.AddSinkBin(fileBin); err != nil {
		return nil, err
	}

	return &FileSink{
		base:       &base{bin: fileBin},
		FileConfig: o,
		Uploader:   u,
		conf:       conf,
	}, nil
}

func (s *FileSink) Start() error {
	return nil
}

func (s *FileSink) UploadManifest(filepath string) (string, bool, error) {
	if s.DisableManifest && !s.conf.Info.BackupStorageUsed {
		return "", false, nil
	}

	storagePath := path.Join(path.Dir(s.StorageFilepath), path.Base(filepath))
	location, _, err := s.Upload(filepath, storagePath, types.OutputTypeJSON, false)
	if err != nil {
		return "", false, err
	}

	return location, true, nil
}

func (s *FileSink) Close() error {
	start := time.Now()

	// An encrypted recording is only complete once the encryptor has flushed
	// it. The encrypted temp file is the only copy, so it is deleted after a
	// successful upload.
	encrypted := s.Encryptor != nil
	if encrypted {
		if err := s.Encryptor.Close(); err != nil {
			return err
		}
	}

	location, size, err := s.Upload(s.LocalFilepath, s.StorageFilepath, s.OutputType, encrypted)
	if err != nil {
		logger.Debugw("file upload failed", err)
		return err
	}

	s.conf.UpdateInfo(func(_ *livekit.EgressInfo) {
		s.FileInfo.Location = location
		s.FileInfo.Size = size
	})
	logger.Debugw("file upload completed",
		"bytes", size,
		"duration", time.Since(start))

	if s.conf.Manifest != nil {
		s.conf.Manifest.AddFile(s.StorageFilepath, location)
	}

	return nil
}
