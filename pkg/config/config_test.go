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
	"context"
	"fmt"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/storage"
)

func TestS3RequestAssumeRoleExternalIDGate(t *testing.T) {
	makeReq := func(externalID string) *livekit.EncodedFileOutput {
		return &livekit.EncodedFileOutput{
			Output: &livekit.EncodedFileOutput_S3{
				S3: &livekit.S3Upload{
					AccessKey:            "ACCESS_KEY",
					Secret:               "SECRET",
					Bucket:               "bucket",
					Region:               "us-east-1",
					AssumeRoleArn:        "arn:aws:iam::123456789012:role/example",
					AssumeRoleExternalId: externalID,
				},
			},
		}
	}

	t.Run("rejects request external_id when flag is false", func(t *testing.T) {
		p := &PipelineConfig{}
		_, err := p.getStorageConfig(makeReq("EXT_ID"))
		require.Error(t, err)
		require.ErrorContains(t, err, "setting assume_role_external_id in the request is disabled for this account")
	})

	t.Run("allows request external_id when flag is true", func(t *testing.T) {
		p := &PipelineConfig{}
		p.S3AllowRequestAssumeRoleExternalID = true
		sc, err := p.getStorageConfig(makeReq("EXT_ID"))
		require.NoError(t, err)
		require.NotNil(t, sc.S3)
		require.Equal(t, "EXT_ID", sc.S3.AssumeRoleExternalID)
	})

	t.Run("allows request external_id matching the server default when flag is false", func(t *testing.T) {
		p := &PipelineConfig{}
		p.S3AssumeRoleArn = "arn:aws:iam::123456789012:role/example"
		p.S3AssumeRoleExternalID = "EXT_ID"
		sc, err := p.getStorageConfig(makeReq("EXT_ID"))
		require.NoError(t, err)
		require.NotNil(t, sc.S3)
		require.Equal(t, "EXT_ID", sc.S3.AssumeRoleExternalID)
	})

	t.Run("rejects request external_id matching the server default with a different ARN when flag is false", func(t *testing.T) {
		p := &PipelineConfig{}
		p.S3AssumeRoleArn = "arn:aws:iam::123456789012:role/configured"
		p.S3AssumeRoleExternalID = "EXT_ID"
		_, err := p.getStorageConfig(makeReq("EXT_ID"))
		require.ErrorContains(t, err, "setting assume_role_external_id in the request is disabled for this account")
	})

	t.Run("rejects request external_id differing from the server default when flag is false", func(t *testing.T) {
		p := &PipelineConfig{}
		p.S3AssumeRoleExternalID = "SERVER_SIDE_EXT_ID"
		_, err := p.getStorageConfig(makeReq("EXT_ID"))
		require.ErrorContains(t, err, "setting assume_role_external_id in the request is disabled for this account")
	})

	t.Run("no rejection when request omits external_id", func(t *testing.T) {
		p := &PipelineConfig{}
		sc, err := p.getStorageConfig(makeReq(""))
		require.NoError(t, err)
		require.NotNil(t, sc.S3)
		require.Equal(t, "", sc.S3.AssumeRoleExternalID)
	})

	t.Run("server-side default external_id still applies when request omits it", func(t *testing.T) {
		p := &PipelineConfig{}
		p.S3AssumeRoleExternalID = "SERVER_SIDE_EXT_ID"
		req := &livekit.EncodedFileOutput{
			Output: &livekit.EncodedFileOutput_S3{
				S3: &livekit.S3Upload{
					AccessKey: "ACCESS_KEY",
					Secret:    "SECRET",
					Bucket:    "bucket",
					Region:    "us-east-1",
				},
			},
		}
		sc, err := p.getStorageConfig(req)
		require.NoError(t, err)
		require.NotNil(t, sc.S3)
		require.Equal(t, "SERVER_SIDE_EXT_ID", sc.S3.AssumeRoleExternalID)
	})
}

