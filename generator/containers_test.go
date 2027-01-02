package generator

import (
	"net/netip"
	"testing"

	"github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"go.uber.org/zap"
)

func TestContainers_TemplateData(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			Names: []string{
				"/container-name",
			},
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.2"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "{{trimPrefix \"/\" (index .Names 0)}}.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{(index .NetworkSettings.Networks \"caddy-network\").IPAddress}}:5000/api",
			},
		},
	}

	const expectedCaddyfile = "container-name.testdomain.com {\n" +
		"	reverse_proxy 172.17.0.2:5000/api\n" +
		"}\n"

	const expectedLogs = commonLogs

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

func TestContainers_PicksRightNetwork(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"other-network": {
						IPAddress: netip.MustParseAddr("10.0.0.1"),
						NetworkID: "other-network-id",
					},
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.2"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams}}",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy 172.17.0.2\n" +
		"}\n"

	const expectedLogs = commonLogs

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

func TestContainers_IPv6OnlyNetwork(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						GlobalIPv6Address: netip.MustParseAddr("fd00::2"),
						NetworkID:         caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):                 "ipv6.testdomain.com",
				fmtLabel("%s.0_reverse_proxy"): "/a {{upstreams}}",
				fmtLabel("%s.1_reverse_proxy"): "/b {{upstreams 8080}}",
				fmtLabel("%s.2_reverse_proxy"): "/c {{upstreams https 8443}}",
			},
		},
		{
			// The IPv4 address is still preferred when there are both
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress:         netip.MustParseAddr("172.17.0.3"),
						GlobalIPv6Address: netip.MustParseAddr("fd00::3"),
						NetworkID:         caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "both.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams 8080}}",
			},
		},
	}

	const expectedCaddyfile = "both.testdomain.com {\n" +
		"	reverse_proxy 172.17.0.3:8080\n" +
		"}\n" +
		"ipv6.testdomain.com {\n" +
		"	reverse_proxy /a [fd00::2]\n" +
		"	reverse_proxy /b [fd00::2]:8080\n" +
		"	reverse_proxy /c https://[fd00::2]:8443\n" +
		"}\n"

	testGeneration(t, dockerClient, nil, expectedCaddyfile, commonLogs)
}

func TestContainers_DifferentNetwork(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			ID:    "CONTAINER-ID",
			Names: []string{"/lonely-container"},
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"other-network": {
						IPAddress: netip.MustParseAddr("10.0.0.1"),
						NetworkID: "other-network-id",
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams}}",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy\n" +
		"}\n"

	const expectedLogs = commonLogs +
		`WARN	Container is not in same network as caddy	{"container": "lonely-container", "container networks": ["other-network"], "ingress networks": []}` + newLine

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

// A stopped container surfaced by CADDY_DOCKER_SCAN_STOPPED_CONTAINERS still
// reports its ingress network but has released its runtime IP address. It is in
// the same network as caddy, so it must not emit the "not in same network"
// warning (matched here by network ID).
func TestContainers_StoppedContainerInIngressNetworkDoesNotWarn(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			ID:    "CONTAINER-ID",
			Names: []string{"/stopped-container"},
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						// No IPAddress: a stopped container has no runtime IP.
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams}}",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy\n" +
		"}\n"

	const expectedLogs = commonLogs

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

// Same as above, but the stopped container reports no runtime NetworkID, so the
// ingress network is matched by name instead. Still no warning.
func TestContainers_StoppedContainerMatchesIngressByName(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			ID:    "CONTAINER-ID",
			Names: []string{"/stopped-container"},
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					// Keyed by the ingress network name, with neither a runtime
					// NetworkID nor an IP address.
					caddyNetworkName: {},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams}}",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy\n" +
		"}\n"

	const expectedLogs = commonLogs

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

