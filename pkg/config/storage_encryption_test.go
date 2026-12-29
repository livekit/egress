// Copyright 2024 LiveKit, Inc.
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
	"crypto/rand"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/storage"

	"github.com/livekit/egress/pkg/types"
)

const testKeyEnv = "EGRESS_TEST_ENCRYPTION_KEY"

func setTestKey(t *testing.T) {
	t.Helper()
	k := make([]byte, 32)
	_, err := rand.Read(k)
	require.NoError(t, err)
	t.Setenv(testKeyEnv, base64.StdEncoding.EncodeToString(k))
}

// ---------- ValidateEncryption ----------

func TestValidateEncryption(t *testing.T) {
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))

	cases := []struct {
		name    string
		conf    *StorageConfig
		env     *string // nil = unset
		wantErr string
	}{
		{name: "nil storage config", conf: nil},
		{name: "no encryption block (existing deployments)", conf: &StorageConfig{}},
		{name: "disabled, no key_env", conf: &StorageConfig{AudioEncryption: &EncryptionConfig{Enabled: false}}},
		{name: "disabled, key env missing is fine", conf: &StorageConfig{AudioEncryption: &EncryptionConfig{Enabled: false, KeyEnv: testKeyEnv}}},
		{name: "enabled, empty key_env", conf: &StorageConfig{AudioEncryption: &EncryptionConfig{Enabled: true}}, wantErr: "key_env"},
		{name: "enabled, env unset", conf: &StorageConfig{AudioEncryption: &EncryptionConfig{Enabled: true, KeyEnv: testKeyEnv}}, wantErr: "not set"},
		{name: "enabled, not base64", conf: &StorageConfig{AudioEncryption: &EncryptionConfig{Enabled: true, KeyEnv: testKeyEnv}}, env: strPtr("%%%not-base64%%%"), wantErr: "base64"},
		{name: "enabled, wrong key length", conf: &StorageConfig{AudioEncryption: &EncryptionConfig{Enabled: true, KeyEnv: testKeyEnv}}, env: &short, wantErr: "32 bytes"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != nil {
				t.Setenv(testKeyEnv, *tc.env)
			} else {
				t.Setenv(testKeyEnv, "")
			}
			err := tc.conf.ValidateEncryption()
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}

	t.Run("enabled, valid key", func(t *testing.T) {
		setTestKey(t)
		conf := &StorageConfig{AudioEncryption: &EncryptionConfig{Enabled: true, KeyEnv: testKeyEnv}}
		require.NoError(t, conf.ValidateEncryption())
	})
}

func strPtr(s string) *string { return &s }

// ---------- YAML parsing / backward compatibility ----------

func TestEncryptionYAML(t *testing.T) {
	t.Run("existing config without encryption block parses unchanged", func(t *testing.T) {
		var b BaseConfig
		require.NoError(t, yaml.Unmarshal([]byte(`
storage:
  prefix: rec
  s3:
    bucket: b
    region: us-east-1
`), &b))
		require.NotNil(t, b.StorageConfig)
		require.Nil(t, b.StorageConfig.AudioEncryption)
		require.Equal(t, "rec", b.StorageConfig.Prefix)
		require.Equal(t, "b", b.StorageConfig.S3.Bucket)
		require.NoError(t, b.StorageConfig.ValidateEncryption())
	})

	t.Run("encryption block parses", func(t *testing.T) {
		var b BaseConfig
		require.NoError(t, yaml.Unmarshal([]byte(`
storage:
  audio_encryption:
    enabled: true
    key_env: `+testKeyEnv+`
`), &b))
		require.NotNil(t, b.StorageConfig.AudioEncryption)
		require.True(t, b.StorageConfig.AudioEncryption.Enabled)
		require.Equal(t, testKeyEnv, b.StorageConfig.AudioEncryption.KeyEnv)
	})
}

// ---------- which outputs are encrypted ----------

