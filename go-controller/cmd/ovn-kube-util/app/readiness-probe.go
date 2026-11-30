// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v2"

	"k8s.io/klog/v2"
	kexec "k8s.io/utils/exec"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

const (
	// readinessCallTimeout is the per-call timeout, in seconds, for the appctl
	// calls to ovn-controller itself. It answers appctl calls from its main loop,
	// so a call waits while it recomputes logical flows, which takes several
	// seconds on clusters with thousands of nodes (up to 10.8 s per loop at 5000
	// nodes). The calls run one after another, so the kubelet's timeoutSeconds
	// for this probe must cover their sum.
	readinessCallTimeout = 12

	// northdStatusTimeout is the timeout, in seconds, of the one appctl call to
	// ovn-northd. northd answers only between engine runs, and back-to-back runs
	// took 15-57 s each at 7003 nodes, so no practical timeout waits one out.
	// A timeout counts as busy, and the e2e_timestamp lag decides instead.
	northdStatusTimeout = 3

	// northdDBReadTimeout is the timeout, in seconds, of each e2e_timestamp read
	// from the node's own NB and SB ovsdb-servers. With the status call the
	// northd probe takes at most 3 + 5 + 5 = 13 s.
	northdDBReadTimeout = 5

	// defaultNorthdMaxLagSeconds is how many seconds the southbound copy of
	// e2e_timestamp may trail the northbound value. The lag reaches about two
	// engine runs plus the 30 s write interval, plus one backoff wait of at most
	// one run, and a run is projected at 21-116 s at 10003 nodes, so the worst
	// lag is about 380 s. A hung northd turns NotReady after this lag plus
	// failureThreshold x periodSeconds.
	defaultNorthdMaxLagSeconds = 600

	northdMaxLagFlag = "northd-max-lag-seconds"

	// e2eTimestampOption is the key that ovnkube-controller sets to the Unix time
	// in NB_Global options every 30 s. northd copies NB_Global options into
	// SB_Global options when it runs.
	e2eTimestampOption = "options:e2e_timestamp"

	// lflowReadyFile caches, in ovn-controller's run directory, the pid and
	// start time of the ovn-controller process whose lflow_run counter was
	// last seen above 0.
	lflowReadyFile = "ovn-controller.lflow-ready"

	defaultProcRoot = "/proc"
)

type readinessFunc func(string) error

// readinessCallbacks maps each --target to its check.
func readinessCallbacks(northdMaxLag time.Duration) map[string]readinessFunc {
	ovnController := &ovnControllerProbe{
		ovnRunDir: config.OvnSouth.RunDir,
		ovsRunDir: config.OvsPaths.RunDir,
		procRoot:  defaultProcRoot,
	}
	northd := &northdProbe{
		pidFile:  filepath.Join(config.OvnNorth.RunDir, "ovn-northd.pid"),
		procRoot: defaultProcRoot,
		maxLag:   northdMaxLag,
	}
	return map[string]readinessFunc{
		"ovn-controller": ovnController.check,
		"ovnnb-db":       ovnNBDBReadiness,
		"ovnsb-db":       ovnSBDBReadiness,
		"ovn-northd":     northd.check,
		"ovs-daemons":    ovsDaemonsReadiness,
		"ovnkube-node":   ovnNodeReadiness,
	}
}

// runningProcess returns the pid in the daemon's pid file and its process
// state. It fails when the pid file is missing or names a process that has
// exited or is stopped. An appctl call alone cannot tell a stopped daemon from
// a busy one: the call times out in both cases.
func runningProcess(name, pidFile, procRoot string) (int, *util.ProcStat, error) {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, nil, fmt.Errorf("%s is not running: %v", name, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, nil, fmt.Errorf("invalid pid file %s: %v", pidFile, err)
	}
	stat, err := util.ReadProcStat(procRoot, pid)
	if err != nil {
		return 0, nil, fmt.Errorf("%s (pid %d) is not running: %v", name, pid, err)
	}
	if stat.Gone() {
		return 0, nil, fmt.Errorf("%s (pid %d) has exited, process state %s", name, pid, stat.State)
	}
	if stat.Stopped() {
		return 0, nil, fmt.Errorf("%s (pid %d) is stopped, process state %s", name, pid, stat.State)
	}
	return pid, stat, nil
}

// ovnControllerProbe checks that ovn-controller is connected to the SB
// database and has computed logical flows once, and that the host's
// ovsdb-server and ovs-vswitchd answer.
type ovnControllerProbe struct {
	// ovnRunDir holds ovn-controller's pid file and the lflow_run cache. It is
	// a hostPath, so the cache outlives the container.
	ovnRunDir string
	// ovsRunDir holds the pid files of the host's ovsdb-server and ovs-vswitchd.
	ovsRunDir string
	// procRoot is /proc except in tests.
	procRoot string
}