func TestContainers_HostNetworkUpstreamUsesEmptyHost(t *testing.T) {
	const hostNetworkID = "host-network-id"
	dockerClient := createBasicDockerClientMock()
	dockerClient.NetworkInspectData[hostNetworkID] = networkInspect(hostNetworkID, "host")
	caddyInspect := dockerClient.ContainerInspectData[caddyContainerID]
	caddyInspect.NetworkSettings.Networks["host"] = &network.EndpointSettings{
		NetworkID: hostNetworkID,
	}

	dockerClient.ContainersData = []container.Summary{
		{
			ID:    "CONTAINER-ID",
			Names: []string{"/host-container"},
			State: container.StateRunning,
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"host": {
						NetworkID: hostNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams 21114}}",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy :21114\n" +
		"}\n"

	testGeneration(t, dockerClient, nil, expectedCaddyfile, commonLogs)
}

func TestContainers_HostNetworkControlledServerSkipsEmptyHost(t *testing.T) {
	generator := &CaddyfileGenerator{}
	hostContainer := &container.Summary{
		ID:    "CONTAINER-ID",
		State: container.StateRunning,
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{
				"host": {},
			},
		},
	}

	ips, err := generator.getContainerIPAddresses(hostContainer, zap.NewNop(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ips) != 0 {
		t.Fatalf("expected no IPs for host-network controlled server, got %q", ips)
	}
}

func TestContainers_StoppedHostNetworkDoesNotAppendEmptyHost(t *testing.T) {
	for _, state := range []container.ContainerState{container.StateExited, container.StateDead} {
		t.Run(string(state), func(t *testing.T) {
			generator := &CaddyfileGenerator{
				ingressNetworks: map[string]bool{"host": true},
			}
			hostContainer := &container.Summary{
				ID:    "CONTAINER-ID",
				State: state,
				NetworkSettings: &container.NetworkSettingsSummary{
					Networks: map[string]*network.EndpointSettings{
						"host": {},
					},
				},
			}

			ips, err := generator.getContainerIPAddresses(hostContainer, zap.NewNop(), true)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(ips) != 0 {
				t.Fatalf("expected no IPs for %s host-network container, got %q", state, ips)
			}
		})
	}
}

func TestContainers_ManualIngressNetworks(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.NetworksData = []network.Summary{
		networkSummary("other-network-id", "other-network-name"),
	}
	dockerClient.ContainersData = []container.Summary{
		{
			ID: "CONTAINER-ID",
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"other-network": {
						IPAddress: netip.MustParseAddr("10.0.0.1"),
						NetworkID: "other-network-id",
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams}}",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy 10.0.0.1\n" +
		"}\n"

	const expectedLogs = swarmIsAvailableLog

	testGeneration(t, dockerClient, func(options *config.Options) {
		options.IngressNetworks = []string{"other-network-name"}
	}, expectedCaddyfile, expectedLogs)
}

func TestContainers_OverrideIngressNetworks(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.NetworksData = []network.Summary{
		networkSummary("other-network-id", "other-network-name"),
		networkSummary("another-network-id", "another-network-name"),
	}
	dockerClient.ContainersData = []container.Summary{
		{
			ID: "CONTAINER-ID",
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"other-network": {
						IPAddress: netip.MustParseAddr("10.0.0.1"),
						NetworkID: "other-network-id",
					},
					"another-network": {
						IPAddress: netip.MustParseAddr("10.0.0.2"),
						NetworkID: "other-network-id",
					},
				},
			},
			Labels: map[string]string{
				"caddy_ingress_network":      "another-network",
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams}}",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy 10.0.0.2\n" +
		"}\n"

	const expectedLogs = swarmIsAvailableLog

	testGeneration(t, dockerClient, func(options *config.Options) {
		options.IngressNetworks = []string{"other-network-name"}
	}, expectedCaddyfile, expectedLogs)
}

func TestContainers_Replicas(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.2"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams}}",
			},
		},
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.3"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams}}",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy 172.17.0.2 172.17.0.3\n" +
		"}\n"

	const expectedLogs = commonLogs

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

