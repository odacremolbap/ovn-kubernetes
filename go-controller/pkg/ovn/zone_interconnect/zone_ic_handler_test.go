// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package zoneinterconnect

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/urfave/cli/v2"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/sbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

const (
	// ovnNodeIDAnnotaton is the node annotation name used to store the node id.
	ovnNodeIDAnnotaton = "k8s.ovn.org/node-id"

	// ovnTransitSwitchPortAddrAnnotation is the node annotation name to store the transit switch port ips.
	ovnTransitSwitchPortAddrAnnotation = "k8s.ovn.org/node-transit-switch-port-ifaddr"

	// ovnNodeChassisIDAnnotation is the node annotation name to store the node chassis id.
	ovnNodeChassisIDAnnotation = "k8s.ovn.org/node-chassis-id"

	// ovnNodeSubnetsAnnotation is the node annotation name to store the node subnets.
	ovnNodeSubnetsAnnotation = "k8s.ovn.org/node-subnets"

	// ovnNodeNetworkIDsAnnotation is the node annotation name to store the network ids.
	ovnNodeNetworkIDsAnnotation = "k8s.ovn.org/network-ids"
)

func newClusterJoinSwitch() *nbdb.LogicalSwitch {
	return &nbdb.LogicalSwitch{
		UUID: types.OVNJoinSwitch + "-UUID",
		Name: types.OVNJoinSwitch,
	}
}

func newOVNClusterRouter(netName string) *nbdb.LogicalRouter {
	return &nbdb.LogicalRouter{
		UUID: getNetworkScopedName(netName, types.OVNClusterRouter) + "-UUID",
		Name: getNetworkScopedName(netName, types.OVNClusterRouter),
	}
}

func createTransitSwitchPortBindings(sbClient libovsdbclient.Client, netName string, nodes ...*corev1.Node) error {
	var ports []string
	for _, node := range nodes {
		ports = append(ports, getNetworkScopedName(netName, types.TransitSwitchToRouterPrefix+node.Name))
	}

	return libovsdbtest.CreateTransitSwitchPortBindings(sbClient, netName, ports...)
}

func getNetworkScopedName(netName, name string) string {
	if netName == types.DefaultNetworkName {
		return name
	}
	return fmt.Sprintf("%s%s", util.GetUserDefinedNetworkPrefix(netName), name)
}

func invokeICHandlerAddNodeFunction(zone string, icHandler *ZoneInterconnectHandler, nodes ...*corev1.Node) error {
	for _, node := range nodes {
		if node.Name == zone {
			err := icHandler.AddLocalZoneNode(node)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		} else {
			err := icHandler.AddRemoteZoneNode(node)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		}
	}

	return nil
}

func invokeICHandlerDeleteNodeFunction(icHandler *ZoneInterconnectHandler, nodes ...*corev1.Node) error {
	for _, node := range nodes {
		err := icHandler.DeleteNode(node)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}

	return nil
}

func checkInterconnectResources(zone string, netName string, nbClient libovsdbclient.Client, testNodesRouteInfo map[string]map[string]string, nodes ...*corev1.Node) error {
	localNodes := []*corev1.Node{}
	remoteZoneNodes := []*corev1.Node{}
	localZoneNodeNames := []string{}
	remoteZoneNodeNames := []string{}
	for _, node := range nodes {
		if node.Name == zone {
			localNodes = append(localNodes, node)
			localZoneNodeNames = append(localZoneNodeNames, node.Name)
		} else {
			remoteZoneNodes = append(remoteZoneNodes, node)
			remoteZoneNodeNames = append(remoteZoneNodeNames, node.Name)
		}

	}

	sort.Strings(localZoneNodeNames)
	sort.Strings(remoteZoneNodeNames)
	// First check if transit switch exists or not
	s := nbdb.LogicalSwitch{
		Name: getNetworkScopedName(netName, types.TransitSwitch),
	}

	ts, err := libovsdbops.GetLogicalSwitch(nbClient, &s)

	if err != nil {
		return fmt.Errorf("could not find transit switch %s in the nb db for network %s : err - %v", s.Name, netName, err)
	}

	noOfTSPorts := len(localNodes) + len(remoteZoneNodes)

	if len(ts.Ports) != noOfTSPorts {
		return fmt.Errorf("transit switch %s doesn't have expected logical ports.  Found %d : Expected %d ports",
			getNetworkScopedName(netName, types.TransitSwitch), len(ts.Ports), noOfTSPorts)
	}
	// Checking just to be sure that the returned switch is infact transit switch.
	if ts.Name != getNetworkScopedName(netName, types.TransitSwitch) {
		return fmt.Errorf("transit switch %s not found in NB DB. Instead found %s", getNetworkScopedName(netName, types.TransitSwitch), ts.Name)
	}

	tsPorts := make([]string, noOfTSPorts)
	i := 0
	for _, p := range ts.Ports {
		lp := nbdb.LogicalSwitchPort{
			UUID: p,
		}

		lsp, err := libovsdbops.GetLogicalSwitchPort(nbClient, &lp)
		if err != nil {
			return fmt.Errorf("could not find logical switch port with uuid %s in the nb db for network %s : err - %v", p, netName, err)
		}
		tsPorts[i] = lsp.Name + ":" + lsp.Type
		i++
	}

	sort.Strings(tsPorts)

	// Verify Transit switch ports.
	// For local nodes, the transit switch port should be of type 'router'
	// and for remote zone nodes, it should be of type 'remote'.
	expectedTsPorts := make([]string, noOfTSPorts)
	i = 0
	for _, node := range localNodes {
		// The logical port for the local zone nodes should be of type patch.
		nodeTSPortName := getNetworkScopedName(netName, types.TransitSwitchToRouterPrefix+node.Name)
		expectedTsPorts[i] = nodeTSPortName + ":router"
		i++
	}

	for _, node := range remoteZoneNodes {
		// The logical port for the local zone nodes should be of type patch.
		nodeTSPortName := getNetworkScopedName(netName, types.TransitSwitchToRouterPrefix+node.Name)
		expectedTsPorts[i] = nodeTSPortName + ":remote"
		i++
	}

	sort.Strings(expectedTsPorts)
	gomega.Expect(tsPorts).To(gomega.Equal(expectedTsPorts))

	r := nbdb.LogicalRouter{
		Name: getNetworkScopedName(netName, types.OVNClusterRouter),
	}

	clusterRouter, err := libovsdbops.GetLogicalRouter(nbClient, &r)
	if err != nil {
		return fmt.Errorf("could not find cluster router %s in the nb db for network %s : err - %v", r.Name, netName, err)
	}

	// Verify that the OVN cluster router ports for each local node
	// connects to the Transit switch.
	icClusterRouterPorts := []string{}
	lrpPrefixName := getNetworkScopedName(netName, types.RouterToTransitSwitchPrefix)
	for _, p := range clusterRouter.Ports {
		lp := nbdb.LogicalRouterPort{
			UUID: p,
		}

		lrp, err := libovsdbops.GetLogicalRouterPort(nbClient, &lp)
		if err != nil {
			return fmt.Errorf("could not find logical router port with uuid %s in the nb db for network %s : err - %v", p, netName, err)
		}

		if lrp.Name[:len(lrpPrefixName)] == lrpPrefixName {
			icClusterRouterPorts = append(icClusterRouterPorts, lrp.Name)
		}
	}

	sort.Strings(icClusterRouterPorts)

	expectedICClusterRouterPorts := []string{}
	for _, node := range localNodes {
		expectedICClusterRouterPorts = append(expectedICClusterRouterPorts, getNetworkScopedName(netName, types.RouterToTransitSwitchPrefix+node.Name))
	}
	sort.Strings(expectedICClusterRouterPorts)

	gomega.Expect(icClusterRouterPorts).To(gomega.Equal(expectedICClusterRouterPorts))

	// Verify the static routes
	expectedStaticRoutes := []string{}

	for _, node := range remoteZoneNodeNames {
		nodeRouteInfo := testNodesRouteInfo[node]
		expectedStaticRoutes = append(expectedStaticRoutes, nodeRouteInfo["node-subnets"]+"-"+nodeRouteInfo["ts-ip"])
		if netName == types.DefaultNetworkName {
			expectedStaticRoutes = append(expectedStaticRoutes, nodeRouteInfo["host-route"]+"-"+nodeRouteInfo["ts-ip"])
		}
	}
	sort.Strings(expectedStaticRoutes)

	clusterRouterStaticRoutes := []string{}
	for _, srUUID := range clusterRouter.StaticRoutes {
		newPredicate := func(item *nbdb.LogicalRouterStaticRoute) bool {
			return item.UUID == srUUID
		}
		sr, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(nbClient, newPredicate)
		if err != nil {
			return err
		}

		clusterRouterStaticRoutes = append(clusterRouterStaticRoutes, sr[0].IPPrefix+"-"+sr[0].Nexthop)
	}
	sort.Strings(clusterRouterStaticRoutes)
	gomega.Expect(clusterRouterStaticRoutes).To(gomega.Equal(expectedStaticRoutes))

	return nil
}

