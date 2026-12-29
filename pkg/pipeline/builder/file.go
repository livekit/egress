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

package builder

import (
	"github.com/go-gst/go-gst/gst"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/encryption"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/types"
)

func BuildFileBin(pipeline *gstreamer.Pipeline, p *config.PipelineConfig) (*gstreamer.Bin, error) {
	b := pipeline.NewBin(fileBinName)
	o := p.GetFileConfig()

	var mux muxer
	var err error
	switch o.OutputType {
	case types.OutputTypeOGG:
		mux, err = newMuxer("oggmux")
	case types.OutputTypeIVF:
		mux, err = newMuxer("avmux_ivf")
	case types.OutputTypeMP4:
		mux, err = newMuxer("mp4mux")
	case types.OutputTypeWebM:
		mux, err = newMuxer("webmmux")
	case types.OutputTypeMP3:
		mux, err = newMP3Muxer()

	default:
		return nil, errors.ErrInvalidInput("output type")
	}
	if err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}

	var sink *gst.Element
	if o.StorageConfig.EncryptsAudio(o.OutputType) {
		// Encrypted output: write into a pipe that encrypts to LocalFilepath,
		// so plaintext never touches the temp directory.
		key, err := encryption.LoadKey(o.StorageConfig.AudioEncryption.KeyEnv)
		if err != nil {
			return nil, err
		}
		// If the disk fails mid-recording, fail the egress now instead of
		// discarding audio until it ends.
		o.Encryptor, err = encryption.NewFileEncryptor(o.LocalFilepath, key, func(err error) {
			pipeline.OnError(errors.ErrEncryptionFailed(err))
		})
		if err != nil {
			return nil, errors.ErrEncryptionFailed(err)
		}
		if sink, err = gst.NewElement("fdsink"); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err = sink.SetProperty("fd", o.Encryptor.Fd()); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
	} else {
		if sink, err = gst.NewElement("filesink"); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
		if err = sink.SetProperty("location", o.LocalFilepath); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
	}
	if err = sink.SetProperty("sync", false); err != nil {
		return nil, errors.ErrGstPipelineError(err)
	}
	if !p.Live {
		if err = sink.SetProperty("async", false); err != nil {
			return nil, errors.ErrGstPipelineError(err)
		}
	}

	if err = b.AddElements(mux.GetElement(), sink); err != nil {
		return nil, err
	}

	b.SetGetSrcPad(func(name string) *gst.Pad {
		return mux.GetRequestPad(name + "_%u")
	})

	return b, nil
}
