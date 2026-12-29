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
	"time"

	"github.com/livekit/protocol/egress"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/storage"

	"github.com/livekit/egress/pkg/encryption"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/egress/pkg/types"
)

// EncryptionConfig configures client-side encryption of audio-only recordings
// (OGG file output).
//
// Why this exists: egress writes recordings to its temp directory and then
// uploads them, so a recording is normally readable in plaintext on the egress
// host's disk and in the bucket. With Enabled set, the audio is encrypted as
// GStreamer produces it, so plaintext never touches the temp directory and
// only ciphertext is uploaded. The encrypted temp file is deleted after a
// successful upload.
//
// Enabled is false by default: with it unset, or the block absent, egress
// behaves exactly as before. Outputs that contain video, images and segments
// are never encrypted, and are written and uploaded as before.
//
// The key is not stored by egress. It is read from the environment variable
// named by KeyEnv as a base64-encoded 32-byte key.
//
//	storage:
//	  audio_encryption:
//	    enabled: true
//	    key_env: EGRESS_AUDIO_ENCRYPTION_KEY  # openssl rand -base64 32
type EncryptionConfig struct {
	// Enabled turns audio encryption on. Default false.
	Enabled bool `yaml:"enabled"`

	// KeyEnv names the environment variable holding the key. Required when Enabled.
	KeyEnv string `yaml:"key_env"`
}

type StorageConfig struct {
	Prefix               string `yaml:"prefix"` // prefix applied to all filenames
	GeneratePresignedUrl bool   `yaml:"generate_presigned_url"`

	// AudioEncryption is off by default; existing deployments are unaffected
	// when this block is absent.
	AudioEncryption *EncryptionConfig `yaml:"audio_encryption,omitempty"`

	S3     *storage.S3Config     `yaml:"s3"`     // upload to s3
	Azure  *storage.AzureConfig  `yaml:"azure"`  // upload to azure
	GCP    *storage.GCPConfig    `yaml:"gcp"`    // upload to gcp
	AliOSS *storage.AliOSSConfig `yaml:"alioss"` // upload to aliyun
	OCI    *storage.OCIConfig    `yaml:"oci"`    // upload to oracle

	// FromRequest is set for storage supplied in the egress request; storage from the config file belongs to the operator.
	FromRequest bool `yaml:"-"`
}

// ValidateEncryption checks the audio_encryption block at startup: when it is
// enabled, key_env must name an environment variable holding a valid key.
// It is a no-op when the block is absent or disabled.
func (c *StorageConfig) ValidateEncryption() error {
	if c == nil || c.AudioEncryption == nil || !c.AudioEncryption.Enabled {
		return nil
	}
	if c.AudioEncryption.KeyEnv == "" {
		return errors.ErrInvalidInput(
			"storage.audio_encryption.key_env (required when audio_encryption is enabled)")
	}
	_, err := encryption.LoadKey(c.AudioEncryption.KeyEnv)
	return err
}

// EncryptsAudio reports whether an output of the given type is written
// encrypted. Only OGG (audio-only) is supported: its muxer writes forward-only,
// so the stream can be encrypted without seeking. MP3 (xingmux) and MP4/WebM
// seek back to patch their headers, so they are left unchanged.
func (c *StorageConfig) EncryptsAudio(t types.OutputType) bool {
	return c != nil && c.AudioEncryption != nil && c.AudioEncryption.Enabled && t == types.OutputTypeOGG
}