func TestS3OperatorAssumeRoleKey(t *testing.T) {
	const configuredArn = "arn:aws:iam::123456789012:role/configured"
	newConfig := func() *PipelineConfig {
		return &PipelineConfig{BaseConfig: BaseConfig{
			S3AssumeRoleKey:        "operator-key",
			S3AssumeRoleSecret:     "operator-secret",
			S3AssumeRoleArn:        configuredArn,
			S3AssumeRoleExternalID: "EXT_ID",
		}}
	}
	makeReq := func(s3 *livekit.S3Upload) *livekit.EncodedFileOutput {
		s3.Bucket = "bucket"
		s3.Region = "us-east-1"
		return &livekit.EncodedFileOutput{Output: &livekit.EncodedFileOutput_S3{S3: s3}}
	}

	t.Run("uses the configured role and external ID", func(t *testing.T) {
		for _, arn := range []string{"", configuredArn} {
			sc, err := newConfig().getStorageConfig(makeReq(&livekit.S3Upload{AssumeRoleArn: arn}))
			require.NoError(t, err)
			require.Equal(t, "operator-key", sc.S3.AccessKey)
			require.Equal(t, configuredArn, sc.S3.AssumeRoleARN)
			require.Equal(t, "EXT_ID", sc.S3.AssumeRoleExternalID)
		}
	})

	t.Run("rejects another role without an external ID", func(t *testing.T) {
		_, err := newConfig().getStorageConfig(makeReq(&livekit.S3Upload{AssumeRoleArn: "arn:aws:iam::111122223333:role/target"}))
		require.ErrorContains(t, err, "setting assume_role_arn in the request is disabled for this account")
	})

	t.Run("rejects a role when none is configured", func(t *testing.T) {
		p := newConfig()
		p.S3AssumeRoleArn = ""
		_, err := p.getStorageConfig(makeReq(&livekit.S3Upload{AssumeRoleArn: "arn:aws:iam::111122223333:role/target"}))
		require.ErrorContains(t, err, "setting assume_role_arn in the request is disabled for this account")
	})

	t.Run("allows a request role when request roles are allowed", func(t *testing.T) {
		p := newConfig()
		p.S3AllowRequestAssumeRoleArn = true
		sc, err := p.getStorageConfig(makeReq(&livekit.S3Upload{AssumeRoleArn: "arn:aws:iam::111122223333:role/target"}))
		require.NoError(t, err)
		require.Equal(t, "arn:aws:iam::111122223333:role/target", sc.S3.AssumeRoleARN)
		require.Equal(t, "EXT_ID", sc.S3.AssumeRoleExternalID)
	})

	t.Run("rejects a request role when only request external IDs are allowed", func(t *testing.T) {
		p := newConfig()
		p.S3AllowRequestAssumeRoleExternalID = true
		_, err := p.getStorageConfig(makeReq(&livekit.S3Upload{
			AssumeRoleArn:        "arn:aws:iam::111122223333:role/target",
			AssumeRoleExternalId: "OTHER_ID",
		}))
		require.ErrorContains(t, err, "setting assume_role_arn in the request is disabled for this account")
	})

	t.Run("allows a request role and external ID when both are allowed", func(t *testing.T) {
		p := newConfig()
		p.S3AllowRequestAssumeRoleArn = true
		p.S3AllowRequestAssumeRoleExternalID = true
		sc, err := p.getStorageConfig(makeReq(&livekit.S3Upload{
			AssumeRoleArn:        "arn:aws:iam::111122223333:role/target",
			AssumeRoleExternalId: "OTHER_ID",
		}))
		require.NoError(t, err)
		require.Equal(t, "arn:aws:iam::111122223333:role/target", sc.S3.AssumeRoleARN)
		require.Equal(t, "OTHER_ID", sc.S3.AssumeRoleExternalID)
	})

	t.Run("rejects a proxy", func(t *testing.T) {
		_, err := newConfig().getStorageConfig(makeReq(&livekit.S3Upload{Proxy: &livekit.ProxyConfig{Url: "http://proxy.example.com:8080"}}))
		require.ErrorContains(t, err, "S3 upload using AssumeRole with a proxy is disabled")
	})

	t.Run("rejects any endpoint when none is configured", func(t *testing.T) {
		for _, endpoint := range []string{
			"https://sts.example.com",
			"http://s3.us-west-2.amazonaws.com",
			"https://my-lb-123.us-west-2.elb.amazonaws.com",
			"https://s3.us-west-2.amazonaws.com",
		} {
			_, err := newConfig().getStorageConfig(makeReq(&livekit.S3Upload{Endpoint: endpoint}))
			require.ErrorContains(t, err, "S3 upload using AssumeRole with an endpoint other than s3_assume_role_endpoint is disabled", endpoint)
		}
	})

	t.Run("uses the configured endpoint", func(t *testing.T) {
		for name, endpoint := range map[string]string{"request sets none": "", "request sets the same": "https://minio.example.com"} {
			p := newConfig()
			p.S3AssumeRoleEndpoint = "https://minio.example.com"
			sc, err := p.getStorageConfig(makeReq(&livekit.S3Upload{Endpoint: endpoint}))
			require.NoError(t, err, name)
			require.Equal(t, "https://minio.example.com", sc.S3.Endpoint, name)
		}
	})

	t.Run("rejects another endpoint when one is configured", func(t *testing.T) {
		p := newConfig()
		p.S3AssumeRoleEndpoint = "https://minio.example.com"
		_, err := p.getStorageConfig(makeReq(&livekit.S3Upload{Endpoint: "https://other.example.com"}))
		require.ErrorContains(t, err, "S3 upload using AssumeRole with an endpoint other than s3_assume_role_endpoint is disabled")
	})

	t.Run("leaves requests with their own key unchanged", func(t *testing.T) {
		sc, err := newConfig().getStorageConfig(makeReq(&livekit.S3Upload{
			AccessKey:     "ACCESS_KEY",
			Secret:        "SECRET",
			AssumeRoleArn: "arn:aws:iam::111122223333:role/target",
			Endpoint:      "https://s3.example.com",
			Proxy:         &livekit.ProxyConfig{Url: "http://proxy.example.com:8080"},
		}))
		require.NoError(t, err)
		require.Equal(t, "ACCESS_KEY", sc.S3.AccessKey)
		require.Equal(t, "arn:aws:iam::111122223333:role/target", sc.S3.AssumeRoleARN)
		require.Equal(t, "", sc.S3.AssumeRoleExternalID)
	})
}