func TestEncryptsAudio(t *testing.T) {
	on := &StorageConfig{AudioEncryption: &EncryptionConfig{Enabled: true, KeyEnv: testKeyEnv}}
	off := &StorageConfig{AudioEncryption: &EncryptionConfig{Enabled: false, KeyEnv: testKeyEnv}}

	// Only OGG is encrypted, and only when the flag is on.
	require.True(t, on.EncryptsAudio(types.OutputTypeOGG))
	for _, ot := range []types.OutputType{
		types.OutputTypeMP4, types.OutputTypeMP3, types.OutputTypeWebM, types.OutputTypeIVF,
		types.OutputTypeTS, types.OutputTypeHLS, types.OutputTypeJPEG, types.OutputTypeJSON,
		types.OutputTypeUnknownFile,
	} {
		require.False(t, on.EncryptsAudio(ot), ot)
	}

	// Flag off, block absent or no config at all: nothing is encrypted.
	require.False(t, off.EncryptsAudio(types.OutputTypeOGG))
	require.False(t, (&StorageConfig{}).EncryptsAudio(types.OutputTypeOGG))
	require.False(t, (*StorageConfig)(nil).EncryptsAudio(types.OutputTypeOGG))
}

// ---------- NewServiceConfig startup validation ----------

func TestNewServiceConfigEncryption(t *testing.T) {
	t.Run("refuses to start: enabled without key", func(t *testing.T) {
		t.Setenv(testKeyEnv, "")
		_, err := NewServiceConfig(`
storage:
  audio_encryption:
    enabled: true
    key_env: ` + testKeyEnv)
		require.Error(t, err)
	})

	// Only one successful NewServiceConfig call per test binary (it registers
	// global prometheus collectors).
	t.Run("starts normally with no encryption block", func(t *testing.T) {
		conf, err := NewServiceConfig(`
storage:
  s3:
    bucket: b
    region: us-east-1`)
		require.NoError(t, err)
		require.Nil(t, conf.StorageConfig.AudioEncryption)
	})
}

// ---------- getStorageConfig: encryption must follow every storage path ----------

func encOn() *StorageConfig {
	return &StorageConfig{
		Prefix:          "p",
		AudioEncryption: &EncryptionConfig{Enabled: true, KeyEnv: testKeyEnv},
	}
}

func TestGetStorageConfigPropagatesEncryption(t *testing.T) {
	requests := map[string]*livekit.EncodedFileOutput{
		"request s3": {Output: &livekit.EncodedFileOutput_S3{S3: &livekit.S3Upload{
			AccessKey: "a", Secret: "s", Bucket: "b", Region: "us-east-1"}}},
		"request gcp": {Output: &livekit.EncodedFileOutput_Gcp{Gcp: &livekit.GCPUpload{
			Bucket: "b"}}},
		"request azure": {Output: &livekit.EncodedFileOutput_Azure{Azure: &livekit.AzureBlobUpload{
			AccountName: "n", AccountKey: "k", ContainerName: "c"}}},
		"request alioss": {Output: &livekit.EncodedFileOutput_AliOSS{AliOSS: &livekit.AliOSSUpload{
			AccessKey: "a", Secret: "s", Bucket: "b", Endpoint: "e"}}},
		"no request storage (server default)": {},
	}

	for name, req := range requests {
		t.Run("flag on / "+name, func(t *testing.T) {
			p := &PipelineConfig{}
			p.StorageConfig = encOn()
			sc, err := p.getStorageConfig(req)
			require.NoError(t, err)
			require.NotNil(t, sc.AudioEncryption, "encryption setting dropped -> uploads would be plaintext")
			require.True(t, sc.AudioEncryption.Enabled)
			require.Equal(t, testKeyEnv, sc.AudioEncryption.KeyEnv)
			require.Equal(t, "p", sc.Prefix)
		})

		t.Run("flag off / "+name, func(t *testing.T) {
			p := &PipelineConfig{}
			p.StorageConfig = &StorageConfig{Prefix: "p", S3: &storage.S3Config{Bucket: "srv"}}
			sc, err := p.getStorageConfig(req)
			require.NoError(t, err)
			require.Nil(t, sc.AudioEncryption)
		})
	}

	t.Run("no server storage config at all", func(t *testing.T) {
		p := &PipelineConfig{}
		sc, err := p.getStorageConfig(requests["request s3"])
		require.NoError(t, err)
		require.Nil(t, sc.AudioEncryption)
	})
}
