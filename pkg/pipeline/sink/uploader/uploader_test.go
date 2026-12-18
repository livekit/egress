package uploader

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/egress/pkg/config"
	"github.com/livekit/egress/pkg/errors"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/netguard"
	"github.com/livekit/storage"
)

func TestUploader(t *testing.T) {
	key := os.Getenv("AWS_ACCESS_KEY")
	secret := os.Getenv("AWS_SECRET")
	region := os.Getenv("AWS_REGION")
	bucket := os.Getenv("AWS_BUCKET")
	if key == "" || secret == "" || region == "" || bucket == "" {
		t.Skip("uploads to a real bucket; set AWS_ACCESS_KEY, AWS_SECRET, AWS_REGION and AWS_BUCKET to run")
	}

	primary := &config.StorageConfig{
		S3: &storage.S3Config{
			AccessKey: "nonsense",
			Secret:    "public",
			Region:    "us-east-1",
			Bucket:    "fake-bucket",
		},
	}
	backup := &config.StorageConfig{
		Prefix: "testProject",
		S3: &storage.S3Config{
			AccessKey: key,
			Secret:    secret,
			Region:    region,
			Bucket:    bucket,
		},
		GeneratePresignedUrl: true,
	}

	info := &livekit.EgressInfo{}
	u, err := New(primary, backup, nil, nil, &config.PipelineConfig{Info: info})
	require.NoError(t, err)

	filepath := "uploader_test.go"
	storagePath := "uploader_test.go"

	location, size, err := u.Upload(filepath, storagePath, "text/plain", false)
	require.NoError(t, err)

	require.NotZero(t, size)
	require.NotEmpty(t, location)
	require.True(t, info.BackupStorageUsed)

	response, err := http.Get(location)
	require.NoError(t, err)
	defer response.Body.Close()

	require.Equal(t, http.StatusOK, response.StatusCode)
	b, err := io.ReadAll(response.Body)
	require.NoError(t, err)

	require.True(t, strings.HasPrefix(string(b), "package uploader"))
}

func TestHasCustomEndpoint(t *testing.T) {
	ociKey := ociPrivateKeyPEM(t)
	// Namespace and the api key fields keep NewOCI off the network and off ~/.oci/config.
	ociConf := func(endpoint string) *storage.OCIConfig {
		return &storage.OCIConfig{
			TenancyOCID: "ocid1.tenancy.oc1..tenancy",
			UserOCID:    "ocid1.user.oc1..user",
			Fingerprint: "aa:bb:cc",
			PrivateKey:  ociKey,
			Region:      "us-ashburn-1",
			Namespace:   "testnamespace",
			Bucket:      "fake-bucket",
			Endpoint:    endpoint,
		}
	}

	cases := []struct {
		name string
		conf *config.StorageConfig
		want bool
	}{
		{
			name: "s3 without endpoint",
			conf: &config.StorageConfig{S3: &storage.S3Config{Region: "us-east-1", Bucket: "b"}},
			want: false,
		},
		{
			name: "s3 with endpoint",
			conf: &config.StorageConfig{S3: &storage.S3Config{Region: "us-east-1", Bucket: "b", Endpoint: "https://minio.example.com"}},
			want: true,
		},
		{
			name: "alioss without endpoint",
			conf: &config.StorageConfig{AliOSS: &storage.AliOSSConfig{Bucket: "fake-bucket"}},
			want: false,
		},
		{
			name: "alioss with endpoint",
			conf: &config.StorageConfig{AliOSS: &storage.AliOSSConfig{Bucket: "fake-bucket", Endpoint: "oss-cn-hangzhou.aliyuncs.com"}},
			want: true,
		},
		{
			name: "oci without endpoint",
			conf: &config.StorageConfig{OCI: ociConf("")},
			want: false,
		},
		{
			name: "oci with endpoint",
			conf: &config.StorageConfig{OCI: ociConf("objectstorage.us-ashburn-1.oraclecloud.com")},
			want: true,
		},
		{
			name: "azure",
			conf: &config.StorageConfig{Azure: &storage.AzureConfig{AccountName: "n", AccountKey: "a2V5", ContainerName: "c"}},
			want: false,
		},
		{
			name: "local",
			conf: &config.StorageConfig{},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := getUploader(tc.conf)
			require.NoError(t, err)
			require.Equal(t, tc.want, s.hasCustomEndpoint)
		})
	}
}

