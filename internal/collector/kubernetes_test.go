package collector

import (
	"context"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	podResourcesAPI "k8s.io/kubelet/pkg/apis/podresources/v1"
)

func fakePod(namespace string, name string, containers ...*podResourcesAPI.ContainerResources) *podResourcesAPI.PodResources {
	return &podResourcesAPI.PodResources{Namespace: namespace, Name: name, Containers: containers}
}

// fakeDevicePluginContainer returns a container holding the given devices of the device plugin.
func fakeDevicePluginContainer(name string, deviceIDs ...string) *podResourcesAPI.ContainerResources {
	return &podResourcesAPI.ContainerResources{
		Name: name,
		Devices: []*podResourcesAPI.ContainerDevices{
			{ResourceName: "furiosa.ai/rngd", DeviceIds: deviceIDs},
			{ResourceName: "example.com/gpu", DeviceIds: []string{"gpu-0"}},
		},
	}
}

// fakeDRAContainer returns a container holding the given devices of the DRA driver through one claim.
func fakeDRAContainer(name string, deviceNames ...string) *podResourcesAPI.ContainerResources {
	claimResources := make([]*podResourcesAPI.ClaimResource, 0, len(deviceNames))
	for _, deviceName := range deviceNames {
		claimResources = append(claimResources, &podResourcesAPI.ClaimResource{
			DriverName: furiosaDRADriverName,
			PoolName:   "node",
			DeviceName: deviceName,
		})
	}

	return &podResourcesAPI.ContainerResources{
		Name: name,
		DynamicResources: []*podResourcesAPI.DynamicResource{
			{ClaimName: "npu-claim", ClaimResources: claimResources},
			{ClaimName: "gpu-claim", ClaimResources: []*podResourcesAPI.ClaimResource{
				{DriverName: "gpu.example.com", PoolName: "node", DeviceName: "gpu0"},
			}},
		},
	}
}

func fakePodInfo(namespace string, name string, containerName string) podInfo {
	return podInfo{
		Namespace:     namespace,
		Name:          name,
		ContainerName: containerName,
		AllocatedPE:   getAllocatedPE(),
		CoreLabel:     "0-7",
	}
}

