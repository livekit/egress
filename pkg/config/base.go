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

package config

import (
	"os"
	"strings"
	"time"

	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/logger/medialogutils"
	"github.com/livekit/protocol/logger/zaputil"
	"github.com/livekit/protocol/redis"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"github.com/livekit/egress/pkg/types"
)

const (
	TmpDir = "/home/egress/tmp"

	logLevelDebug = "debug"
	logLevelInfo  = "info"
	logLevelWarn  = "warn"
	logLevelError = "error"
)

type BaseConfig struct {
	NodeID string // do not supply - will be overwritten

	// required
	Redis     *redis.RedisConfig `yaml:"redis"`      // redis config
	ApiKey    string             `yaml:"api_key"`    // (env LIVEKIT_API_KEY)
	ApiSecret string             `yaml:"api_secret"` // (env LIVEKIT_API_SECRET)
	WsUrl     string             `yaml:"ws_url"`     // (env LIVEKIT_WS_URL)

	// optional
	Logging               *logger.Config `yaml:"logging"`                  // logging config
	TemplateBase          string         `yaml:"template_base"`            // custom template base url
	ClusterID             string         `yaml:"cluster_id"`               // cluster this instance belongs to
	EnableChromeSandbox   bool           `yaml:"enable_chrome_sandbox"`    // enable Chrome sandbox, requires extra docker configuration
	MaxUploadQueue        int            `yaml:"max_upload_queue"`         // maximum upload queue size, in minutes
	DisallowLocalStorage  bool           `yaml:"disallow_local_storage"`   // require an upload config for all requests
	IOCreateTimeout       time.Duration  `yaml:"io_create_timeout"`        // timeout for CreateEgress calls
	IOUpdateTimeout       time.Duration  `yaml:"io_update_timeout"`        // timeout for UpdateEgress calls
	IOSelectionTimeout    time.Duration  `yaml:"io_selection_timeout"`     // timeout for affinity stage of IO RPC
	IOWorkers             int            `yaml:"io_workers"`               // number of IO update workers
	IOUpdateRetryDeadline time.Duration  `yaml:"io_update_retry_deadline"` // how long to retry a failed UpdateEgress before dropping it; negative to retry forever
	MuteAudio             bool           `yaml:"mute_audio"`               // disables all audio output from the browser instance.

	SessionLimits                      `yaml:"session_limits"` // session duration limits
	StorageConfig                      *StorageConfig          `yaml:"storage,omitempty"`                        // storage config
	BackupConfig                       *StorageConfig          `yaml:"backup,omitempty"`                         // backup config, for storage failures
	S3AssumeRoleKey                    string                  `yaml:"s3_assume_role_key"`                       // if set, this key is used for S3 uploads to assume the role defined in the assume_role_arn field of the S3 config
	S3AssumeRoleSecret                 string                  `yaml:"s3_assume_role_secret"`                    // if set, this secret is used for S3 uploads to assume the role defined in the assume_role_arn field of the S3 config
	S3AssumeRoleArn                    string                  `yaml:"s3_assume_role_arn"`                       // if set, this arn is used by default for S3 uploads
	S3AssumeRoleExternalID             string                  `yaml:"s3_assume_role_external_id"`               // if set, this external ID is used by default for S3 uploads
	S3AllowRequestAssumeRoleExternalID bool                    `yaml:"s3_allow_request_assume_role_external_id"` // DEPRECATED: allow the assume_role_external_id field on S3 upload requests
	S3AllowRequestAssumeRoleArn        bool                    `yaml:"s3_allow_request_assume_role_arn"`         // allow S3 upload requests to set an assume_role_arn other than s3_assume_role_arn when using s3_assume_role_key
	S3AssumeRoleEndpoint               string                  `yaml:"s3_assume_role_endpoint"`                  // endpoint for S3 uploads using s3_assume_role_key. Requests may set only this endpoint; if empty, they may set none

	// BlockPrivateStorageAddresses refuses storage from a request that connects to
	// internal addresses, or that has no credentials and would use this host's.
	BlockPrivateStorageAddresses bool `yaml:"block_private_storage_addresses"`

	// BlockPrivateStreamAddresses refuses RTMP, SRT and websocket outputs that
	// connect to internal addresses.
	BlockPrivateStreamAddresses bool `yaml:"block_private_stream_addresses"`

	// advanced
	Insecure                      bool                                `yaml:"insecure"`                           // allow chrome to connect to an insecure websocket, bypasses chrome LNA checks
	Secure                        SecureConfig                        `yaml:"secure"`                             // secure config like --ignore-certificate-errors,--allow-running-insecure-content
	Debug                         DebugConfig                         `yaml:"debug"`                              // create dot file on internal error
	ChromeFlags                   map[string]interface{}              `yaml:"chrome_flags"`                       // additional flags to pass to Chrome
	Latency                       LatencyConfig                       `yaml:"latency"`                            // gstreamer latencies, modifying these may break the service
	LatencyOverrides              map[types.RequestType]LatencyConfig `yaml:"latency_overrides"`                  // latency overrides for different request types, experimental only, will be removed
	EnableTemplateSDK             bool                                `yaml:"enable_template_sdk"`                // use GStreamer compositor instead of Chrome for default template layouts
	VideoEncoderThreads           uint                                `yaml:"video_encoder_threads"`              // x264enc thread count, 0 = x264 auto (1.5x host cores)
	EnableOneShotSenderReportSync bool                                `yaml:"enable_one_shot_sender_report_sync"` // temporary rollout flag enabling one-shot sender report correction for room composite / track requests that previously used audio PTS adjustment disabling
	EnableSyncEngine              bool                                `yaml:"enable_sync_engine"`                 // use Chrome-inspired sync engine for improved cross-participant alignment and A/V sync
	AudioTempoController          AudioTempoController                `yaml:"audio_tempo_controller"`             // audio tempo controller
	TestOverrides                 TestOverrides                       `yaml:"test_overrides"`                     // set of config overrides for testing purposes

	// LoggerTee duplicates the log stream InitLogger builds. Set it before
	// InitLogger; the zero value is a no-op.
	LoggerTee zaputil.Tee `yaml:"-"`
}