func TestStorageConfigFromRequest(t *testing.T) {
	operator := &StorageConfig{S3: &storage.S3Config{Bucket: "operator-bucket"}}
	p := &PipelineConfig{BaseConfig: BaseConfig{StorageConfig: operator}}

	sc, err := p.getStorageConfig(&livekit.EncodedFileOutput{
		Output: &livekit.EncodedFileOutput_Gcp{Gcp: &livekit.GCPUpload{Bucket: "request-bucket"}},
	})
	require.NoError(t, err)
	require.True(t, sc.FromRequest)

	sc, err = p.getStorageConfig(&livekit.EncodedFileOutput{})
	require.NoError(t, err)
	require.False(t, sc.FromRequest)
	require.False(t, operator.FromRequest)
}

func TestBlockPrivateStorageAddresses(t *testing.T) {
	outputs := map[string]*livekit.EncodedFileOutput{
		"S3": {Output: &livekit.EncodedFileOutput_S3{S3: &livekit.S3Upload{AccessKey: "key", Secret: "secret", Bucket: "bucket"}}},
		"S3 operator assume role key": {Output: &livekit.EncodedFileOutput_S3{S3: &livekit.S3Upload{
			Bucket: "bucket", AssumeRoleArn: "arn:aws:iam::123456789012:role/example",
		}}},
		"GCP":    {Output: &livekit.EncodedFileOutput_Gcp{Gcp: &livekit.GCPUpload{Credentials: "{}", Bucket: "bucket"}}},
		"Azure":  {Output: &livekit.EncodedFileOutput_Azure{Azure: &livekit.AzureBlobUpload{AccountName: "account", AccountKey: "key"}}},
		"AliOSS": {Output: &livekit.EncodedFileOutput_AliOSS{AliOSS: &livekit.AliOSSUpload{AccessKey: "key", Secret: "secret", Bucket: "bucket"}}},
	}
	blocked := func(sc *StorageConfig) bool {
		switch {
		case sc.S3 != nil:
			return sc.S3.BlockPrivateAddresses
		case sc.GCP != nil:
			return sc.GCP.BlockPrivateAddresses
		case sc.Azure != nil:
			return sc.Azure.BlockPrivateAddresses
		case sc.AliOSS != nil:
			return sc.AliOSS.BlockPrivateAddresses
		}
		t.Fatal("no storage")
		return false
	}

	for _, on := range []bool{true, false} {
		operator := &StorageConfig{S3: &storage.S3Config{Bucket: "operator-bucket"}}
		p := &PipelineConfig{BaseConfig: BaseConfig{
			StorageConfig:                operator,
			S3AssumeRoleKey:              "operator-key",
			S3AssumeRoleSecret:           "operator-secret",
			S3AssumeRoleArn:              "arn:aws:iam::123456789012:role/example",
			BlockPrivateStorageAddresses: on,
		}}
		for name, req := range outputs {
			sc, err := p.getStorageConfig(req)
			require.NoError(t, err, name)
			require.Equal(t, on, blocked(sc), name)
		}

		sc, err := p.getStorageConfig(&livekit.EncodedFileOutput{})
		require.NoError(t, err)
		require.False(t, blocked(sc), "operator storage")
	}
}

// Storage from a request without credentials would use the host's own.
func TestBlockPrivateStorageAddressesRequiresCredentials(t *testing.T) {
	keyless := map[string]struct {
		field string
		req   *livekit.EncodedFileOutput
	}{
		"S3 without keys": {"s3 access_key and secret", &livekit.EncodedFileOutput{
			Output: &livekit.EncodedFileOutput_S3{S3: &livekit.S3Upload{Bucket: "bucket"}},
		}},
		"S3 without a secret": {"s3 access_key and secret", &livekit.EncodedFileOutput{
			Output: &livekit.EncodedFileOutput_S3{S3: &livekit.S3Upload{AccessKey: "key", Bucket: "bucket"}},
		}},
		"GCP without credentials": {"gcp credentials", &livekit.EncodedFileOutput{
			Output: &livekit.EncodedFileOutput_Gcp{Gcp: &livekit.GCPUpload{Bucket: "bucket"}},
		}},
	}
	for name, c := range keyless {
		field, req := c.field, c.req
		p := &PipelineConfig{BaseConfig: BaseConfig{BlockPrivateStorageAddresses: true}}
		_, err := p.getStorageConfig(req)
		require.ErrorContains(t, err, "missing or invalid field: "+field)

		p.BlockPrivateStorageAddresses = false
		_, err = p.getStorageConfig(req)
		require.NoError(t, err, name)
	}
}

