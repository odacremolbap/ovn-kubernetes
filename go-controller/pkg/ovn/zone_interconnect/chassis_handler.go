// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package zoneinterconnect

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/sbdb"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// ZoneChassisHandler creates chassis records for the remote zone nodes
// in the OVN Southbound DB. It also creates the encap records.
type ZoneChassisHandler struct {
	sbClient libovsdbclient.Client
	// remoteBatcher queues the remote chassis writes when batching is enabled, else nil.
	remoteBatcher *remoteNodeBatcher[remoteChassis]
}

// remoteChassis is a queued remote chassis write.
type remoteChassis struct {
	chassis *sbdb.Chassis
	encaps  []*sbdb.Encap
}

// NewZoneChassisHandler returns a new ZoneChassisHandler instance
func NewZoneChassisHandler(sbClient libovsdbclient.Client) *ZoneChassisHandler {
	return &ZoneChassisHandler{
		sbClient: sbClient,
	}
}

// EnableRemoteNodeBatching makes AddRemoteZoneNode queue the remote chassis writes and write
// them in one SB transaction per window, or as soon as maxSize nodes are queued. onFlushError
// gets the nodes of a failed write, which the caller must reconcile again. Call it before the
// handler is used.
func (zch *ZoneChassisHandler) EnableRemoteNodeBatching(window time.Duration, maxSize int, onFlushError func(nodeNames []string)) {
	zch.remoteBatcher = newRemoteNodeBatcher("SB chassis", window, maxSize, zch.writeRemoteChassis, onFlushError)
}

// StopRemoteNodeBatching drops the queued remote chassis writes and waits for one in flight.
// Later remote node adds write at once.
func (zch *ZoneChassisHandler) StopRemoteNodeBatching() {
	if zch.remoteBatcher != nil {
		zch.remoteBatcher.stop()
	}
}

// forgetRemoteNode drops a queued remote chassis write of the node and waits for one in
// flight, so that what the caller writes or deletes next is not overwritten by it.
func (zch *ZoneChassisHandler) forgetRemoteNode(nodeName string) {
	if zch.remoteBatcher != nil {
		zch.remoteBatcher.remove(nodeName)
	}
}

// AddLocalZoneNode marks the chassis entry for the node in the SB DB to a local chassis
func (zch *ZoneChassisHandler) AddLocalZoneNode(node *corev1.Node) error {
	zch.forgetRemoteNode(node.Name)
	if err := zch.createOrUpdateNodeChassis(node, false); err != nil {
		return fmt.Errorf("failed to update chassis to local for local node %s, error: %w", node.Name, err)
	}

	return nil
}

// AddRemoteZoneNode creates the remote chassis for the remote zone node in the SB DB or marks
// the entry as remote if it was local chassis earlier.
func (zch *ZoneChassisHandler) AddRemoteZoneNode(node *corev1.Node) error {
	var err error
	if zch.remoteBatcher == nil {
		err = zch.createOrUpdateNodeChassis(node, true)
	} else {
		err = zch.queueRemoteNodeChassis(node)
	}
	if err != nil {
		return fmt.Errorf("failed to create or update chassis to remote for remote node %s, error: %w", node.Name, err)
	}

	return nil
}

// queueRemoteNodeChassis queues the remote chassis write of the node. Annotation errors are
// returned at once, as without batching.
func (zch *ZoneChassisHandler) queueRemoteNodeChassis(node *corev1.Node) error {
	chassis, encaps, err := nodeChassis(node, true)
	if err != nil {
		return err
	}
	return zch.remoteBatcher.add(node.Name, remoteChassis{chassis: chassis, encaps: encaps}, func() error {
		return libovsdbops.CreateOrUpdateChassis(zch.sbClient, chassis, encaps...)
	})
}

// writeRemoteChassis writes the queued remote chassis and their encaps in one SB transaction.
func (zch *ZoneChassisHandler) writeRemoteChassis(entries map[string]remoteChassis) error {
	var ops []ovsdb.Operation
	var err error
	for _, nodeName := range sets.List(sets.KeySet(entries)) {
		entry := entries[nodeName]
		ops, err = libovsdbops.CreateOrUpdateChassisOps(zch.sbClient, ops, entry.chassis, entry.encaps...)
		if err != nil {
			return fmt.Errorf("failed to build the chassis ops of remote node %s: %w", nodeName, err)
		}
	}
	_, err = libovsdbops.TransactAndCheck(zch.sbClient, ops)
	return err
}