// NewOCI parses the key while building the client, so a placeholder PEM won't do.
func ociPrivateKeyPEM(t *testing.T) string {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
}

func TestUploadErrorHasStatusCode(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
	}{
		{"forbidden", http.StatusForbidden},
		{"internal server error", http.StatusInternalServerError},
		{"unknown origin error", 520},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.statusCode)
			}))
			defer server.Close()

			primary := &config.StorageConfig{
				S3: &storage.S3Config{
					AccessKey:      "test",
					Secret:         "test",
					Region:         "us-east-1",
					Bucket:         "test-bucket",
					Endpoint:       server.URL,
					ForcePathStyle: true,
					MaxRetries:     1,
				},
			}

			u, err := New(primary, nil, nil, nil, &config.PipelineConfig{Info: &livekit.EgressInfo{}})
			require.NoError(t, err)

			_, _, err = u.Upload("uploader_test.go", "uploader_test.go", "text/plain", false)
			require.Error(t, err)

			var statusErr *storage.ErrorWithStatusCode
			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, tc.statusCode, statusErr.StatusCode)
			require.True(t, errors.IsDestinationError(err))
		})
	}
}

// Backup storage is operator-owned, so its failures are never destination errors.
func TestBackupUploadErrorIsNotDestinationError(t *testing.T) {
	newStatusServer := func(statusCode int) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(statusCode)
		}))
		t.Cleanup(server.Close)
		return server
	}
	s3Config := func(endpoint string) *config.StorageConfig {
		return &config.StorageConfig{
			S3: &storage.S3Config{
				AccessKey:      "test",
				Secret:         "test",
				Region:         "us-east-1",
				Bucket:         "test-bucket",
				Endpoint:       endpoint,
				ForcePathStyle: true,
				MaxRetries:     1,
			},
		}
	}

	primary := s3Config(newStatusServer(http.StatusServiceUnavailable).URL)
	backup := s3Config(newStatusServer(http.StatusInternalServerError).URL)

	t.Run("primary and backup fail", func(t *testing.T) {
		u, err := New(primary, backup, nil, nil, &config.PipelineConfig{Info: &livekit.EgressInfo{}})
		require.NoError(t, err)

		_, _, err = u.Upload("uploader_test.go", "uploader_test.go", "text/plain", false)
		require.Error(t, err)
		require.False(t, errors.IsDestinationError(err))
	})

	t.Run("backup fails after primary failover", func(t *testing.T) {
		u, err := New(primary, backup, nil, nil, &config.PipelineConfig{Info: &livekit.EgressInfo{}})
		require.NoError(t, err)
		u.primaryFailed.Store(true)

		_, _, err = u.Upload("uploader_test.go", "uploader_test.go", "text/plain", false)
		require.Error(t, err)
		require.False(t, errors.IsDestinationError(err))
	})
}

