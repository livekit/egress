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

package builder

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-gst/go-gst/gst"
	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/encryption"
	"github.com/livekit/egress/pkg/gstreamer"
	"github.com/livekit/egress/pkg/types"
)

const fileTestKeyEnv = "EGRESS_FILE_TEST_AUDIO_KEY"

// requireElement skips the test when a GStreamer plugin is not installed.
func requireElement(t *testing.T, name string) {
	t.Helper()
	initGStreamer(t)
	e, err := gst.NewElement(name)
	if err != nil {
		t.Skipf("gstreamer element %q not available: %v", name, err)
	}
	e.Unref()
}

func setFileTestKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, encryption.KeySize)
	_, err := rand.Read(key)
	require.NoError(t, err)
	t.Setenv(fileTestKeyEnv, base64.StdEncoding.EncodeToString(key))
	return key
}

func audioEncryptionOn() *config.StorageConfig {
	return &config.StorageConfig{
		AudioEncryption: &config.EncryptionConfig{Enabled: true, KeyEnv: fileTestKeyEnv},
	}
}

// buildFile runs BuildFileBin for a file output of the given type.
func buildFile(t *testing.T, ot types.OutputType, sc *config.StorageConfig) (*config.FileConfig, error) {
	t.Helper()
	initGStreamer(t)

	fc := &config.FileConfig{
		LocalFilepath: filepath.Join(t.TempDir(), "rec"),
		StorageConfig: sc,
	}
	fc.OutputType = ot
	p := &config.PipelineConfig{
		Outputs: map[types.EgressType][]config.OutputConfig{types.EgressTypeFile: {fc}},
	}

	pipeline, err := gstreamer.NewPipeline("file-test", 0, false, &gstreamer.Callbacks{})
	require.NoError(t, err)

	_, err = BuildFileBin(pipeline, p)
	if fc.Encryptor != nil {
		t.Cleanup(func() { _ = fc.Encryptor.Close() })
	}
	return fc, err
}

func requireNotCreated(t *testing.T, path string) {
	t.Helper()
	_, err := os.Stat(path)
	require.True(t, os.IsNotExist(err), "%s must not exist before the pipeline starts", path)
}

// With the flag unset or off, the file sink is built exactly as before:
// no encryptor, and nothing is written until the pipeline runs.
func TestBuildFileBin_EncryptionOffIsUnchanged(t *testing.T) {
	requireElement(t, "oggmux")
	setFileTestKey(t)

	for name, sc := range map[string]*config.StorageConfig{
		"nil storage config":        nil,
		"no audio_encryption block": {},
		"enabled=false": {
			AudioEncryption: &config.EncryptionConfig{Enabled: false, KeyEnv: fileTestKeyEnv},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fc, err := buildFile(t, types.OutputTypeOGG, sc)
			require.NoError(t, err)
			require.Nil(t, fc.Encryptor)
			requireNotCreated(t, fc.LocalFilepath)
		})
	}
}

// With the flag on, an OGG output writes through the encryptor: the file at
// LocalFilepath is created immediately and only ever holds ciphertext.
func TestBuildFileBin_EncryptionOnEncryptsOGG(t *testing.T) {
	requireElement(t, "oggmux")
	key := setFileTestKey(t)

	fc, err := buildFile(t, types.OutputTypeOGG, audioEncryptionOn())
	require.NoError(t, err)
	require.NotNil(t, fc.Encryptor)
	require.Positive(t, fc.Encryptor.Fd())

	info, err := os.Stat(fc.LocalFilepath)
	require.NoError(t, err, "encrypted file should exist from the start")
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// An empty recording is a valid encrypted file: header plus tag.
	require.NoError(t, fc.Encryptor.Close())
	f, err := os.Open(fc.LocalFilepath)
	require.NoError(t, err)
	defer f.Close()
	var out bytes.Buffer
	require.NoError(t, encryption.Decrypt(f, &out, key))
	require.Empty(t, out.Bytes())
}

// Only OGG is encrypted. Everything else keeps its filesink and is untouched
// even when the flag is on.
func TestBuildFileBin_EncryptionOnLeavesOtherOutputsAlone(t *testing.T) {
	setFileTestKey(t)

	for _, tc := range []struct {
		ot    types.OutputType
		muxer string
	}{
		{types.OutputTypeMP4, "mp4mux"},
		{types.OutputTypeWebM, "webmmux"},
		{types.OutputTypeMP3, "xingmux"},
	} {
		t.Run(string(tc.ot), func(t *testing.T) {
			requireElement(t, tc.muxer)
			fc, err := buildFile(t, tc.ot, audioEncryptionOn())
			require.NoError(t, err)
			require.Nil(t, fc.Encryptor)
			requireNotCreated(t, fc.LocalFilepath)
		})
	}
}

// A bad key fails the build instead of silently recording in plaintext.
func TestBuildFileBin_EncryptionOnWithoutKeyFails(t *testing.T) {
	requireElement(t, "oggmux")
	t.Setenv(fileTestKeyEnv, "")

	fc, err := buildFile(t, types.OutputTypeOGG, audioEncryptionOn())
	require.Error(t, err)
	require.Nil(t, fc.Encryptor)
	requireNotCreated(t, fc.LocalFilepath)
}