// check is the ovn-controller readiness check. ovn-controller answers appctl
// only between runs of its main loop, and every node join forces a full
// recompute on every node, so a connection-status call that times out while
// ovn-controller keeps using CPU counts as busy (util.RunOVSAppctlBusyAware).
// The lflow_run check costs another call of up to 12 s, so it runs only until
// it first passes for a process. The worst case is 12 + 12 + 5 + 5 = 34 s for
// a new process and 22 s after that.
func (p *ovnControllerProbe) check(target string) error {
	pid, stat, err := runningProcess(target, filepath.Join(p.ovnRunDir, "ovn-controller.pid"), p.procRoot)
	if err != nil {
		return err
	}
	output, busy, err := util.RunOVSAppctlBusyAware(p.procRoot, pid, readinessCallTimeout, "-t", target, "connection-status")
	if err != nil {
		return fmt.Errorf("failed getting connection status of %q: %v", target, err)
	} else if !busy && output != "connected" {
		return fmt.Errorf("%q is not connected to OVN SB database, status: (%s)", target, output)
	}
	if err = p.checkLflowRun(target, pid, stat.StartTime); err != nil {
		return err
	}

	// Ensure that the ovs-vswitchd and ovsdb-server processes that ovn-controller
	// dependent on are running and you need to use ovs-appctl via the unix control path
	ovsdbPid, err := os.ReadFile(filepath.Join(p.ovsRunDir, "ovsdb-server.pid"))
	if err != nil {
		return fmt.Errorf("failed to get pid for ovsdb-server process: %v", err)
	}
	ctlFile := filepath.Join(p.ovsRunDir, fmt.Sprintf("ovsdb-server.%s.ctl", strings.Trim(string(ovsdbPid), " \n")))
	_, _, err = util.RunOVSAppctlWithTimeout(5, "-t", ctlFile, "ovsdb-server/list-dbs")
	if err != nil {
		return fmt.Errorf("failed retrieving list of databases from ovsdb-server: %v", err)
	}

	ovsPid, err := os.ReadFile(filepath.Join(p.ovsRunDir, "ovs-vswitchd.pid"))
	if err != nil {
		return fmt.Errorf("failed to get pid for ovs-vswitchd process: %v", err)
	}
	ctlFile = filepath.Join(p.ovsRunDir, fmt.Sprintf("ovs-vswitchd.%s.ctl", strings.Trim(string(ovsPid), " \n")))
	_, _, err = util.RunOVSAppctlWithTimeout(5, "-t", ctlFile, "ofproto/list")
	if err != nil {
		return fmt.Errorf("failed to retrieve ofproto instances from ovs-vswitchd: %v", err)
	}
	return nil
}

// checkLflowRun fails until ovn-controller has computed logical flows once,
// that is, until its lflow_run counter is above 0. The counter never drops
// within one process, so the first pass is cached in lflowReadyFile, keyed by
// pid and start time, and later probes skip the call. The pid alone is not
// enough: ovn-controller runs in its container's PID namespace, so a restarted
// container usually gets the same pid, and the cache file outlives it.
func (p *ovnControllerProbe) checkLflowRun(target string, pid int, startTime uint64) error {
	cacheFile := filepath.Join(p.ovnRunDir, lflowReadyFile)
	key := fmt.Sprintf("%d %d", pid, startTime)
	if cached, err := os.ReadFile(cacheFile); err == nil && strings.TrimSpace(string(cached)) == key {
		return nil
	}
	result, _, err := util.RunOVSAppctlWithTimeout(readinessCallTimeout, "-t", target, "coverage/read-counter", "lflow_run")
	if err != nil {
		return fmt.Errorf("failed getting coverage/read-counter of %q: (%v)", target, err)
	} else if result == "0" {
		return fmt.Errorf("%q has not completed logical flows processing yet", target)
	}
	if err = replaceFile(cacheFile, key+"\n"); err != nil {
		klog.Warningf("Failed to cache the lflow_run result of %s in %s: %v", target, cacheFile, err)
	}
	return nil
}

