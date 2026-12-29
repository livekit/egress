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
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/frostbyte73/core"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/pipeline/builder"
	"github.com/livekit/egress/pkg/pipeline/sink/uploader"
	"github.com/livekit/egress/pkg/pipeline/watchdog"
	"github.com/livekit/egress/pkg/stats"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

type ImageSink struct {
	*base
	*config.ImageConfig
	*uploader.Uploader

	conf      *config.PipelineConfig
	callbacks *gstreamer.Callbacks

	initialized      bool
	startTime        time.Time
	startRunningTime uint64

	createdImages chan *imageUpdate
	done          core.Fuse
	watch         *watchdog.Destination
}

type imageUpdate struct {
	timestamp uint64
	filename  string
}

// covers frame bursts that outpace the capture interval: videorate's
// skip-to-first plus the first rate-aligned frame at startup, and the EOS flush
const minPendingUploads = 4

func imageQueueCapacity(maxUploadQueue int, captureInterval uint32) int {
	return max((maxUploadQueue*60)/int(captureInterval), minPendingUploads)
}

func newImageSink(
	p *gstreamer.Pipeline,
	conf *config.PipelineConfig,
	o *config.ImageConfig,
	callbacks *gstreamer.Callbacks,
	monitor *stats.HandlerMonitor,
	wd *watchdog.Watchdog,
) (*ImageSink, error) {
	u, err := uploader.New(o.StorageConfig, conf.BackupConfig, monitor, conf.StorageObserver, conf)
	if err != nil {
		return nil, err
	}

	watch := wd.Attach(types.EgressTypeImages, string(o.OutputType))
	watch.TrackFirstOutput(watchdog.FirstOutput{
		Allowance: time.Duration(o.CaptureInterval) * time.Second,
	})
	imageBin, err := builder.BuildImageBin(o, p, conf, watch.Input)
	if err != nil {
		return nil, err
	}
	if err = p.AddSinkBin(imageBin); err != nil {
		return nil, err
	}

	return &ImageSink{
		base: &base{
			bin: imageBin,
		},

		ImageConfig: o,
		Uploader:    u,

		conf:          conf,
		callbacks:     callbacks,
		createdImages: make(chan *imageUpdate, imageQueueCapacity(conf.MaxUploadQueue, o.CaptureInterval)),
		watch:         watch,
	}, nil
}

func (s *ImageSink) Start() error {
	go func() {
		defer s.done.Break()

		// keep draining after a failure: NewImage sends from the pipeline's bus
		// thread, and a send with no receiver would block it forever
		var failed bool
		for update := range s.createdImages {
			if failed {
				continue
			}
			if err := s.handleNewImage(update); err != nil {
				if errors.IsDestinationError(err) {
					logger.Warnw("new image handling failed", err)
				} else {
					logger.Errorw("new image handling failed", err)
				}
				failed = true
				s.callbacks.OnError(err)
			}
		}
	}()

	return nil
}

func (s *ImageSink) handleNewImage(update *imageUpdate) error {
	s.conf.UpdateInfo(func(_ *livekit.EgressInfo) { s.ImagesInfo.ImageCount++ })

	filename := update.filename
	ts := s.getImageTime(update.timestamp)
	imageLocalPath := path.Join(s.LocalDir, filename)
	if s.ImageSuffix != livekit.ImageFileSuffix_IMAGE_SUFFIX_INDEX {
		var newFilename string

		switch s.ImageSuffix {
		case livekit.ImageFileSuffix_IMAGE_SUFFIX_TIMESTAMP:
			newFilename = fmt.Sprintf("%s_%s%03d%s", s.ImagePrefix, ts.Format("20060102150405"), ts.UnixMilli()%1000, types.FileExtensionForOutputType[s.OutputType])
		case livekit.ImageFileSuffix_IMAGE_SUFFIX_NONE_OVERWRITE:
			newFilename = fmt.Sprintf("%s%s", s.ImagePrefix, types.FileExtensionForOutputType[s.OutputType])
		default:
			return errors.ErrNotSupported(s.ImageSuffix.String())
		}

		filename = newFilename
	}

	imageStoragePath := path.Join(s.StorageDir, filename)

	location, _, backup, err := s.UploadWithDestination(imageLocalPath, imageStoragePath, s.OutputType, true)
	if err != nil {
		return err
	}
	if !backup {
		s.watch.MarkFirstOutput()
	}

	if s.conf.Manifest != nil {
		s.conf.Manifest.AddImage(imageStoragePath, ts, location)
	}

	return nil
}

func (s *ImageSink) getImageTime(pts uint64) time.Time {
	if !s.initialized {
		s.startTime = time.Now()
		s.startRunningTime = pts
		s.initialized = true
	}

	return s.startTime.Add(time.Duration(pts - s.startRunningTime))
}

func (s *ImageSink) NewImage(filepath string, ts uint64) error {
	if !strings.HasPrefix(filepath, s.LocalDir) {
		return fmt.Errorf("invalid filepath")
	}

	filename := filepath[len(s.LocalDir)+1:]

	// never block: this is called from the pipeline's bus thread
	select {
	case s.createdImages <- &imageUpdate{
		filename:  filename,
		timestamp: ts,
	}:
		return nil
	default:
		return errors.ErrUploadQueueFull("image", cap(s.createdImages))
	}
}

func (s *ImageSink) UploadManifest(filepath string) (string, bool, error) {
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

func (s *ImageSink) Close() error {
	close(s.createdImages)
	<-s.done.Watch()

	return nil
}
