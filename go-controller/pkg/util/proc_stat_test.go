// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// procStatLine returns a /proc/<pid>/stat line in the kernel's format
// (proc(5)) with the given state, utime (14), stime (15) and start time (22).
func procStatLine(pid int, comm, state string, utime, stime, startTime uint64) string {
	return fmt.Sprintf("%d (%s) %s 1 %d %d 0 -1 4194560 1500 0 0 0 %d %d 0 0 20 0 4 0 %d "+
		"300000000 5000 18446744073709551615 1 1 0 0 0 0 0 0 0 0 0 0 17 1 0 0 0 0 0 0 0 0 0 0 0 0 0\n",
		pid, comm, state, pid, pid, utime, stime, startTime)
}

func writeStatFile(t *testing.T, procRoot string, pid int, content string) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(content), 0o644))
}

func TestReadProcStat(t *testing.T) {
	procRoot := t.TempDir()
	// A command name may hold spaces and parentheses, so a naive split by
	// spaces would read the wrong fields.
	writeStatFile(t, procRoot, 17, procStatLine(17, "ovn) S (x) T", "Z", 50, 20, 1000))
	writeStatFile(t, procRoot, 18, "18 ovn-northd S 1\n")
	writeStatFile(t, procRoot, 19, "19 (ovn-northd) S 1 19 19\n")
	writeStatFile(t, procRoot, 20, "20 (ovn-northd) S 1 20 20 0 -1 4194560 1500 0 0 0 x 20 0 0 20 0 4 0 1000 1 1\n")

	stat, err := ReadProcStat(procRoot, 17)
	require.NoError(t, err)
	assert.Equal(t, &ProcStat{State: "Z", CPUTicks: 70, StartTime: 1000}, stat)
	assert.Equal(t, 700*time.Millisecond, stat.CPUTime())

	_, err = ReadProcStat(procRoot, 18)
	require.ErrorContains(t, err, "unexpected format")

	_, err = ReadProcStat(procRoot, 19)
	require.ErrorContains(t, err, "unexpected format")

	_, err = ReadProcStat(procRoot, 20)
	require.ErrorContains(t, err, "unexpected field")

	_, err = ReadProcStat(procRoot, 21)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestProcStatState(t *testing.T) {
	tests := []struct {
		state   string
		gone    bool
		stopped bool
	}{
		{state: "R"},
		{state: "S"},
		{state: "D"},
		{state: "T", stopped: true},
		{state: "t", stopped: true},
		{state: "Z", gone: true},
		{state: "X", gone: true},
		{state: "x", gone: true},
	}
	for _, tc := range tests {
		t.Run(tc.state, func(t *testing.T) {
			stat := &ProcStat{State: tc.state}
			assert.Equal(t, tc.gone, stat.Gone())
			assert.Equal(t, tc.stopped, stat.Stopped())
		})
	}
}