func TestSegmentNaming(t *testing.T) {
	t.Cleanup(func() {
		_ = os.RemoveAll("conf_test/")
	})

	for _, test := range []struct {
		filenamePrefix               string
		playlistName                 string
		livePlaylistName             string
		expectedStorageDir           string
		expectedPlaylistFilename     string
		expectedLivePlaylistFilename string
		expectedSegmentPrefix        string
	}{
		{
			filenamePrefix: "", playlistName: "playlist", livePlaylistName: "",
			expectedStorageDir: "", expectedPlaylistFilename: "playlist.m3u8", expectedLivePlaylistFilename: "", expectedSegmentPrefix: "playlist",
		},
		{
			filenamePrefix: "", playlistName: "conf_test/playlist", livePlaylistName: "conf_test/live_playlist",
			expectedStorageDir: "conf_test/", expectedPlaylistFilename: "playlist.m3u8", expectedLivePlaylistFilename: "live_playlist.m3u8", expectedSegmentPrefix: "playlist",
		},
		{
			filenamePrefix: "filename", playlistName: "", livePlaylistName: "live_playlist2.m3u8",
			expectedStorageDir: "", expectedPlaylistFilename: "filename.m3u8", expectedLivePlaylistFilename: "live_playlist2.m3u8", expectedSegmentPrefix: "filename",
		},
		{
			filenamePrefix: "filename", playlistName: "playlist", livePlaylistName: "",
			expectedStorageDir: "", expectedPlaylistFilename: "playlist.m3u8", expectedLivePlaylistFilename: "", expectedSegmentPrefix: "filename",
		},
		{
			filenamePrefix: "filename", playlistName: "conf_test/", livePlaylistName: "",
			expectedStorageDir: "conf_test/", expectedPlaylistFilename: "filename.m3u8", expectedLivePlaylistFilename: "", expectedSegmentPrefix: "filename",
		},
		{
			filenamePrefix: "filename", playlistName: "conf_test/playlist", livePlaylistName: "",
			expectedStorageDir: "conf_test/", expectedPlaylistFilename: "playlist.m3u8", expectedLivePlaylistFilename: "", expectedSegmentPrefix: "filename",
		},
		{
			filenamePrefix: "conf_test/", playlistName: "playlist", livePlaylistName: "",
			expectedStorageDir: "conf_test/", expectedPlaylistFilename: "playlist.m3u8", expectedLivePlaylistFilename: "", expectedSegmentPrefix: "playlist",
		},
		{
			filenamePrefix: "conf_test/filename", playlistName: "playlist", livePlaylistName: "",
			expectedStorageDir: "conf_test/", expectedPlaylistFilename: "playlist.m3u8", expectedLivePlaylistFilename: "", expectedSegmentPrefix: "filename",
		},
		{
			filenamePrefix: "conf_test/filename", playlistName: "conf_test/playlist", livePlaylistName: "",
			expectedStorageDir: "conf_test/", expectedPlaylistFilename: "playlist.m3u8", expectedLivePlaylistFilename: "", expectedSegmentPrefix: "filename",
		},
		{
			filenamePrefix: "conf_test_2/filename", playlistName: "conf_test/playlist", livePlaylistName: "",
			expectedStorageDir: "conf_test/", expectedPlaylistFilename: "playlist.m3u8", expectedLivePlaylistFilename: "", expectedSegmentPrefix: "conf_test_2/filename",
		},
	} {
		p := &PipelineConfig{Info: &livekit.EgressInfo{EgressId: "egress_ID"}}
		seg := &livekit.SegmentedFileOutput{
			FilenamePrefix:   test.filenamePrefix,
			PlaylistName:     test.playlistName,
			LivePlaylistName: test.livePlaylistName,
		}
		o, err := p.getSegmentConfig(seg, seg)
		require.NoError(t, err)

		require.Equal(t, test.expectedStorageDir, o.StorageDir)
		require.Equal(t, test.expectedPlaylistFilename, o.PlaylistFilename)
		require.Equal(t, test.expectedLivePlaylistFilename, o.LivePlaylistFilename)
		require.Equal(t, test.expectedSegmentPrefix, o.SegmentPrefix)
	}
}

