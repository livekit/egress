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

// Package encryption encrypts a recording as it is written, so plaintext never
// reaches the disk.
//
// File format:
//
//	"LKAE" | 16-byte random IV | AES-256-CTR ciphertext | 32-byte HMAC-SHA256
//
// The HMAC covers everything before it (magic, IV and ciphertext), so any
// change to the file is detected on decrypt. CTR is used because it encrypts a
// stream of unknown length in one pass; AES-GCM cannot, as it needs the whole
// message. The encryption and MAC keys are derived from the one configured key.
package encryption

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"sync"

	"github.com/livekit/psrpc"
)

const (
	// KeySize is the required key length in bytes (AES-256).
	KeySize = 32

	magic   = "LKAE"
	ivSize  = aes.BlockSize
	tagSize = sha256.Size
)

// LoadKey reads the key from the environment variable envVar, which must hold
// a standard base64 string that decodes to exactly KeySize bytes.
func LoadKey(envVar string) ([]byte, error) {
	val := os.Getenv(envVar)
	if val == "" {
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument,
			"encryption key env var %q is not set or is empty; "+
				"set it to a base64-encoded 32-byte key (openssl rand -base64 32)", envVar)
	}

	key, err := base64.StdEncoding.DecodeString(val)
	if err != nil {
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument,
			"encryption key env var %q is not valid base64: %v", envVar, err)
	}
	if len(key) != KeySize {
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument,
			"encryption key must decode to exactly %d bytes, got %d (env var %q)", KeySize, len(key), envVar)
	}
	return key, nil
}

func subkeys(key []byte) (encKey, macKey []byte, err error) {
	if len(key) != KeySize {
		return nil, nil, fmt.Errorf("encryption key must be %d bytes, got %d", KeySize, len(key))
	}
	derive := func(label string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(label))
		return h.Sum(nil)
	}
	return derive("egress-audio-enc"), derive("egress-audio-mac"), nil
}

// Writer encrypts everything written to it and writes the result to dst.
// Close must be called to write the authentication tag.
type Writer struct {
	dst    io.Writer
	stream cipher.Stream
	mac    hash.Hash
}

// NewWriter returns a Writer that writes the header to dst immediately.
func NewWriter(dst io.Writer, key []byte) (*Writer, error) {
	encKey, macKey, err := subkeys(key)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}

	header := make([]byte, len(magic)+ivSize)
	copy(header, magic)
	if _, err = io.ReadFull(rand.Reader, header[len(magic):]); err != nil {
		return nil, err
	}

	w := &Writer{
		dst:    dst,
		stream: cipher.NewCTR(block, header[len(magic):]),
		mac:    hmac.New(sha256.New, macKey),
	}
	w.mac.Write(header)
	if _, err = dst.Write(header); err != nil {
		return nil, err
	}
	return w, nil
}

// Write encrypts p without modifying it.
func (w *Writer) Write(p []byte) (int, error) {
	buf := make([]byte, len(p))
	w.stream.XORKeyStream(buf, p)
	w.mac.Write(buf)
	return w.dst.Write(buf)
}

// Close writes the authentication tag. It does not close dst.
func (w *Writer) Close() error {
	_, err := w.dst.Write(w.mac.Sum(nil))
	return err
}

// FileEncryptor lets GStreamer's fdsink write a recording that ends up on disk
// encrypted. GStreamer writes plaintext into a pipe (Fd); a goroutine encrypts
// it and writes the ciphertext to the file, so the plaintext never touches disk.
type FileEncryptor struct {
	w    *os.File
	done chan error
	once sync.Once
	err  error
}

// NewFileEncryptor creates path (mode 0600) and starts encrypting into it.
//
// If writing to the file fails, onError (which may be nil) is called once, as
// soon as it happens, so the caller can stop the recording instead of finding
// out at Close. Later data is still read and dropped so GStreamer never blocks;
// Close returns the same error.
func NewFileEncryptor(path string, key []byte, onError func(error)) (*FileEncryptor, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return newFileEncryptor(f, key, onError)
}

// newFileEncryptor encrypts into f and closes it when finished.
func newFileEncryptor(f io.WriteCloser, key []byte, onError func(error)) (*FileEncryptor, error) {
	r, w, err := os.Pipe()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	ew, err := NewWriter(f, key)
	if err != nil {
		_ = r.Close()
		_ = w.Close()
		_ = f.Close()
		return nil, err
	}

	e := &FileEncryptor{w: w, done: make(chan error, 1)}
	go func() {
		_, err := io.Copy(ew, r)
		if err != nil {
			if onError != nil {
				onError(err)
			}
			// Keep reading so GStreamer never blocks on a full pipe.
			_, _ = io.Copy(io.Discard, r)
		} else {
			err = ew.Close()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		_ = r.Close()
		e.done <- err
	}()
	return e, nil
}

// Fd is the write end of the pipe, for fdsink's "fd" property.
func (e *FileEncryptor) Fd() int {
	return int(e.w.Fd())
}

// Close ends the stream, waits until the file is complete and returns any
// error hit while encrypting or writing. It is safe to call more than once.
func (e *FileEncryptor) Close() error {
	e.once.Do(func() {
		_ = e.w.Close()
		e.err = <-e.done
	})
	return e.err
}

// Decrypt verifies and decrypts a file written by this package into dst.
// Nothing is written to dst unless the authentication tag is valid.
func Decrypt(src *os.File, dst io.Writer, key []byte) error {
	encKey, macKey, err := subkeys(key)
	if err != nil {
		return err
	}
	st, err := src.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	bodyEnd := size - tagSize
	if bodyEnd < int64(len(magic)+ivSize) {
		return errors.New("encrypted file is too short")
	}

	mac := hmac.New(sha256.New, macKey)
	if _, err = io.Copy(mac, io.NewSectionReader(src, 0, bodyEnd)); err != nil {
		return err
	}
	tag := make([]byte, tagSize)
	if _, err = src.ReadAt(tag, bodyEnd); err != nil {
		return err
	}
	if !hmac.Equal(mac.Sum(nil), tag) {
		return errors.New("authentication failed (wrong key or modified file)")
	}

	header := make([]byte, len(magic)+ivSize)
	if _, err = src.ReadAt(header, 0); err != nil {
		return err
	}
	if string(header[:len(magic)]) != magic {
		return errors.New("not an encrypted egress file")
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return err
	}
	body := io.NewSectionReader(src, int64(len(header)), bodyEnd-int64(len(header)))
	_, err = io.Copy(dst, cipher.StreamReader{S: cipher.NewCTR(block, header[len(magic):]), R: body})
	return err
}
