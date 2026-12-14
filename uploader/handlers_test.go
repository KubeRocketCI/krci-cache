package uploader

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	daysField  = "days"
	fileField  = "file"
	targzField = "targz"
)

func authServer(t *testing.T, creds string) (*echo.Echo, string) {
	t.Helper()

	tempdir := withStagingDir(t)
	require.NoError(t, setupStagingDir())

	e := echo.New()
	e.HideBanner = true
	registerAuth(e, creds)
	registerRoutes(e, http.FileServer(hideStagingFS{root: http.Dir(tempdir)}))

	return e, tempdir
}

func serve(e *echo.Echo, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	return rec
}

func TestRegisterAuth_EmptyCredentialsAllowsAnonymousWrites(t *testing.T) {
	e, _ := authServer(t, "")

	rec := serve(e, buildUploadRequest(t, "anon.txt", []byte("x"), ""))

	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

func TestRegisterAuth_MutatingEndpointsRequireCredentials(t *testing.T) {
	e, tempdir := authServer(t, "alice:s3cret")
	require.NoError(t, os.WriteFile(filepath.Join(tempdir, "f.txt"), []byte("x"), 0o644))

	tests := []struct {
		name string
		req  func() *http.Request
	}{
		{"POST /upload", func() *http.Request { return buildUploadRequest(t, "new.txt", []byte("x"), "") }},
		{"DELETE /upload", func() *http.Request {
			return buildDeleteRequest(t, "/upload", map[string]string{pathField: "f.txt"})
		}},
		{"DELETE /delete", func() *http.Request {
			return buildDeleteRequest(t, "/delete", map[string]string{pathField: "", daysField: "0"})
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := serve(e, tt.req())
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "no credentials")

			req := tt.req()
			req.SetBasicAuth("alice", "wrong")
			assert.Equal(t, http.StatusUnauthorized, serve(e, req).Code, "wrong password")

			req = tt.req()
			req.SetBasicAuth("mallory", "s3cret")
			assert.Equal(t, http.StatusUnauthorized, serve(e, req).Code, "wrong user")
		})
	}

	_, err := os.Stat(filepath.Join(tempdir, "f.txt"))
	require.NoError(t, err, "rejected requests must not touch the cache")

	_, err = os.Stat(filepath.Join(tempdir, "new.txt"))
	require.True(t, os.IsNotExist(err), "rejected upload must not create a file")
}