func TestSegmentProtocol(t *testing.T) {
	for _, test := range []struct {
		protocol                  livekit.SegmentedFileProtocol
		expectedSegmentOutputType types.OutputType
		expectedInitSegment       string
		expectedErr               bool
	}{
		{
			protocol:                  livekit.SegmentedFileProtocol_DEFAULT_SEGMENTED_FILE_PROTOCOL,
			expectedSegmentOutputType: types.OutputTypeTS,
		},
		{
			protocol:                  livekit.SegmentedFileProtocol_HLS_PROTOCOL,
			expectedSegmentOutputType: types.OutputTypeTS,
		},
		{
			protocol:                  livekit.SegmentedFileProtocol_HLS_FMP4_PROTOCOL,
			expectedSegmentOutputType: types.OutputTypeM4S, expectedInitSegment: "playlist_init.mp4",
		},
		{
			protocol: livekit.SegmentedFileProtocol(99), expectedErr: true,
		},
	} {
		p := &PipelineConfig{Info: &livekit.EgressInfo{EgressId: "egress_ID"}}
		seg := &livekit.SegmentedFileOutput{
			PlaylistName: "playlist",
			Protocol:     test.protocol,
		}

		o, err := p.getSegmentConfig(seg, seg)
		if test.expectedErr {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)

		require.Equal(t, types.OutputTypeHLS, o.OutputType)
		require.Equal(t, test.expectedSegmentOutputType, o.SegmentOutputType)
		require.Equal(t, test.expectedInitSegment, o.InitSegmentFilename)
	}
}

func TestSegmentDurationFollowsKeyFrameInterval(t *testing.T) {
	stream := &livekit.StreamOutput{Protocol: livekit.StreamProtocol_RTMP, Urls: []string{"rtmp://localhost/live/key"}}

	for _, test := range []struct {
		keyFrameInterval float64
		segmentDuration  uint32
		expected         int
	}{
		{keyFrameInterval: 0.5, expected: 1},
		{keyFrameInterval: 1.5, expected: 1},
		{keyFrameInterval: 2, expected: 2},
		{keyFrameInterval: 10, segmentDuration: 6, expected: 6},
	} {
		segments := &livekit.SegmentedFileOutput{
			FilenamePrefix:  "segment",
			PlaylistName:    "playlist",
			SegmentDuration: test.segmentDuration,
		}
		newConfig := func() *PipelineConfig {
			p := &PipelineConfig{
				TmpDir:  t.TempDir(),
				Outputs: make(map[types.EgressType][]OutputConfig),
				Info:    &livekit.EgressInfo{EgressId: "egress_ID"},
				Live:    true,
			}
			p.VideoEnabled = true
			p.KeyFrameInterval = test.keyFrameInterval
			return p
		}

		t.Run(fmt.Sprintf("v1 interval %v", test.keyFrameInterval), func(t *testing.T) {
			p := newConfig()
			require.NoError(t, p.updateEncodedOutputs(t.Context(), &livekit.RoomCompositeEgressRequest{
				StreamOutputs:  []*livekit.StreamOutput{stream},
				SegmentOutputs: []*livekit.SegmentedFileOutput{segments},
			}))
			require.Equal(t, test.expected, p.GetSegmentConfig().SegmentDuration)
		})

		t.Run(fmt.Sprintf("v2 interval %v", test.keyFrameInterval), func(t *testing.T) {
			p := newConfig()
			require.NoError(t, p.updateOutputs(t.Context(), &livekit.StartEgressRequest{
				Outputs: []*livekit.Output{
					{Config: &livekit.Output_Stream{Stream: stream}},
					{Config: &livekit.Output_Segments{Segments: segments}},
				},
			}))
			require.Equal(t, test.expected, p.GetSegmentConfig().SegmentDuration)
		})
	}
}

func TestValidateAndUpdateOutputParamsRejectsHLSMP3(t *testing.T) {
	p := &PipelineConfig{
		Outputs: map[types.EgressType][]OutputConfig{
			types.EgressTypeSegments: {
				&SegmentConfig{outputConfig: outputConfig{OutputType: types.OutputTypeHLS}},
			},
		},
	}

	p.AudioEnabled = true
	p.VideoEnabled = false
	p.AudioOutCodec = types.MimeTypeMP3
	p.Info = &livekit.EgressInfo{}

	err := p.validateAndUpdateOutputParams()
	require.Error(t, err)
	require.ErrorContains(t, err, "format application/x-mpegurl incompatible with codec audio/mpeg")
}

func TestValidateAndUpdateOutputParamsRejectsVideoFileMP3(t *testing.T) {
	p := &PipelineConfig{
		Outputs: map[types.EgressType][]OutputConfig{
			types.EgressTypeFile: {
				&FileConfig{outputConfig: outputConfig{OutputType: types.OutputTypeMP3}},
			},
		},
	}

	p.AudioEnabled = true
	p.VideoEnabled = true
	p.AudioOutCodec = types.MimeTypeMP3
	p.VideoOutCodec = types.MimeTypeH264
	p.Info = &livekit.EgressInfo{}

	err := p.validateAndUpdateOutputParams()
	require.Error(t, err)
	require.ErrorContains(t, err, "format audio/mpeg incompatible with codec video/h264")
}

