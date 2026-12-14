package uploader

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func tempFilesIn(t *testing.T) []string {
	t.Helper()

	entries, err := os.ReadDir(absStagePath)
	require.NoError(t, err)

	var names []string

	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "up-") {
			names = append(names, e.Name())
		}
	}

	return names
}

func TestPublishFile_CreatesParentsAndReplacesExisting(t *testing.T) {
	root := withStagingDir(t)
	require.NoError(t, setupStagingDir())

	dst := filepath.Join(root, "a", "b", "file.txt")

	require.NoError(t, publishFile(dst, strings.NewReader("first")))
	require.NoError(t, publishFile(dst, strings.NewReader("second")))

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "second", string(got))
	assert.Empty(t, tempFilesIn(t), "temp files must not outlive a successful publish")
}

func TestPublishFile_RenameFailureRemovesTemp(t *testing.T) {
	root := withStagingDir(t)
	require.NoError(t, setupStagingDir())

	// A non-empty directory at dst makes rename(2) of a file onto it fail.
	dst := filepath.Join(root, "occupied")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, "child"), 0o755))

	err := publishFile(dst, strings.NewReader("data"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "publish rename")
	assert.Empty(t, tempFilesIn(t))
	assert.DirExists(t, filepath.Join(dst, "child"), "existing destination must be untouched")
}

func TestPublishFile_ReadErrorRemovesTemp(t *testing.T) {
	root := withStagingDir(t)
	require.NoError(t, setupStagingDir())

	dst := filepath.Join(root, "never.txt")
	err := publishFile(dst, failingReader{err: errors.New("boom")})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "write temp")
	assert.NoFileExists(t, dst)
	assert.Empty(t, tempFilesIn(t))
}

func TestPublishFile_MissingStagingDir(t *testing.T) {
	root := withStagingDir(t)

	err := publishFile(filepath.Join(root, "f.txt"), strings.NewReader("x"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "create temp")
}

func TestPublishFile_ParentIsRegularFile(t *testing.T) {
	root := withStagingDir(t)
	require.NoError(t, setupStagingDir())
	require.NoError(t, os.WriteFile(filepath.Join(root, "blocker"), []byte("f"), 0o644))

	err := publishFile(filepath.Join(root, "blocker", "child.txt"), strings.NewReader("x"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "create parent")
}

func TestPublishStaged(t *testing.T) {
	root := withStagingDir(t)
	require.NoError(t, setupStagingDir())

	t.Run("moves file and creates parents", func(t *testing.T) {
		staged := filepath.Join(absStagePath, "up-manual")
		require.NoError(t, os.WriteFile(staged, []byte("payload"), 0o644))

		dst := filepath.Join(root, "x", "y", "out.bin")
		require.NoError(t, publishStaged(staged, dst))

		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		assert.Equal(t, "payload", string(got))
		assert.NoFileExists(t, staged)
	})

	t.Run("missing staged file", func(t *testing.T) {
		err := publishStaged(filepath.Join(absStagePath, "up-absent"), filepath.Join(root, "o.bin"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "publish rename")
	})

	t.Run("parent is a regular file", func(t *testing.T) {
		require.NoError(t, os.WriteFile(filepath.Join(root, "blocker"), []byte("f"), 0o644))

		err := publishStaged(filepath.Join(absStagePath, "up-any"), filepath.Join(root, "blocker", "o.bin"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "create parent")
	})
}

func TestSweepStagingOrphans_MissingDirDoesNotPanic(t *testing.T) {
	root := withStagingDir(t)

	assert.NotPanics(t, func() { sweepStagingOrphans(filepath.Join(root, "absent")) })
}

func TestReserveStagingName(t *testing.T) {
	withStagingDir(t)

	a, err := reserveStagingName("old-")
	require.NoError(t, err)

	b, err := reserveStagingName("old-")
	require.NoError(t, err)

	assert.NotEqual(t, a, b, "names must be unique")
	assert.Equal(t, absStagePath, filepath.Dir(a))
	assert.True(t, strings.HasPrefix(filepath.Base(a), "old-"))
	assert.True(t, looksLikeStagingArtifact(filepath.Base(a)), "reserved names must be swept on startup")
}
