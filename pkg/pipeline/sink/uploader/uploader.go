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

package uploader

import (
	"context"
	"os"
	"path"
	"strings"
	"time"

	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/encryption"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/stats"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/observability/storageobs"
	"github.com/livekit/psrpc"
	"github.com/livekit/storage"
)

const presignedExpiration = time.Hour * 24 * 7 // 7 days

type Uploader struct {
	primary         *store
	backup          *store
	primaryFailed   atomic.Bool
	disabled        atomic.Bool
	conf            *config.PipelineConfig
	monitor         *stats.HandlerMonitor
	storageObserver config.StorageObserver
	encryptor       *encryption.Encryptor // nil when encryption is off
}

// DisableUploads makes subsequent Upload calls no-ops.
func (u *Uploader) DisableUploads() {
	u.disabled.Store(true)
}

type store struct {
	storage.Storage
	conf              *config.StorageConfig
	name              string
	hasCustomEndpoint bool
}

func New(primary, backup *config.StorageConfig, monitor *stats.HandlerMonitor, storageObserver config.StorageObserver, conf *config.PipelineConfig) (*Uploader, error) {
	p, err := getUploader(primary)
	if err != nil {
		return nil, err
	}

	u := &Uploader{
		primary:         p,
		conf:            conf,
		monitor:         monitor,
		storageObserver: storageObserver,
	}

	// The file is encrypted once and the same bytes go to primary and backup, so use the keys from both
	// configs. That way whoever holds either key can read it, and backup never gets plaintext.
	var (
		recipients []string
		enabled    bool
	)
	for _, c := range []*config.StorageConfig{primary, backup} {
		if c != nil && c.Encryption != nil && c.Encryption.Enabled {
			enabled = true
			recipients = append(recipients, c.Encryption.Recipients...)
		}
	}
	// enabled with no keys is an error here too, not just in startup validation (debug storage isn't validated there)
	if enabled {
		e, err := encryption.New(recipients)
		if err != nil {
			return nil, errors.ErrEncryptionFailed(err)
		}
		u.encryptor = e
	}

	if backup != nil {
		b, err := getUploader(backup)
		if err != nil {
			logger.Errorw("failed to create backup uploader", err)
		} else {
			u.backup = b
		}
	}

	return u, nil
}

func getUploader(conf *config.StorageConfig) (*store, error) {
	if conf == nil {
		conf = &config.StorageConfig{}
	}

	var (
		s                 storage.Storage
		err               error
		name              string
		hasCustomEndpoint bool
	)
	switch {
	case conf.S3 != nil:
		s, err = storage.NewS3(conf.S3)
		name = "S3"
		hasCustomEndpoint = conf.S3.Endpoint != ""
	case conf.GCP != nil:
		s, err = storage.NewGCP(conf.GCP)
		name = "GCP"
	case conf.Azure != nil:
		s, err = storage.NewAzure(conf.Azure)
		name = "Azure"
	case conf.AliOSS != nil:
		s, err = storage.NewAliOSS(conf.AliOSS)
		name = "AliOSS"
		hasCustomEndpoint = conf.AliOSS.Endpoint != ""
	case conf.OCI != nil:
		s, err = storage.NewOCI(conf.OCI)
		name = "OCI"
		hasCustomEndpoint = conf.OCI.Endpoint != ""
	default:
		s, err = storage.NewLocal(&storage.LocalConfig{})
		name = "Local"
	}
	if err != nil {
		return nil, psrpc.NewErrorf(failureCode(conf), "%s storage setup failed: %w", name, err)
	}

	return &store{
		Storage:           s,
		conf:              conf,
		name:              name,
		hasCustomEndpoint: hasCustomEndpoint,
	}, nil
}

func (u *Uploader) Upload(
	localFilepath, storageFilepath string,
	outputType types.OutputType,
	deleteAfterUpload bool,
) (string, int64, error) {
	location, size, _, err := u.UploadWithDestination(localFilepath, storageFilepath, outputType, deleteAfterUpload)
	return location, size, err
}