func TestValidateAndUpdateOutputParamsRejectsVideoCodecWithoutAudioCodec(t *testing.T) {
	p := &PipelineConfig{
		Outputs: map[types.EgressType][]OutputConfig{
			types.EgressTypeFile: {
				&FileConfig{outputConfig: outputConfig{OutputType: types.OutputTypeWebM}},
			},
		},
	}

	p.AudioEnabled = false
	p.VideoEnabled = true
	p.VideoOutCodec = types.MimeTypeH264
	p.Info = &livekit.EgressInfo{}

	err := p.validateAndUpdateOutputParams()
	require.Error(t, err)
	require.ErrorContains(t, err, "format video/webm incompatible with codec video/h264")
}

func TestFilenameUTCReplacementIgnoresLocalTimezone(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("test", 5*60*60)
	t.Cleanup(func() { time.Local = local })

	p := &PipelineConfig{}
	p.Info = &livekit.EgressInfo{RoomName: "room"}
	_, replacements := p.getFilenameInfo()

	utc := replacements["{utc}"]
	require.Len(t, utc, len("20060102150405000"))
	parsed, err := time.ParseInLocation("20060102150405", utc[:14], time.UTC)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), parsed, 10*time.Second)
}

func TestPlaceholderValuesStayUnderPrefix(t *testing.T) {
	for _, test := range []struct {
		name string
		keys func(p *PipelineConfig) ([]string, error)
	}{
		{
			name: "file template",
			keys: func(p *PipelineConfig) ([]string, error) {
				o, err := p.getEncodedFileConfig(&livekit.EncodedFileOutput{FileType: livekit.EncodedFileType_MP4, Filepath: "{room_name}"})
				if err != nil {
					return nil, err
				}
				return []string{o.StorageFilepath}, nil
			},
		},
		{
			name: "file default name",
			keys: func(p *PipelineConfig) ([]string, error) {
				o, err := p.getEncodedFileConfig(&livekit.EncodedFileOutput{FileType: livekit.EncodedFileType_MP4})
				if err != nil {
					return nil, err
				}
				return []string{o.StorageFilepath}, nil
			},
		},
		{
			name: "segment playlist template",
			keys: func(p *PipelineConfig) ([]string, error) {
				seg := &livekit.SegmentedFileOutput{PlaylistName: "{room_name}"}
				o, err := p.getSegmentConfig(seg, seg)
				if err != nil {
					return nil, err
				}
				return []string{path.Join(o.StorageDir, o.PlaylistFilename), path.Join(o.StorageDir, o.SegmentPrefix)}, nil
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := &PipelineConfig{Info: &livekit.EgressInfo{
				EgressId: "egress_ID",
				RoomName: "../../p_victim/EG_victim/recording",
			}}
			keys, err := test.keys(p)
			require.NoError(t, err)
			for _, key := range keys {
				require.True(t, strings.HasPrefix(path.Join("p_attacker", key), "p_attacker/"), key)
			}
		})
	}
}

func TestOpusPassthrough(t *testing.T) {
	for _, test := range []struct {
		name     string
		mimeType types.MimeType
		output   types.EgressType
		expected bool
	}{
		{"opus file", types.MimeTypeOpus, types.EgressTypeFile, true},
		{"opus websocket needs pcm", types.MimeTypeOpus, types.EgressTypeWebsocket, false},
		{"pcmu file is encoded to opus", types.MimeTypePCMU, types.EgressTypeFile, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := &PipelineConfig{Passthrough: true, RequestType: types.RequestTypeMedia, Outputs: map[types.EgressType][]OutputConfig{}}
			if test.output == types.EgressTypeFile {
				p.Outputs[test.output] = []OutputConfig{&FileConfig{}}
			} else {
				p.Outputs[test.output] = []OutputConfig{&StreamConfig{}}
			}
			require.Equal(t, test.expected, p.OpusPassthrough(test.mimeType))
		})
	}
}

func TestMediaAudioValidation(t *testing.T) {
	tmpDir := t.TempDir()
	defaultOut := &livekit.Output{Config: &livekit.Output_File{File: &livekit.FileOutput{Filepath: tmpDir + "/out"}}}

	audioAll := &livekit.AudioConfig{CaptureAll: true}
	trackRoute := func(mod func(*livekit.AudioRoute)) *livekit.AudioConfig {
		route := &livekit.AudioRoute{Match: &livekit.AudioRoute_TrackId{TrackId: "TR_audio"}}
		mod(route)
		return &livekit.AudioConfig{Routes: []*livekit.AudioRoute{route}}
	}
	passthrough := &livekit.StartEgressRequest_Preset{Preset: livekit.EncodingOptionsPreset_PASSTHROUGH}

	for _, test := range []struct {
		name     string
		media    *livekit.MediaSource
		preset   *livekit.StartEgressRequest_Preset
		expected string
	}{
		{name: "passthrough route with track name", media: &livekit.MediaSource{Audio: trackRoute(func(r *livekit.AudioRoute) { r.TrackName = "mic" })}, preset: passthrough, expected: "passthrough audio route"},
		{name: "passthrough route with exclude", media: &livekit.MediaSource{Audio: trackRoute(func(r *livekit.AudioRoute) { r.Exclude = true })}, preset: passthrough, expected: "passthrough audio route"},
		{name: "data tracks", media: &livekit.MediaSource{Audio: audioAll, Data: &livekit.DataConfig{CaptureAll: true}}, expected: "media.data"},
		{name: "audio with only excludes", media: &livekit.MediaSource{Audio: trackRoute(func(r *livekit.AudioRoute) { r.Exclude = true })}, expected: "media.audio"},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := &livekit.StartEgressRequest{
				RoomName: "room",
				Source:   &livekit.StartEgressRequest_Media{Media: test.media},
				Outputs:  []*livekit.Output{defaultOut},
			}
			if test.preset != nil {
				req.Encoding = test.preset
			}
			_, err := NewPipelineConfig("tmp_dir: "+tmpDir, &rpc.StartEgressRequest{
				EgressId: "EG_mediaAudioTest",
				Token:    "token",
				WsUrl:    "wss://test",
				Request:  &rpc.StartEgressRequest_Egress{Egress: req},
			})
			require.ErrorContains(t, err, test.expected)
		})
	}
}

