// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli/v2"

	kexec "k8s.io/utils/exec"

	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func setFakeExec(t *testing.T, cmds []*ovntest.ExpectedCmd) *ovntest.FakeExec {
	t.Helper()
	fexec := ovntest.NewFakeExec()
	fexec.AddFakeCmds(cmds)
	if err := util.SetExec(fexec); err != nil {
		t.Fatalf("failed to set the fake exec: %v", err)
	}
	t.Cleanup(util.ResetRunner)
	return fexec
}

// commandTimeoutErr returns the error that k8s.io/utils/exec reports for an OVS
// or OVN utility that ran out of its --timeout: the utility dies of SIGALRM.
func commandTimeoutErr(t *testing.T) error {
	t.Helper()
	err := kexec.New().Command("sh", "-c", "kill -ALRM $$").Run()
	if !util.IsCommandTimeout(err) {
		t.Fatalf("expected the shell to die of SIGALRM, got: %v", err)
	}
	return err
}

// fakeProc is a process that a test puts into a fake /proc.
type fakeProc struct {
	pid   int
	comm  string
	state string
	// cpuTicks is utime plus stime, and startTime the start time after boot,
	// both in clock ticks.
	cpuTicks  uint64
	startTime uint64
}

// writeStat writes p's /proc/<pid>/stat below procRoot, in the kernel's format
// (proc(5)).
func (p fakeProc) writeStat(procRoot string) error {
	dir := filepath.Join(procRoot, strconv.Itoa(p.pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	utime := p.cpuTicks / 2
	stat := fmt.Sprintf("%d (%s) %s 1 %d %d 0 -1 4194560 1500 0 0 0 %d %d 0 0 20 0 4 0 %d "+
		"300000000 5000 18446744073709551615 1 1 0 0 0 0 0 0 0 0 0 0 17 1 0 0 0 0 0 0 0 0 0 0 0 0 0\n",
		p.pid, p.comm, p.state, p.pid, p.pid, utime, p.cpuTicks-utime, p.startTime)
	return os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644)
}

// writeFakeProc writes p's pid file and its /proc/<pid>/stat below dir. It
// returns the paths of the pid file and of the fake /proc.
func writeFakeProc(t *testing.T, dir string, p fakeProc) (pidFile, procRoot string) {
	t.Helper()
	pidFile = filepath.Join(dir, "run", p.comm+".pid")
	procRoot = filepath.Join(dir, "proc")
	if err := os.MkdirAll(filepath.Dir(pidFile), 0o755); err != nil {
		t.Fatalf("failed to create %s: %v", filepath.Dir(pidFile), err)
	}
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d\n", p.pid)), 0o644); err != nil {
		t.Fatalf("failed to write %s: %v", pidFile, err)
	}
	if err := p.writeStat(procRoot); err != nil {
		t.Fatalf("failed to write the stat file: %v", err)
	}
	return pidFile, procRoot
}

// copyCmds returns copies of cmds: FakeExec prefixes the command path and
// marks commands as called, so cases cannot share them.
func copyCmds(cmds ...*ovntest.ExpectedCmd) []*ovntest.ExpectedCmd {
	copies := make([]*ovntest.ExpectedCmd, 0, len(cmds))
	for _, cmd := range cmds {
		c := *cmd
		copies = append(copies, &c)
	}
	return copies
}

