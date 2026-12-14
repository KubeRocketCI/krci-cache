package uploader

import (
	"archive/tar"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	bodyLimit = 1024
	bigName   = "big.bin"
)

func limitedServer(t *testing.T) (*echo.Echo, string) {
	t.Helper()

	root := withStagingDir(t)
	require.NoError(t, setupStagingDir())

	return newServer(serverConfig{maxUploadSize: "1KiB"}), root
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()

	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)

	return b
}

// Unknown length skips BodyLimit's Content-Length check so the limit trips
// while the handler is reading the body.
func streamed(req *http.Request) *http.Request {
	req.ContentLength = -1

	return req
}

func rawMultipart(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(body))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=bnd")

	return streamed(req)
}

func assertRejectedAsTooLarge(t *testing.T, e *echo.Echo, root string, req *http.Request, published string) {
	t.Helper()

	rec := serve(e, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())

	if published != "" {
		assert.NoFileExists(t, filepath.Join(root, published))
	}

	assert.Empty(t, stagingLeftovers(t, root), "staging dir must be cleaned")
}

func TestBodyLimit_MidStreamReturns413(t *testing.T) {
	big := randomBytes(t, 4*bodyLimit)

	tinyEntries := make([]tarEntry, 0, 300)

	for range 300 {
		name := hex.EncodeToString(randomBytes(t, 8))
		tinyEntries = append(tinyEntries, tarEntry{hdr: tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"})
	}

	tests := []struct {
		name      string
		req       func() *http.Request
		published string
	}{
		{
			name: "file part, path first",
			req: func() *http.Request {
				return streamed(multipartUpload(t,
					formPart{name: pathField, content: []byte(bigName)},
					formPart{name: fileField, filename: bigName, content: big},
				))
			},
			published: bigName,
		},
		{
			name: "file part before path",
			req: func() *http.Request {
				return streamed(multipartUpload(t,
					formPart{name: fileField, filename: bigName, content: big},
					formPart{name: pathField, content: []byte(bigName)},
				))
			},
			published: bigName,
		},
		{
			name: "streamed tar, one large entry",
			req: func() *http.Request {
				archive := buildTarGz(t, tarEntry{hdr: tar.Header{Name: "blob", Typeflag: tar.TypeReg, Mode: 0o644}, body: string(big)})

				return streamed(multipartUpload(t,
					formPart{name: pathField, content: []byte("out/tar")},
					formPart{name: targzField, content: []byte("true")},
					formPart{name: fileField, filename: "a.tar.gz", content: archive},
				))
			},
			published: "out/tar",
		},
		{
			name: "streamed tar, many small entries",
			req: func() *http.Request {
				archive := buildTarGz(t, tinyEntries...)
				require.Greater(t, len(archive), bodyLimit, "archive must exceed the limit")

				return streamed(multipartUpload(t,
					formPart{name: pathField, content: []byte("out/tiny")},
					formPart{name: targzField, content: []byte("true")},
					formPart{name: fileField, filename: "a.tar.gz", content: archive},
				))
			},
			published: "out/tiny",
		},
		{
			name: "non-file form field",
			req: func() *http.Request {
				return streamed(multipartUpload(t, formPart{name: pathField, content: big}))
			},
		},
		{
			name: "preamble before first boundary",
			req: func() *http.Request {
				return rawMultipart(strings.Repeat("x", 2*bodyLimit) + "\r\n--bnd\r\n")
			},
		},
		{
			name: "oversized part header",
			req: func() *http.Request {
				return rawMultipart("--bnd\r\nContent-Disposition: form-data; name=\"path\"\r\nX-Pad: " +
					strings.Repeat("p", 2*bodyLimit) + "\r\n\r\nv\r\n--bnd--\r\n")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, root := limitedServer(t)

			assertRejectedAsTooLarge(t, e, root, tt.req(), tt.published)
		})
	}
}

func TestBodyLimit_DeclaredLengthReturns413(t *testing.T) {
	e, root := limitedServer(t)

	req := buildUploadRequest(t, bigName, randomBytes(t, 4*bodyLimit), "")
	require.Greater(t, req.ContentLength, int64(bodyLimit))

	assertRejectedAsTooLarge(t, e, root, req, bigName)
}

func TestBodyLimit_UnderLimitStillAccepted(t *testing.T) {
	e, root := limitedServer(t)

	rec := serve(e, streamed(buildUploadRequest(t, "small.bin", []byte("tiny"), "")))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	got, err := os.ReadFile(filepath.Join(root, "small.bin"))
	require.NoError(t, err)
	assert.Equal(t, "tiny", string(got))
}
