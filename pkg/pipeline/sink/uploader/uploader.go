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
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"go.uber.org/atomic"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/stats"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/observability/storageobs"
	"github.com/livekit/psrpc"
	"github.com/livekit/storage"
)

var errUploadTimeout = errors.New("upload deadline exceeded")

const (
	presignedExpiration = time.Hour * 24 * 7 // 7 days

	defaultUploadTimeout        = 30 * time.Second
	defaultUploadMinThroughput  = 1 << 20 // 1 MiB/s
	defaultUploadBackupCooldown = time.Minute
)

type Uploader struct {
	primary        *store
	backup         *store
	timeout        time.Duration
	minThroughput  int64
	backupCooldown time.Duration
	// primaryRetryAt is when the primary is next tried, in unix nanoseconds; zero while it is in use.
	primaryRetryAt  atomic.Int64
	disabled        atomic.Bool
	info            *livekit.EgressInfo
	monitor         *stats.HandlerMonitor
	storageObserver config.StorageObserver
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

func New(
	primary, backup *config.StorageConfig,
	conf config.UploadConfig,
	monitor *stats.HandlerMonitor,
	storageObserver config.StorageObserver,
	info *livekit.EgressInfo,
) (*Uploader, error) {
	p, err := getUploader(primary)
	if err != nil {
		return nil, err
	}

	u := &Uploader{
		primary:         p,
		timeout:         conf.Timeout,
		minThroughput:   conf.MinThroughput,
		backupCooldown:  conf.BackupCooldown,
		info:            info,
		monitor:         monitor,
		storageObserver: storageObserver,
	}
	if u.timeout <= 0 {
		u.timeout = defaultUploadTimeout
	}
	if u.minThroughput <= 0 {
		u.minThroughput = defaultUploadMinThroughput
	}
	if u.backupCooldown <= 0 {
		u.backupCooldown = defaultUploadBackupCooldown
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

	var primaryErr error
	if u.tryPrimary() {
		start := time.Now()
		location, size, err := u.upload(localFilepath, storageFilepath, outputType, true)
		elapsed := time.Since(start)
		if err == nil {
			if u.monitor != nil {
				u.monitor.IncUploadCountSuccess(string(outputType), u.primary.hasCustomEndpoint, float64(elapsed.Milliseconds()))
			}
			if u.primaryRetryAt.Swap(0) != 0 {
				logger.Infow("primary storage recovered, leaving backup storage", "storage", u.primary.name)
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
			retryAt := time.Now().Add(u.backupCooldown)
			if u.primaryRetryAt.Swap(retryAt.UnixNano()) == 0 {
				logger.Warnw("primary upload failed, switching to backup storage", err,
					"storage", u.primary.name,
					"outputType", outputType,
					"storageFilepath", storageFilepath,
					"retryIn", u.backupCooldown,
				)
			} else {
				logger.Infow("primary upload failed, staying on backup storage",
					"error", err,
					"storage", u.primary.name,
					"storageFilepath", storageFilepath,
					"retryIn", u.backupCooldown,
				)
			}
		}
	}

	if u.backup != nil {
		location, size, backupErr := u.upload(localFilepath, storageFilepath, outputType, false)
		if backupErr == nil {
			if u.info != nil {
				u.info.SetBackupUsed()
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

// tryPrimary reports whether an upload should go to the primary. While uploads go to
// backup, one upload per cooldown is let through to see whether the primary has recovered.
func (u *Uploader) tryPrimary() bool {
	if u.backup == nil {
		return true
	}
	retryAt := u.primaryRetryAt.Load()
	if retryAt == 0 {
		return true
	}
	now := time.Now()
	if now.UnixNano() < retryAt {
		return false
	}
	return u.primaryRetryAt.CompareAndSwap(retryAt, now.Add(u.backupCooldown).UnixNano())
}

// UsingBackup reports whether uploads are currently going to backup storage.
func (u *Uploader) UsingBackup() bool {
	return u.primaryRetryAt.Load() != 0
}

// uploadTimeout allows the configured timeout plus the time to send size bytes at the minimum throughput.
func (u *Uploader) uploadTimeout(size int64) time.Duration {
	tp := u.minThroughput
	return u.timeout +
		time.Duration(size/tp)*time.Second +
		time.Duration(size%tp)*time.Second/time.Duration(tp)
}

func uploadErrorStatus(err error) string {
	// Checked first: a throttled upload retries until its deadline, so it carries a 4xx as well.
	if errors.Is(err, errUploadTimeout) {
		return "timeout"
	}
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

func (u *Uploader) upload(localFilepath string, storageFilepath string, outputType types.OutputType, primary bool) (location string, size int64, err error) {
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

	var fileSize int64
	if fi, statErr := os.Stat(localFilepath); statErr == nil {
		fileSize = fi.Size()
	}
	// SDK retries (GCS above all) run until the context ends, so an upload needs a deadline.
	timeout := u.uploadTimeout(fileSize)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	location, size, err = s.UploadFile(ctx, storageFilepath, localFilepath, storage.PutOptions{ContentType: string(outputType)})
	if err != nil {
		err = deadlineError(ctx, err, timeout)
		// The SDK's error is logged; the egress reports a summary of it.
		logger.Warnw("upload failed", err, "storage", s.name, "storageFilepath", storageFilepath)
		return "", 0, uploadFailed(s.conf, s.name, err)
	}

	if !primary && u.storageObserver != nil {
		u.storageObserver.OnStorageEvent(u.info.EgressId, string(storageobs.EventOperationUpload), location, size, int64(presignedExpiration/time.Hour/24))
	}

	if s.conf.GeneratePresignedUrl {
		location, err = s.PresignedURL(ctx, storageFilepath, presignedExpiration)
		if err != nil {
			err = deadlineError(ctx, err, timeout)
			logger.Warnw("presigned url failed", err, "storage", s.name, "storageFilepath", storageFilepath)
			return "", 0, uploadFailed(s.conf, s.name, err)
		}

		if !primary && u.storageObserver != nil {
			u.storageObserver.OnStorageEvent(u.info.EgressId, string(storageobs.EventOperationDownload), location, size, 0)
		}
	}

	return location, size, nil
}

// deadlineError marks err as caused by the upload deadline once it has passed.
func deadlineError(ctx context.Context, err error, timeout time.Duration) error {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w after %s: %w", errUploadTimeout, timeout, err)
}