func transitSwitchPortOptions(nbClient libovsdbclient.Client, netName, nodeName string) map[string]string {
	lsp, err := libovsdbops.GetLogicalSwitchPort(nbClient, &nbdb.LogicalSwitchPort{
		Name: getNetworkScopedName(netName, types.TransitSwitchToRouterPrefix+nodeName),
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return lsp.Options
}

var _ = ginkgo.Describe("briefError", func() {
	ginkgo.It("prints a short error whole and a long one as its innermost error", func() {
		inner := fmt.Errorf("constraint violation: duplicate encap")
		short := fmt.Errorf("failed to write: %w", inner)
		gomega.Expect(briefError{err: short}).To(gomega.MatchError(short.Error()))

		// 2000 digits stand for the operations that TransactAndCheck prints.
		long := fmt.Errorf("error in transact with ops %02000d: %w", 0, inner)
		gomega.Expect(briefError{err: long}).To(gomega.MatchError(fmt.Sprintf(
			"constraint violation: duplicate encap (innermost error of a %d byte error)", len(long.Error()))))
		gomega.Expect(briefError{err: long}).To(gomega.MatchError(inner))

		huge := fmt.Errorf("%03000d", 0)
		gomega.Expect(briefError{err: huge}.Error()).To(gomega.HavePrefix(fmt.Sprintf("%0*d...", maxBriefErrorLen, 0)))
	})
})

var _ = ginkgo.Describe("Zone Interconnect Operations", func() {
	var (
		app                *cli.App
		libovsdbCleanup    *libovsdbtest.Context
		testNode1          corev1.Node
		testNode2          corev1.Node
		testNode3          corev1.Node
		node1Chassis       sbdb.Chassis
		node2Chassis       sbdb.Chassis
		node3Chassis       sbdb.Chassis
		initialNBDB        []libovsdbtest.TestData
		initialSBDB        []libovsdbtest.TestData
		testNodesRouteInfo map[string]map[string]string
		nodeRouteInfoMap   map[string]map[string]map[string]string
	)

	const (
		clusterIPNet   string = "10.1.0.0"
		clusterCIDR    string = clusterIPNet + "/16"
		clusterv6CIDR  string = "aef0::/48"
		joinSubnetCIDR string = "100.64.0.0/16/19"
		vlanID                = 1024
	)

	ginkgo.BeforeEach(func() {
		// Restore global default values before each testcase
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())

		app = cli.NewApp()
		app.Name = "test"
		app.Flags = config.Flags
		libovsdbCleanup = nil

		node1Chassis = sbdb.Chassis{Name: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6", Hostname: "node1", UUID: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6"}
		node2Chassis = sbdb.Chassis{Name: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac7", Hostname: "node2", UUID: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac7"}
		node3Chassis = sbdb.Chassis{Name: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac8", Hostname: "node3", UUID: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac8"}

	})

	ginkgo.AfterEach(func() {
		if libovsdbCleanup != nil {
			libovsdbCleanup.Cleanup()
		}
	})

	ginkgo.Context("Default network", func() {
		ginkgo.BeforeEach(func() {
			// node1 is a local zone node
			testNode1 = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node1",
					Annotations: map[string]string{
						ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
						ovnNodeIDAnnotaton:                 "2",
						ovnNodeSubnetsAnnotation:           "{\"default\":[\"10.244.2.0/24\"]}",
						ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.2/16\"}",
						ovnNodeNetworkIDsAnnotation:        "{\"default\":\"0\"}",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.10"}},
				},
			}
			// node2 is a remote zone node
			testNode2 = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node2",
					Annotations: map[string]string{
						ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac7",
						ovnNodeIDAnnotaton:                 "3",
						ovnNodeSubnetsAnnotation:           "{\"default\":[\"10.244.3.0/24\"]}",
						ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.3/16\"}",
						ovnNodeNetworkIDsAnnotation:        "{\"default\":\"0\"}",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.11"}},
				},
			}
			// node3 is a remote zone node
			testNode3 = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node3",
					Annotations: map[string]string{
						ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac8",
						ovnNodeIDAnnotaton:                 "4",
						ovnNodeSubnetsAnnotation:           "{\"default\":[\"10.244.4.0/24\"]}",
						ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.4/16\"}",
						ovnNodeNetworkIDsAnnotation:        "{\"default\":\"0\"}",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.12"}},
				},
			}

			testNodesRouteInfo = map[string]map[string]string{
				"node1": {"node-subnets": "10.244.2.0/24", "ts-ip": "100.88.0.2", "host-route": "100.64.0.2/32"},
				"node2": {"node-subnets": "10.244.3.0/24", "ts-ip": "100.88.0.3", "host-route": "100.64.0.3/32"},
				"node3": {"node-subnets": "10.244.4.0/24", "ts-ip": "100.88.0.4", "host-route": "100.64.0.4/32"},
			}
			initialNBDB = []libovsdbtest.TestData{
				newClusterJoinSwitch(),
				newOVNClusterRouter(types.DefaultNetworkName),
			}

			initialSBDB = []libovsdbtest.TestData{
				&node1Chassis, &node2Chassis, &node3Chassis}
		})

		ginkgo.It("Basic checks", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("Basic checks in dual-stack", func() {
			app.Action = func(ctx *cli.Context) error {

				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(config.IPv4Mode).To(gomega.BeTrue())
				gomega.Expect(config.IPv6Mode).To(gomega.BeTrue())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(libovsdbOvnSBClient.Connected()).To(gomega.BeTrue())
				gomega.Expect(libovsdbOvnNBClient.Connected()).To(gomega.BeTrue())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Set annotations to include ipv6 to node3 (remote zone)
				node3Ipv4Subnet := "10.244.4.0/24"
				_, node3Ipv4SubnetNet, err := net.ParseCIDR(node3Ipv4Subnet)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				node3Ipv4SubnetPrefix := node3Ipv4SubnetNet.IP.String() + "/24"
				node3TransitIpv4 := "100.88.0.4"
				node3Ipv6Subnet := "aef0:0:0:4::2895/64"
				_, node3Ipv6SubnetNet, err := net.ParseCIDR(node3Ipv6Subnet)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				node3Ipv6SubnetPrefix := node3Ipv6SubnetNet.IP.String() + "/64"
				node3TransitIpv6 := "fd97::4"

				testNode3.Annotations[ovnNodeSubnetsAnnotation] = "{\"default\":[\"" + node3Ipv4Subnet + "\", \"" + node3Ipv6Subnet + "\"]}"
				testNode3.Annotations[ovnTransitSwitchPortAddrAnnotation] = "{\"ipv4\":\"" + node3TransitIpv4 + "/16\", \"ipv6\":\"" + node3TransitIpv6 + "/64\"}"

				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				r := nbdb.LogicalRouter{
					Name: getNetworkScopedName(types.DefaultNetworkName, types.OVNClusterRouter),
				}
				clusterRouter, err := libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &r)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Make sure cluster router now has an static route for the remote node's ipv4 and ipv6
				staticIpv4RouteFound := false
				staticIpv6RouteFound := false
				for _, srUUID := range clusterRouter.StaticRoutes {
					newPredicate := func(item *nbdb.LogicalRouterStaticRoute) bool {
						return item.UUID == srUUID
					}
					sr, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, newPredicate)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					gomega.Expect(sr).Should(gomega.HaveLen(1), "The static route should have been found by uuid")
					if sr[0].IPPrefix == node3Ipv4SubnetPrefix && sr[0].Nexthop == node3TransitIpv4 {
						staticIpv4RouteFound = true
					} else if sr[0].IPPrefix == node3Ipv6SubnetPrefix && sr[0].Nexthop == node3TransitIpv6 {
						staticIpv6RouteFound = true
					}
				}
				gomega.Expect(staticIpv4RouteFound).To(gomega.BeTrue())
				gomega.Expect(staticIpv6RouteFound).To(gomega.BeTrue())
				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR + "," + clusterv6CIDR,
				"-k8s-service-cidr=10.96.0.0/16,fd00:10:96::/112",
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("Re-add node-name zones", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Re-add the existing node-name zones to verify the operations are idempotent.
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Reconcile again with node1 as the only local zone node.
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("Sync nodes", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Call ICHandler CleanupStaleNodes function removing the testNode3 from the list of nodes
				var kNodes []interface{}
				kNodes = append(kNodes, &testNode1)
				kNodes = append(kNodes, &testNode2)
				err = zoneICHandler.CleanupStaleNodes(kNodes)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.DescribeTable("sets receive_multicast=false only on remote ports, and only with transit-remote-flood off",
			func(remoteFlood bool) {
				app.Action = func(ctx *cli.Context) error {
					dbSetup := libovsdbtest.TestSetup{
						NBData: initialNBDB,
						SBData: initialSBDB,
					}

					_, err := config.InitConfig(ctx, nil, nil)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					gomega.Expect(config.OVNKubernetesFeature.TransitRemoteFlood).To(gomega.Equal(remoteFlood))

					var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
					libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())

					err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())

					zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
					err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())

					// node1 is the local node: its port is a router port and keeps flooding.
					gomega.Expect(transitSwitchPortOptions(libovsdbOvnNBClient, types.DefaultNetworkName, "node1")).
						NotTo(gomega.HaveKey(libovsdbops.ReceiveMulticast))
					for _, remote := range []string{"node2", "node3"} {
						options := transitSwitchPortOptions(libovsdbOvnNBClient, types.DefaultNetworkName, remote)
						gomega.Expect(options).To(gomega.HaveKey(libovsdbops.RequestedTnlKey))
						gomega.Expect(options).To(gomega.HaveKey(libovsdbops.RequestedChassis))
						if remoteFlood {
							gomega.Expect(options).NotTo(gomega.HaveKey(libovsdbops.ReceiveMulticast))
						} else {
							gomega.Expect(options).To(gomega.HaveKeyWithValue(libovsdbops.ReceiveMulticast, "false"))
						}
					}
					return nil
				}

				err := app.Run([]string{
					app.Name,
					"-cluster-subnets=" + clusterCIDR,
					"-init-cluster-manager",
					"-zone-join-switch-subnets=" + joinSubnetCIDR,
					fmt.Sprintf("-transit-remote-flood=%t", remoteFlood),
				})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
			},
			ginkgo.Entry("on, the default", true),
			ginkgo.Entry("off", false),
		)

		ginkgo.It("applies a changed transit-remote-flood to existing remote ports", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(config.OVNKubernetesFeature.TransitRemoteFlood).To(gomega.BeTrue())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				recorder := libovsdbtest.NewRecordingClient(libovsdbOvnNBClient)
				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, recorder, libovsdbOvnSBClient, nil)
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				ginkgo.By("syncing with the setting unchanged, which writes nothing")
				recorder.Transactions = nil
				gomega.Expect(zoneICHandler.SyncRemotePortFlood()).To(gomega.Succeed())
				gomega.Expect(recorder.Transactions).To(gomega.BeEmpty())

				ginkgo.By("turning flooding off: a re-added node gets the option at once")
				config.OVNKubernetesFeature.TransitRemoteFlood = false
				gomega.Expect(zoneICHandler.AddRemoteZoneNode(&testNode2)).To(gomega.Succeed())
				gomega.Expect(transitSwitchPortOptions(libovsdbOvnNBClient, types.DefaultNetworkName, "node2")).
					To(gomega.HaveKeyWithValue(libovsdbops.ReceiveMulticast, "false"))
				gomega.Expect(transitSwitchPortOptions(libovsdbOvnNBClient, types.DefaultNetworkName, "node3")).
					NotTo(gomega.HaveKey(libovsdbops.ReceiveMulticast))

				ginkgo.By("syncing writes only the remote port that still differs, in one transaction")
				recorder.Transactions = nil
				gomega.Expect(zoneICHandler.SyncRemotePortFlood()).To(gomega.Succeed())
				gomega.Expect(recorder.Transactions).To(gomega.HaveLen(1))
				gomega.Expect(transitSwitchPortOptions(libovsdbOvnNBClient, types.DefaultNetworkName, "node3")).
					To(gomega.HaveKeyWithValue(libovsdbops.ReceiveMulticast, "false"))
				gomega.Expect(transitSwitchPortOptions(libovsdbOvnNBClient, types.DefaultNetworkName, "node1")).
					NotTo(gomega.HaveKey(libovsdbops.ReceiveMulticast))
				recorder.Transactions = nil
				gomega.Expect(zoneICHandler.SyncRemotePortFlood()).To(gomega.Succeed())
				gomega.Expect(recorder.Transactions).To(gomega.BeEmpty())

				ginkgo.By("turning flooding back on removes the option and keeps the other options")
				config.OVNKubernetesFeature.TransitRemoteFlood = true
				gomega.Expect(zoneICHandler.SyncRemotePortFlood()).To(gomega.Succeed())
				gomega.Expect(recorder.Transactions).To(gomega.HaveLen(1))
				for _, remote := range []string{"node2", "node3"} {
					options := transitSwitchPortOptions(libovsdbOvnNBClient, types.DefaultNetworkName, remote)
					gomega.Expect(options).NotTo(gomega.HaveKey(libovsdbops.ReceiveMulticast))
					gomega.Expect(options).To(gomega.HaveKey(libovsdbops.RequestedTnlKey))
					gomega.Expect(options).To(gomega.HaveKey(libovsdbops.RequestedChassis))
				}
				err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("AddRemoteZoneNode cleans up conflicting routes from previously-deleted nodes before adding the node", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Set up 3 healthy nodes - all transit ports + legitimate routes present
				err = invokeICHandlerAddNodeFunction("global", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("global", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Inject a stale route attributed to a deleted node "oldNode4" whose
				// prefix matches one of node3's prefixes but with a different
				// nexthop. This represents the bug: a previously-deleted node
				// left behind a route on a subnet that's now being recycled to
				// node3, and the dead nexthop would cause ECMP collision.
				staleConflictingRoute := nbdb.LogicalRouterStaticRoute{
					IPPrefix: "10.244.4.0/24", // matches one of node3's subnet prefixes
					Nexthop:  "100.88.0.99",   // dead transit IP belonging to oldNode4
					ExternalIDs: map[string]string{
						"ic-node":             "oldNode4",
						"k8s.ovn.org/network": types.DefaultNetworkName,
					},
				}
				staleConflictingRoutePredicate := func(route *nbdb.LogicalRouterStaticRoute) bool {
					return route.IPPrefix == staleConflictingRoute.IPPrefix &&
						route.Nexthop == staleConflictingRoute.Nexthop &&
						route.ExternalIDs != nil &&
						route.ExternalIDs["ic-node"] == "oldNode4"
				}
				ops, err := libovsdbops.CreateOrUpdateLogicalRouterStaticRoutesWithPredicateOps(libovsdbOvnNBClient, nil, types.OVNClusterRouter, &staleConflictingRoute, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				_, err = libovsdbops.TransactAndCheck(libovsdbOvnNBClient, ops)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Sanity: stale route exists before cleanup
				clusterRouter, err := libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				staleRoutesBefore, err := libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, clusterRouter, staleConflictingRoutePredicate)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(staleRoutesBefore).To(gomega.HaveLen(1), "stale conflicting route should exist before cleanup")

				// Re-add node3. The per-node cleanup must detect the stale route from
				// oldNode4 on a prefix that belongs to node3 and remove it before
				// node3's new routes are added. This prevents ECMP collision.
				err = zoneICHandler.AddRemoteZoneNode(&testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Stale conflicting route should be gone
				clusterRouter, err = libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				staleRoutesAfter, err := libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, clusterRouter, staleConflictingRoutePredicate)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(staleRoutesAfter).To(gomega.BeEmpty(), "stale conflicting route from oldNode4 should have been removed")

				// Verify only ONE route exists for the recycled prefix - no ECMP
				prefixPredicate := func(route *nbdb.LogicalRouterStaticRoute) bool {
					return route.IPPrefix == "10.244.4.0/24"
				}
				routesForPrefix, err := libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, clusterRouter, prefixPredicate)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(routesForPrefix).To(gomega.HaveLen(1), "only node3's route should exist for the recycled prefix - no ECMP collision")
				gomega.Expect(routesForPrefix[0].ExternalIDs["ic-node"]).To(gomega.Equal(testNode3.Name), "the remaining route should belong to node3")

				// All 3 nodes' resources otherwise intact
				err = checkInterconnectResources("global", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("CleanupStaleNodes with nil should cleanup all transit switch ports for no-overlay migration", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				gomega.Expect(zoneICHandler).NotTo(gomega.BeNil())

				// Create transit switch and add nodes (simulating previous overlay configuration)
				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Set up nodes: testNode1 as local zone, testNode2 and testNode3 as remote zones
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Verify transit switch exists with ports
				ts, err := libovsdbops.GetLogicalSwitch(libovsdbOvnNBClient, &nbdb.LogicalSwitch{Name: types.TransitSwitch})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(ts.Ports).NotTo(gomega.BeEmpty(), "Transit switch should have ports before cleanup")

				// Verify IC router ports exist (for local zone node)
				clusterRouter, err := libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				icRouterPorts := 0
				for _, p := range clusterRouter.Ports {
					lrp, err := libovsdbops.GetLogicalRouterPort(libovsdbOvnNBClient, &nbdb.LogicalRouterPort{UUID: p})
					if err != nil {
						continue
					}
					if len(lrp.Name) >= len(types.RouterToTransitSwitchPrefix) && lrp.Name[:len(types.RouterToTransitSwitchPrefix)] == types.RouterToTransitSwitchPrefix {
						icRouterPorts++
					}
				}
				gomega.Expect(icRouterPorts).To(gomega.Equal(1), "Should have router port for local zone node before cleanup")

				// Verify IC static routes exist (for remote zone nodes)
				p := func(route *nbdb.LogicalRouterStaticRoute) bool {
					return route.ExternalIDs != nil && route.ExternalIDs["ic-node"] != ""
				}
				routes, err := libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, clusterRouter, p)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(routes).NotTo(gomega.BeEmpty(), "Should have IC static routes for remote zone nodes before cleanup")

				// Call CleanupStaleNodes with nil to simulate no-overlay migration
				// nil means "no current IC nodes", so all nodes become stale and should be cleaned up
				err = zoneICHandler.CleanupStaleNodes(nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Verify all transit switch ports are cleaned up
				ts, err = libovsdbops.GetLogicalSwitch(libovsdbOvnNBClient, &nbdb.LogicalSwitch{Name: types.TransitSwitch})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(ts.Ports).To(gomega.BeEmpty(), "Transit switch ports should be cleaned up")

				// Verify all IC router ports are cleaned up (local zone node resources)
				clusterRouter, err = libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				icRouterPorts = 0
				for _, p := range clusterRouter.Ports {
					lrp, err := libovsdbops.GetLogicalRouterPort(libovsdbOvnNBClient, &nbdb.LogicalRouterPort{UUID: p})
					if err != nil {
						continue
					}
					if len(lrp.Name) >= len(types.RouterToTransitSwitchPrefix) && lrp.Name[:len(types.RouterToTransitSwitchPrefix)] == types.RouterToTransitSwitchPrefix {
						icRouterPorts++
					}
				}
				gomega.Expect(icRouterPorts).To(gomega.Equal(0), "All IC router ports should be cleaned up")

				// Verify all IC static routes are cleaned up (remote zone node resources)
				routes, err = libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, clusterRouter, p)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(routes).To(gomega.BeEmpty(), "All IC static routes should be cleaned up")

				// Now call Cleanup to remove all interconnect resources (transit switch and any remaining nodes)
				err = zoneICHandler.Cleanup()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Verify transit switch is deleted
				_, err = libovsdbops.GetLogicalSwitch(libovsdbOvnNBClient, &nbdb.LogicalSwitch{Name: types.TransitSwitch})
				gomega.Expect(err).To(gomega.MatchError(libovsdbclient.ErrNotFound))

				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("CleanupStaleNodes with nil should cleanup orphaned IC resources when transit switch doesn't exist", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				gomega.Expect(zoneICHandler).NotTo(gomega.BeNil())

				// Create transit switch and add nodes (simulating previous IC configuration)
				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Add testNode1 as local zone, testNode2 and testNode3 as remote zone
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Verify IC resources exist
				clusterRouter, err := libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Count IC router ports (for local zone nodes)
				icRouterPorts := 0
				for _, p := range clusterRouter.Ports {
					lrp, err := libovsdbops.GetLogicalRouterPort(libovsdbOvnNBClient, &nbdb.LogicalRouterPort{UUID: p})
					if err != nil {
						continue
					}
					if len(lrp.Name) >= len(types.RouterToTransitSwitchPrefix) && lrp.Name[:len(types.RouterToTransitSwitchPrefix)] == types.RouterToTransitSwitchPrefix {
						icRouterPorts++
					}
				}
				gomega.Expect(icRouterPorts).To(gomega.Equal(1), "Should have router port for local zone node (node1)")

				// Count IC static routes (for remote zone nodes)
				p := func(route *nbdb.LogicalRouterStaticRoute) bool {
					return route.ExternalIDs != nil && route.ExternalIDs["ic-node"] != ""
				}
				routes, err := libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, clusterRouter, p)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(routes).ToNot(gomega.BeEmpty(), "Should have IC static routes for remote zone nodes (node2, node3)")

				// Manually delete the transit switch to simulate the resource leak scenario
				// This leaves orphaned router ports and static routes
				err = libovsdbops.DeleteLogicalSwitch(libovsdbOvnNBClient, types.TransitSwitch)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Verify transit switch is gone
				_, err = libovsdbops.GetLogicalSwitch(libovsdbOvnNBClient, &nbdb.LogicalSwitch{Name: types.TransitSwitch})
				gomega.Expect(err).To(gomega.MatchError(libovsdbclient.ErrNotFound))

				// Verify orphaned resources still exist
				clusterRouter, err = libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				icRouterPorts = 0
				for _, p := range clusterRouter.Ports {
					lrp, err := libovsdbops.GetLogicalRouterPort(libovsdbOvnNBClient, &nbdb.LogicalRouterPort{UUID: p})
					if err != nil {
						continue
					}
					if len(lrp.Name) >= len(types.RouterToTransitSwitchPrefix) && lrp.Name[:len(types.RouterToTransitSwitchPrefix)] == types.RouterToTransitSwitchPrefix {
						icRouterPorts++
					}
				}
				gomega.Expect(icRouterPorts).To(gomega.Equal(1), "Router port should still exist before cleanup (the leak)")

				routes, err = libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, clusterRouter, p)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(routes).ToNot(gomega.BeEmpty(), "IC static routes should still exist before cleanup (the leak)")

				// Call CleanupStaleNodes with nil - should discover all nodes and clean them
				err = zoneICHandler.CleanupStaleNodes(nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Verify all router ports are cleaned up
				clusterRouter, err = libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				icRouterPorts = 0
				for _, p := range clusterRouter.Ports {
					lrp, err := libovsdbops.GetLogicalRouterPort(libovsdbOvnNBClient, &nbdb.LogicalRouterPort{UUID: p})
					if err != nil {
						continue
					}
					if len(lrp.Name) >= len(types.RouterToTransitSwitchPrefix) && lrp.Name[:len(types.RouterToTransitSwitchPrefix)] == types.RouterToTransitSwitchPrefix {
						icRouterPorts++
					}
				}
				gomega.Expect(icRouterPorts).To(gomega.Equal(0), "All router ports should be cleaned up")

				// Verify all IC static routes are cleaned up
				routes, err = libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, clusterRouter, p)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(routes).To(gomega.BeEmpty(), "All IC static routes should be cleaned up")

				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("AddRemoteZoneNode rejects missing node-id even when the legacy join annotation is present", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = invokeICHandlerAddNodeFunction("global", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				clusterRouter, err := libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				routesBefore := len(clusterRouter.StaticRoutes)

				remoteNodeWithoutNodeID := corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "remote-without-node-id",
						Annotations: map[string]string{
							ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac9",
							ovnNodeSubnetsAnnotation:           "{\"default\":[\"10.244.5.0/24\"]}",
							ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.5/16\"}",
							// Retired annotation with a valid value: if the deprecated
							// node-id fallback is ever restored, this add would stop
							// failing and thus catch the regression.
							"k8s.ovn.org/node-gateway-router-lrp-ifaddr": "{\"ipv4\":\"100.64.0.5/16\"}",
						},
					},
				}

				err = zoneICHandler.AddRemoteZoneNode(&remoteNodeWithoutNodeID)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to get node id for node - remote-without-node-id")))

				clusterRouter, err = libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(clusterRouter.StaticRoutes).To(gomega.HaveLen(routesBefore))

				remotePortName := getNetworkScopedName(types.DefaultNetworkName, types.TransitSwitchToRouterPrefix+remoteNodeWithoutNodeID.Name)
				_, err = libovsdbops.GetLogicalSwitchPort(libovsdbOvnNBClient, &nbdb.LogicalSwitchPort{Name: remotePortName})
				gomega.Expect(err).To(gomega.HaveOccurred())

				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("deleteLocalNodeStaticRoutes cleans up gateway-router routes when node-id lookup fails", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = invokeICHandlerAddNodeFunction("global", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				nodeWithoutNodeID := testNode3.DeepCopy()
				delete(nodeWithoutNodeID.Annotations, ovnNodeIDAnnotaton)
				// Retired annotation with a valid value: if the deprecated node-id
				// fallback is ever restored, this delete would stop failing and thus
				// catch the regression.
				nodeWithoutNodeID.Annotations["k8s.ovn.org/node-gateway-router-lrp-ifaddr"] = "{\"ipv4\":\"100.64.0.4/16\"}"

				nodeTransitSwitchPortIPs, err := util.ParseNodeTransitSwitchPortAddrs(nodeWithoutNodeID)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = zoneICHandler.deleteLocalNodeStaticRoutes(nodeWithoutNodeID, nodeTransitSwitchPortIPs)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to get the gateway router port IP addresses for node node3")))

				clusterRouter, err := libovsdbops.GetLogicalRouter(libovsdbOvnNBClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				nodeRoutesPredicate := func(route *nbdb.LogicalRouterStaticRoute) bool {
					return route.ExternalIDs != nil && route.ExternalIDs["ic-node"] == testNode3.Name
				}
				nodeRoutes, err := libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(libovsdbOvnNBClient, clusterRouter, nodeRoutesPredicate)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(nodeRoutes).To(gomega.BeEmpty())

				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})
	})

	ginkgo.Context("Secondary networks", func() {
		ginkgo.BeforeEach(func() {
			testNode1 = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node1",
					Annotations: map[string]string{
						ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
						ovnNodeIDAnnotaton:                 "2",
						ovnNodeSubnetsAnnotation:           "{\"blue\":[\"10.244.2.0/24\"]}",
						ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.2/16\"}",
						ovnNodeNetworkIDsAnnotation:        "{\"blue\":\"1\"}",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.10"}},
				},
			}
			// node2 is a remote zone node
			testNode2 = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node2",
					Annotations: map[string]string{
						ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac7",
						ovnNodeIDAnnotaton:                 "3",
						ovnNodeSubnetsAnnotation:           "{\"blue\":[\"10.244.3.0/24\"]}",
						ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.3/16\"}",
						ovnNodeNetworkIDsAnnotation:        "{\"blue\":\"1\"}",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.11"}},
				},
			}
			// node3 is a remote zone node
			testNode3 = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node3",
					Annotations: map[string]string{
						ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac8",
						ovnNodeIDAnnotaton:                 "4",
						ovnNodeSubnetsAnnotation:           "{\"blue\":[\"10.244.4.0/24\"]}",
						ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.4/16\"}",
						ovnNodeNetworkIDsAnnotation:        "{\"blue\":\"1\"}",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.12"}},
				},
			}
			testNodesRouteInfo = map[string]map[string]string{
				"node1": {"node-subnets": "10.244.2.0/24", "ts-ip": "100.88.0.2", "host-route": "100.64.0.2/32"},
				"node2": {"node-subnets": "10.244.3.0/24", "ts-ip": "100.88.0.3", "host-route": "100.64.0.3/32"},
				"node3": {"node-subnets": "10.244.4.0/24", "ts-ip": "100.88.0.4", "host-route": "100.64.0.4/32"},
			}
			initialNBDB = []libovsdbtest.TestData{
				newOVNClusterRouter("blue"),
			}

			initialSBDB = []libovsdbtest.TestData{
				&node1Chassis, &node2Chassis, &node3Chassis}
		})

		ginkgo.It("Basic checks", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, "blue", &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				netInfo, err := util.NewNetInfo(&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: "blue"}, Topology: types.Layer3Topology}, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				zoneICHandler := NewZoneInterconnectHandler(netInfo, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				err = zoneICHandler.createOrUpdateTransitSwitch(1)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", "blue", libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("Sync nodes", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, "blue", &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				netInfo, err := util.NewNetInfo(&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: "blue"}, Topology: types.Layer3Topology}, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				zoneICHandler := NewZoneInterconnectHandler(netInfo, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				err = zoneICHandler.createOrUpdateTransitSwitch(1)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = invokeICHandlerAddNodeFunction("node1", zoneICHandler, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", "blue", libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Call ICHandler CleanupStaleNodes function removing the testNode3 from the list of nodes
				var kNodes []interface{}
				kNodes = append(kNodes, &testNode1)
				kNodes = append(kNodes, &testNode2)
				err = zoneICHandler.CleanupStaleNodes(kNodes)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", "blue", libovsdbOvnNBClient, testNodesRouteInfo, &testNode1, &testNode2)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})
	})

	ginkgo.Context("Two secondary networks", func() {
		ginkgo.BeforeEach(func() {
			testNode1 = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node1",
					Annotations: map[string]string{
						ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
						ovnNodeIDAnnotaton:                 "2",
						ovnNodeSubnetsAnnotation:           "{\"red\":[\"10.244.2.0/24\"], \"blue\":[\"11.244.2.0/24\"]}",
						ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.2/16\"}",
						ovnNodeNetworkIDsAnnotation:        "{\"red\":\"2\", \"blue\":\"1\"}",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.10"}},
				},
			}
			// node2 is a remote zone node
			testNode2 = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node2",
					Annotations: map[string]string{
						ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac7",
						ovnNodeIDAnnotaton:                 "3",
						ovnNodeSubnetsAnnotation:           "{\"red\":[\"10.244.3.0/24\"], \"blue\":[\"11.244.3.0/24\"]}",
						ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.3/16\"}",
						ovnNodeNetworkIDsAnnotation:        "{\"red\":\"2\", \"blue\":\"1\"}",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.11"}},
				},
			}
			// node3 is a remote zone node
			testNode3 = corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node3",
					Annotations: map[string]string{
						ovnNodeChassisIDAnnotation:         "cb9ec8fa-b409-4ef3-9f42-d9283c47aac8",
						ovnNodeIDAnnotaton:                 "4",
						ovnNodeSubnetsAnnotation:           "{\"red\":[\"10.244.4.0/24\"], \"blue\":[\"11.244.4.0/24\"]}",
						ovnTransitSwitchPortAddrAnnotation: "{\"ipv4\":\"100.88.0.4/16\"}",
						ovnNodeNetworkIDsAnnotation:        "{\"red\":\"2\", \"blue\":\"1\"}",
					},
				},
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.12"}},
				},
			}

			nodeRouteInfoMap = map[string]map[string]map[string]string{
				"red": {
					"node1": {"node-subnets": "10.244.2.0/24", "ts-ip": "100.88.0.2", "host-route": "100.64.0.2/32"},
					"node2": {"node-subnets": "10.244.3.0/24", "ts-ip": "100.88.0.3", "host-route": "100.64.0.3/32"},
					"node3": {"node-subnets": "10.244.4.0/24", "ts-ip": "100.88.0.4", "host-route": "100.64.0.4/32"},
				},
				"blue": {
					"node1": {"node-subnets": "11.244.2.0/24", "ts-ip": "100.88.0.2", "host-route": "100.64.0.2/32"},
					"node2": {"node-subnets": "11.244.3.0/24", "ts-ip": "100.88.0.3", "host-route": "100.64.0.3/32"},
					"node3": {"node-subnets": "11.244.4.0/24", "ts-ip": "100.88.0.4", "host-route": "100.64.0.4/32"},
				},
			}
			initialNBDB = []libovsdbtest.TestData{
				newOVNClusterRouter("blue"),
				newOVNClusterRouter("red"),
			}

			initialSBDB = []libovsdbtest.TestData{
				&node1Chassis, &node2Chassis, &node3Chassis}
		})

		ginkgo.It("Delete remote node", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := map[string]*ZoneInterconnectHandler{}
				for _, netName := range []string{"red", "blue"} {
					err = createTransitSwitchPortBindings(libovsdbOvnSBClient, netName, &testNode1, &testNode2, &testNode3)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())

					netInfo, err := util.NewNetInfo(&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: netName}, Topology: types.Layer3Topology}, nil)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					zoneICHandler[netName] = NewZoneInterconnectHandler(netInfo, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
					err = zoneICHandler[netName].createOrUpdateTransitSwitch(1)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					err = invokeICHandlerAddNodeFunction("node1", zoneICHandler[netName], &testNode1, &testNode2, &testNode3)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					err = checkInterconnectResources("node1", netName, libovsdbOvnNBClient, nodeRouteInfoMap[netName], &testNode1, &testNode2, &testNode3)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
				}

				// Check the logical entities are as expected when a remote node is deleted
				ginkgo.By("Delete remote node \"red\"")
				delete(nodeRouteInfoMap["red"], "node3")
				err = invokeICHandlerDeleteNodeFunction(zoneICHandler["red"], &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", "red", libovsdbOvnNBClient, nodeRouteInfoMap["red"], &testNode1, &testNode2)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = checkInterconnectResources("node1", "blue", libovsdbOvnNBClient, nodeRouteInfoMap["blue"], &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})
	})

	ginkgo.Context("Error scenarios", func() {
		ginkgo.BeforeEach(func() {
			initialNBDB = []libovsdbtest.TestData{}
			initialSBDB = []libovsdbtest.TestData{}
		})

		ginkgo.It("Missing annotations and error scenarios for local node", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				testNode4 := corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node4",
					},
					Status: corev1.NodeStatus{
						Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.10"}},
					},
				}

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				gomega.Expect(zoneICHandler).NotTo(gomega.BeNil())

				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = zoneICHandler.AddLocalZoneNode(&testNode4)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to get node id for node - node4")))

				// Set the node id
				testNode4.Annotations = map[string]string{
					ovnNodeIDAnnotaton: "5",
				}
				err = zoneICHandler.AddLocalZoneNode(&testNode4)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to get the node transit switch port ips for node node4")))

				// Set the node transit switch port ips
				testNode4.Annotations[ovnTransitSwitchPortAddrAnnotation] = "{\"ipv4\":\"100.88.0.5/16\"}"
				err = zoneICHandler.AddLocalZoneNode(&testNode4)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to create/update cluster router ovn_cluster_router to add transit switch port rtots-node4 for the node node4")))

				// Create the cluster router
				r := newOVNClusterRouter(types.DefaultNetworkName)
				err = libovsdbops.CreateOrUpdateLogicalRouter(libovsdbOvnNBClient, r)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = zoneICHandler.AddLocalZoneNode(&testNode4)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to parse node node4 subnets annotation")))

				// Set node subnet annotation
				testNode4.Annotations[ovnNodeSubnetsAnnotation] = "{\"default\":[\"10.244.5.0/24\"]}"

				err = zoneICHandler.AddLocalZoneNode(&testNode4)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				testNodesRouteInfo = map[string]map[string]string{
					"node4": {"node-subnets": "10.244.5.0/24", "ts-ip": "100.88.0.5", "host-route": "100.64.0.5/32"},
				}
				err = checkInterconnectResources(testNode4.Name, types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode4)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("Missing annotations and error scenarios for remote node", func() {
			app.Action = func(ctx *cli.Context) error {
				dbSetup := libovsdbtest.TestSetup{
					NBData: initialNBDB,
					SBData: initialSBDB,
				}

				_, err := config.InitConfig(ctx, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
				libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				testNode4 := corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "node4",
						Annotations: map[string]string{},
					},
					Status: corev1.NodeStatus{
						Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.10"}},
					},
				}

				err = createTransitSwitchPortBindings(libovsdbOvnSBClient, types.DefaultNetworkName, &testNode1, &testNode2, &testNode3, &testNode4)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				zoneICHandler := NewZoneInterconnectHandler(&util.DefaultNetInfo{}, libovsdbOvnNBClient, libovsdbOvnSBClient, nil)
				gomega.Expect(zoneICHandler).NotTo(gomega.BeNil())

				err = zoneICHandler.createOrUpdateTransitSwitch(0)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				err = zoneICHandler.AddRemoteZoneNode(&testNode4)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to get node id for node - node4")))

				// Set the node id
				testNode4.Annotations[ovnNodeIDAnnotaton] = "5"
				err = zoneICHandler.AddRemoteZoneNode(&testNode4)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to parse node node4 subnets annotation")))

				// Set node subnet annotation
				testNode4.Annotations[ovnNodeSubnetsAnnotation] = "{\"default\":[\"10.244.5.0/24\"]}"
				err = zoneICHandler.AddRemoteZoneNode(&testNode4)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to get the node transit switch port IP addresses")))

				// Set the node transit switch port ips
				testNode4.Annotations[ovnTransitSwitchPortAddrAnnotation] = "{\"ipv4\":\"100.88.0.5/16\"}"
				err = zoneICHandler.AddRemoteZoneNode(&testNode4)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("k8s.ovn.org/node-chassis-id annotation not found for node node4")))

				// Set chassis-id annotation
				testNode4.Annotations[ovnNodeChassisIDAnnotation] = "c44f341d-2862-4fbe-8b93-10e98b0fa84f"
				err = zoneICHandler.AddRemoteZoneNode(&testNode4)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to create static route ops: unable to get logical router static routes with predicate on router ovn_cluster_router")))

				// Create the cluster router
				r := newOVNClusterRouter(types.DefaultNetworkName)
				err = libovsdbops.CreateOrUpdateLogicalRouter(libovsdbOvnNBClient, r)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = zoneICHandler.AddRemoteZoneNode(&testNode4)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				testNodesRouteInfo = map[string]map[string]string{
					"node4": {"node-subnets": "10.244.5.0/24", "ts-ip": "100.88.0.5", "host-route": "100.64.0.5/32"},
				}
				err = checkInterconnectResources("node1", types.DefaultNetworkName, libovsdbOvnNBClient, testNodesRouteInfo, &testNode4)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				return nil
			}

			err := app.Run([]string{
				app.Name,
				"-cluster-subnets=" + clusterCIDR,
				"-init-cluster-manager",
				"-zone-join-switch-subnets=" + joinSubnetCIDR,
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

	})
})

