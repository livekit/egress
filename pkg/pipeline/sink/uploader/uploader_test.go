package uploader

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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
	u, err := New(primary, backup, config.UploadConfig{}, nil, nil, info)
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
		name         string
		statusCode   int
		metricStatus string
	}{
		{"forbidden", http.StatusForbidden, "4xx"},
		{"internal server error", http.StatusInternalServerError, "5xx"},
		{"unknown origin error", 520, "5xx"},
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

			u, err := New(primary, nil, config.UploadConfig{}, nil, nil, &livekit.EgressInfo{})
			require.NoError(t, err)

			_, _, err = u.Upload("uploader_test.go", "uploader_test.go", "text/plain", false)
			require.Error(t, err)

			var statusErr *storage.ErrorWithStatusCode
			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, tc.statusCode, statusErr.StatusCode)
			require.True(t, errors.IsDestinationError(err))
			require.Equal(t, tc.metricStatus, uploadErrorStatus(err))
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
		u, err := New(primary, backup, config.UploadConfig{}, nil, nil, &livekit.EgressInfo{})
		require.NoError(t, err)

		_, _, err = u.Upload("uploader_test.go", "uploader_test.go", "text/plain", false)
		require.Error(t, err)
		require.False(t, errors.IsDestinationError(err))
	})

	t.Run("backup fails after primary failover", func(t *testing.T) {
		u, err := New(primary, backup, config.UploadConfig{}, nil, nil, &livekit.EgressInfo{})
		require.NoError(t, err)
		useBackup(u)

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
			u, err := New(tc.primary, tc.backup, config.UploadConfig{}, nil, nil, &livekit.EgressInfo{})
			if err == nil {
				if tc.primaryFailed {
					useBackup(u)
				}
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
	}, nil, config.UploadConfig{}, nil, nil, &livekit.EgressInfo{})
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

	u, err := New(&config.StorageConfig{Prefix: "p"}, nil, config.UploadConfig{}, nil, nil, nil)
	require.NoError(t, err)

	_, _, err = u.Upload("local", "../p_other/x", "text/plain", false)
	require.Error(t, err)
	require.NoFileExists(t, "p_other/x")
}

func useBackup(u *Uploader) {
	u.primaryRetryAt.Store(time.Now().Add(time.Hour).UnixNano())
}

func s3StubConfig(endpoint string) *config.StorageConfig {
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

// uploadWithin fails the test if the upload is still running after limit.
func uploadWithin(t *testing.T, u *Uploader, limit time.Duration) (bool, error) {
	t.Helper()

	type result struct {
		backup bool
		err    error
	}
	done := make(chan result, 1)
	go func() {
		_, _, backup, err := u.UploadWithDestination("segment.ts", "uploaded.ts", "text/plain", false)
		done <- result{backup, err}
	}()

	select {
	case r := <-done:
		return r.backup, r.err
	case <-time.After(limit):
		t.Fatalf("upload still running after %s", limit)
		return false, nil
	}
}

// GCS retries a throttled single-request upload until its context ends.
func TestUploadDeadlineEndsThrottledUpload(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)

	primary := &config.StorageConfig{GCP: &storage.GCPConfig{Bucket: "test-bucket", Endpoint: server.URL}}
	limits := config.UploadConfig{Timeout: 500 * time.Millisecond}

	t.Run("no backup", func(t *testing.T) {
		u, err := New(primary, nil, limits, nil, nil, &livekit.EgressInfo{})
		require.NoError(t, err)

		backup, err := uploadWithin(t, u, 10*time.Second)
		require.ErrorIs(t, err, errUploadTimeout)
		require.False(t, backup)
		require.Greater(t, requests.Load(), int32(1), "the upload was not retried")
		require.Equal(t, "timeout", uploadErrorStatus(err))
	})

	t.Run("backup", func(t *testing.T) {
		u, err := New(primary, &config.StorageConfig{}, limits, nil, nil, &livekit.EgressInfo{})
		require.NoError(t, err)

		backup, err := uploadWithin(t, u, 10*time.Second)
		require.NoError(t, err)
		require.True(t, backup)
		require.FileExists(t, "uploaded.ts")
	})
}

func TestUploadDeadlineEndsStalledUpload(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))

	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	t.Cleanup(server.Close)
	// Close waits for handlers, and the client may keep the stalled connection open.
	t.Cleanup(func() { close(stop) })

	u, err := New(s3StubConfig(server.URL), nil, config.UploadConfig{Timeout: 500 * time.Millisecond}, nil, nil, &livekit.EgressInfo{})
	require.NoError(t, err)

	_, err = uploadWithin(t, u, 10*time.Second)
	require.ErrorIs(t, err, errUploadTimeout)
	require.Equal(t, "timeout", uploadErrorStatus(err))
}