type SessionLimits struct {
	FileOutputMaxDuration    time.Duration `yaml:"file_output_max_duration"`
	FileOutputMaxSize        int64         `yaml:"file_output_max_size"` // max on-disk size in bytes before stopping; 0 to disable
	StreamOutputMaxDuration  time.Duration `yaml:"stream_output_max_duration"`
	SegmentOutputMaxDuration time.Duration `yaml:"segment_output_max_duration"`
	ImageOutputMaxDuration   time.Duration `yaml:"image_output_max_duration"`
}

type DebugConfig struct {
	EnableProfiling     bool             `yaml:"enable_profiling"`      // create dot file and pprof on internal error
	EnableTrackLogging  bool             `yaml:"enable_track_logging"`  // log packets and keyframes for each track
	EnableStreamLogging bool             `yaml:"enable_stream_logging"` // log bytes and keyframes for each stream
	EnableChromeLogging bool             `yaml:"enable_chrome_logging"` // log all chrome console events
	StorageConfig       `yaml:",inline"` // upload config (S3, Azure, GCP, AliOSS, or OCI)
}

type SecureConfig struct {
	DisableWebSecurity          bool `yaml:"disable_web_security"`           //disable-web-security
	IgnoreCertificateErrors     bool `yaml:"ignore_certificate_errors"`      // allow self-signed certificates
	AllowRunningInsecureContent bool `yaml:"allow_running_insecure_content"` // allow Mixed Content,https load http
}

type LatencyConfig struct {
	JitterBufferLatency             time.Duration `yaml:"jitter_buffer_latency"`                         // jitter buffer max latency for sdk egress
	AudioMixerLatency               time.Duration `yaml:"audio_mixer_latency"`                           // audio mixer latency, must be greater than jitter buffer latency
	PipelineLatency                 time.Duration `yaml:"pipeline_latency"`                              // max latency for the entire pipeline
	RTPMaxAllowedTsDiff             time.Duration `ymal:"rtp_max_allowed_ts_diff"`                       // max allowed PTS discont. for a RTP stream, before applying PTS alignment
	RTPMaxDriftAdjustment           time.Duration `ymal:"rtp_max_drift_adjustment,omitempty"`            // max allowed drift adjustment for a RTP stream
	RTPDriftAdjustmentWindowPercent float64       `ymal:"rtp_drift_adjustment_window_percent,omitempty"` // how much to throttle drift adjustment, 0.0 disables it
	OldPacketThreshold              time.Duration `yaml:"old_packet_threshold,omitempty"`                // syncrhonizer drops packets older than this, 0 to disable packet drops
}

type AudioTempoController struct {
	Enabled        bool    `yaml:"enabled"`         // enable audio tempo adjustments for compensating PTS drift
	AdjustmentRate float64 `yaml:"adjustment_rate"` // rate at which to adjust the tempo to compensate for PTS drift
}

func (c *BaseConfig) InitLogger(serviceName string, values ...interface{}) error {
	_, exists := os.LookupEnv("GST_DEBUG")

	// If GST_DEBUG is not set, use pre-defined values based on logging level
	if !exists {
		var gstDebug []string
		switch c.Logging.Level {
		case logLevelDebug:
			gstDebug = []string{"3"}
		case logLevelInfo, logLevelWarn:
			gstDebug = []string{"2"}
		case logLevelError:
			gstDebug = []string{"1"}
		}
		gstDebug = append(gstDebug,
			"rtmpclient:4",
			"srtlib:1",
		)

		if err := os.Setenv("GST_DEBUG", strings.Join(gstDebug, ",")); err != nil {
			return err
		}
	}

	zl, err := logger.NewZapLogger(c.Logging, logger.WithTee(c.LoggerTee))
	if err != nil {
		return err
	}

	l := zl.WithValues(values...)

	logger.SetLogger(l, serviceName)
	lksdk.SetLogger(medialogutils.NewOverrideLogger(logger.GetLogger().WithComponent("lksdk")))
	return nil
}

func (c *BaseConfig) getLatencyConfig(requestType types.RequestType) LatencyConfig {
	if override, ok := c.LatencyOverrides[requestType]; ok {
		return override
	}
	return c.Latency
}
