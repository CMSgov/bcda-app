package utils

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateDir(t *testing.T) {
	dir := t.TempDir()
	testDir := dir + "/testdir"

	err := CreateDir(testDir)
	assert.NoError(t, err)
	assert.DirExists(t, testDir)

	info, err := os.Stat(testDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0744), info.Mode().Perm())

	// run it again for idempotency
	err = CreateDir(testDir)
	assert.NoError(t, err)
	assert.DirExists(t, testDir)
}

func TestCreateDirWithPerm(t *testing.T) {
	dir := t.TempDir()
	parentDir := filepath.Join(dir, "dpc")
	jobDir := filepath.Join(parentDir, "12345")

	err := CreateDirWithPerm(jobDir, 0755)
	require.NoError(t, err)
	assert.DirExists(t, jobDir)

	for _, p := range []string{parentDir, jobDir} {
		info, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0755), info.Mode().Perm())
	}

	// run it again for idempotency
	err = CreateDirWithPerm(jobDir, 0755)
	require.NoError(t, err)
}
