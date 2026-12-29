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

package sink

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/encryption"
	"github.com/livekit/egress/pkg/pipeline/sink/uploader"
	"github.com/livekit/egress/pkg/types"
	"github.com/livekit/protocol/livekit"
)

// These tests run offline. The "bucket" is local storage, which resolves
// storage paths against the working directory, so each test works in its own
// temp dir.

type fileSinkEnv struct {
	root  string // working dir == local storage root
	local string // stands in for the egress temp file
	key   []byte
}

func newFileSinkEnv(t *testing.T) *fileSinkEnv {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)

	tmp := filepath.Join(root, "tmp")
	require.NoError(t, os.MkdirAll(tmp, 0o755))

	key := make([]byte, encryption.KeySize)
	_, err := rand.Read(key)
	require.NoError(t, err)

	return &fileSinkEnv{root: root, local: filepath.Join(tmp, "rec.ogg"), key: key}
}

func (e *fileSinkEnv) sink(t *testing.T, storagePath string, enc *encryption.FileEncryptor) *FileSink {
	t.Helper()
	u, err := uploader.New(nil, nil, nil, nil, nil)
	require.NoError(t, err)

	fc := &config.FileConfig{
		FileInfo:        &livekit.FileInfo{},
		LocalFilepath:   e.local,
		StorageFilepath: storagePath,
		Encryptor:       enc,
	}
	fc.OutputType = types.OutputTypeOGG

	return &FileSink{base: &base{}, FileConfig: fc, Uploader: u, conf: &config.PipelineConfig{}}
}

// writeLikeFdsink pushes data into the encryptor's pipe the way GStreamer's fdsink does.
func writeLikeFdsink(t *testing.T, enc *encryption.FileEncryptor, data []byte) {
	t.Helper()
	for len(data) > 0 {
		n, err := syscall.Write(enc.Fd(), data)
		require.NoError(t, err)
		data = data[n:]
	}
}

func (e *fileSinkEnv) decrypt(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	var out bytes.Buffer
	require.NoError(t, encryption.Decrypt(f, &out, e.key))
	return out.Bytes()
}

var oggLike = append([]byte("OggS\x00\x02"), bytes.Repeat([]byte("audio-payload-"), 5000)...)

// Encryption off: the sink uploads the local file as-is and leaves it in
// place, exactly as it did before the feature existed.
func TestFileSinkCloseWithoutEncryptionIsUnchanged(t *testing.T) {
	e := newFileSinkEnv(t)
	require.NoError(t, os.WriteFile(e.local, oggLike, 0o644))
	s := e.sink(t, "out/rec.ogg", nil)

	require.NoError(t, s.Close())

	stored, err := os.ReadFile(filepath.Join(e.root, "out", "rec.ogg"))
	require.NoError(t, err)
	require.Equal(t, oggLike, stored, "must upload plaintext unchanged")
	require.Equal(t, int64(len(oggLike)), s.FileInfo.Size)

	_, err = os.Stat(e.local)
	require.NoError(t, err, "without encryption the local file is not deleted by Close")
}

// Encryption on: Close finishes the encrypted file, uploads ciphertext, and
// deletes the encrypted temp file once the upload succeeded.
func TestFileSinkCloseUploadsCiphertextAndDeletesTempFile(t *testing.T) {
	e := newFileSinkEnv(t)
	enc, err := encryption.NewFileEncryptor(e.local, e.key, nil)
	require.NoError(t, err)
	s := e.sink(t, "out/rec.ogg", enc)

	// Written right before Close with no pause: Close must wait for the
	// encryptor to flush, or the upload would read a partial file.
	writeLikeFdsink(t, enc, oggLike)
	require.NoError(t, s.Close())

	storedPath := filepath.Join(e.root, "out", "rec.ogg")
	stored, err := os.ReadFile(storedPath)
	require.NoError(t, err)
	require.False(t, bytes.Contains(stored, []byte("OggS")), "plaintext in uploaded object")
	require.Equal(t, e.decrypt(t, storedPath), oggLike)
	require.Equal(t, int64(len(oggLike)+52), s.FileInfo.Size, "size is of the ciphertext: header + data + tag")

	_, err = os.Stat(e.local)
	require.True(t, os.IsNotExist(err), "encrypted temp file must be deleted after a successful upload")
}

// A failed upload keeps the encrypted temp file (the only copy), and no
// plaintext appears anywhere.
func TestFileSinkCloseKeepsCiphertextWhenUploadFails(t *testing.T) {
	e := newFileSinkEnv(t)

	// "blocker" is a regular file, so local storage cannot create "blocker/".
	require.NoError(t, os.WriteFile(filepath.Join(e.root, "blocker"), []byte("x"), 0o644))

	enc, err := encryption.NewFileEncryptor(e.local, e.key, nil)
	require.NoError(t, err)
	s := e.sink(t, "blocker/rec.ogg", enc)

	writeLikeFdsink(t, enc, oggLike)
	require.Error(t, s.Close())

	require.False(t, fileContains(t, e.local, []byte("OggS")), "plaintext found in the temp file")
	require.Equal(t, e.decrypt(t, e.local), oggLike, "the encrypted temp file must survive a failed upload intact")
}

func fileContains(t *testing.T, path string, needle []byte) bool {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return bytes.Contains(b, needle)
}