func TestBuildMultiWiseCacheFrom(t *testing.T) {
	tests := []struct {
		description string
		pods        []*podResourcesAPI.PodResources
		expected    deviceWiseCache
	}{
		{
			description: "no pod",
			pods:        nil,
			expected:    deviceWiseCache{},
		},
		{
			description: "devices allocated by the device plugin only",
			pods: []*podResourcesAPI.PodResources{
				fakePod("ns-a", "pod-a", fakeDevicePluginContainer("main", "uuid-0", "uuid-1"), &podResourcesAPI.ContainerResources{Name: "sidecar"}),
			},
			expected: deviceWiseCache{
				"uuid-0": fakePodInfo("ns-a", "pod-a", "main"),
				"uuid-1": fakePodInfo("ns-a", "pod-a", "main"),
			},
		},
		{
			description: "devices allocated by the device plugin and by the DRA driver",
			pods: []*podResourcesAPI.PodResources{
				fakePod("ns-a", "pod-a", fakeDevicePluginContainer("main", "uuid-0")),
				fakePod("ns-b", "pod-b", fakeDRAContainer("main", "npu1", "npu2")),
			},
			expected: deviceWiseCache{
				"uuid-0": fakePodInfo("ns-a", "pod-a", "main"),
				"npu1":   fakePodInfo("ns-b", "pod-b", "main"),
				"npu2":   fakePodInfo("ns-b", "pod-b", "main"),
			},
		},
		{
			description: "device listed more than once for a container",
			pods: []*podResourcesAPI.PodResources{
				fakePod("ns-a", "pod-a", fakeDRAContainer("main", "npu0", "npu0"), fakeDevicePluginContainer("sub", "uuid-1", "uuid-1")),
			},
			expected: deviceWiseCache{
				"npu0":   fakePodInfo("ns-a", "pod-a", "main"),
				"uuid-1": fakePodInfo("ns-a", "pod-a", "sub"),
			},
		},
		{
			description: "device shared by containers of a pod keeps the pod only",
			pods: []*podResourcesAPI.PodResources{
				fakePod("ns-a", "pod-a", fakeDRAContainer("main", "npu0", "npu1"), fakeDRAContainer("sidecar", "npu0"), fakeDRAContainer("main", "npu0")),
				fakePod("ns-b", "pod-b", fakeDevicePluginContainer("main", "uuid-2"), fakeDevicePluginContainer("sidecar", "uuid-2")),
			},
			expected: deviceWiseCache{
				"npu0":   fakePodInfo("ns-a", "pod-a", ""),
				"npu1":   fakePodInfo("ns-a", "pod-a", "main"),
				"uuid-2": fakePodInfo("ns-b", "pod-b", ""),
			},
		},
		{
			description: "device shared by pods keeps no pod information",
			pods: []*podResourcesAPI.PodResources{
				fakePod("ns-a", "pod-a", fakeDRAContainer("main", "npu0", "npu1")),
				fakePod("ns-a", "pod-b", fakeDRAContainer("main", "npu0")),
				fakePod("ns-a", "pod-a", fakeDRAContainer("main", "npu0")),
				fakePod("ns-b", "pod-c", fakeDevicePluginContainer("main", "uuid-2")),
				fakePod("ns-c", "pod-c", fakeDevicePluginContainer("main", "uuid-2")),
			},
			expected: deviceWiseCache{
				"npu0":   fakePodInfo("", "", ""),
				"npu1":   fakePodInfo("ns-a", "pod-a", "main"),
				"uuid-2": fakePodInfo("", "", ""),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			// the result must not depend on the order of the response
			for _, reversed := range []bool{false, true} {
				pods := slices.Clone(tc.pods)
				if reversed {
					slices.Reverse(pods)
				}

				deviceWise, coreWise := buildMultiWiseCacheFrom(&podResourcesAPI.ListPodResourcesResponse{PodResources: pods})

				assert.Equal(t, tc.expected, deviceWise)
				assert.Len(t, coreWise, len(tc.expected))

				for key, expected := range tc.expected {
					assert.Len(t, coreWise[key], len(getAllocatedPE()), key)

					for _, coreIdx := range getAllocatedPE() {
						assert.Equal(t, expected, coreWise[key][coreIdx], key)
					}
				}
			}
		})
	}
}

func TestKubeResourcesMapper_TransformDeviceMetrics(t *testing.T) {
	deviceWise, coreWise := buildMultiWiseCacheFrom(&podResourcesAPI.ListPodResourcesResponse{
		PodResources: []*podResourcesAPI.PodResources{
			fakePod("ns-a", "pod-a", fakeDevicePluginContainer("main", "uuid-0")),
			fakePod("ns-b", "pod-b", fakeDRAContainer("main", "npu1")),
			fakePod("ns-c", "pod-c", fakeDRAContainer("main", "npu2"), fakeDRAContainer("sidecar", "npu2")),
			fakePod("ns-d", "pod-d", fakeDRAContainer("main", "npu3")),
			fakePod("ns-e", "pod-e", fakeDRAContainer("main", "npu3")),
			// npu5 is the device name of uuid-5, and npu6 of uuid-6
			fakePod("ns-f", "pod-f", fakeDevicePluginContainer("main", "uuid-5"), fakeDRAContainer("sidecar", "npu5")),
			fakePod("ns-g", "pod-g", fakeDevicePluginContainer("main", "uuid-6")),
			fakePod("ns-h", "pod-h", fakeDRAContainer("main", "npu6")),
		},
	})
	mapper := &kubeResourcesMapper{enabled: true, deviceWiseCache: deviceWise, coreWiseCache: coreWise}

	tests := []struct {
		description       string
		device            string
		uuid              string
		allocated         bool
		expectedNamespace string
		expectedPod       string
		expectedContainer string
	}{
		{
			description:       "device allocated by the device plugin is matched by uuid",
			device:            "npu0",
			uuid:              "uuid-0",
			allocated:         true,
			expectedNamespace: "ns-a",
			expectedPod:       "pod-a",
			expectedContainer: "main",
		},
		{
			description:       "device allocated by the DRA driver is matched by device name",
			device:            "npu1",
			uuid:              "uuid-1",
			allocated:         true,
			expectedNamespace: "ns-b",
			expectedPod:       "pod-b",
			expectedContainer: "main",
		},
		{
			description:       "device shared by containers of a pod",
			device:            "npu2",
			uuid:              "uuid-2",
			allocated:         true,
			expectedNamespace: "ns-c",
			expectedPod:       "pod-c",
		},
		{
			description: "device shared by pods",
			device:      "npu3",
			uuid:        "uuid-3",
			allocated:   true,
		},
		{
			description:       "device allocated by the device plugin and by the DRA driver to containers of a pod",
			device:            "npu5",
			uuid:              "uuid-5",
			allocated:         true,
			expectedNamespace: "ns-f",
			expectedPod:       "pod-f",
		},
		{
			description: "device allocated by the device plugin and by the DRA driver to different pods",
			device:      "npu6",
			uuid:        "uuid-6",
			allocated:   true,
		},
		{
			description: "device allocated to no pod",
			device:      "npu4",
			uuid:        "uuid-4",
		},
	}

	for _, tc := range tests {
		for _, coreWiseMetric := range []bool{false, true} {
			name := tc.description + ", device wise metric"
			if coreWiseMetric {
				name = tc.description + ", core wise metric"
			}

			t.Run(name, func(t *testing.T) {
				metric := newMetric()
				metric[device] = tc.device
				metric[uuid] = tc.uuid
				metric[core] = "3"

				expected := maps.Clone(metric)
				expected[kubernetesNamespace] = tc.expectedNamespace
				expected[kubernetesPod] = tc.expectedPod
				expected[kubernetesContainer] = tc.expectedContainer

				// a device wise metric of an allocated device covers every core of the device
				if tc.allocated && !coreWiseMetric {
					expected[core] = "0-7"
				}

				source := maps.Clone(metric)
				transformed := mapper.TransformDeviceMetrics(MetricContainer{metric}, coreWiseMetric)

				assert.Equal(t, MetricContainer{expected}, transformed)
				assert.Equal(t, source, metric, "the source metric must not be modified")
			})
		}
	}
}