func TestUploadTimeoutScalesWithSize(t *testing.T) {
	u, err := New(nil, nil, config.UploadConfig{Timeout: 30 * time.Second, MinThroughput: 1 << 20}, nil, nil, nil)
	require.NoError(t, err)

	require.Equal(t, 30*time.Second, u.uploadTimeout(0))
	require.Equal(t, 30*time.Second+1500*time.Millisecond, u.uploadTimeout(3<<19))
	require.Equal(t, 30*time.Second+10240*time.Second, u.uploadTimeout(10<<30), "overflowed")
}

// After the primary fails, uploads go to backup for the cooldown, then the primary is tried again.
func TestBackupCooldown(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))

	var healthy atomic.Bool
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(server.Close)

	cooldown := 500 * time.Millisecond
	u, err := New(s3StubConfig(server.URL), &config.StorageConfig{}, config.UploadConfig{BackupCooldown: cooldown}, nil, nil, &livekit.EgressInfo{})
	require.NoError(t, err)

	upload := func() bool {
		t.Helper()
		backup, err := uploadWithin(t, u, 10*time.Second)
		require.NoError(t, err)
		return backup
	}

	require.True(t, upload(), "primary failure did not move to backup")
	require.True(t, u.usingBackup())

	healthy.Store(true)
	sent := requests.Load()
	require.True(t, upload(), "left backup during the cooldown")
	require.Equal(t, sent, requests.Load(), "primary tried during the cooldown")

	time.Sleep(cooldown)
	require.False(t, upload(), "primary not tried after the cooldown")
	require.False(t, u.usingBackup())
	require.False(t, upload())
}

// Once the cooldown ends, one upload tries the primary while the others go to backup.
func TestBackupCooldownSingleProbe(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(server.Close)

	cooldown := 100 * time.Millisecond
	u, err := New(s3StubConfig(server.URL), &config.StorageConfig{}, config.UploadConfig{BackupCooldown: cooldown}, nil, nil, nil)
	require.NoError(t, err)

	backup, err := uploadWithin(t, u, 10*time.Second)
	require.NoError(t, err)
	require.True(t, backup)

	time.Sleep(cooldown)
	sent := requests.Load()

	const uploads = 5
	errs := make(chan error, uploads)
	for i := range uploads {
		go func() {
			_, _, _, err := u.UploadWithDestination("segment.ts", fmt.Sprintf("uploaded-%d.ts", i), "text/plain", false)
			errs <- err
		}()
	}
	for range uploads {
		select {
		case err := <-errs:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("upload still running after 10s")
		}
	}
	require.Equal(t, sent+1, requests.Load(), "primary tries after one cooldown")
}

// An upload sent to the primary before it failed does not end the cooldown by succeeding.
func TestEarlierUploadDoesNotEndCooldown(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))

	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/slow.ts") {
			arrived <- struct{}{}
			<-release
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	u, err := New(s3StubConfig(server.URL), &config.StorageConfig{}, config.UploadConfig{BackupCooldown: time.Hour}, nil, nil, nil)
	require.NoError(t, err)

	type result struct {
		backup bool
		err    error
	}
	slow := make(chan result, 1)
	go func() {
		_, _, backup, err := u.UploadWithDestination("segment.ts", "slow.ts", "text/plain", false)
		slow <- result{backup, err}
	}()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("slow upload never reached the primary")
	}

	_, _, backup, err := u.UploadWithDestination("segment.ts", "fast.ts", "text/plain", false)
	require.NoError(t, err)
	require.True(t, backup)
	require.True(t, u.usingBackup())

	releaseOnce.Do(func() { close(release) })
	select {
	case r := <-slow:
		require.NoError(t, r.err)
		require.False(t, r.backup)
	case <-time.After(10 * time.Second):
		t.Fatal("slow upload still running after 10s")
	}
	require.True(t, u.usingBackup(), "an upload sent before the failure ended the cooldown")
}

// A trial still running when the next cooldown ends keeps other uploads off the primary, and its success ends the cooldown.
func TestSlowTrialEndsCooldown(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))

	var healthy atomic.Bool
	arrived := make(chan struct{}, 10)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		arrived <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	cooldown := 100 * time.Millisecond
	u, err := New(s3StubConfig(server.URL), &config.StorageConfig{}, config.UploadConfig{BackupCooldown: cooldown}, nil, nil, nil)
	require.NoError(t, err)

	backup, err := uploadWithin(t, u, 10*time.Second)
	require.NoError(t, err)
	require.True(t, backup)

	healthy.Store(true)
	time.Sleep(cooldown)
	type result struct {
		backup bool
		err    error
	}
	trial := make(chan result, 1)
	go func() {
		_, _, backup, err := u.UploadWithDestination("segment.ts", "trial.ts", "text/plain", false)
		trial <- result{backup, err}
	}()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("trial never reached the primary")
	}

	time.Sleep(cooldown)
	backup, err = uploadWithin(t, u, 5*time.Second)
	require.NoError(t, err)
	require.True(t, backup, "a second trial started while the first was running")

	release <- struct{}{}
	select {
	case r := <-trial:
		require.NoError(t, r.err)
		require.False(t, r.backup)
	case <-time.After(10 * time.Second):
		t.Fatal("trial still running after 10s")
	}
	require.False(t, u.usingBackup(), "the trial succeeded but uploads stayed on backup")
}

