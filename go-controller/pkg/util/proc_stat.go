// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// procClockTick is the unit of the times in /proc/<pid>/stat. The kernel
// reports them in USER_HZ, which is 100 on every Linux architecture whatever
// the kernel's own HZ.
const procClockTick = time.Second / 100

// ProcStat holds the fields of /proc/<pid>/stat that the readiness probes use.
type ProcStat struct {
	// State is the one-letter process state from proc(5), such as R, S, D,
	// T (stopped), t (tracing stop), Z (zombie) or X (dead).
	State string
	// CPUTicks is the user plus system CPU time of all the process's threads
	// (fields 14 and 15), in clock ticks.
	CPUTicks uint64
	// StartTime is when the process started, in clock ticks after boot
	// (field 22). Pids are reused, so pid and start time together name one
	// process.
	StartTime uint64
}

// Gone reports whether the process has exited and only its zombie or dead
// entry is left.
func (s *ProcStat) Gone() bool {
	return s.State == "Z" || s.State == "X" || s.State == "x"
}

// Stopped reports whether the process is stopped by a signal or a tracer,
// so it cannot run its main loop.
func (s *ProcStat) Stopped() bool {
	return s.State == "T" || s.State == "t"
}

// CPUTime returns CPUTicks as a duration.
func (s *ProcStat) CPUTime() time.Duration {
	return time.Duration(s.CPUTicks) * procClockTick
}

// ReadProcStat reads /proc/<pid>/stat below procRoot, which is /proc except in
// tests. The pid belongs to the PID namespace that procRoot shows.
func ReadProcStat(procRoot string, pid int) (*ProcStat, error) {
	path := filepath.Join(procRoot, strconv.Itoa(pid), "stat")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// The second field is the command name in parentheses, which may itself hold
	// spaces and parentheses, so the numbered fields are counted from the last ')'.
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return nil, fmt.Errorf("unexpected format of %s: %q", path, data)
	}
	// fields[0] is field 3 of proc(5), so field N is fields[N-3].
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 {
		return nil, fmt.Errorf("unexpected format of %s: %q", path, data)
	}
	field := func(n int) (uint64, error) {
		value, err := strconv.ParseUint(fields[n-3], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("unexpected field %d in %s: %v", n, path, err)
		}
		return value, nil
	}
	utime, err := field(14)
	if err != nil {
		return nil, err
	}
	stime, err := field(15)
	if err != nil {
		return nil, err
	}
	startTime, err := field(22)
	if err != nil {
		return nil, err
	}
	return &ProcStat{State: fields[0], CPUTicks: utime + stime, StartTime: startTime}, nil
}