func TestMCAPRequestValidation(t *testing.T) {
	tmpDir := t.TempDir()
	mcapOut := &livekit.Output{Config: &livekit.Output_File{File: &livekit.FileOutput{FileType: livekit.EncodedFileType_MCAP, Filepath: tmpDir + "/out.mcap"}}}
	mp4Out := &livekit.Output{Config: &livekit.Output_File{File: &livekit.FileOutput{FileType: livekit.EncodedFileType_MP4, Filepath: tmpDir + "/out.mp4"}}}
	defaultOut := &livekit.Output{Config: &livekit.Output_File{File: &livekit.FileOutput{Filepath: tmpDir + "/out"}}}
	streamOut := &livekit.Output{Config: &livekit.Output_Stream{Stream: &livekit.StreamOutput{Urls: []string{"rtmp://localhost/live/key"}}}}

	videosAll := &livekit.MediaSource_Videos{Videos: &livekit.VideoConfig{CaptureAll: true}}
	audioAll := &livekit.AudioConfig{CaptureAll: true}
	dataAll := &livekit.DataConfig{CaptureAll: true}
	trackRoute := func(mod func(*livekit.AudioRoute)) *livekit.AudioConfig {
		route := &livekit.AudioRoute{Match: &livekit.AudioRoute_TrackId{TrackId: "TR_audio"}}
		mod(route)
		return &livekit.AudioConfig{Routes: []*livekit.AudioRoute{route}}
	}
	passthrough := &livekit.StartEgressRequest_Preset{Preset: livekit.EncodingOptionsPreset_PASSTHROUGH}

	for _, test := range []struct {
		name     string
		media    *livekit.MediaSource
		preset   *livekit.StartEgressRequest_Preset
		outputs  []*livekit.Output
		expected string
	}{
		{name: "data and videos to mcap", media: &livekit.MediaSource{Video: videosAll, Data: dataAll}, outputs: []*livekit.Output{mcapOut}},
		{name: "data only to mcap", media: &livekit.MediaSource{Data: dataAll}, outputs: []*livekit.Output{mcapOut}},
		{name: "data to mp4", media: &livekit.MediaSource{Data: dataAll}, outputs: []*livekit.Output{mp4Out}, expected: "requires an MCAP file output"},
		{name: "data with only excludes", media: &livekit.MediaSource{Data: &livekit.DataConfig{Selectors: []*livekit.DataSelector{{TrackName: "imu", Exclude: true}}}}, outputs: []*livekit.Output{mcapOut}, expected: "media.data"},
		{name: "passthrough data", media: &livekit.MediaSource{Video: &livekit.MediaSource_VideoTrackId{VideoTrackId: "TR_video"}, Data: dataAll}, preset: passthrough, outputs: []*livekit.Output{defaultOut}, expected: "requires an MCAP file output"},
		{name: "videos and audio to mcap", media: &livekit.MediaSource{Video: videosAll, Audio: audioAll}, outputs: []*livekit.Output{mcapOut}},
		{name: "videos with both-channel routes", media: &livekit.MediaSource{Video: videosAll, Audio: trackRoute(func(*livekit.AudioRoute) {})}, outputs: []*livekit.Output{mcapOut}},
		{name: "videos to mp4", media: &livekit.MediaSource{Video: videosAll}, outputs: []*livekit.Output{mp4Out}, expected: "requires an MCAP file output"},
		{name: "mcap with a second output", media: &livekit.MediaSource{Video: videosAll}, outputs: []*livekit.Output{mcapOut, streamOut}, expected: "MCAP must be the only output"},
		{name: "mcap with a single video track", media: &livekit.MediaSource{Video: &livekit.MediaSource_VideoTrackId{VideoTrackId: "TR_video"}}, outputs: []*livekit.Output{mcapOut}},
		{name: "mcap with a left route", media: &livekit.MediaSource{Audio: trackRoute(func(r *livekit.AudioRoute) { r.Channel = livekit.AudioChannel_AUDIO_CHANNEL_LEFT })}, outputs: []*livekit.Output{mcapOut}, expected: "MCAP audio route channel"},
		{name: "passthrough route to mcap", media: &livekit.MediaSource{Audio: trackRoute(func(*livekit.AudioRoute) {})}, preset: passthrough, outputs: []*livekit.Output{mcapOut}},
		{name: "passthrough videos to mcap", media: &livekit.MediaSource{Video: videosAll, Audio: audioAll}, preset: passthrough, outputs: []*livekit.Output{mcapOut}},
		{name: "videos with only excludes", media: &livekit.MediaSource{Video: &livekit.MediaSource_Videos{Videos: &livekit.VideoConfig{Selectors: []*livekit.VideoSelector{{TrackName: "camera", Exclude: true}}}}}, outputs: []*livekit.Output{mcapOut}, expected: "media.videos"},
		{name: "audio with only excludes", media: &livekit.MediaSource{Video: videosAll, Audio: trackRoute(func(r *livekit.AudioRoute) { r.Exclude = true })}, outputs: []*livekit.Output{mcapOut}, expected: "media.audio"},
		{name: "videos selector without a match", media: &livekit.MediaSource{Video: &livekit.MediaSource_Videos{Videos: &livekit.VideoConfig{CaptureAll: true, Selectors: []*livekit.VideoSelector{{Exclude: true}}}}}, outputs: []*livekit.Output{mcapOut}, expected: "media.videos.selectors"},
		{name: "passthrough videos", media: &livekit.MediaSource{Video: videosAll}, preset: passthrough, outputs: []*livekit.Output{defaultOut}, expected: "requires an MCAP file output"},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := &livekit.StartEgressRequest{
				RoomName: "room",
				Source:   &livekit.StartEgressRequest_Media{Media: test.media},
				Outputs:  test.outputs,
			}
			if test.preset != nil {
				req.Encoding = test.preset
			}
			conf, err := NewPipelineConfig("tmp_dir: "+tmpDir, &rpc.StartEgressRequest{
				EgressId: "EG_mcapTest",
				Token:    "token",
				WsUrl:    "wss://test",
				Request:  &rpc.StartEgressRequest_Egress{Egress: req},
			})
			if test.expected == "" {
				require.NoError(t, err)
				// a passthrough flag left set would rewrite the MCAP output type per track
				require.False(t, conf.Passthrough)
			} else {
				require.ErrorContains(t, err, test.expected)
			}
		})
	}
}