// The egress error code decides who a failure is charged to: 4xx to the requester, 5xx to the service.
func TestStorageFailureErrorCode(t *testing.T) {
	statusServer := func(statusCode int) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(statusCode)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	s3Config := func(endpoint string, fromRequest bool) *config.StorageConfig {
		return &config.StorageConfig{
			FromRequest: fromRequest,
			S3: &storage.S3Config{
				AccessKey:      "test",
				Secret:         "test",
				Region:         "us-east-1",
				Bucket:         "test-bucket",
				Endpoint:       endpoint,
				ForcePathStyle: true,
				MaxRetries:     1,
			},
		}
	}
	// NewGCP rejects credentials JSON with no type without touching the network.
	badGCPConfig := func(fromRequest bool) *config.StorageConfig {
		return &config.StorageConfig{
			FromRequest: fromRequest,
			GCP:         &storage.GCPConfig{Bucket: "test-bucket", CredentialsJSON: "{}"},
		}
	}

	cases := []struct {
		name          string
		primary       *config.StorageConfig
		backup        *config.StorageConfig
		primaryFailed bool
		want          int32
	}{
		{
			name:    "request storage rejects upload",
			primary: s3Config(statusServer(http.StatusForbidden), true),
			want:    http.StatusBadRequest,
		},
		{
			name:    "request storage provider outage",
			primary: s3Config(statusServer(http.StatusServiceUnavailable), true),
			want:    http.StatusBadRequest,
		},
		{
			name:    "operator storage rejects upload",
			primary: s3Config(statusServer(http.StatusForbidden), false),
			want:    http.StatusServiceUnavailable,
		},
		{
			name:    "backup fails after request storage fails",
			primary: s3Config(statusServer(http.StatusForbidden), true),
			backup:  s3Config(statusServer(http.StatusInternalServerError), false),
			want:    http.StatusServiceUnavailable,
		},
		{
			name:          "backup fails after failover",
			primary:       s3Config(statusServer(http.StatusForbidden), true),
			backup:        s3Config(statusServer(http.StatusInternalServerError), false),
			primaryFailed: true,
			want:          http.StatusServiceUnavailable,
		},
		{
			name:    "request storage client setup fails",
			primary: badGCPConfig(true),
			want:    http.StatusBadRequest,
		},
		{
			name:    "operator storage client setup fails",
			primary: badGCPConfig(false),
			want:    http.StatusServiceUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := New(tc.primary, tc.backup, nil, nil, &config.PipelineConfig{Info: &livekit.EgressInfo{}})
			if err == nil {
				u.primaryFailed.Store(tc.primaryFailed)
				_, _, err = u.Upload("uploader_test.go", "uploader_test.go", "text/plain", false)
			}
			require.Error(t, err)

			info := &livekit.EgressInfo{}
			info.SetFailed(err)
			require.Equal(t, tc.want, info.ErrorCode, "error: %v", err)
		})
	}
}

// Request storage on an internal address is refused at once, as the requester's
// error.
func TestUploadToBlockedRequestStorage(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
	}))
	t.Cleanup(server.Close)

	u, err := New(&config.StorageConfig{
		FromRequest: true,
		S3: &storage.S3Config{
			AccessKey:             "test",
			Secret:                "test",
			Region:                "us-east-1",
			Bucket:                "test-bucket",
			Endpoint:              server.URL,
			ForcePathStyle:        true,
			MaxRetries:            5,
			BlockPrivateAddresses: true,
		},
	}, nil, nil, nil, &config.PipelineConfig{Info: &livekit.EgressInfo{}})
	require.NoError(t, err)

	start := time.Now()
	_, _, err = u.Upload("uploader_test.go", "uploader_test.go", "text/plain", false)
	require.ErrorIs(t, err, netguard.ErrBlockedAddress)
	require.Less(t, time.Since(start), 2*time.Second, "the refusal was retried")
	require.Zero(t, requests.Load(), "a request reached the server")

	info := &livekit.EgressInfo{}
	info.SetFailed(err)
	require.EqualValues(t, http.StatusBadRequest, info.ErrorCode, "error: %v", err)
}

func TestUploadRefusesKeyOutsidePrefix(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("local", []byte("x"), 0644))

	u, err := New(&config.StorageConfig{Prefix: "p"}, nil, nil, nil, nil)
	require.NoError(t, err)

	_, _, err = u.Upload("local", "../p_other/x", "text/plain", false)
	require.Error(t, err)
	require.NoFileExists(t, "p_other/x")
}