// countingClient counts the transactions sent through a libovsdb client. Batches are written
// on their own goroutines, so the count is atomic.
type countingClient struct {
	libovsdbclient.Client
	transactions atomic.Int32
}

func (c *countingClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.transactions.Add(1)
	return c.Client.Transact(ctx, ops...)
}

// newBatchTestNode returns remote node i with every annotation a remote node add reads. Node
// IDs start at 3, after the local node's 2.
func newBatchTestNode(i int) *corev1.Node {
	id := i + 3
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("remote%04d", i),
			Annotations: map[string]string{
				ovnNodeChassisIDAnnotation:         fmt.Sprintf("00000000-0000-4000-8000-%012d", id),
				ovnNodeIDAnnotaton:                 strconv.Itoa(id),
				ovnNodeSubnetsAnnotation:           fmt.Sprintf("{\"default\":[\"10.%d.%d.0/24\"]}", 100+id/256, id%256),
				ovnTransitSwitchPortAddrAnnotation: fmt.Sprintf("{\"ipv4\":\"100.88.%d.%d/16\"}", id/256, id%256),
				ovnNodeNetworkIDsAnnotation:        "{\"default\":\"0\"}",
				"k8s.ovn.org/node-encap-ips":       fmt.Sprintf("[\"10.0.%d.%d\"]", id/256, id%256),
			},
		},
	}
}