// A request without a request time gets the validating service's, and the handler
// config built from the serialized request carries the same value; a set value is kept.
func TestRequestedAtReachesHandler(t *testing.T) {
	tmpDir := t.TempDir()
	service := &ServiceConfig{BaseConfig: BaseConfig{TemplateBase: "http://localhost"}}

	newRequest := func(requestedAt int64) *rpc.StartEgressRequest {
		return &rpc.StartEgressRequest{
			EgressId:    "EG_requestedAtTest",
			RequestedAt: requestedAt,
			Token:       "token",
			WsUrl:       "wss://test",
			Request: &rpc.StartEgressRequest_RoomComposite{
				RoomComposite: &livekit.RoomCompositeEgressRequest{
					RoomName:  "room",
					AudioOnly: true,
					FileOutputs: []*livekit.EncodedFileOutput{{
						Filepath: path.Join(tmpDir, "out.ogg"),
					}},
				},
			},
		}
	}
	handlerRequestedAt := func(t *testing.T, req *rpc.StartEgressRequest) int64 {
		serialized, err := protojson.Marshal(req)
		require.NoError(t, err)
		received := &rpc.StartEgressRequest{}
		require.NoError(t, protojson.Unmarshal(serialized, received))

		p, err := NewPipelineConfig("tmp_dir: "+tmpDir+"\ntemplate_base: http://localhost", received)
		require.NoError(t, err)
		return p.RequestedAt
	}

	t.Run("unset", func(t *testing.T) {
		before := time.Now().UnixNano()
		req := newRequest(0)
		validated, err := GetValidatedPipelineConfig(context.Background(), service, req)
		require.NoError(t, err)
		require.GreaterOrEqual(t, validated.RequestedAt, before)
		require.Equal(t, validated.RequestedAt, handlerRequestedAt(t, req))
	})

	t.Run("set", func(t *testing.T) {
		requestedAt := time.Now().Add(-time.Minute).UnixNano()
		req := newRequest(requestedAt)
		validated, err := GetValidatedPipelineConfig(context.Background(), service, req)
		require.NoError(t, err)
		require.Equal(t, requestedAt, validated.RequestedAt)
		require.Equal(t, requestedAt, handlerRequestedAt(t, req))
	})
}
