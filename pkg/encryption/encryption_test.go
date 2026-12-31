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

package encryption

import (
	"bytes"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/stretchr/testify/require"
)

func TestNewRejectsBadRecipients(t *testing.T) {
	_, err := New(nil)
	require.Error(t, err)
	_, err = New([]string{"not-a-key"})
	require.Error(t, err)
	// a private key is not a recipient
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	_, err = New([]string{id.String()})
	require.Error(t, err)
}

func TestEncryptFileRoundTrip(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	e, err := New([]string{id.Recipient().String()})
	require.NoError(t, err)

	plain := make([]byte, 3<<20+17) // spans several age chunks
	_, err = rand.Read(plain)
	require.NoError(t, err)
	dir := t.TempDir()
	src := filepath.Join(dir, "rec.mp4")
	require.NoError(t, os.WriteFile(src, plain, 0o644))

	dst, err := e.EncryptFile(src)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(dst, Suffix))
	require.True(t, src != dst)
	require.Equal(t, dir, filepath.Dir(dst))

	info, err := os.Stat(dst)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	ct, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.False(t, bytes.Contains(ct, plain[:64]), "plaintext leaked into ciphertext")

	r, err := age.Decrypt(bytes.NewReader(ct), id)
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, plain, got)

	// source is left for the caller's own cleanup
	_, err = os.Stat(src)
	require.NoError(t, err)
}

func TestWrongKeyCannotDecrypt(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	other, _ := age.GenerateX25519Identity()
	e, err := New([]string{id.Recipient().String()})
	require.NoError(t, err)

	src := filepath.Join(t.TempDir(), "a.ogg")
	require.NoError(t, os.WriteFile(src, []byte("secret"), 0o644))
	dst, err := e.EncryptFile(src)
	require.NoError(t, err)
	f, err := os.Open(dst)
	require.NoError(t, err)
	defer f.Close()
	_, err = age.Decrypt(f, other)
	require.Error(t, err)
}

func TestEncryptFileMissingSourceLeavesNothing(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	e, _ := New([]string{id.Recipient().String()})
	dir := t.TempDir()
	_, err := e.EncryptFile(filepath.Join(dir, "missing"))
	require.Error(t, err)
	entries, _ := os.ReadDir(dir)
	require.Empty(t, entries)
}

func TestEncryptFileLongName(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	e, _ := New([]string{id.Recipient().String()})
	src := filepath.Join(t.TempDir(), strings.Repeat("a", 250)+".mp4")
	require.NoError(t, os.WriteFile(src, []byte("x"), 0o644))
	dst, err := e.EncryptFile(src)
	require.NoError(t, err)
	require.NoError(t, os.Remove(dst))
}