// DeleteRemoteZoneNode deletes the remote chassis (if it exists) for the node.
func (zch *ZoneChassisHandler) DeleteRemoteZoneNode(node *corev1.Node) error {
	zch.forgetRemoteNode(node.Name)
	chassisID, err := util.ParseNodeChassisIDAnnotation(node)
	if err != nil {
		// if the chassis annotation wasn't found, there's no chance we'll find it at the next retry, since
		// we'd be inspecting the exact same node resource, which we received together with the delete event.
		// So delete the remote node by node name instead.
		klog.Infof("Failed to parse node chassis-id for node - %s, will remove chassis by node name; error: %v", node.Name, err)
		p := func(chassis *sbdb.Chassis) bool {
			return chassis.Hostname == node.Name && chassis.OtherConfig != nil && strings.ToLower(chassis.OtherConfig["is-remote"]) == "true"
		}
		if err := libovsdbops.DeleteChassisWithPredicate(zch.sbClient, p); err != nil {
			return fmt.Errorf("failed to remove the remote chassis associated with remote node %s in the OVN SB Chassis table: %v", node.Name, err)
		}
		return nil
	}

	ch := &sbdb.Chassis{
		Name:     chassisID,
		Hostname: node.Name,
	}

	chassis, err := libovsdbops.GetChassis(zch.sbClient, ch)
	if err != nil {
		if errors.Is(err, libovsdbclient.ErrNotFound) {
			// Nothing to do
			return nil
		}
		return fmt.Errorf("failed to get the chassis record for the remote zone node %s, error: %w", node.Name, err)
	}
	if chassis.OtherConfig != nil && strings.ToLower(chassis.OtherConfig["is-remote"]) == "true" {
		// Its a remote chassis, delete it.
		return libovsdbops.DeleteChassis(zch.sbClient, chassis)
	}

	return nil
}

// SyncNodes cleans up the remote chassis records in the OVN Southbound db
// for the stale nodes
func (zic *ZoneChassisHandler) SyncNodes(kNodes []interface{}) error {
	chassis, err := libovsdbops.ListChassis(zic.sbClient)

	if err != nil {
		return fmt.Errorf("failed to get the list of chassis from OVN Southbound db : %w", err)
	}

	foundNodes := sets.New[string]()
	for _, tmp := range kNodes {
		node, ok := tmp.(*corev1.Node)
		if !ok {
			klog.Errorf("Spurious object in syncNodes: %v", tmp)
			continue
		}
		foundNodes.Insert(node.Name)
	}

	for _, ch := range chassis {
		if ch.OtherConfig != nil && strings.ToLower(ch.OtherConfig["is-remote"]) == "true" {
			if !foundNodes.Has(ch.Hostname) {
				// Its a stale remote chassis, delete it.
				if err = libovsdbops.DeleteChassis(zic.sbClient, ch); err != nil {
					return fmt.Errorf("failed to delete remote stale chassis for node %s : %w", ch.Hostname, err)
				}
			}
		}
	}

	return nil
}

// createOrUpdateNodeChassis creates or updates the node chassis to local or remote.
func (zch *ZoneChassisHandler) createOrUpdateNodeChassis(node *corev1.Node, isRemote bool) error {
	chassis, encaps, err := nodeChassis(node, isRemote)
	if err != nil {
		return err
	}
	return libovsdbops.CreateOrUpdateChassis(zch.sbClient, chassis, encaps...)
}

// nodeChassis returns the node's chassis and encap rows, local or remote.
func nodeChassis(node *corev1.Node, isRemote bool) (*sbdb.Chassis, []*sbdb.Encap, error) {
	// Get the chassis id.
	chassisID, err := util.ParseNodeChassisIDAnnotation(node)
	if err != nil {
		parsedErr := err
		if isRemote {
			parsedErr = ovntypes.NewSuppressedError(err)
		}
		return nil, nil, fmt.Errorf("failed to parse node chassis-id for node - %s, error: %w",
			node.Name, parsedErr)
	}

	// Get the encap IPs.
	encapIPs, err := util.ParseNodeEncapIPsAnnotation(node)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse node-encap-ips for node - %s, error: %w",
			node.Name, err)
	}

	encaps := make([]*sbdb.Encap, 0, len(encapIPs))
	encapOptions := map[string]string{}
	encapOptions["csum"] = "true"
	// set the geneve port if using something else than default
	if config.Default.EncapPort != config.DefaultEncapPort {
		encapOptions["dst_port"] = strconv.FormatUint(uint64(config.Default.EncapPort), 10)
	}

	for _, ovnEncapIP := range encapIPs {
		encap := sbdb.Encap{
			ChassisName: chassisID,
			IP:          strings.TrimSpace(ovnEncapIP),
			Type:        "geneve",
			Options:     encapOptions,
		}
		encaps = append(encaps, &encap)
	}

	chassis := sbdb.Chassis{
		Name: chassisID,
		OtherConfig: map[string]string{
			"is-remote": strconv.FormatBool(isRemote),
		},
	}
	if isRemote {
		// For debugging purposes we add KAPI node name as the chassis hostname.
		// It is not used for anything other than a helpful hint for debugging.
		// There is no need to set it for the local node, as ovn-controller will
		// set it automatically from the OVS external_id:hostname field.
		chassis.Hostname = node.Name
	}

	return &chassis, encaps, nil
}
