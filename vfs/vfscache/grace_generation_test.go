package vfscache

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/require"
)

func TestRemovedGraceReaderDoesNotOverwriteReplacementMetadata(t *testing.T) {
	r, c := newItemTestCacheHandleCaching(t, time.Hour)
	_, object, old := newFile(t, r, c, "reused-name")
	require.NoError(t, old.Open(object))
	buf := make([]byte, 1)
	_, err := old.ReadAt(buf, 0)
	require.NoError(t, err)
	require.NoError(t, old.Close(nil))
	old.mu.Lock()
	require.NotNil(t, old.graceTimer)
	retainedFD := old.fd
	require.NotNil(t, retainedFD)
	old.graceTimer.Stop() // Drive the queued callback deterministically below.
	old.mu.Unlock()
	c.Remove("reused-name")
	// ReadAt checks descriptor closure on both systems. Windows Stat may
	// expose ERROR_INVALID_HANDLE instead of wrapping os.ErrClosed.
	_, err = retainedFD.ReadAt(make([]byte, 1), 0)
	require.ErrorIs(t, err, os.ErrClosed, "removed reader leaked its old descriptor")

	// A new local generation uses the same cache pathname, while the removed
	// reader still has its original descriptor and delayed close callback.
	c.opt.WriteBack = fs.Duration(time.Hour)
	fresh, _ := c.get("reused-name")
	require.NotSame(t, old, fresh)
	require.NoError(t, fresh.Open(nil))
	_, err = fresh.WriteAt([]byte("new pending bytes"), 0)
	require.NoError(t, err)
	require.NoError(t, fresh.Close(nil))
	readInfo := func() Info {
		raw, err := os.ReadFile(c.toOSPathMeta("reused-name"))
		require.NoError(t, err)
		var info Info
		require.NoError(t, json.Unmarshal(raw, &info))
		return info
	}
	before := readInfo()
	require.True(t, before.Dirty)
	require.Equal(t, int64(len("new pending bytes")), before.Size)
	old.closeAfterGrace()
	after := readInfo()
	require.Equal(t, before, after, "removed reader rewrote a new generation's durable authority")
	data, err := os.ReadFile(c.toOSPath("reused-name"))
	require.NoError(t, err)
	require.Equal(t, "new pending bytes", string(data))
}