func TestContainers_DoNotMergeDifferentProxies(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.2"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "/a/* {{upstreams}}",
			},
		},
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.3"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "/b/* {{upstreams}}",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy /a/* 172.17.0.2\n" +
		"	reverse_proxy /b/* 172.17.0.3\n" +
		"}\n"

	const expectedLogs = commonLogs

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

func TestContainers_ComplexMerge(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.2"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):                                "service.testdomain.com",
				fmtLabel("%s.route"):                          "/a/*",
				fmtLabel("%s.route.0_uri"):                    "strip_prefix /a",
				fmtLabel("%s.route.reverse_proxy"):            "{{upstreams}}",
				fmtLabel("%s.route.reverse_proxy.health_uri"): "/health",
				fmtLabel("%s.redir"):                          "/a /a1",
				fmtLabel("%s.tls"):                            "internal",
			},
		},
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.3"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):                                "service.testdomain.com",
				fmtLabel("%s.route"):                          "/b/*",
				fmtLabel("%s.route.0_uri"):                    "strip_prefix /b",
				fmtLabel("%s.route.reverse_proxy"):            "{{upstreams}}",
				fmtLabel("%s.route.reverse_proxy.health_uri"): "/health",
				fmtLabel("%s.redir"):                          "/b /b1",
				fmtLabel("%s.tls"):                            "internal",
			},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	redir /a /a1\n" +
		"	redir /b /b1\n" +
		"	route /a/* {\n" +
		"		uri strip_prefix /a\n" +
		"		reverse_proxy 172.17.0.2 {\n" +
		"			health_uri /health\n" +
		"		}\n" +
		"	}\n" +
		"	route /b/* {\n" +
		"		uri strip_prefix /b\n" +
		"		reverse_proxy 172.17.0.3 {\n" +
		"			health_uri /health\n" +
		"		}\n" +
		"	}\n" +
		"	tls internal\n" +
		"}\n"

	const expectedLogs = commonLogs

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

func TestContainers_WithSnippets(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.3"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "service.testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams}}",
				fmtLabel("%s.import"):        "mysnippet-1",
			},
		},
		{
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.2"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s_1"):     "(mysnippet-1)",
				fmtLabel("%s_1.tls"): "internal",
				fmtLabel("%s_2"):     "(mysnippet-2)",
				fmtLabel("%s_2.tls"): "internal",
			},
		},
	}

	const expectedCaddyfile = "(mysnippet-1) {\n" +
		"	tls internal\n" +
		"}\n" +
		"(mysnippet-2) {\n" +
		"	tls internal\n" +
		"}\n" +
		"service.testdomain.com {\n" +
		"	import mysnippet-1\n" +
		"	reverse_proxy 172.17.0.3\n" +
		"}\n"

	const expectedLogs = commonLogs

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

func TestContainers_LowestExposedPort(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			Names: []string{
				"/container-name",
			},
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr("172.17.0.2"),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Ports: []container.PortSummary{
				{PrivatePort: 9090, Type: "tcp"},
				{PrivatePort: 53, Type: "udp"},
				{PrivatePort: 8080, Type: "tcp"},
			},
			Labels: map[string]string{
				fmtLabel("%s"):               "testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams https lowestExposedPort}}",
			},
		},
	}

	const expectedCaddyfile = "testdomain.com {\n" +
		"	reverse_proxy https://172.17.0.2:8080\n" +
		"}\n"

	const expectedLogs = commonLogs

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

func TestContainers_LowestExposedPortWithoutTcpPorts(t *testing.T) {
	_, err := getContainerLowestExposedPort(&container.Summary{
		Names: []string{"/container-name"},
		Ports: []container.PortSummary{{PrivatePort: 53, Type: "udp"}},
	})

	if err == nil {
		t.Fatal("expected an error for a container without exposed TCP ports")
	}
}

// A container whose lowestExposedPort lookup fails is skipped and logged,
// without affecting other containers.
func TestContainers_LowestExposedPortFailureDoesNotAffectOthers(t *testing.T) {
	newContainer := func(id string, name string, ip string, ports []container.PortSummary) container.Summary {
		return container.Summary{
			ID:    id,
			Names: []string{"/" + name},
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr(ip),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Ports: ports,
			Labels: map[string]string{
				fmtLabel("%s"):               name + ".testdomain.com",
				fmtLabel("%s.reverse_proxy"): "{{upstreams lowestExposedPort}}",
			},
		}
	}

	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		newContainer("CONTAINER-1", "no-ports", "172.17.0.2", nil),
		newContainer("CONTAINER-2", "udp-only", "172.17.0.3", []container.PortSummary{{PrivatePort: 53, Type: "udp"}}),
		newContainer("CONTAINER-3", "with-port", "172.17.0.4", []container.PortSummary{{PrivatePort: 3000, Type: "tcp"}}),
	}

	const expectedCaddyfile = "with-port.testdomain.com {\n" +
		"	reverse_proxy 172.17.0.4:3000\n" +
		"}\n"

	const expectedLogs = commonLogs +
		`ERROR	Failed to get Container Caddyfile	{"container": "CONTAINER-1", "error": "template: :1:12: executing \"\" at <lowestExposedPort>: error calling lowestExposedPort: container no-ports doesn't expose any TCP port"}` + newLine +
		`ERROR	Failed to get Container Caddyfile	{"container": "CONTAINER-2", "error": "template: :1:12: executing \"\" at <lowestExposedPort>: error calling lowestExposedPort: container udp-only doesn't expose any TCP port"}` + newLine

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}

// A label without a name after a dot, such as "caddy." or "caddy..tls", only
// makes the generator skip that container.
func TestContainers_LabelWithoutNameDoesNotAffectOthers(t *testing.T) {
	newContainer := func(id string, name string, ip string, label string) container.Summary {
		return container.Summary{
			ID:    id,
			Names: []string{"/" + name},
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"caddy-network": {
						IPAddress: netip.MustParseAddr(ip),
						NetworkID: caddyNetworkID,
					},
				},
			},
			Labels: map[string]string{
				fmtLabel("%s"): name + ".testdomain.com",
				label:          "{{upstreams}}",
			},
		}
	}

	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		newContainer("CONTAINER-1", "trailing-dot", "172.17.0.2", fmtLabel("%s.")),
		newContainer("CONTAINER-2", "double-dot", "172.17.0.3", fmtLabel("%s..reverse_proxy")),
		newContainer("CONTAINER-3", "valid", "172.17.0.4", fmtLabel("%s.reverse_proxy")),
	}

	const expectedCaddyfile = "valid.testdomain.com {\n" +
		"	reverse_proxy 172.17.0.4\n" +
		"}\n"

	const expectedLogs = commonLogs +
		`ERROR	Failed to get Container Caddyfile	{"container": "CONTAINER-1", "error": "invalid label \"caddy.\": missing name after \"caddy.\""}` + newLine +
		`ERROR	Failed to get Container Caddyfile	{"container": "CONTAINER-2", "error": "invalid label \"caddy..reverse_proxy\": missing name after \"caddy.\""}` + newLine

	testGeneration(t, dockerClient, nil, expectedCaddyfile, expectedLogs)
}
