package uploader

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tarEntry struct {
	hdr  tar.Header
	body string
}

func buildTarGz(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for _, e := range entries {
		hdr := e.hdr
		hdr.Size = int64(len(e.body))

		require.NoError(t, tw.WriteHeader(&hdr))

		_, err := tw.Write([]byte(e.body))
		require.NoError(t, err)
	}

	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	return buf.Bytes()
}

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	_, err := gz.Write(raw)
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	return buf.Bytes()
}

type formPart struct {
	name     string
	filename string // non-empty makes it a file part
	noName   bool   // file part without a filename in Content-Disposition
	content  []byte
}

// Parts are written in slice order so tests can control field/file ordering.
func multipartUpload(t *testing.T, parts ...formPart) *http.Request {
	t.Helper()

	body := &bytes.Buffer{}
	w := multipart.NewWriter(body)

	for _, p := range parts {
		switch {
		case p.noName:
			h := make(textproto.MIMEHeader)
			h.Set("Content-Disposition", `form-data; name="`+p.name+`"; `)
			h.Set("Content-Type", "application/octet-stream")

			pw, err := w.CreatePart(h)
			require.NoError(t, err)
			_, err = pw.Write(p.content)
			require.NoError(t, err)
		case p.filename != "":
			pw, err := w.CreateFormFile(p.name, p.filename)
			require.NoError(t, err)
			_, err = pw.Write(p.content)
			require.NoError(t, err)
		default:
			require.NoError(t, w.WriteField(p.name, string(p.content)))
		}
	}

	require.NoError(t, w.Close())

	req := httptest.NewRequest(http.MethodPost, "/upload", body)
	req.Header.Set("Content-Type", w.FormDataContentType())

	return req
}

// Entries left in the staging dir after a request has finished.
func stagingLeftovers(t *testing.T, root string) []string {
	t.Helper()

	entries, err := os.ReadDir(filepath.Join(root, stagingDir))
	require.NoError(t, err)

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

func TestUpload_MissingFilePart(t *testing.T) {
	e, _ := concurrencyServer(t)

	rec := serve(e, multipartUpload(t, formPart{name: pathField, content: []byte("x.txt")}))

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "missing 'file' part")
}

func TestUpload_MissingDestination(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	rec := serve(e, multipartUpload(t, formPart{name: fileField, noName: true, content: []byte("data")}))

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "missing destination path")
	assert.Empty(t, stagingLeftovers(t, tempdir), "staged temp file must be removed")
}

func TestUpload_EmptyPathFieldFallsBackToFilename(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	rec := serve(e, multipartUpload(t,
		formPart{name: pathField, content: nil},
		formPart{name: fileField, filename: "named.txt", content: []byte("by-name")},
	))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	got, err := os.ReadFile(filepath.Join(tempdir, "named.txt"))
	require.NoError(t, err)
	assert.Equal(t, "by-name", string(got))
}

func TestUpload_FilenameWithoutPathField(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	rec := serve(e, multipartUpload(t, formPart{name: fileField, filename: "only-name.txt", content: []byte("v")}))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	_, err := os.Stat(filepath.Join(tempdir, "only-name.txt"))
	require.NoError(t, err)
}

func TestUpload_MalformedMultipartBody(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		message string
	}{
		{"malformed part header", "--bnd\r\nnot-a-header\r\n\r\nabc\r\n--bnd--\r\n", "read multipart"},
		{"truncated field", "--bnd\r\nContent-Disposition: form-data; name=\"path\"\r\n\r\nabc", "read form field"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, _ := concurrencyServer(t)

			req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "multipart/form-data; boundary=bnd")

			rec := serve(e, req)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), tt.message)
		})
	}
}

func TestUpload_LateTarFallbackExtracts(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	archive := buildTarGz(t,
		tarEntry{hdr: tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755}},
		tarEntry{hdr: tar.Header{Name: "bin/tool", Typeflag: tar.TypeReg, Mode: 0o755}, body: "tool-bytes"},
		tarEntry{hdr: tar.Header{Name: "README", Typeflag: tar.TypeReg, Mode: 0o644}, body: "readme"},
	)

	// File part precedes path/targz, so the server has already spooled it to
	// a temp file and must extract it afterwards.
	rec := serve(e, multipartUpload(t,
		formPart{name: fileField, filename: "bundle.tar.gz", content: archive},
		formPart{name: pathField, content: []byte("extracted/bundle")},
		formPart{name: targzField, content: []byte("true")},
	))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	tool, err := os.ReadFile(filepath.Join(tempdir, "extracted", "bundle", "bin", "tool"))
	require.NoError(t, err)
	assert.Equal(t, "tool-bytes", string(tool))

	readme, err := os.ReadFile(filepath.Join(tempdir, "extracted", "bundle", "README"))
	require.NoError(t, err)
	assert.Equal(t, "readme", string(readme))

	for _, name := range stagingLeftovers(t, tempdir) {
		assert.False(t, strings.HasPrefix(name, "up-"), "spooled temp file leaked: %s", name)
	}
}

func TestUpload_LateTarFallbackInvalidArchive(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	rec := serve(e, multipartUpload(t,
		formPart{name: fileField, filename: "bad.tar.gz", content: []byte("not a gzip stream")},
		formPart{name: pathField, content: []byte("out/bad")},
		formPart{name: targzField, content: []byte("true")},
	))

	assert.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, rec.Body.String())

	_, err := os.Stat(filepath.Join(tempdir, "out", "bad"))
	assert.True(t, os.IsNotExist(err), "nothing may be published for a bad archive")
	assert.Empty(t, stagingLeftovers(t, tempdir), "temp file and stage dir must be cleaned")
}

