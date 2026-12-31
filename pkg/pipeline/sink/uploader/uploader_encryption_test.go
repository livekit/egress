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

package uploader

import (
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"
	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/psrpc"
)

func encConf(t *testing.T) (*config.StorageConfig, *age.X25519Identity) {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	return &config.StorageConfig{
		Encryption: &config.EncryptionConfig{Enabled: true, Recipients: []string{id.Recipient().String()}},
	}, id
}

func decryptFile(t *testing.T, path string, id age.Identity) []byte {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	r, err := age.Decrypt(f, id)
	require.NoError(t, err)
	b := make([]byte, 1<<20)
	n, _ := r.Read(b)
	return b[:n]
}

func TestUploadEncrypted(t *testing.T) {
	t.Chdir(t.TempDir())
	plain := []byte("some recording bytes")
	require.NoError(t, os.WriteFile("rec.mp4", plain, 0o644))

	conf, id := encConf(t)
	u, err := New(conf, nil, nil, nil, &config.PipelineConfig{Info: &livekit.EgressInfo{}})
	require.NoError(t, err)

	_, size, err := u.Upload("rec.mp4", "out/rec.mp4", "video/mp4", true)
	require.NoError(t, err)

	// stored under the original name, as ciphertext
	stored, err := os.ReadFile("out/rec.mp4")
	require.NoError(t, err)
	require.EqualValues(t, len(stored), size)
	require.NotContains(t, string(stored), string(plain))
	require.Equal(t, plain, decryptFile(t, "out/rec.mp4", id))

	// plaintext is deleted, and no temp file is left over
	require.NoFileExists(t, "rec.mp4")
	matches, err := filepath.Glob("egress-*.age")
	require.NoError(t, err)
	require.Empty(t, matches)
}

func TestUploadEncryptedKeepsSourceWhenAsked(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("rec.ogg", []byte("x"), 0o644))

	conf, _ := encConf(t)
	u, err := New(conf, nil, nil, nil, nil)
	require.NoError(t, err)

	_, _, err = u.Upload("rec.ogg", "rec.ogg", "audio/ogg", false)
	require.NoError(t, err)
	require.FileExists(t, "rec.ogg")
	matches, _ := filepath.Glob("egress-*.age")
	require.Empty(t, matches)
}

func TestUploadWithoutEncryptionIsUnchanged(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("rec.ogg", []byte("plain"), 0o644))

	for _, c := range []*config.StorageConfig{
		{},
		{Encryption: &config.EncryptionConfig{Enabled: false, Recipients: []string{"ignored"}}},
	} {
		u, err := New(c, nil, nil, nil, nil)
		require.NoError(t, err)
		_, _, err = u.Upload("rec.ogg", "rec.ogg.copy", "audio/ogg", false)
		require.NoError(t, err)
		b, err := os.ReadFile("rec.ogg.copy")
		require.NoError(t, err)
		require.Equal(t, "plain", string(b))
	}
}

func TestUploadFailsClosed(t *testing.T) {
	t.Chdir(t.TempDir())

	conf, _ := encConf(t)
	u, err := New(conf, nil, nil, nil, nil)
	require.NoError(t, err)

	// source can't be read, so nothing should be uploaded
	_, _, err = u.Upload("missing.mp4", "out/missing.mp4", "video/mp4", false)
	require.Error(t, err)
	var perr psrpc.Error
	require.ErrorAs(t, err, &perr)
	require.Equal(t, psrpc.Unavailable, perr.Code(), "must not be Internal: a 500 shuts the server down")
	require.NoDirExists(t, "out")
}

func TestInvalidRecipientRefusesToStart(t *testing.T) {
	for _, recipients := range [][]string{{"bogus"}, nil} {
		_, err := New(&config.StorageConfig{
			Encryption: &config.EncryptionConfig{Enabled: true, Recipients: recipients},
		}, nil, nil, nil, nil)
		require.Error(t, err, "recipients: %v", recipients)
	}
}

func TestBackupOnlyEncryptionStillEncryptsPrimary(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("rec.ogg", []byte("plain"), 0o644))

	backup, id := encConf(t)
	u, err := New(&config.StorageConfig{}, backup, nil, nil, &config.PipelineConfig{Info: &livekit.EgressInfo{}})
	require.NoError(t, err)

	_, _, err = u.Upload("rec.ogg", "out/rec.ogg", "audio/ogg", false)
	require.NoError(t, err)
	require.Equal(t, []byte("plain"), decryptFile(t, "out/rec.ogg", id))
}

func TestPrimaryAndBackupKeysCanBothDecrypt(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("rec.ogg", []byte("plain"), 0o644))

	primary, id1 := encConf(t)
	backup, id2 := encConf(t)
	u, err := New(primary, backup, nil, nil, &config.PipelineConfig{Info: &livekit.EgressInfo{}})
	require.NoError(t, err)

	_, _, err = u.Upload("rec.ogg", "out/rec.ogg", "audio/ogg", false)
	require.NoError(t, err)
	require.Equal(t, []byte("plain"), decryptFile(t, "out/rec.ogg", id1))
	require.Equal(t, []byte("plain"), decryptFile(t, "out/rec.ogg", id2))
}