// TestNorthdReadiness checks the ovn-northd probe: one 3 s status call where a
// timeout counts as busy, the process check, and the NB-to-SB e2e_timestamp
// lag read with 5 s ovn-nbctl and ovn-sbctl calls that are not retried.
func TestNorthdReadiness(t *testing.T) {
	const (
		statusCmd = "ovn-appctl --timeout=3 -t ovn-northd status"
		nbCmd     = "ovn-nbctl --timeout=5 --if-exists get NB_Global . options:e2e_timestamp"
		sbCmd     = "ovn-sbctl --timeout=5 --if-exists get SB_Global . options:e2e_timestamp"
		nbStamp   = 1764500000
	)
	timeout := commandTimeoutErr(t)
	exitStatus1 := fmt.Errorf("exit status 1")
	// ovn-nbctl and ovn-sbctl quote the value because it starts with a digit.
	stamp := func(s int) string { return fmt.Sprintf("%q", strconv.Itoa(s)) }
	active := &ovntest.ExpectedCmd{Cmd: statusCmd, Output: "Status: active\n"}
	busy := &ovntest.ExpectedCmd{Cmd: statusCmd, Err: timeout}
	nb := &ovntest.ExpectedCmd{Cmd: nbCmd, Output: stamp(nbStamp)}
	sbLag := func(lag int) *ovntest.ExpectedCmd {
		return &ovntest.ExpectedCmd{Cmd: sbCmd, Output: stamp(nbStamp - lag)}
	}

	tests := []struct {
		name string
		// state is the process state in the fake /proc; "" leaves the process out.
		state      string
		noPidFile  bool
		maxLag     time.Duration
		cmds       []*ovntest.ExpectedCmd
		wantErrHas string
	}{
		{
			name:  "a status timeout with a 20 s lag passes",
			state: "R",
			cmds:  []*ovntest.ExpectedCmd{busy, nb, sbLag(20)},
		},
		{
			name:  "active with a 400 s lag passes the 600 s default",
			state: "S",
			cmds:  []*ovntest.ExpectedCmd{active, nb, sbLag(400)},
		},
		{
			name:       "a 400 s lag fails a 300 s limit",
			state:      "S",
			maxLag:     300 * time.Second,
			cmds:       []*ovntest.ExpectedCmd{busy, nb, sbLag(400)},
			wantErrHas: "trails the NB database by 6m40s, more than 5m0s",
		},
		{
			name:       "a 601 s lag fails the 600 s default",
			state:      "R",
			cmds:       []*ovntest.ExpectedCmd{busy, nb, sbLag(601)},
			wantErrHas: "trails the NB database by 10m1s",
		},
		{
			name:  "an SB value newer than NB passes",
			state: "S",
			cmds:  []*ovntest.ExpectedCmd{active, nb, sbLag(-30)},
		},
		{
			name:  "paused passes without reading the databases",
			state: "S",
			cmds:  []*ovntest.ExpectedCmd{{Cmd: statusCmd, Output: "Status: paused\n"}},
		},
		{
			name:  "standby with a 20 s lag passes",
			state: "S",
			cmds:  []*ovntest.ExpectedCmd{{Cmd: statusCmd, Output: "Status: standby\n"}, nb, sbLag(20)},
		},
		{
			name:       "standby with a 601 s lag fails",
			state:      "S",
			cmds:       []*ovntest.ExpectedCmd{{Cmd: statusCmd, Output: "Status: standby\n"}, nb, sbLag(601)},
			wantErrHas: "trails the NB database by 10m1s",
		},
		{
			name:       "an unknown status fails",
			state:      "S",
			cmds:       []*ovntest.ExpectedCmd{{Cmd: statusCmd, Output: "Status: lost\n"}},
			wantErrHas: `status is "lost"`,
		},
		{
			name:  "Connection refused from status fails at once",
			state: "S",
			cmds: []*ovntest.ExpectedCmd{{
				Cmd:    statusCmd,
				Err:    exitStatus1,
				Stderr: "2026-11-30T00:00:00Z|00001|unixctl|WARN|failed to connect to /var/run/ovn/ovn-northd.1.ctl\novn-appctl: cannot connect to \"/var/run/ovn/ovn-northd.1.ctl\" (Connection refused)\n",
			}},
			wantErrHas: "failed to get status from ovn-northd",
		},
		{
			name:  "Connection refused from the NB database fails without a retry",
			state: "S",
			cmds: []*ovntest.ExpectedCmd{active, {
				Cmd:    nbCmd,
				Err:    exitStatus1,
				Stderr: "ovn-nbctl: unix:/var/run/ovn/ovnnb_db.sock: database connection failed (Connection refused)\n",
			}},
			wantErrHas: "failed to read NB_Global options:e2e_timestamp",
		},
		{
			name:  "Connection refused from the SB database fails without a retry",
			state: "S",
			cmds: []*ovntest.ExpectedCmd{active, nb, {
				Cmd:    sbCmd,
				Err:    exitStatus1,
				Stderr: "ovn-sbctl: unix:/var/run/ovn/ovnsb_db.sock: database connection failed (Connection refused)\n",
			}},
			wantErrHas: "failed to read SB_Global options:e2e_timestamp",
		},
		{
			name:  "a missing NB e2e_timestamp passes without reading SB",
			state: "S",
			cmds:  []*ovntest.ExpectedCmd{active, {Cmd: nbCmd}},
		},
		{
			name:       "a missing SB e2e_timestamp fails while NB has one",
			state:      "S",
			cmds:       []*ovntest.ExpectedCmd{busy, nb, {Cmd: sbCmd}},
			wantErrHas: "has not copied NB_Global options:e2e_timestamp 1764500000 to SB_Global yet",
		},
		{
			name:  "an NB read timeout passes",
			state: "S",
			cmds:  []*ovntest.ExpectedCmd{active, {Cmd: nbCmd, Err: timeout}},
		},
		{
			name:  "an SB read timeout passes",
			state: "S",
			cmds:  []*ovntest.ExpectedCmd{busy, nb, {Cmd: sbCmd, Err: timeout}},
		},
		{
			name:       "an invalid NB e2e_timestamp fails",
			state:      "S",
			cmds:       []*ovntest.ExpectedCmd{active, {Cmd: nbCmd, Output: `"soon"`}},
			wantErrHas: `invalid NB_Global options:e2e_timestamp "soon"`,
		},
		{
			name:       "a missing pid file fails",
			state:      "S",
			noPidFile:  true,
			wantErrHas: "ovn-northd is not running",
		},
		{
			name:       "a pid without a process fails",
			wantErrHas: "ovn-northd (pid 4242) is not running",
		},
		{
			name:       "a zombie fails",
			state:      "Z",
			wantErrHas: "ovn-northd (pid 4242) has exited",
		},
		{
			name:       "a stopped process fails",
			state:      "T",
			wantErrHas: "ovn-northd (pid 4242) is stopped",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pidFile, procRoot := writeFakeProc(t, dir, fakeProc{pid: 4242, comm: "ovn-northd", state: tc.state})
			if tc.state == "" {
				if err := os.RemoveAll(filepath.Join(procRoot, "4242")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.noPidFile {
				if err := os.Remove(pidFile); err != nil {
					t.Fatal(err)
				}
			}
			fexec := setFakeExec(t, copyCmds(tc.cmds...))
			maxLag := tc.maxLag
			if maxLag == 0 {
				maxLag = defaultNorthdMaxLagSeconds * time.Second
			}
			probe := &northdProbe{pidFile: pidFile, procRoot: procRoot, maxLag: maxLag}

			err := probe.check("ovn-northd")
			switch {
			case tc.wantErrHas == "" && err != nil:
				t.Fatalf("expected the probe to pass, got: %v", err)
			case tc.wantErrHas != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrHas)):
				t.Fatalf("expected an error containing %q, got: %v", tc.wantErrHas, err)
			}
			if !fexec.CalledMatchesExpected() {
				t.Fatal(fexec.ErrorDesc())
			}
		})
	}
}