type fakePodResourcesServer struct {
	podResourcesAPI.UnimplementedPodResourcesListerServer

	mu       sync.Mutex
	response *podResourcesAPI.ListPodResourcesResponse
}

func (s *fakePodResourcesServer) setPods(pods ...*podResourcesAPI.PodResources) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.response = &podResourcesAPI.ListPodResourcesResponse{PodResources: pods}
}

func (s *fakePodResourcesServer) List(context.Context, *podResourcesAPI.ListPodResourcesRequest) (*podResourcesAPI.ListPodResourcesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.response, nil
}

// TestKubeResourcesMapper_SyncPodInfoCache lists pod resources from a PodResources v1 server over a unix socket.
func TestKubeResourcesMapper_SyncPodInfoCache(t *testing.T) {
	// not t.TempDir(): its path can exceed the length limit of a unix socket path
	dir, err := os.MkdirTemp("", "podres")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socket := filepath.Join(dir, "kubelet.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)

	fakeServer := &fakePodResourcesServer{}
	server := grpc.NewServer()
	podResourcesAPI.RegisterPodResourcesListerServer(server, fakeServer)

	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	mapper := &kubeResourcesMapper{enabled: true, socket: socket}
	alive := func() Metric {
		metric := newMetric()
		metric[device] = "npu0"
		metric[uuid] = "uuid-0"

		return mapper.TransformDeviceMetrics(MetricContainer{metric}, false)[0]
	}

	fakeServer.setPods(fakePod("ns-a", "pod-a", fakeDRAContainer("main", "npu0")))
	mapper.syncPodInfoCache()

	assert.Equal(t, "ns-a", alive()[kubernetesNamespace])
	assert.Equal(t, "pod-a", alive()[kubernetesPod])
	assert.Equal(t, "main", alive()[kubernetesContainer])

	// a later response replaces the cache, the released device loses its pod information
	fakeServer.setPods(fakePod("ns-b", "pod-b", fakeDevicePluginContainer("main", "uuid-1")))
	mapper.syncPodInfoCache()

	assert.Equal(t, deviceWiseCache{"uuid-1": fakePodInfo("ns-b", "pod-b", "main")}, mapper.deviceWiseCache)
	assert.Equal(t, "", alive()[kubernetesPod])

	fakeServer.setPods()
	mapper.syncPodInfoCache()

	assert.Empty(t, mapper.deviceWiseCache)
	assert.Empty(t, mapper.coreWiseCache)
}
