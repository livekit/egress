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

package encryption

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, KeySize)
	_, err := rand.Read(k)
	require.NoError(t, err)
	return k
}

func decryptFile(t *testing.T, path string, key []byte) ([]byte, error) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	var out bytes.Buffer
	err = Decrypt(f, &out, key)
	return out.Bytes(), err
}

func TestLoadKey(t *testing.T) {
	const env = "EGRESS_ENC_TEST_KEY"
	valid := testKey(t)

	t.Setenv(env, "")
	_, err := LoadKey(env)
	require.ErrorContains(t, err, "not set")

	t.Setenv(env, "%%%not-base64%%%")
	_, err = LoadKey(env)
	require.ErrorContains(t, err, "base64")

	t.Setenv(env, base64.StdEncoding.EncodeToString(make([]byte, 16)))
	_, err = LoadKey(env)
	require.ErrorContains(t, err, "32 bytes")

	t.Setenv(env, base64.StdEncoding.EncodeToString(valid))
	got, err := LoadKey(env)
	require.NoError(t, err)
	require.Equal(t, valid, got)
}

// writeEncrypted pushes chunks through a FileEncryptor the way fdsink does:
// raw writes to the pipe's file descriptor.
func writeEncrypted(t *testing.T, path string, key []byte, chunks ...[]byte) *FileEncryptor {
	t.Helper()
	e, err := NewFileEncryptor(path, key, nil)
	require.NoError(t, err)
	for _, c := range chunks {
		for len(c) > 0 {
			n, err := syscall.Write(e.Fd(), c)
			require.NoError(t, err)
			c = c[n:]
		}
	}
	return e
}

func TestFileEncryptorRoundTrip(t *testing.T) {
	key := testKey(t)
	path := filepath.Join(t.TempDir(), "rec.ogg")

	// Larger than the pipe buffer, written in uneven pieces.
	plain := bytes.Repeat([]byte("OggS-audio-payload-"), 100_000)
	e := writeEncrypted(t, path, key, plain[:7], plain[7:500_000], plain[500_000:])
	require.NoError(t, e.Close())
	require.NoError(t, e.Close(), "Close must be idempotent")

	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, len(plain)+len(magic)+ivSize+tagSize, len(stored))
	require.False(t, bytes.Contains(stored, []byte("OggS")), "plaintext visible in the file")

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	got, err := decryptFile(t, path, key)
	require.NoError(t, err)
	require.Equal(t, plain, got)
}

func TestFileEncryptorEmpty(t *testing.T) {
	key := testKey(t)
	path := filepath.Join(t.TempDir(), "empty.ogg")
	require.NoError(t, writeEncrypted(t, path, key).Close())

	got, err := decryptFile(t, path, key)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestWriterDoesNotModifyInput(t *testing.T) {
	var out bytes.Buffer
	w, err := NewWriter(&out, testKey(t))
	require.NoError(t, err)
	in := []byte("keep me intact")
	orig := append([]byte(nil), in...)
	_, err = w.Write(in)
	require.NoError(t, err)
	require.Equal(t, orig, in)
}

func TestDecryptRejectsBadFiles(t *testing.T) {
	key := testKey(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "rec.ogg")
	require.NoError(t, writeEncrypted(t, path, key, []byte("some audio bytes")).Close())
	good, err := os.ReadFile(path)
	require.NoError(t, err)

	check := func(name string, data []byte, k []byte) {
		t.Helper()
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, data, 0o600))
		_, err := decryptFile(t, p, k)
		require.Error(t, err, name)
	}

	flipped := append([]byte(nil), good...)
	flipped[len(magic)+ivSize+2] ^= 1
	check("modified-ciphertext", flipped, key)

	badIV := append([]byte(nil), good...)
	badIV[len(magic)+1] ^= 1
	check("modified-header", badIV, key)

	check("truncated", good[:len(good)-5], key)
	check("tag-removed", good[:len(good)-tagSize], key)
	check("too-short", good[:10], key)
	check("wrong-key", good, testKey(t))
}

func TestNewFileEncryptorBadPath(t *testing.T) {
	_, err := NewFileEncryptor(filepath.Join(t.TempDir(), "missing-dir", "rec.ogg"), testKey(t), nil)
	require.Error(t, err)
}

func TestNewFileEncryptorBadKey(t *testing.T) {
	_, err := NewFileEncryptor(filepath.Join(t.TempDir(), "rec.ogg"), []byte("short"), nil)
	require.Error(t, err)
}

// failingFile accepts the header write, then fails like a full disk.
type failingFile struct {
	writes int
	closed bool
}

func (f *failingFile) Write(p []byte) (int, error) {
	f.writes++
	if f.writes > 1 {
		return 0, syscall.ENOSPC
	}
	return len(p), nil
}

func (f *failingFile) Close() error {
	f.closed = true
	return nil
}

// A disk failure mid-recording is reported as soon as it happens (so the
// egress can fail), exactly once, GStreamer's writes never block, and Close
// returns the same error.
func TestFileEncryptorReportsWriteFailureEarly(t *testing.T) {
	f := &failingFile{}
	reported := make(chan error, 4)
	e, err := newFileEncryptor(f, testKey(t), func(err error) { reported <- err })
	require.NoError(t, err)

	// More than a pipe buffer, so a stalled reader would block this loop.
	chunk := make([]byte, 64*1024)
	for i := 0; i < 64; i++ {
		_, err := syscall.Write(e.Fd(), chunk)
		require.NoError(t, err)
	}

	select {
	case err := <-reported:
		require.ErrorIs(t, err, syscall.ENOSPC)
	case <-time.After(5 * time.Second):
		t.Fatal("write failure was not reported before Close")
	}

	require.ErrorIs(t, e.Close(), syscall.ENOSPC)
	require.True(t, f.closed)
	require.Len(t, reported, 0, "onError must be called once")
}