// TestReadinessProbeMaxLagFlag checks that the command rejects a northd max lag
// below 1 s before it runs any check.
func TestReadinessProbeMaxLagFlag(t *testing.T) {
	cmd := ReadinessProbeCommand
	app := &cli.App{Commands: []*cli.Command{&cmd}}
	err := app.Run([]string{"ovn-kube-util", "readiness-probe", "-t", "ovn-northd", "--northd-max-lag-seconds", "0"})
	if err == nil || !strings.Contains(err.Error(), "--northd-max-lag-seconds must be at least 1") {
		t.Fatalf("expected the max lag to be rejected, got: %v", err)
	}
}

// TestOVNControllerReadiness checks the ovn-controller probe: a 12 s
// connection-status call whose timeout passes as busy only while
// ovn-controller uses CPU, a 12 s lflow_run call cached per pid and start
// time, and the two 5 s calls to the host's OVS daemons.
func TestOVNControllerReadiness(t *testing.T) {
	const (
		connCmd  = "ovs-appctl --timeout=12 -t ovn-controller connection-status"
		lflowCmd = "ovs-appctl --timeout=12 -t ovn-controller coverage/read-counter lflow_run"
		// cacheKey is the pid and start time of proc below.
		cacheKey = "4242 1000"
	)
	proc := fakeProc{pid: 4242, comm: "ovn-controller", state: "S", cpuTicks: 5000, startTime: 1000}
	timeout := commandTimeoutErr(t)
	connected := &ovntest.ExpectedCmd{Cmd: connCmd, Output: "connected\n"}
	noAnswer := &ovntest.ExpectedCmd{Cmd: connCmd, Err: timeout}
	lflowRan := &ovntest.ExpectedCmd{Cmd: lflowCmd, Output: "7\n"}
	// used adds CPU time, in clock ticks of 10 ms, while connection-status runs.
	used := func(ticks uint64) func(*fakeProc) {
		return func(p *fakeProc) { p.cpuTicks += ticks }
	}

	tests := []struct {
		name string
		// cache is the lflow-ready file before the probe; "" leaves it out.
		cache string
		conn  *ovntest.ExpectedCmd
		// during changes the process while connection-status runs.
		during func(*fakeProc)
		// lflow is the lflow_run call, if the probe makes it.
		lflow *ovntest.ExpectedCmd
		// host is whether the probe goes on to the host's OVS daemons.
		host       bool
		wantErrHas string
		// wantCache is the lflow-ready file after the probe.
		wantCache string
	}{
		{
			name:      "connected with lflow_run above 0 passes and caches the pid and start time",
			conn:      connected,
			lflow:     lflowRan,
			host:      true,
			wantCache: cacheKey,
		},
		{
			name:      "the cache skips lflow_run for the same pid and start time",
			cache:     cacheKey,
			conn:      connected,
			host:      true,
			wantCache: cacheKey,
		},
		{
			name:      "a cache for another pid is replaced",
			cache:     "17 1000",
			conn:      connected,
			lflow:     lflowRan,
			host:      true,
			wantCache: cacheKey,
		},
		{
			name:      "a cache for another start time is replaced",
			cache:     "4242 900",
			conn:      connected,
			lflow:     lflowRan,
			host:      true,
			wantCache: cacheKey,
		},
		{
			name:      "a timeout with 4 s of CPU in 12 s passes as busy",
			cache:     cacheKey,
			conn:      noAnswer,
			during:    used(400),
			host:      true,
			wantCache: cacheKey,
		},
		{
			name:      "a busy new process still needs lflow_run",
			conn:      noAnswer,
			during:    used(400),
			lflow:     lflowRan,
			host:      true,
			wantCache: cacheKey,
		},
		{
			name:       "a timeout with 1 s of CPU fails",
			cache:      cacheKey,
			conn:       noAnswer,
			during:     used(100),
			wantErrHas: "used only 1s of CPU, less than the 3.6s of a busy daemon",
			wantCache:  cacheKey,
		},
		{
			name:       "a timeout while stopped fails",
			cache:      cacheKey,
			conn:       noAnswer,
			during:     func(p *fakeProc) { p.cpuTicks += 400; p.state = "T" },
			wantErrHas: "is in state T",
			wantCache:  cacheKey,
		},
		{
			name:       "a timeout that ends as a zombie fails",
			cache:      cacheKey,
			conn:       noAnswer,
			during:     func(p *fakeProc) { p.cpuTicks += 400; p.state = "Z" },
			wantErrHas: "is in state Z",
			wantCache:  cacheKey,
		},
		{
			name:       "a timeout across a restart fails",
			cache:      cacheKey,
			conn:       noAnswer,
			during:     func(p *fakeProc) { p.cpuTicks += 400; p.startTime = 2000 },
			wantErrHas: "is a new process",
			wantCache:  cacheKey,
		},
		{
			name:       "not connected fails",
			cache:      cacheKey,
			conn:       &ovntest.ExpectedCmd{Cmd: connCmd, Output: "not connected\n"},
			wantErrHas: `is not connected to OVN SB database, status: (not connected)`,
			wantCache:  cacheKey,
		},
		{
			name: "another connection-status error fails",
			conn: &ovntest.ExpectedCmd{
				Cmd:    connCmd,
				Err:    fmt.Errorf("exit status 1"),
				Stderr: "ovs-appctl: cannot connect to \"/var/run/ovn/ovn-controller.4242.ctl\" (Connection refused)\n",
			},
			wantErrHas: "Connection refused",
		},
		{
			name:       "lflow_run 0 fails and is not cached",
			conn:       connected,
			lflow:      &ovntest.ExpectedCmd{Cmd: lflowCmd, Output: "0\n"},
			wantErrHas: "has not completed logical flows processing yet",
		},
		{
			name:       "an lflow_run timeout fails",
			conn:       connected,
			lflow:      &ovntest.ExpectedCmd{Cmd: lflowCmd, Err: timeout},
			wantErrHas: "failed getting coverage/read-counter",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pidFile, procRoot := writeFakeProc(t, dir, proc)
			probe := &ovnControllerProbe{
				ovnRunDir: filepath.Dir(pidFile),
				ovsRunDir: filepath.Join(dir, "openvswitch"),
				procRoot:  procRoot,
			}
			cacheFile := filepath.Join(probe.ovnRunDir, lflowReadyFile)
			if tc.cache != "" {
				if err := os.WriteFile(cacheFile, []byte(tc.cache+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(probe.ovsRunDir, 0o755); err != nil {
				t.Fatal(err)
			}
			for name, pid := range map[string]string{"ovsdb-server.pid": "100\n", "ovs-vswitchd.pid": "200\n"} {
				if err := os.WriteFile(filepath.Join(probe.ovsRunDir, name), []byte(pid), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			conn := *tc.conn
			if tc.during != nil {
				conn.Action = func() error {
					p := proc
					tc.during(&p)
					return p.writeStat(procRoot)
				}
			}
			cmds := []*ovntest.ExpectedCmd{&conn}
			if tc.lflow != nil {
				cmds = append(cmds, tc.lflow)
			}
			if tc.host {
				cmds = append(cmds,
					&ovntest.ExpectedCmd{Cmd: "ovs-appctl --timeout=5 -t " +
						filepath.Join(probe.ovsRunDir, "ovsdb-server.100.ctl") + " ovsdb-server/list-dbs"},
					&ovntest.ExpectedCmd{Cmd: "ovs-appctl --timeout=5 -t " +
						filepath.Join(probe.ovsRunDir, "ovs-vswitchd.200.ctl") + " ofproto/list"})
			}
			fexec := setFakeExec(t, copyCmds(cmds...))

			err := probe.check("ovn-controller")
			switch {
			case tc.wantErrHas == "" && err != nil:
				t.Fatalf("expected the probe to pass, got: %v", err)
			case tc.wantErrHas != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrHas)):
				t.Fatalf("expected an error containing %q, got: %v", tc.wantErrHas, err)
			}
			if !fexec.CalledMatchesExpected() {
				t.Fatal(fexec.ErrorDesc())
			}
			cache, err := os.ReadFile(cacheFile)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(cache)); got != tc.wantCache {
				t.Fatalf("expected the lflow-ready cache %q, got %q", tc.wantCache, got)
			}
		})
	}
}

// TestOVNControllerReadinessProcess checks that the probe fails before any
// call when ovn-controller's pid file or process is missing or the process
// has exited.
func TestOVNControllerReadinessProcess(t *testing.T) {
	tests := []struct {
		name       string
		state      string
		noPidFile  bool
		wantErrHas string
	}{
		{name: "a missing pid file", state: "S", noPidFile: true, wantErrHas: "ovn-controller is not running"},
		{name: "a pid without a process", wantErrHas: "ovn-controller (pid 4242) is not running"},
		{name: "a zombie", state: "Z", wantErrHas: "ovn-controller (pid 4242) has exited"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pidFile, procRoot := writeFakeProc(t, t.TempDir(), fakeProc{pid: 4242, comm: "ovn-controller", state: tc.state})
			if tc.state == "" {
				if err := os.RemoveAll(filepath.Join(procRoot, "4242")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.noPidFile {
				if err := os.Remove(pidFile); err != nil {
					t.Fatal(err)
				}
			}
			fexec := setFakeExec(t, nil)
			probe := &ovnControllerProbe{ovnRunDir: filepath.Dir(pidFile), ovsRunDir: t.TempDir(), procRoot: procRoot}
			err := probe.check("ovn-controller")
			if err == nil || !strings.Contains(err.Error(), tc.wantErrHas) {
				t.Fatalf("expected an error containing %q, got: %v", tc.wantErrHas, err)
			}
			if !fexec.CalledMatchesExpected() {
				t.Fatal(fexec.ErrorDesc())
			}
		})
	}
}
