package uploader

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func freePort(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	_, p, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	require.NoError(t, l.Close())

	return p
}

// Restores package globals and TMPDIR mutated by loadConfig and Uploader.
func restoreServerGlobals(t *testing.T) {
	t.Helper()

	origHost, origPort, origDir := host, port, directory

	t.Setenv("TMPDIR", os.Getenv("TMPDIR"))

	t.Cleanup(func() {
		host, port = origHost, origPort
		_ = setUploadDirectory(origDir)
	})
}

func httpDo(t *testing.T, req *http.Request) *http.Response {
	t.Helper()

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	t.Cleanup(func() { _ = resp.Body.Close() })

	return resp
}

func newGet(t *testing.T, url string) *http.Request {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	require.NoError(t, err)

	return req
}

// Client-side upload request carrying the same multipart body as buildUploadRequest.
func newUpload(t *testing.T, base, name string, content []byte, user, pass string) *http.Request {
	t.Helper()

	src := buildUploadRequest(t, name, content, "")

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/upload", src.Body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", src.Header.Get("Content-Type"))

	if user != "" {
		req.SetBasicAuth(user, pass)
	}

	return req
}

func waitHealthy(t *testing.T, base string) {
	t.Helper()

	require.Eventually(t, func() bool {
		resp, err := http.DefaultClient.Do(newGet(t, base+"/health"))
		if err != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond, "server did not become ready")
}

// Resends SIGTERM until done fires: the server registers its handler after
// starting its goroutine, so an early signal would otherwise be lost. The
// extra handler here keeps the test process from dying on an early signal.
func terminateSelf(t *testing.T, done <-chan error) error {
	t.Helper()

	guard := make(chan os.Signal, 8)
	signal.Notify(guard, syscall.SIGTERM)

	defer signal.Stop(guard)

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	timeout := time.After(10 * time.Second)

	for {
		select {
		case err := <-done:
			return err
		case <-ticker.C:
			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
		case <-timeout:
			t.Fatal("server did not return after SIGTERM")
		}
	}
}

func TestUploader_ServesAndShutsDownOnSIGTERM(t *testing.T) {
	restoreServerGlobals(t)

	root := t.TempDir()
	p := freePort(t)
	base := "http://127.0.0.1:" + p

	t.Setenv("UPLOADER_DIRECTORY", root)
	t.Setenv("UPLOADER_HOST", "127.0.0.1")
	t.Setenv("UPLOADER_PORT", p)
	t.Setenv("UPLOADER_UPLOAD_CREDENTIALS", "ci:token")
	t.Setenv("UPLOADER_MAX_UPLOAD_SIZE", "1M")
	t.Setenv("UPLOADER_SHUTDOWN_TIMEOUT", "5s")

	done := make(chan error, 1)

	go func() { done <- Uploader() }()

	waitHealthy(t, base)

	assert.DirExists(t, filepath.Join(root, stagingDir), "startup must create the staging dir")

	resp := httpDo(t, newUpload(t, base, "srv.txt", []byte("served"), "", ""))
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "anonymous write")

	resp = httpDo(t, newUpload(t, base, "srv.txt", []byte("served"), "ci", "token"))
	require.Equal(t, http.StatusCreated, resp.StatusCode, "authenticated write")

	resp = httpDo(t, newGet(t, base+"/srv.txt"))
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "served", string(body), "anonymous read")

	resp = httpDo(t, newUpload(t, base, "big.bin", make([]byte, 2<<20), "ci", "token"))
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, "UPLOADER_MAX_UPLOAD_SIZE=1M")
	assert.NoFileExists(t, filepath.Join(root, "big.bin"), "oversized upload must not be published")

	require.NoError(t, terminateSelf(t, done))

	_, err = http.DefaultClient.Do(newGet(t, base+"/health"))
	assert.Error(t, err, "listener must be closed after shutdown")
}

func TestUploader_RejectsInvalidConfig(t *testing.T) {
	restoreServerGlobals(t)

	t.Setenv("UPLOADER_DIRECTORY", t.TempDir())
	t.Setenv("UPLOADER_UPLOAD_CREDENTIALS", "missing-colon")

	err := Uploader()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "username:password")
}

func TestUploader_FailsWhenDirectoryNotUsable(t *testing.T) {
	restoreServerGlobals(t)

	file := filepath.Join(t.TempDir(), "afile")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))

	t.Setenv("UPLOADER_DIRECTORY", file)
	t.Setenv("UPLOADER_UPLOAD_CREDENTIALS", "")

	err := Uploader()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "create staging dir")
}

func TestRunWithGracefulShutdown_ReturnsListenError(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer func() { _ = l.Close() }()

	e := echo.New()
	e.HideBanner = true
	e.HidePort = true

	err = runWithGracefulShutdown(e, l.Addr().String(), time.Second)

	require.Error(t, err)
	assert.ErrorContains(t, err, "address already in use")
}