func (p *PipelineConfig) getStorageConfig(req egress.UploadRequest) (*StorageConfig, error) {
	sc := &StorageConfig{FromRequest: true}
	if p.StorageConfig != nil {
		sc.Prefix = p.StorageConfig.Prefix
		sc.GeneratePresignedUrl = p.StorageConfig.GeneratePresignedUrl
		// Keep the server-wide setting for requests that bring their own bucket,
		// so they are not silently exempt.
		sc.AudioEncryption = p.StorageConfig.AudioEncryption
	}

	if s3 := req.GetS3(); s3 != nil {
		if s3.AssumeRoleExternalId != "" {
			// a matching external ID is only accepted for the configured role, so it can't be paired with an arbitrary ARN
			idMatches := s3.AssumeRoleExternalId == p.S3AssumeRoleExternalID
			arnMatches := s3.AssumeRoleArn == "" || s3.AssumeRoleArn == p.S3AssumeRoleArn
			if !idMatches || !arnMatches {
				if !p.S3AllowRequestAssumeRoleExternalID {
					return nil, errors.ErrFeatureDisabled("setting assume_role_external_id in the request")
				}
				logger.Infow("request assume_role_external_id or assume_role_arn differs from configured default",
					"egressID", p.Info.GetEgressId(),
					"externalIDDiffers", !idMatches,
					"arnDiffers", !arnMatches,
				)
			}
		}
		sc.S3 = &storage.S3Config{
			AccessKey:             s3.AccessKey,
			Secret:                s3.Secret,
			SessionToken:          s3.SessionToken,
			AssumeRoleARN:         s3.AssumeRoleArn,
			AssumeRoleExternalID:  s3.AssumeRoleExternalId,
			Region:                s3.Region,
			Endpoint:              s3.Endpoint,
			Bucket:                s3.Bucket,
			ForcePathStyle:        s3.ForcePathStyle,
			Metadata:              s3.Metadata,
			Tagging:               s3.Tagging,
			ContentDisposition:    s3.ContentDisposition,
			BlockPrivateAddresses: p.BlockPrivateStorageAddresses,
		}
		if p.StorageConfig != nil && p.StorageConfig.S3 != nil {
			sc.S3.MaxRetries = p.StorageConfig.S3.MaxRetries
			sc.S3.MaxRetryDelay = p.StorageConfig.S3.MaxRetryDelay
			sc.S3.MinRetryDelay = p.StorageConfig.S3.MinRetryDelay
		}

		if sc.S3.AssumeRoleARN == "" {
			sc.S3.AssumeRoleARN = p.S3AssumeRoleArn
			sc.S3.AssumeRoleExternalID = p.S3AssumeRoleExternalID
		}

		if sc.S3.AssumeRoleARN != "" && sc.S3.AccessKey == "" {
			if p.S3AssumeRoleKey == "" {
				return nil, errors.ErrFeatureDisabled("S3 upload using AssumeRole")
			}
			// the operator's key only assumes the configured role, with the configured external ID, unless allowed otherwise
			if sc.S3.AssumeRoleARN != p.S3AssumeRoleArn && !p.S3AllowRequestAssumeRoleArn {
				logger.Infow("request assume_role_arn differs from configured default",
					"egressID", p.Info.GetEgressId(),
					"requestArn", sc.S3.AssumeRoleARN,
					"configuredArn", p.S3AssumeRoleArn,
				)
				return nil, errors.ErrFeatureDisabled("setting assume_role_arn in the request")
			}
			if !p.S3AllowRequestAssumeRoleExternalID {
				sc.S3.AssumeRoleExternalID = p.S3AssumeRoleExternalID
			}
			// the AssumeRole call goes out on the S3 client's endpoint and proxy, so only the configured endpoint may receive it
			if s3.GetProxy().GetUrl() != "" {
				return nil, errors.ErrFeatureDisabled("S3 upload using AssumeRole with a proxy")
			}
			if sc.S3.Endpoint != "" && sc.S3.Endpoint != p.S3AssumeRoleEndpoint {
				return nil, errors.ErrFeatureDisabled("S3 upload using AssumeRole with an endpoint other than s3_assume_role_endpoint")
			}
			sc.S3.Endpoint = p.S3AssumeRoleEndpoint
			// If an AssummedRole is set but not any AccessKey, default to using the one from conf. This is useful for uploading to S3
			// using an external account.
			sc.S3.AccessKey = p.S3AssumeRoleKey
			sc.S3.Secret = p.S3AssumeRoleSecret
		}

		// Without both, the SDK would use this host's own credentials.
		if p.BlockPrivateStorageAddresses && (sc.S3.AccessKey == "" || sc.S3.Secret == "") {
			return nil, errors.ErrInvalidInput("s3 access_key and secret")
		}

		if s3.Proxy != nil {
			sc.S3.ProxyConfig = &storage.ProxyConfig{
				URL:      s3.Proxy.Url,
				Username: s3.Proxy.Username,
				Password: s3.Proxy.Password,
			}
		}
		if sc.S3.MaxRetries == 0 {
			sc.S3.MaxRetries = 5
		}
		if sc.S3.MaxRetryDelay == 0 {
			sc.S3.MaxRetryDelay = time.Second * 5
		}
		if sc.S3.MinRetryDelay == 0 {
			sc.S3.MinRetryDelay = time.Millisecond * 100
		}
		return sc, nil
	}

	if gcp := req.GetGcp(); gcp != nil {
		// Without credentials, the SDK would use this host's own.
		if p.BlockPrivateStorageAddresses && gcp.Credentials == "" {
			return nil, errors.ErrInvalidInput("gcp credentials")
		}
		sc.GCP = &storage.GCPConfig{
			CredentialsJSON:       gcp.Credentials,
			Bucket:                gcp.Bucket,
			BlockPrivateAddresses: p.BlockPrivateStorageAddresses,
		}
		if gcp.Proxy != nil {
			sc.GCP.ProxyConfig = &storage.ProxyConfig{
				URL:      gcp.Proxy.Url,
				Username: gcp.Proxy.Username,
				Password: gcp.Proxy.Password,
			}
		}
		return sc, nil
	}

	if azure := req.GetAzure(); azure != nil {
		sc.Azure = &storage.AzureConfig{
			AccountName:           azure.AccountName,
			AccountKey:            azure.AccountKey,
			ContainerName:         azure.ContainerName,
			BlockPrivateAddresses: p.BlockPrivateStorageAddresses,
		}
		return sc, nil
	}

	if ali := req.GetAliOSS(); ali != nil {
		sc.AliOSS = &storage.AliOSSConfig{
			AccessKey:             ali.AccessKey,
			Secret:                ali.Secret,
			Endpoint:              ali.Endpoint,
			Bucket:                ali.Bucket,
			BlockPrivateAddresses: p.BlockPrivateStorageAddresses,
		}
		return sc, nil
	}

	sc = p.StorageConfig
	if p.DisallowLocalStorage && (sc == nil || sc.IsLocal()) {
		return nil, errors.ErrInvalidInput("output")
	}

	return sc, nil
}

func (c *StorageConfig) IsLocal() bool {
	return c.S3 == nil && c.GCP == nil && c.Azure == nil && c.AliOSS == nil && c.OCI == nil
}

// resolveStorageConfig returns the first non-nil StorageConfig from the chain:
// per-output override -> request-level default.
// Server config fallback is handled by getStorageConfig when result is nil.
func resolveStorageConfig(outputStorage, requestStorage *livekit.StorageConfig) *livekit.StorageConfig {
	if outputStorage != nil {
		return outputStorage
	}
	return requestStorage
}
