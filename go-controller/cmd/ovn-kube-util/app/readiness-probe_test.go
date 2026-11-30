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
}

// writeFakeProc writes p's pid file and its /proc/<pid>/stat, in the kernel's
// format (proc(5)), below dir. It returns the paths of the pid file and of the
// fake /proc.
func writeFakeProc(t *testing.T, dir string, p fakeProc) (pidFile, procRoot string) {
	t.Helper()
	pidFile = filepath.Join(dir, "run", p.comm+".pid")
	procRoot = filepath.Join(dir, "proc")
	statDir := filepath.Join(procRoot, strconv.Itoa(p.pid))
	for _, d := range []string{filepath.Dir(pidFile), statDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("failed to create %s: %v", d, err)
		}
	}
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d\n", p.pid)), 0o644); err != nil {
		t.Fatalf("failed to write %s: %v", pidFile, err)
	}
	stat := fmt.Sprintf("%d (%s) %s 1 %d %d 0 -1 4194560 1500 0 0 0 50 20 0 0 20 0 4 0 1000 "+
		"300000000 5000 18446744073709551615 1 1 0 0 0 0 0 0 0 0 0 0 17 1 0 0 0 0 0 0 0 0 0 0 0 0 0\n",
		p.pid, p.comm, p.state, p.pid, p.pid)
	if err := os.WriteFile(filepath.Join(statDir, "stat"), []byte(stat), 0o644); err != nil {
		t.Fatalf("failed to write the stat file: %v", err)
	}
	return pidFile, procRoot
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
			// Each test gets its own copies: FakeExec prefixes the command path and
			// marks commands as called.
			cmds := make([]*ovntest.ExpectedCmd, 0, len(tc.cmds))
			for _, cmd := range tc.cmds {
				c := *cmd
				cmds = append(cmds, &c)
			}
			fexec := setFakeExec(t, cmds)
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

// TestOVNControllerReadinessCallTimeout checks that the two calls to ovn-controller
// itself use readinessCallTimeout. The lflow_run counter is 0, so the check stops
// before it reads the OVS pid files and calls ovsdb-server and ovs-vswitchd.
func TestOVNControllerReadinessCallTimeout(t *testing.T) {
	fexec := setFakeExec(t, []*ovntest.ExpectedCmd{
		{Cmd: "ovs-appctl --timeout=12 -t ovn-controller connection-status", Output: "connected"},
		{Cmd: "ovs-appctl --timeout=12 -t ovn-controller coverage/read-counter lflow_run", Output: "0"},
	})
	err := ovnControllerReadiness("ovn-controller")
	if err == nil || !strings.Contains(err.Error(), "has not completed logical flows processing yet") {
		t.Fatalf("expected the lflow_run check to fail, got: %v", err)
	}
	if !fexec.CalledMatchesExpected() {
		t.Fatal(fexec.ErrorDesc())
	}
}
