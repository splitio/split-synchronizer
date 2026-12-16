package storage

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	generationCrashHelperEnv  = "FME_GENERATION_CRASH_HELPER_DESTINATION"
	generationCrashExitStatus = 3
)

// TestGenerationCrashHelper runs only in the child process started by TestCommitIncrementalCrashDuringMutationKeepsPreviousGeneration.
// It exits the process at the first entity write, while the destination transaction is still uncommitted.
func TestGenerationCrashHelper(t *testing.T) {
	path := os.Getenv(generationCrashHelperEnv)
	if path == "" {
		t.Skip("helper process only")
	}
	persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
	_ = persistence.commitIncremental(context.Background(), path, incrementalCommitManifest(7, 43), func(bucket, _ string) {
		if bucket != string(generationManifestBucket) {
			os.Exit(generationCrashExitStatus)
		}
	})
	t.Fatal("helper completed without reaching the crash point")
}

func TestCommitIncrementalCrashDuringMutationKeepsPreviousGeneration(t *testing.T) {
	previousManifest := incrementalCommitManifest(6, 42)
	path := newIncrementalCommitDestination(t, "old", "42", previousManifest)

	cmd := exec.Command(os.Args[0], "-test.run=^TestGenerationCrashHelper$", "-test.count=1")
	// The child exits without Discard, so its BoltInMemoryMode temp file would leak. Pointing TMPDIR at a
	// parent-owned directory lets TempDir cleanup remove it. Later duplicate keys override os.Environ entries.
	cmd.Env = append(os.Environ(), generationCrashHelperEnv+"="+path, "TMPDIR="+t.TempDir())
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.True(t, errors.As(err, &exitErr), "helper must exit at the crash point: %v\n%s", err, output)
	require.Equal(t, generationCrashExitStatus, exitErr.ExitCode(), "%s", output)

	assert.Equal(t, previousManifest, readCommittedManifest(t, path), "the previous manifest must survive the crash")
	contents := readBoltContents(t, path)
	assert.Equal(t, "old", contents["flags"]["split-a"], "no entity from the crashed commit may be visible")
	assert.Equal(t, int64(42), readStoredSplitCursor(t, path))

	persistence, _ := newIncrementalCommitCandidate(t, "new", "43")
	manifest := incrementalCommitManifest(7, 43)
	require.NoError(t, persistence.CommitIncremental(context.Background(), path, manifest), "a fresh candidate must reconcile after the crash")
	assert.Equal(t, manifest, readCommittedManifest(t, path))
	assert.Equal(t, "new", readBoltContents(t, path)["flags"]["split-a"])
	assert.Equal(t, int64(43), readStoredSplitCursor(t, path))
}
