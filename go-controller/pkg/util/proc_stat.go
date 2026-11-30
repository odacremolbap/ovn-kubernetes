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
)

// ProcStat holds the fields of /proc/<pid>/stat that the readiness probes use.
type ProcStat struct {
	// State is the one-letter process state from proc(5), such as R, S, D,
	// T (stopped), t (tracing stop), Z (zombie) or X (dead).
	State string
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
	// fields[0] is field 3 of proc(5).
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 1 {
		return nil, fmt.Errorf("unexpected format of %s: %q", path, data)
	}
	return &ProcStat{State: fields[0]}, nil
}