func TestRegisterAuth_ValidCredentialsAccepted(t *testing.T) {
	e, tempdir := authServer(t, "alice:s3cret")

	req := buildUploadRequest(t, "ok.txt", []byte("payload"), "")
	req.SetBasicAuth("alice", "s3cret")
	rec := serve(e, req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	content, err := os.ReadFile(filepath.Join(tempdir, "ok.txt"))
	require.NoError(t, err)
	assert.Equal(t, "payload", string(content))

	del := buildDeleteRequest(t, "/upload", map[string]string{pathField: "ok.txt"})
	del.SetBasicAuth("alice", "s3cret")
	require.Equal(t, http.StatusAccepted, serve(e, del).Code)

	_, err = os.Stat(filepath.Join(tempdir, "ok.txt"))
	assert.True(t, os.IsNotExist(err))
}

func TestRegisterAuth_PasswordMayContainColon(t *testing.T) {
	e, _ := authServer(t, "alice:pa:ss")

	req := buildUploadRequest(t, "c.txt", []byte("x"), "")
	req.SetBasicAuth("alice", "pa:ss")

	assert.Equal(t, http.StatusCreated, serve(e, req).Code)
}

func TestRegisterAuth_ReadEndpointsStayAnonymous(t *testing.T) {
	e, tempdir := authServer(t, "alice:s3cret")
	require.NoError(t, os.WriteFile(filepath.Join(tempdir, "pub.txt"), []byte("hello"), 0o644))

	rec := serve(e, httptest.NewRequest(http.MethodGet, "/health", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "health")

	rec = serve(e, httptest.NewRequest(http.MethodGet, "/pub.txt", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "GET")
	assert.Equal(t, "hello", rec.Body.String())

	rec = serve(e, httptest.NewRequest(http.MethodHead, "/pub.txt", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "HEAD")
}

func TestLastModified(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	mtime := time.Date(2024, time.March, 5, 10, 30, 0, 0, time.UTC)
	file := filepath.Join(tempdir, "artifact.bin")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	require.NoError(t, os.Chtimes(file, mtime, mtime))

	t.Run("existing file returns mtime", func(t *testing.T) {
		rec := serve(e, httptest.NewRequest(http.MethodHead, "/artifact.bin", nil))

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, mtime.Format(http.TimeFormat), rec.Header().Get(echo.HeaderLastModified))
	})

	t.Run("missing file returns 404", func(t *testing.T) {
		rec := serve(e, httptest.NewRequest(http.MethodHead, "/missing.bin", nil))

		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Empty(t, rec.Header().Get(echo.HeaderLastModified))
	})

	t.Run("traversal returns 403", func(t *testing.T) {
		rec := serve(e, httptest.NewRequest(http.MethodHead, "/..", nil))

		assert.Equal(t, http.StatusForbidden, rec.Code)
	})
}

func TestUploaderDelete(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	t.Run("missing file returns 404", func(t *testing.T) {
		rec := serve(e, buildDeleteRequest(t, "/upload", map[string]string{pathField: "nope.txt"}))

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("traversal returns 403 and leaves outside file intact", func(t *testing.T) {
		outside := filepath.Join(filepath.Dir(tempdir), "outside-"+filepath.Base(tempdir)+".txt")
		require.NoError(t, os.WriteFile(outside, []byte("keep"), 0o644))
		t.Cleanup(func() { _ = os.Remove(outside) })

		rec := serve(e, buildDeleteRequest(t, "/upload", map[string]string{pathField: "../" + filepath.Base(outside)}))

		assert.Equal(t, http.StatusForbidden, rec.Code)

		_, err := os.Stat(outside)
		require.NoError(t, err)
	})

	t.Run("directory is removed recursively", func(t *testing.T) {
		dir := filepath.Join(tempdir, "tree", "nested")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "leaf.txt"), []byte("x"), 0o644))

		rec := serve(e, buildDeleteRequest(t, "/upload", map[string]string{pathField: "tree"}))

		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		_, err := os.Stat(filepath.Join(tempdir, "tree"))
		assert.True(t, os.IsNotExist(err))
	})
}

type deleteOldResponse struct {
	Message string `json:"message"`
	Count   int    `json:"count"`
	Deleted int    `json:"deleted_count"`
}

func decodeDeleteOld(t *testing.T, rec *httptest.ResponseRecorder) deleteOldResponse {
	t.Helper()

	var resp deleteOldResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())

	return resp
}

func TestDeleteOldFiles(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	old := time.Now().Add(-10 * 24 * time.Hour)

	writeFile := func(rel string, mtime time.Time) string {
		p := filepath.Join(tempdir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644))
		require.NoError(t, os.Chtimes(p, mtime, mtime))

		return p
	}

	exists := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}

	t.Run("non-recursive removes only old regular files", func(t *testing.T) {
		oldFile := writeFile("cache/old.txt", old)
		freshFile := writeFile("cache/fresh.txt", time.Now())

		oldDir := filepath.Join(tempdir, "cache", "olddir")
		require.NoError(t, os.MkdirAll(oldDir, 0o755))
		require.NoError(t, os.Chtimes(oldDir, old, old))

		rec := serve(e, buildDeleteRequest(t, "/delete", map[string]string{pathField: "cache", daysField: "5"}))

		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		resp := decodeDeleteOld(t, rec)
		assert.Equal(t, 1, resp.Count)
		assert.Equal(t, 1, resp.Deleted)
		assert.False(t, exists(oldFile), "old file removed")
		assert.True(t, exists(freshFile), "fresh file kept")
		assert.True(t, exists(oldDir), "directories kept without recursive=true")
	})

	t.Run("nothing old reports zero", func(t *testing.T) {
		fresh := writeFile("recent/fresh.txt", time.Now())

		rec := serve(e, buildDeleteRequest(t, "/delete", map[string]string{pathField: "recent", daysField: "5"}))

		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		resp := decodeDeleteOld(t, rec)
		assert.Equal(t, 0, resp.Count)
		assert.Equal(t, "No old files found to delete", resp.Message)
		assert.True(t, exists(fresh))
	})

	t.Run("missing directory returns 404", func(t *testing.T) {
		rec := serve(e, buildDeleteRequest(t, "/delete", map[string]string{pathField: "absent", daysField: "1"}))

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("path that is a file returns 500", func(t *testing.T) {
		writeFile("plain.txt", old)

		rec := serve(e, buildDeleteRequest(t, "/delete", map[string]string{pathField: "plain.txt", daysField: "1"}))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})

	t.Run("traversal returns 403", func(t *testing.T) {
		rec := serve(e, buildDeleteRequest(t, "/delete", map[string]string{pathField: "../..", daysField: "0"}))

		assert.Equal(t, http.StatusForbidden, rec.Code)
	})
}

func TestHideStagingFS_ServesFilesButNotDirectories(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	require.NoError(t, os.MkdirAll(filepath.Join(tempdir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tempdir, "sub", "index.html"), []byte("<h1>idx</h1>"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tempdir, "sub", "a.txt"), []byte("file-a"), 0o644))

	t.Run("file is served", func(t *testing.T) {
		rec := serve(e, httptest.NewRequest(http.MethodGet, "/sub/a.txt", nil))

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "file-a", rec.Body.String())
	})

	t.Run("directory listing is refused", func(t *testing.T) {
		for _, p := range []string{"/", "/sub", "/sub/"} {
			rec := serve(e, httptest.NewRequest(http.MethodGet, p, nil))

			assert.Equal(t, http.StatusNotFound, rec.Code, p)
			assert.NotContains(t, rec.Body.String(), "a.txt", p)
			assert.NotContains(t, rec.Body.String(), "idx", p)
		}
	})

	t.Run("missing file returns 404", func(t *testing.T) {
		rec := serve(e, httptest.NewRequest(http.MethodGet, "/sub/none.txt", nil))

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}
