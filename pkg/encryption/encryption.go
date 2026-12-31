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

// Package encryption encrypts finished files with age (https://age-encryption.org) before they are uploaded.
// We only ever get public keys, so egress can lock files but never unlock them.
package encryption

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"filippo.io/age"
)

const (
	// Suffix is only for the temp file; the uploaded object keeps its name.
	Suffix = ".age"
	// ContentType is used instead of the real media type, since the bytes are ciphertext.
	ContentType = "application/octet-stream"
)

type Encryptor struct {
	recipients []age.Recipient
}

// New builds an Encryptor from age public keys (age1...).
func New(recipients []string) (*Encryptor, error) {
	if len(recipients) == 0 {
		return nil, errors.New("at least one recipient is required")
	}
	e := &Encryptor{}
	for _, r := range recipients {
		rec, err := age.ParseX25519Recipient(r)
		if err != nil {
			return nil, fmt.Errorf("invalid recipient: %w", err)
		}
		e.recipients = append(e.recipients, rec)
	}
	return e, nil
}

// EncryptFile writes an encrypted copy of src next to it and returns the path. The caller deletes it.
// If anything fails, the copy is removed.
func (e *Encryptor) EncryptFile(src string) (dst string, err error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()

	out, err := os.CreateTemp(filepath.Dir(src), "egress-*"+Suffix) // not based on src, its name could already be close to the limit
	if err != nil {
		return "", err
	}
	dst = out.Name()
	defer func() {
		if err != nil {
			_ = out.Close()
			_ = os.Remove(dst)
			dst = ""
		}
	}()

	w, err := age.Encrypt(out, e.recipients...)
	if err != nil {
		return "", err
	}
	if _, err = io.Copy(w, in); err != nil {
		return "", err
	}
	if err = w.Close(); err != nil {
		return "", err
	}
	if err = out.Sync(); err != nil {
		return "", err
	}
	return dst, out.Close()
}