func TestUpload_StreamedTarInvalidArchive(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	rec := serve(e, multipartUpload(t,
		formPart{name: pathField, content: []byte("out/bad")},
		formPart{name: targzField, content: []byte("true")},
		formPart{name: fileField, filename: "bad.tar.gz", content: []byte("not a gzip stream")},
	))

	assert.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, rec.Body.String())

	_, err := os.Stat(filepath.Join(tempdir, "out", "bad"))
	assert.True(t, os.IsNotExist(err), "nothing may be published for a bad archive")
	assert.Empty(t, stagingLeftovers(t, tempdir), "stage dir must be cleaned")
}

func TestUpload_TarGzFlagOffStoresArchiveAsIs(t *testing.T) {
	e, tempdir := concurrencyServer(t)

	archive := buildTarGz(t, tarEntry{hdr: tar.Header{Name: "a", Typeflag: tar.TypeReg, Mode: 0o644}, body: "a"})

	rec := serve(e, multipartUpload(t,
		formPart{name: pathField, content: []byte("kept.tar.gz")},
		formPart{name: targzField, content: []byte("false")},
		formPart{name: fileField, filename: "kept.tar.gz", content: archive},
	))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	got, err := os.ReadFile(filepath.Join(tempdir, "kept.tar.gz"))
	require.NoError(t, err)
	assert.Equal(t, archive, got)
}

func TestUntarGz_NestedFileWithoutDirectoryEntry(t *testing.T) {
	dst := t.TempDir()

	archive := buildTarGz(t,
		tarEntry{hdr: tar.Header{Name: "a/b/c.txt", Typeflag: tar.TypeReg, Mode: 0o600}, body: "deep"},
		tarEntry{hdr: tar.Header{Name: "a/b/d.txt", Typeflag: tar.TypeReg, Mode: 0o600}, body: "deep2"},
	)

	require.NoError(t, UntarGz(dst, bytes.NewReader(archive)))

	got, err := os.ReadFile(filepath.Join(dst, "a", "b", "c.txt"))
	require.NoError(t, err)
	assert.Equal(t, "deep", string(got))

	got, err = os.ReadFile(filepath.Join(dst, "a", "b", "d.txt"))
	require.NoError(t, err)
	assert.Equal(t, "deep2", string(got))
}

func TestUntarGz_ZeroModeGetsDefaults(t *testing.T) {
	dst := t.TempDir()

	archive := buildTarGz(t,
		tarEntry{hdr: tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0}},
		tarEntry{hdr: tar.Header{Name: "dir/file", Typeflag: tar.TypeReg, Mode: 0}, body: "x"},
	)

	require.NoError(t, UntarGz(dst, bytes.NewReader(archive)))

	dirInfo, err := os.Stat(filepath.Join(dst, "dir"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), dirInfo.Mode().Perm())

	fileInfo, err := os.Stat(filepath.Join(dst, "dir", "file"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), fileInfo.Mode().Perm())
}

func TestUntarGz_SkipsUnsupportedEntryTypes(t *testing.T) {
	dst := t.TempDir()

	archive := buildTarGz(t,
		tarEntry{hdr: tar.Header{Name: "pipe", Typeflag: tar.TypeFifo, Mode: 0o644}},
		tarEntry{hdr: tar.Header{Name: "kept.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "kept"},
	)

	require.NoError(t, UntarGz(dst, bytes.NewReader(archive)))

	_, err := os.Lstat(filepath.Join(dst, "pipe"))
	assert.True(t, os.IsNotExist(err), "fifo entry must not be created")

	got, err := os.ReadFile(filepath.Join(dst, "kept.txt"))
	require.NoError(t, err)
	assert.Equal(t, "kept", string(got))
}

func TestUntarGz_RejectsHardLink(t *testing.T) {
	dst := t.TempDir()

	archive := buildTarGz(t,
		tarEntry{hdr: tar.Header{Name: "link", Typeflag: tar.TypeLink, Linkname: "target", Mode: 0o644}},
	)

	err := UntarGz(dst, bytes.NewReader(archive))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not allowed")
}

func TestUntarGz_CorruptTarStream(t *testing.T) {
	dst := t.TempDir()

	err := UntarGz(dst, bytes.NewReader(gzipBytes(t, bytes.Repeat([]byte("x"), 1024))))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read tar header")
}

func TestUntarGz_FileBlockedByExistingFileAsParent(t *testing.T) {
	dst := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dst, "blocker"), []byte("f"), 0o644))

	archive := buildTarGz(t,
		tarEntry{hdr: tar.Header{Name: "blocker/child.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
	)

	err := UntarGz(dst, bytes.NewReader(archive))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to extract file")
}

func TestUntarGz_DirectoryBlockedByExistingFile(t *testing.T) {
	dst := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dst, "blocker"), []byte("f"), 0o644))

	archive := buildTarGz(t,
		tarEntry{hdr: tar.Header{Name: "blocker/", Typeflag: tar.TypeDir, Mode: 0o755}},
	)

	err := UntarGz(dst, bytes.NewReader(archive))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create directory")
}
