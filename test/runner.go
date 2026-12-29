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

//go:build integration

package test

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/linkdata/deadlock"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/psrpc"

	"github.com/livekit/egress/pkg/config"
)

type Runner struct {
	StartEgress func(ctx context.Context, request *rpc.StartEgressRequest) (*livekit.EgressInfo, error) `yaml:"-"`

	svc             Server           `yaml:"-"`
	client          rpc.EgressClient `yaml:"-"`
	updates         *latestInfo      `yaml:"-"`
	sourceFramerate float64          `yaml:"-"`
	testNumber      int              `yaml:"-"`

	// service config
	*config.ServiceConfig `yaml:",inline"`
	S3Upload              *livekit.S3Upload        `yaml:"-"`
	GCPUpload             *livekit.GCPUpload       `yaml:"-"`
	AzureUpload           *livekit.AzureBlobUpload `yaml:"-"`

	// testing config
	FilePrefix   string `yaml:"file_prefix"`
	RoomName     string `yaml:"room_name"`
	RoomBaseName string `yaml:"-"`
	Dotfiles     bool   `yaml:"dot_files"`
	Short        bool   `yaml:"short"`

	// flagset used to determine which tests to run
	shouldRun uint `yaml:"-"`

	RoomTestsOnly           bool `yaml:"room_only"`
	WebTestsOnly            bool `yaml:"web_only"`
	ParticipantTestsOnly    bool `yaml:"participant_only"`
	TrackCompositeTestsOnly bool `yaml:"track_composite_only"`
	TrackTestsOnly          bool `yaml:"track_only"`
	TemplateTestsOnly       bool `yaml:"template_only"`
	MediaTestsOnly          bool `yaml:"media_only"`
	EdgeCasesOnly           bool `yaml:"edge_cases_only"`

	FileTestsOnly    bool `yaml:"file_only"`
	StreamTestsOnly  bool `yaml:"stream_only"`
	SegmentTestsOnly bool `yaml:"segments_only"`
	ImageTestsOnly   bool `yaml:"images_only"`
	MultiTestsOnly   bool `yaml:"multi_only"`
}

type latestInfo struct {
	deadlock.Mutex
	*livekit.EgressInfo
}

type Server interface {
	StartTemplatesServer(fs.FS) error
	Run() error
	Status() ([]byte, error)
	GetGstPipelineDotFile(string) (string, error)
	IsIdle() bool
	KillAll()
	Shutdown(bool, bool)
	Drain()
}