// UploadWithDestination is Upload, also reporting whether the file went to backup storage.
func (u *Uploader) UploadWithDestination(
	localFilepath, storageFilepath string,
	outputType types.OutputType,
	deleteAfterUpload bool,
) (string, int64, bool, error) {

	if u.disabled.Load() {
		if deleteAfterUpload {
			_ = os.Remove(localFilepath)
		}
		return "", 0, false, nil
	}

	// if encryption fails we stop here, plaintext must never be uploaded instead
	// keep the object name as is, filenames in the results, manifests and playlists point at it
	uploadPath, contentType := localFilepath, string(outputType)
	if u.encryptor != nil {
		encrypted, err := u.encryptor.EncryptFile(localFilepath)
		if err != nil {
			logger.Warnw("could not encrypt file", err, "storageFilepath", storageFilepath)
			return "", 0, false, errors.ErrEncryptionFailed(err)
		}
		defer os.Remove(encrypted)
		uploadPath, contentType = encrypted, encryption.ContentType
	}

	var primaryErr error
	if !u.primaryFailed.Load() {
		start := time.Now()
		location, size, err := u.upload(uploadPath, storageFilepath, contentType, true)
		elapsed := time.Since(start)
		if err == nil {
			if u.monitor != nil {
				u.monitor.IncUploadCountSuccess(string(outputType), u.primary.hasCustomEndpoint, float64(elapsed.Milliseconds()))
			}
			if deleteAfterUpload {
				_ = os.Remove(localFilepath)
			}
			return location, size, false, nil
		}
		if u.monitor != nil {
			u.monitor.IncUploadCountFailure(string(outputType), uploadErrorStatus(err), u.primary.hasCustomEndpoint, float64(elapsed.Milliseconds()))
		}
		primaryErr = err
		if u.backup != nil {
			u.primaryFailed.Store(true)
			logger.Warnw("primary upload failed, switching to backup storage", err,
				"storage", u.primary.name,
				"outputType", outputType,
				"storageFilepath", storageFilepath,
			)
		}
	}

	if u.backup != nil {
		location, size, backupErr := u.upload(uploadPath, storageFilepath, contentType, false)
		if backupErr == nil {
			if u.conf != nil {
				u.conf.UpdateInfo(func(info *livekit.EgressInfo) { info.SetBackupUsed() })
			}
			if u.monitor != nil {
				u.monitor.IncBackupStorageWrites(string(outputType))
			}
			if deleteAfterUpload {
				_ = os.Remove(localFilepath)
			}
			return location, size, true, nil
		}

		if primaryErr != nil {
			return "", 0, false, psrpc.NewErrorf(failureCode(u.backup.conf),
				"primary: %s\nbackup: %s", primaryErr.Error(), backupErr.Error())
		}
		return "", 0, false, psrpc.NewErrorf(failureCode(u.backup.conf), "%s", backupErr.Error())
	}

	return "", 0, false, primaryErr
}

// PrimaryFailed reports whether this uploader has fallen back to backup storage.
func (u *Uploader) PrimaryFailed() bool {
	return u.primaryFailed.Load()
}

func uploadErrorStatus(err error) string {
	var statusErr *storage.ErrorWithStatusCode
	if errors.As(err, &statusErr) {
		switch {
		case statusErr.StatusCode >= 400 && statusErr.StatusCode < 500:
			return "4xx"
		case statusErr.StatusCode >= 500 && statusErr.StatusCode < 600:
			return "5xx"
		}
	}
	return "internal"
}

// failureCode blames the requester for request-supplied storage and the service otherwise.
// Not Internal: a 500 from the handler shuts the server down.
func failureCode(conf *config.StorageConfig) psrpc.ErrorCode {
	if conf.FromRequest {
		return psrpc.InvalidArgument
	}
	return psrpc.Unavailable
}

func (u *Uploader) upload(localFilepath string, storageFilepath string, contentType string, primary bool) (location string, size int64, err error) {
	var s *store
	if primary {
		s = u.primary
	} else {
		s = u.backup
	}

	key := path.Join(s.conf.Prefix, storageFilepath)
	// the prefix is the only boundary between projects sharing a bucket
	if base := path.Clean(s.conf.Prefix); s.conf.Prefix != "" && base != "/" && base != "." && !strings.HasPrefix(key, base+"/") {
		return "", 0, errors.ErrInvalidInput("storage filepath")
	}
	storageFilepath = key

	location, size, err = s.UploadFile(context.Background(), storageFilepath, localFilepath, storage.PutOptions{ContentType: contentType})
	if err != nil {
		// The SDK's error is logged; the egress reports a summary of it.
		logger.Warnw("upload failed", err, "storage", s.name, "storageFilepath", storageFilepath)
		return "", 0, uploadFailed(s.conf, s.name, err)
	}

	if !primary && u.storageObserver != nil {
		u.storageObserver.OnStorageEvent(u.conf.Info.EgressId, string(storageobs.EventOperationUpload), location, size, int64(presignedExpiration/time.Hour/24))
	}

	if s.conf.GeneratePresignedUrl {
		location, err = s.PresignedURL(context.Background(), storageFilepath, presignedExpiration)
		if err != nil {
			logger.Warnw("presigned url failed", err, "storage", s.name, "storageFilepath", storageFilepath)
			return "", 0, uploadFailed(s.conf, s.name, err)
		}

		if !primary && u.storageObserver != nil {
			u.storageObserver.OnStorageEvent(u.conf.Info.EgressId, string(storageobs.EventOperationDownload), location, size, 0)
		}
	}

	return location, size, nil
}