// replaceFile writes content to path through a temporary file and a rename,
// so a reader never sees a partial file.
func replaceFile(path, content string) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(f.Name())
		}
	}()
	if _, err = f.WriteString(content); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func ovnNBDBReadiness(target string) error {
	var err error
	var output string

	// 1. Check if the OVN NB process is running.
	// 2. Check if OVN NB process is listening on the port that it is supposed to
	_, _, err = util.RunOVNNBAppCtlWithTimeout(5, "ovsdb-server/list-dbs")
	if err != nil {
		return fmt.Errorf("failed connecting to %q: (%v)", target, err)
	}
	output, _, err = util.RunOVNNbctlWithTimeout(5, "--data=bare", "--no-heading", "--columns=target",
		"find", "connection", "target!=_")
	if err != nil {
		return fmt.Errorf("%s is not ready: (%v)", target, err)
	}

	// If the OVN NB is listening only on unix sockets then the 'output' will be empty
	if strings.HasPrefix(output, "ptcp") || strings.HasPrefix(output, "pssl") || output == "" {
		return nil
	}
	return fmt.Errorf("%s is not setup for passive connection: %v", target, output)
}

func ovnSBDBReadiness(target string) error {
	var err error
	var output string

	// 1. Check if the OVN SB process is running.
	// 2. Check if OVN SB process is listening on the port that it is supposed to
	_, _, err = util.RunOVNSBAppCtl("--timeout=5", "ovsdb-server/list-dbs")
	if err != nil {
		return fmt.Errorf("failed connecting to %q: (%v)", target, err)
	}
	output, _, err = util.RunOVNSbctlWithTimeout(5, "--data=bare", "--no-heading", "--columns=target",
		"find", "connection", "target!=_")
	if err != nil {
		return fmt.Errorf("%s is not ready: (%v)", target, err)
	}

	// If the OVN SB is listening only on unix sockets then the 'output' will be empty
	if strings.HasPrefix(output, "ptcp") || strings.HasPrefix(output, "pssl") || output == "" {
		return nil
	}
	return fmt.Errorf("%s is not setup for passive connection: %v", target, output)
}

// northdProbe checks that ovn-northd runs and keeps up with the northbound
// database.
type northdProbe struct {
	// pidFile is ovn-northd's pid file. The probe runs in northd's container,
	// so the pid is valid in the probe's PID namespace.
	pidFile string
	// procRoot is /proc except in tests.
	procRoot string
	// maxLag is how far the southbound e2e_timestamp may trail the northbound one.
	maxLag time.Duration
}

// check fails when ovn-northd is not running, reports a status other than
// active, standby or paused, or, unless paused, trails the northbound database
// by more than maxLag.
//
// northd answers appctl only between engine runs, and each node join forces a
// full run on every node. So the status call is short and a timeout counts as
// busy. Progress is read from the databases instead: ovnkube-controller writes
// the time to NB_Global options:e2e_timestamp every 30 s, and northd copies
// NB_Global options to SB_Global when it runs, so NB minus SB is how far
// northd trails. Writing the key does not force a full northd run.
func (p *northdProbe) check(target string) error {
	if _, _, err := runningProcess(target, p.pidFile, p.procRoot); err != nil {
		return err
	}
	stdout, stderr, err := util.RunOVNAppctlWithTimeout(northdStatusTimeout, "-t", target, "status")
	switch {
	case util.IsCommandTimeout(err):
		// Only an active northd runs its engine, so the lag check applies.
		klog.Infof("%s is busy: status did not answer within %d s", target, northdStatusTimeout)
	case err != nil:
		return fmt.Errorf("failed to get status from %s: %v, stderr: %q", target, err, stderr)
	default:
		status, parseErr := parseNorthdStatus(stdout)
		if parseErr != nil {
			return fmt.Errorf("%s: %v", target, parseErr)
		}
		// A paused northd does not copy NB to SB, so a lag is expected. A
		// standby one does not either, but the chart runs one northd per node
		// against that node's databases, so standby means northd has lost or
		// never took the SB lock, for example because it lost its SB session.
		// The lag check fails it once that lasts longer than maxLag.
		if status == "paused" {
			return nil
		}
	}
	return p.checkLag(target)
}

// parseNorthdStatus returns active, standby or paused from the reply to
// ovn-appctl status, "Status: <state>".
func parseNorthdStatus(stdout string) (string, error) {
	for _, line := range strings.Split(stdout, "\n") {
		value, found := strings.CutPrefix(line, "Status:")
		if !found {
			continue
		}
		status := strings.TrimSpace(value)
		switch status {
		case "active", "standby", "paused":
			return status, nil
		}
		return "", fmt.Errorf("status is %q, not active, standby or paused", status)
	}
	return "", fmt.Errorf("unexpected reply to status: %q", stdout)
}