func NewRunner(t *testing.T) *Runner {
	confString := os.Getenv("EGRESS_CONFIG_STRING")
	if confString == "" {
		confFile := os.Getenv("EGRESS_CONFIG_FILE")
		require.NotEmpty(t, confFile)
		b, err := os.ReadFile(confFile)
		require.NoError(t, err)
		confString = string(b)
	}

	r := &Runner{}
	err := yaml.Unmarshal([]byte(confString), r)
	require.NoError(t, err)

	switch os.Getenv("INTEGRATION_TYPE") {
	case "room":
		r.RoomTestsOnly = true
		r.RoomName = fmt.Sprintf("room-integration-%d", rand.Intn(100))
	case "web":
		r.WebTestsOnly = true
		r.RoomName = fmt.Sprintf("web-integration-%d", rand.Intn(100))
	case "participant":
		r.ParticipantTestsOnly = true
		r.RoomName = fmt.Sprintf("participant-integration-%d", rand.Intn(100))
	case "track_composite":
		r.TrackCompositeTestsOnly = true
		r.RoomName = fmt.Sprintf("track-composite-integration-%d", rand.Intn(100))
	case "track":
		r.TrackTestsOnly = true
		r.RoomName = fmt.Sprintf("track-integration-%d", rand.Intn(100))
	case "template":
		r.TemplateTestsOnly = true
		r.RoomName = fmt.Sprintf("template-integration-%d", rand.Intn(100))
	case "media":
		r.MediaTestsOnly = true
		r.RoomName = fmt.Sprintf("media-integration-%d", rand.Intn(100))
	case "file-room":
		r.shouldRun = runFile | runRoom
		r.RoomName = fmt.Sprintf("file-room-integration-%d", rand.Intn(100))
	case "file-web":
		r.shouldRun = runFile | runWeb | runTemplate
		r.RoomName = fmt.Sprintf("file-web-integration-%d", rand.Intn(100))
	case "file-track":
		r.shouldRun = runFile | runTrackComposite | runTrack
		r.RoomName = fmt.Sprintf("file-track-integration-%d", rand.Intn(100))
	case "file-media":
		r.shouldRun = runFile | runMedia | runParticipant
		r.RoomName = fmt.Sprintf("file-media-integration-%d", rand.Intn(100))
	case "file-mcap-passthrough":
		r.shouldRun = runFile | runMCAPPassthrough
		r.RoomName = fmt.Sprintf("file-mcap-passthrough-integration-%d", rand.Intn(100))
	case "file":
		r.FileTestsOnly = true
		r.RoomName = fmt.Sprintf("file-integration-%d", rand.Intn(100))
	case "stream":
		r.StreamTestsOnly = true
		r.RoomName = fmt.Sprintf("stream-integration-%d", rand.Intn(100))
	case "segments":
		r.SegmentTestsOnly = true
		r.RoomName = fmt.Sprintf("segments-integration-%d", rand.Intn(100))
	case "images":
		r.ImageTestsOnly = true
		r.RoomName = fmt.Sprintf("images-integration-%d", rand.Intn(100))
	case "multi":
		r.MultiTestsOnly = true
		r.RoomName = fmt.Sprintf("multi-integration-%d", rand.Intn(100))
	case "edge":
		r.EdgeCasesOnly = true
		r.RoomName = fmt.Sprintf("edge-integration-%d", rand.Intn(100))
	default:
		if r.RoomName == "" {
			r.RoomName = fmt.Sprintf("egress-integration-%d", rand.Intn(100))
		}
	}

	conf, err := config.NewServiceConfig(confString)
	require.NoError(t, err)

	conf.EnableSyncEngine = true
	conf.EnableTemplateSDK = true
	conf.AudioTempoController.Enabled = true
	conf.AudioTempoController.AdjustmentRate = 0.05
	// short grace so the pulse sink reaper edge case completes quickly
	conf.PulseSinkReapGraceSec = 3
	if conf.ChromeFlags == nil {
		conf.ChromeFlags = make(map[string]interface{})
	}
	conf.ChromeFlags["host-resolver-rules"] = fmt.Sprintf("MAP %s %s", plainHTTPHost, webFixtureAddr())

	r.ServiceConfig = conf

	if conf.ApiKey == "" || conf.ApiSecret == "" || conf.WsUrl == "" {
		t.Fatal("api key, secret, and ws url required")
	}
	if conf.Redis == nil {
		t.Fatal("redis required")
	}

	if s3 := os.Getenv("S3_UPLOAD"); s3 != "" {
		logger.Infow("using s3 uploads")
		r.S3Upload = &livekit.S3Upload{}
		require.NoError(t, json.Unmarshal([]byte(s3), r.S3Upload))
	} else {
		logger.Infow("no s3 config supplied")
	}

	if gcp := os.Getenv("GCP_UPLOAD"); gcp != "" {
		logger.Infow("using gcp uploads")
		r.GCPUpload = &livekit.GCPUpload{}
		require.NoError(t, json.Unmarshal([]byte(gcp), r.GCPUpload))
	} else {
		logger.Infow("no gcp config supplied")
	}

	if azure := os.Getenv("AZURE_UPLOAD"); azure != "" {
		logger.Infow("using azure uploads")
		r.AzureUpload = &livekit.AzureBlobUpload{}
		require.NoError(t, json.Unmarshal([]byte(azure), r.AzureUpload))
	} else {
		logger.Infow("no azure config supplied")
	}

	if r.RoomBaseName == "" {
		r.RoomBaseName = r.RoomName
	}

	if r.shouldRun == 0 {
		r.updateFlagset()
	}

	return r
}

func (r *Runner) StartServer(t *testing.T, svc Server, bus psrpc.MessageBus, templateFs fs.FS) {
	r.svc = svc
	t.Cleanup(func() {
		r.svc.Shutdown(false, true)
	})

	psrpcClient, err := rpc.NewEgressClient(rpc.ClientParams{Bus: bus})
	require.NoError(t, err)
	r.StartEgress = func(ctx context.Context, req *rpc.StartEgressRequest) (*livekit.EgressInfo, error) {
		return psrpcClient.StartEgress(ctx, "", req)
	}

	// start templates handler
	err = r.svc.StartTemplatesServer(templateFs)
	require.NoError(t, err)

	go r.svc.Run()
	time.Sleep(time.Second * 3)

	r.client = psrpcClient
	r.updates = &latestInfo{}

	_, err = newIOTestServer(bus, r.updates)
	require.NoError(t, err)

	// check status
	if r.HealthPort != 0 {
		status := r.getStatus(t)
		require.Len(t, status, 1)
		require.Contains(t, status, "CpuLoad")
	}
}
