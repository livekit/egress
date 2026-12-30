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

package config

import (
	"testing"

	"filippo.io/age"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
)

func TestStorageEncryptionConfig(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	pub := id.Recipient().String()

	on := func(recipients ...string) *StorageConfig {
		return &StorageConfig{Encryption: &EncryptionConfig{Enabled: true, Recipients: recipients}}
	}

	// off by default, and a disabled block needs no recipients
	var unset *StorageConfig
	require.NoError(t, unset.ValidateEncryption())
	require.NoError(t, (&StorageConfig{}).ValidateEncryption())
	require.NoError(t, (&StorageConfig{Encryption: &EncryptionConfig{Recipients: []string{"ignored"}}}).ValidateEncryption())
	require.NoError(t, on(pub).ValidateEncryption())

	// enabled without a usable recipient must not start, rather than upload plaintext
	require.Error(t, on().ValidateEncryption())
	require.Error(t, on("nonsense").ValidateEncryption())
	require.Error(t, on(id.String()).ValidateEncryption()) // a private key is not a recipient
}

func TestRequestStorageKeepsEncryption(t *testing.T) {
	enc := &EncryptionConfig{Enabled: true, Recipients: []string{"age1x"}}
	p := &PipelineConfig{
		BaseConfig: BaseConfig{StorageConfig: &StorageConfig{Encryption: enc}},
		Info:       &livekit.EgressInfo{},
	}

	sc, err := p.getStorageConfig(&livekit.EncodedFileOutput{
		Output: &livekit.EncodedFileOutput_S3{S3: &livekit.S3Upload{Bucket: "b", AccessKey: "k", Secret: "s"}},
	})
	require.NoError(t, err)
	require.True(t, sc.FromRequest)
	require.Same(t, enc, sc.Encryption, "request-supplied storage must not drop the operator's encryption")

	// a request that supplies no storage uses the configured one as is
	sc, err = p.getStorageConfig(&livekit.EncodedFileOutput{})
	require.NoError(t, err)
	require.Same(t, enc, sc.Encryption)
}