// checkLag fails when the SB_Global copy of e2e_timestamp trails the NB_Global
// value by more than maxLag. NB is read first, so a later SB read can only make
// the lag look smaller, never larger.
//
// A missing NB key passes: a new node has none until ovnkube-controller's first
// write, 30 s after it starts. A missing SB key while NB has one fails, because
// northd has not finished a run since that write. On a new node that write
// comes before ovnkube-controller loads the cluster into the NB database, so
// northd's next run is short; a pod that already passed needs failureThreshold
// failures in a row to turn NotReady. A read that times out passes: each
// database has its own readiness probe, and a slow database should not also
// fail northd.
func (p *northdProbe) checkLag(target string) error {
	nbStamp, found, err := readE2ETimestamp(util.RunOVNNbctlNoRetry, "NB_Global")
	if util.IsCommandTimeout(err) {
		klog.Infof("Skipping the %s lag check: the NB database did not answer within %d s", target, northdDBReadTimeout)
		return nil
	}
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	sbStamp, found, err := readE2ETimestamp(util.RunOVNSbctlNoRetry, "SB_Global")
	if util.IsCommandTimeout(err) {
		klog.Infof("Skipping the %s lag check: the SB database did not answer within %d s", target, northdDBReadTimeout)
		return nil
	}
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%s has not copied NB_Global %s %d to SB_Global yet", target, e2eTimestampOption, nbStamp)
	}
	lag := time.Duration(nbStamp-sbStamp) * time.Second
	if lag > p.maxLag {
		return fmt.Errorf("%s trails the NB database by %s, more than %s: NB_Global %s is %d, SB_Global has %d",
			target, lag, p.maxLag, e2eTimestampOption, nbStamp, sbStamp)
	}
	return nil
}

// readE2ETimestamp reads e2e_timestamp from the options of the only row of
// table with run, which is RunOVNNbctlNoRetry or RunOVNSbctlNoRetry. found is
// false when the row or the key does not exist.
func readE2ETimestamp(run func(int, ...string) (string, string, error), table string) (stamp int64, found bool, err error) {
	stdout, stderr, err := run(northdDBReadTimeout, "--if-exists", "get", table, ".", e2eTimestampOption)
	if err != nil {
		return 0, false, fmt.Errorf("failed to read %s %s: %w, stderr: %q", table, e2eTimestampOption, err, stderr)
	}
	if stdout == "" {
		return 0, false, nil
	}
	stamp, err = strconv.ParseInt(stdout, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("invalid %s %s %q: %v", table, e2eTimestampOption, stdout, err)
	}
	return stamp, true, nil
}

func ovsDaemonsReadiness(_ string) error {
	_, _, err := util.RunOVSAppctlWithTimeout(5, "-t", "ovsdb-server", "ovsdb-server/list-dbs")
	if err != nil {
		return fmt.Errorf("failed retrieving list of databases from ovsdb-server: %v", err)
	}
	_, _, err = util.RunOVSAppctlWithTimeout(5, "-t", "ovs-vswitchd", "ofproto/list")
	if err != nil {
		return fmt.Errorf("failed to retrieve ofproto instances from ovs-vswitchd: %v", err)
	}
	return nil
}

func ovnNodeReadiness(_ string) error {
	// Inside the pod we always use `/etc/cni/net.d` folder even if kubelet
	// was started with a different conf directory
	confFile := "/etc/cni/net.d/10-ovn-kubernetes.conf"
	_, err := os.Stat(confFile)
	if os.IsNotExist(err) {
		return fmt.Errorf("OVN-Kubernetes config file %q doesn't exist", confFile)
	}
	return nil
}

// ReadinessProbeCommand runs readiness probes against various targets
var ReadinessProbeCommand = cli.Command{
	Name:  "readiness-probe",
	Usage: "check readiness of the specified target daemon",
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:    "target",
			Aliases: []string{"t"},
			Usage:   "target daemon to check for readiness",
		},
		&cli.IntFlag{
			Name: northdMaxLagFlag,
			Usage: "ovn-northd only: fail when the SB_Global copy of options:e2e_timestamp trails " +
				"the NB_Global value by more than this many seconds",
			Value: defaultNorthdMaxLagSeconds,
		},
	},
	Action: func(ctx *cli.Context) error {
		target := ctx.String("target")
		maxLag := ctx.Int(northdMaxLagFlag)
		if maxLag < 1 {
			return fmt.Errorf("--%s must be at least 1, got %d", northdMaxLagFlag, maxLag)
		}
		if err := util.SetExec(kexec.New()); err != nil {
			return err
		}
		if cbfunc, ok := readinessCallbacks(time.Duration(maxLag) * time.Second)[target]; ok {
			return cbfunc(target)
		}
		return fmt.Errorf("incorrect target specified")
	},
}