func remotePortNames(nbClient libovsdbclient.Client) sets.Set[string] {
	lsps, err := libovsdbops.FindLogicalSwitchPortWithPredicate(nbClient, func(lsp *nbdb.LogicalSwitchPort) bool {
		return lsp.Type == lportTypeRemote
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	names := sets.New[string]()
	for _, lsp := range lsps {
		names.Insert(lsp.Name)
	}
	return names
}

// remoteRouteNodes counts the interconnect routes of each remote node.
func remoteRouteNodes(nbClient libovsdbclient.Client) map[string]int {
	routes, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(nbClient, func(route *nbdb.LogicalRouterStaticRoute) bool {
		return route.ExternalIDs["ic-node"] != ""
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	counts := map[string]int{}
	for _, route := range routes {
		counts[route.ExternalIDs["ic-node"]]++
	}
	return counts
}

func remoteChassisHosts(sbClient libovsdbclient.Client) sets.Set[string] {
	chassis, err := libovsdbops.ListChassis(sbClient)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	hosts := sets.New[string]()
	for _, ch := range chassis {
		if ch.OtherConfig["is-remote"] == "true" {
			hosts.Insert(ch.Hostname)
		}
	}
	return hosts
}

func transitPortName(node *corev1.Node) string {
	return types.TransitSwitchToRouterPrefix + node.Name
}

var _ = ginkgo.Describe("Zone Interconnect remote node batching", func() {
	var (
		app             *cli.App
		libovsdbCleanup *libovsdbtest.Context
		nbClient        libovsdbclient.Client
		sbClient        libovsdbclient.Client
		nbCounter       *countingClient
		sbCounter       *countingClient
		zic             *ZoneInterconnectHandler
		zch             *ZoneChassisHandler
		failedMu        sync.Mutex
		failedNodes     []string
	)

	onFlushError := func(nodeNames []string) {
		failedMu.Lock()
		defer failedMu.Unlock()
		failedNodes = append(failedNodes, nodeNames...)
	}
	// takeFailed returns the nodes of failed batches reported so far and forgets them.
	takeFailed := func() []string {
		failedMu.Lock()
		defer failedMu.Unlock()
		nodeNames := failedNodes
		failedNodes = nil
		return nodeNames
	}
	clusterRouterNBDB := func() []libovsdbtest.TestData {
		return []libovsdbtest.TestData{newClusterJoinSwitch(), newOVNClusterRouter(types.DefaultNetworkName)}
	}

	// run runs body against fresh databases holding nbData, with handlers that count their
	// transactions and an existing transit switch.
	run := func(nbData []libovsdbtest.TestData, body func()) {
		app.Action = func(ctx *cli.Context) error {
			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nbClient, sbClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(libovsdbtest.TestSetup{NBData: nbData})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nbCounter = &countingClient{Client: nbClient}
			sbCounter = &countingClient{Client: sbClient}
			zic = NewZoneInterconnectHandler(&util.DefaultNetInfo{}, nbCounter, sbCounter, nil)
			zch = NewZoneChassisHandler(sbCounter)
			gomega.Expect(zic.createOrUpdateTransitSwitch(0)).To(gomega.Succeed())
			body()
			return nil
		}
		gomega.Expect(app.Run([]string{
			app.Name,
			"-cluster-subnets=10.1.0.0/16",
			"-init-cluster-manager",
			"-zone-join-switch-subnets=100.64.0.0/16/19",
		})).To(gomega.Succeed())
	}

	ginkgo.BeforeEach(func() {
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
		app = cli.NewApp()
		app.Name = "test"
		app.Flags = config.Flags
		libovsdbCleanup = nil
		zic, zch = nil, nil
		takeFailed()
	})

	ginkgo.AfterEach(func() {
		// Stop the batchers first, so no write runs against closed databases.
		if zic != nil {
			zic.StopRemoteNodeBatching()
		}
		if zch != nil {
			zch.StopRemoteNodeBatching()
		}
		if libovsdbCleanup != nil {
			libovsdbCleanup.Cleanup()
		}
	})

	ginkgo.It("writes 1000 remote nodes in 2 SB and 2 NB transactions", func() {
		run(clusterRouterNBDB(), func() {
			zch.EnableRemoteNodeBatching(time.Hour, 500, onFlushError)
			zic.EnableRemoteNodeBatching(time.Hour, 500, onFlushError)
			nbCounter.transactions.Store(0)
			sbCounter.transactions.Store(0)

			wantPorts := sets.New[string]()
			wantHosts := sets.New[string]()
			for i := 0; i < 1000; i++ {
				node := newBatchTestNode(i)
				gomega.Expect(zch.AddRemoteZoneNode(node)).To(gomega.Succeed())
				gomega.Expect(zic.AddRemoteZoneNode(node)).To(gomega.Succeed())
				wantPorts.Insert(transitPortName(node))
				wantHosts.Insert(node.Name)
			}

			gomega.Eventually(func() sets.Set[string] { return remotePortNames(nbClient) }, 60*time.Second).Should(gomega.Equal(wantPorts))
			gomega.Eventually(func() sets.Set[string] { return remoteChassisHosts(sbClient) }, 60*time.Second).Should(gomega.Equal(wantHosts))
			gomega.Expect(nbCounter.transactions.Load()).To(gomega.Equal(int32(2)))
			gomega.Expect(sbCounter.transactions.Load()).To(gomega.Equal(int32(2)))
			gomega.Expect(takeFailed()).To(gomega.BeEmpty())

			ginkgo.By("writing the same rows as one remote node add without batching")
			routeNodes := remoteRouteNodes(nbClient)
			gomega.Expect(routeNodes).To(gomega.HaveLen(1000))
			for _, count := range routeNodes {
				gomega.Expect(count).To(gomega.Equal(2))
			}
			last := newBatchTestNode(999)
			lsp, err := libovsdbops.GetLogicalSwitchPort(nbClient, &nbdb.LogicalSwitchPort{Name: transitPortName(last)})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(lsp.Addresses).To(gomega.Equal([]string{"0a:58:64:58:03:ea 100.88.3.234/16"}))
			gomega.Expect(lsp.Options).To(gomega.Equal(map[string]string{
				libovsdbops.RequestedTnlKey:  "1002",
				libovsdbops.RequestedChassis: "00000000-0000-4000-8000-000000001002",
			}))
			gomega.Expect(lsp.ExternalIDs).To(gomega.Equal(map[string]string{"node": last.Name}))
			routes, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(nbClient, func(route *nbdb.LogicalRouterStaticRoute) bool {
				return route.ExternalIDs["ic-node"] == last.Name
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			prefixes := map[string]string{}
			for _, route := range routes {
				prefixes[route.IPPrefix] = route.Nexthop
				gomega.Expect(route.ExternalIDs).To(gomega.HaveKeyWithValue(types.NetworkExternalID, types.DefaultNetworkName))
			}
			gomega.Expect(prefixes).To(gomega.Equal(map[string]string{
				"10.103.234.0/24": "100.88.3.234",
				"100.64.3.234/32": "100.88.3.234",
			}))
			chassis, err := libovsdbops.GetChassis(sbClient, &sbdb.Chassis{Name: "00000000-0000-4000-8000-000000001002"})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(chassis.Encaps).To(gomega.HaveLen(1))
			encap := &sbdb.Encap{UUID: chassis.Encaps[0]}
			gomega.Expect(sbClient.Get(context.Background(), encap)).To(gomega.Succeed())
			gomega.Expect(encap.IP).To(gomega.Equal("10.0.3.234"))
			gomega.Expect(encap.Options).To(gomega.HaveKeyWithValue("csum", "true"))
		})
	})

	ginkgo.It("leaves no rows for a node deleted before its batch is written", func() {
		run(clusterRouterNBDB(), func() {
			zch.EnableRemoteNodeBatching(time.Hour, 500, onFlushError)
			zic.EnableRemoteNodeBatching(time.Hour, 500, onFlushError)
			deleted, kept := newBatchTestNode(0), newBatchTestNode(1)
			for _, node := range []*corev1.Node{deleted, kept} {
				gomega.Expect(zch.AddRemoteZoneNode(node)).To(gomega.Succeed())
				gomega.Expect(zic.AddRemoteZoneNode(node)).To(gomega.Succeed())
			}
			gomega.Expect(zic.DeleteNode(deleted)).To(gomega.Succeed())
			gomega.Expect(zch.DeleteRemoteZoneNode(deleted)).To(gomega.Succeed())

			zic.remoteBatcher.flush()
			zch.remoteBatcher.flush()
			gomega.Expect(remotePortNames(nbClient)).To(gomega.Equal(sets.New(transitPortName(kept))))
			gomega.Expect(remoteRouteNodes(nbClient)).To(gomega.Equal(map[string]int{kept.Name: 2}))
			gomega.Expect(remoteChassisHosts(sbClient)).To(gomega.Equal(sets.New(kept.Name)))
		})
	})

	ginkgo.It("hands every node of a failed batch back, then writes each on its own until it succeeds", func() {
		// Without the cluster router the routes of the batch cannot be built.
		run([]libovsdbtest.TestData{newClusterJoinSwitch()}, func() {
			zic.EnableRemoteNodeBatching(time.Hour, 3, onFlushError)
			nodes := []*corev1.Node{newBatchTestNode(0), newBatchTestNode(1), newBatchTestNode(2)}
			for _, node := range nodes {
				gomega.Expect(zic.AddRemoteZoneNode(node)).To(gomega.Succeed())
			}
			gomega.Eventually(takeFailed).Should(gomega.Equal([]string{nodes[0].Name, nodes[1].Name, nodes[2].Name}))
			gomega.Expect(remotePortNames(nbClient)).To(gomega.BeEmpty())

			ginkgo.By("writing a failed node at once on its next add")
			gomega.Expect(libovsdbops.CreateOrUpdateLogicalRouter(nbClient, newOVNClusterRouter(types.DefaultNetworkName))).To(gomega.Succeed())
			for _, node := range nodes {
				gomega.Expect(zic.AddRemoteZoneNode(node)).To(gomega.Succeed())
				gomega.Expect(remotePortNames(nbClient)).To(gomega.HaveKey(transitPortName(node)))
			}
			gomega.Expect(remoteRouteNodes(nbClient)).To(gomega.HaveLen(3))

			ginkgo.By("queueing it again once it has been written")
			nbCounter.transactions.Store(0)
			gomega.Expect(zic.AddRemoteZoneNode(nodes[0])).To(gomega.Succeed())
			added := newBatchTestNode(3)
			gomega.Expect(zic.AddRemoteZoneNode(added)).To(gomega.Succeed())
			gomega.Expect(nbCounter.transactions.Load()).To(gomega.BeZero())
			gomega.Expect(remotePortNames(nbClient)).NotTo(gomega.HaveKey(transitPortName(added)))
			zic.remoteBatcher.flush()
			gomega.Expect(nbCounter.transactions.Load()).To(gomega.Equal(int32(1)))
			gomega.Expect(remotePortNames(nbClient)).To(gomega.HaveKey(transitPortName(added)))
			gomega.Expect(takeFailed()).To(gomega.BeEmpty())
		})
	})

	ginkgo.It("writes the chassis of a failed batch one by one, so one bad node does not block the rest", func() {
		run(clusterRouterNBDB(), func() {
			zch.EnableRemoteNodeBatching(time.Hour, 2, onFlushError)
			// Two new encaps with the same type and IP break the Encap index, which fails the
			// whole SB transaction. Written one by one, the second chassis reuses the encap.
			first, second := newBatchTestNode(0), newBatchTestNode(1)
			second.Annotations["k8s.ovn.org/node-encap-ips"] = first.Annotations["k8s.ovn.org/node-encap-ips"]
			gomega.Expect(zch.AddRemoteZoneNode(first)).To(gomega.Succeed())
			gomega.Expect(zch.AddRemoteZoneNode(second)).To(gomega.Succeed())
			gomega.Eventually(takeFailed).Should(gomega.Equal([]string{first.Name, second.Name}))
			gomega.Expect(remoteChassisHosts(sbClient)).To(gomega.BeEmpty())

			gomega.Expect(zch.AddRemoteZoneNode(first)).To(gomega.Succeed())
			gomega.Expect(zch.AddRemoteZoneNode(second)).To(gomega.Succeed())
			gomega.Expect(remoteChassisHosts(sbClient)).To(gomega.Equal(sets.New(first.Name, second.Name)))
		})
	})

	ginkgo.It("keeps the per-node writes when batching is off", func() {
		run(clusterRouterNBDB(), func() {
			node := newBatchTestNode(0)
			nbCounter.transactions.Store(0)
			sbCounter.transactions.Store(0)
			gomega.Expect(zch.AddRemoteZoneNode(node)).To(gomega.Succeed())
			gomega.Expect(sbCounter.transactions.Load()).To(gomega.Equal(int32(1)))
			gomega.Expect(remoteChassisHosts(sbClient)).To(gomega.Equal(sets.New(node.Name)))

			// The transit switch update (a no-op here), the port, and both routes.
			gomega.Expect(zic.AddRemoteZoneNode(node)).To(gomega.Succeed())
			gomega.Expect(nbCounter.transactions.Load()).To(gomega.Equal(int32(3)))
			gomega.Expect(remotePortNames(nbClient)).To(gomega.Equal(sets.New(transitPortName(node))))
			gomega.Expect(remoteRouteNodes(nbClient)).To(gomega.Equal(map[string]int{node.Name: 2}))
		})
	})

	ginkgo.It("fixes the routes and ports of a node that moved here from the local zone", func() {
		run(clusterRouterNBDB(), func() {
			node := newBatchTestNode(0)
			const subnetPrefix, grPrefix, nexthop = "10.100.3.0/24", "100.64.0.3/32", "100.88.0.3"
			routerPortName := types.RouterToTransitSwitchPrefix + node.Name
			routerRoutes := func(prefixes ...string) []*nbdb.LogicalRouterStaticRoute {
				router := &nbdb.LogicalRouter{Name: types.OVNClusterRouter}
				routes, err := libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(nbClient, router,
					func(route *nbdb.LogicalRouterStaticRoute) bool { return sets.New(prefixes...).Has(route.IPPrefix) })
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				return routes
			}

			ginkgo.By("starting from a node of the local zone, with a router port and a router-type transit port")
			gomega.Expect(zic.AddLocalZoneNode(node)).To(gomega.Succeed())
			_, err := libovsdbops.GetLogicalRouterPort(nbClient, &nbdb.LogicalRouterPort{Name: routerPortName})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			ginkgo.By("adding two stale routes for its subnet and a gateway router route without the network ID")
			var ops []ovsdb.Operation
			for _, route := range []*nbdb.LogicalRouterStaticRoute{
				{IPPrefix: subnetPrefix, Nexthop: "100.88.0.99", ExternalIDs: map[string]string{"ic-node": "gone1", types.NetworkExternalID: types.DefaultNetworkName}},
				{IPPrefix: subnetPrefix, Nexthop: "100.88.0.98", ExternalIDs: map[string]string{"ic-node": "gone2", types.NetworkExternalID: types.DefaultNetworkName}},
				{IPPrefix: grPrefix, Nexthop: nexthop, ExternalIDs: map[string]string{"ic-node": node.Name}},
			} {
				ops, err = libovsdbops.CreateOrUpdateLogicalRouterStaticRoutesWithPredicateOps(nbClient, ops, types.OVNClusterRouter, route, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
			}
			_, err = libovsdbops.TransactAndCheck(nbClient, ops)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(routerRoutes(subnetPrefix)).To(gomega.HaveLen(2))
			grRoutes := routerRoutes(grPrefix)
			gomega.Expect(grRoutes).To(gomega.HaveLen(1))

			ginkgo.By("writing it as a remote node in a batch")
			zic.EnableRemoteNodeBatching(time.Hour, 500, onFlushError)
			gomega.Expect(zic.AddRemoteZoneNode(node)).To(gomega.Succeed())
			zic.remoteBatcher.flush()
			gomega.Expect(takeFailed()).To(gomega.BeEmpty())

			wantExternalIDs := map[string]string{"ic-node": node.Name, types.NetworkExternalID: types.DefaultNetworkName}
			routes := routerRoutes(subnetPrefix, grPrefix)
			gomega.Expect(routes).To(gomega.HaveLen(2))
			for _, route := range routes {
				gomega.Expect(route.Nexthop).To(gomega.Equal(nexthop))
				gomega.Expect(route.ExternalIDs).To(gomega.Equal(wantExternalIDs))
				if route.IPPrefix == grPrefix {
					// Updated in place rather than replaced.
					gomega.Expect(route.UUID).To(gomega.Equal(grRoutes[0].UUID))
				}
			}
			_, err = libovsdbops.GetLogicalRouterPort(nbClient, &nbdb.LogicalRouterPort{Name: routerPortName})
			gomega.Expect(err).To(gomega.MatchError(libovsdbclient.ErrNotFound))
			lsp, err := libovsdbops.GetLogicalSwitchPort(nbClient, &nbdb.LogicalSwitchPort{Name: transitPortName(node)})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(lsp.Type).To(gomega.Equal(lportTypeRemote))
			gomega.Expect(lsp.Options).To(gomega.Equal(map[string]string{
				libovsdbops.RequestedTnlKey:  "3",
				libovsdbops.RequestedChassis: "00000000-0000-4000-8000-000000000003",
			}))
		})
	})

	ginkgo.It("drops the queued remote writes of a node that moves to the local zone", func() {
		run(clusterRouterNBDB(), func() {
			zch.EnableRemoteNodeBatching(time.Hour, 500, onFlushError)
			zic.EnableRemoteNodeBatching(time.Hour, 500, onFlushError)
			node := newBatchTestNode(0)
			gomega.Expect(zch.AddRemoteZoneNode(node)).To(gomega.Succeed())
			gomega.Expect(zic.AddRemoteZoneNode(node)).To(gomega.Succeed())
			gomega.Expect(zch.AddLocalZoneNode(node)).To(gomega.Succeed())
			gomega.Expect(zic.AddLocalZoneNode(node)).To(gomega.Succeed())

			zic.remoteBatcher.flush()
			zch.remoteBatcher.flush()
			lsp, err := libovsdbops.GetLogicalSwitchPort(nbClient, &nbdb.LogicalSwitchPort{Name: transitPortName(node)})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(lsp.Type).To(gomega.Equal(lportTypeRouter))
			gomega.Expect(remoteRouteNodes(nbClient)).To(gomega.BeEmpty())
			gomega.Expect(remoteChassisHosts(sbClient)).To(gomega.BeEmpty())
			gomega.Expect(takeFailed()).To(gomega.BeEmpty())
		})
	})

	ginkgo.It("is race free with 15 node workers and concurrent flushes", func() {
		run(clusterRouterNBDB(), func() {
			zch.EnableRemoteNodeBatching(20*time.Millisecond, 25, onFlushError)
			zic.EnableRemoteNodeBatching(20*time.Millisecond, 25, onFlushError)

			// Like the node controller: 15 workers, whose handler calls for one network are
			// serialized by the network lock, while batches are written on their own goroutines.
			const workers, nodesPerWorker = 15, 20
			var networkLock sync.Mutex
			locked := func(calls ...func() error) {
				networkLock.Lock()
				defer networkLock.Unlock()
				for _, call := range calls {
					gomega.Expect(call()).To(gomega.Succeed())
				}
			}
			nodes := make([]*corev1.Node, workers*nodesPerWorker)
			nodesByName := map[string]*corev1.Node{}
			wantPorts := sets.New[string]()
			wantHosts := sets.New[string]()
			for i := range nodes {
				nodes[i] = newBatchTestNode(i)
				nodesByName[nodes[i].Name] = nodes[i]
				if i%3 != 0 {
					wantPorts.Insert(transitPortName(nodes[i]))
					wantHosts.Insert(nodes[i].Name)
				}
			}
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func(w int) {
					defer ginkgo.GinkgoRecover()
					defer wg.Done()
					for i := w * nodesPerWorker; i < (w+1)*nodesPerWorker; i++ {
						node := nodes[i]
						locked(func() error { return zch.AddRemoteZoneNode(node) }, func() error { return zic.AddRemoteZoneNode(node) })
						if i%3 == 0 {
							locked(func() error { return zic.DeleteNode(node) }, func() error { return zch.DeleteRemoteZoneNode(node) })
						}
					}
				}(w)
			}
			wg.Wait()

			gomega.Eventually(func(g gomega.Gomega) {
				// Retry the nodes of failed batches, as the controller does.
				for _, nodeName := range takeFailed() {
					if node := nodesByName[nodeName]; wantHosts.Has(nodeName) {
						locked(func() error { return zch.AddRemoteZoneNode(node) }, func() error { return zic.AddRemoteZoneNode(node) })
					}
				}
				g.Expect(remotePortNames(nbClient)).To(gomega.Equal(wantPorts))
				g.Expect(remoteChassisHosts(sbClient)).To(gomega.Equal(wantHosts))
				routeNodes := remoteRouteNodes(nbClient)
				g.Expect(routeNodes).To(gomega.HaveLen(wantHosts.Len()))
				for nodeName := range routeNodes {
					g.Expect(wantHosts.Has(nodeName)).To(gomega.BeTrue())
				}
			}, 60*time.Second, 100*time.Millisecond).Should(gomega.Succeed())
		})
	})
})