// Once the cooldown ends, a large upload goes to backup and leaves the trial to a small one.
func TestLargeUploadDoesNotTryFailedPrimary(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))
	f, err := os.Create("large.mp4")
	require.NoError(t, err)
	require.NoError(t, f.Truncate(maxTrialUploadSize+1))
	require.NoError(t, f.Close())

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(server.Close)

	cooldown := 100 * time.Millisecond
	u, err := New(s3StubConfig(server.URL), &config.StorageConfig{}, config.UploadConfig{BackupCooldown: cooldown}, nil, nil, nil)
	require.NoError(t, err)

	backup, err := uploadWithin(t, u, 10*time.Second)
	require.NoError(t, err)
	require.True(t, backup)

	time.Sleep(cooldown)
	sent := requests.Load()

	_, _, backup, err = u.UploadWithDestination("large.mp4", "large-uploaded.mp4", "video/mp4", false)
	require.NoError(t, err)
	require.True(t, backup)
	require.Equal(t, sent, requests.Load(), "a large upload tried the primary")

	backup, err = uploadWithin(t, u, 10*time.Second)
	require.NoError(t, err)
	require.True(t, backup)
	require.Equal(t, sent+1, requests.Load(), "the small upload did not try the primary")
}

// A missing local file fails the upload without counting against the primary.
func TestMissingLocalFileKeepsPrimary(t *testing.T) {
	t.Chdir(t.TempDir())

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
	}))
	t.Cleanup(server.Close)

	u, err := New(s3StubConfig(server.URL), &config.StorageConfig{}, config.UploadConfig{}, nil, nil, nil)
	require.NoError(t, err)

	_, _, _, err = u.UploadWithDestination("missing.ts", "uploaded.ts", "text/plain", false)
	require.Error(t, err)
	require.False(t, u.usingBackup(), "a missing local file moved uploads to backup")
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))
	backup, err := uploadWithin(t, u, 10*time.Second)
	require.NoError(t, err)
	require.False(t, backup)
	require.EqualValues(t, 1, requests.Load())
}

func TestUploadTo(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
	}))
	t.Cleanup(server.Close)

	u, err := New(s3StubConfig(server.URL), &config.StorageConfig{}, config.UploadConfig{}, nil, nil, nil)
	require.NoError(t, err)

	_, _, err = u.UploadTo("segment.ts", "in-backup.ts", "text/plain", true)
	require.NoError(t, err)
	require.FileExists(t, "in-backup.ts")
	require.Zero(t, requests.Load())
	require.False(t, u.usingBackup())

	_, _, err = u.UploadTo("segment.ts", "in-primary.ts", "text/plain", false)
	require.NoError(t, err)
	require.EqualValues(t, 1, requests.Load())

	noBackup, err := New(s3StubConfig(server.URL), nil, config.UploadConfig{}, nil, nil, nil)
	require.NoError(t, err)
	_, _, err = noBackup.UploadTo("segment.ts", "in-backup.ts", "text/plain", true)
	require.Error(t, err)
}

// slowStorage takes uploadDelay to upload and signDelay to sign, giving up on signing when its context ends.
type slowStorage struct {
	storage.Storage
	uploadDelay, signDelay time.Duration
}

func (s *slowStorage) UploadFile(_ context.Context, storagePath, _ string, _ storage.PutOptions) (string, int64, error) {
	time.Sleep(s.uploadDelay)
	return storagePath, 1, nil
}

func (s *slowStorage) PresignedURL(ctx context.Context, storagePath string, _ time.Duration) (string, error) {
	select {
	case <-time.After(s.signDelay):
		return "signed/" + storagePath, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Signing has a deadline of its own, not what the upload left of its deadline.
func TestPresignedURLHasOwnDeadline(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("segment.ts", []byte("x"), 0644))

	u, err := New(nil, nil, config.UploadConfig{Timeout: time.Second}, nil, nil, nil)
	require.NoError(t, err)
	u.primary = &store{
		Storage: &slowStorage{uploadDelay: 800 * time.Millisecond, signDelay: 400 * time.Millisecond},
		conf:    &config.StorageConfig{GeneratePresignedUrl: true},
		name:    "slow",
	}

	location, _, err := u.Upload("segment.ts", "uploaded.ts", "text/plain", false)
	require.NoError(t, err)
	require.Equal(t, "signed/uploaded.ts", location)
}
