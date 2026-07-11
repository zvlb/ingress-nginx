/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/flowcontrol"

	"k8s.io/ingress-nginx/internal/ingress/annotations"
	ngx_config "k8s.io/ingress-nginx/internal/ingress/controller/config"
	"k8s.io/ingress-nginx/internal/nginx"
	"k8s.io/ingress-nginx/internal/task"
	"k8s.io/ingress-nginx/pkg/apis/ingress"
)

// fakeEndpointsStore extends fakeIngressStore with configurable Service and
// EndpointSlice lookups, used to exercise the incremental syncEndpoints path.
type fakeEndpointsStore struct {
	fakeIngressStore
	services map[string]*corev1.Service
	slices   map[string][]*discoveryv1.EndpointSlice
}

func (f *fakeEndpointsStore) GetService(key string) (*corev1.Service, error) {
	svc, ok := f.services[key]
	if !ok {
		return nil, fmt.Errorf("service %q not found", key)
	}
	return svc, nil
}

func (f *fakeEndpointsStore) GetServiceEndpointsSlices(key string) ([]*discoveryv1.EndpointSlice, error) {
	return f.slices[key], nil
}

func readyEndpointSlice(svcName, addr string, port int32, portName string, proto corev1.Protocol) *discoveryv1.EndpointSlice {
	ready := true
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{discoveryv1.LabelServiceName: svcName},
		},
		Endpoints: []discoveryv1.Endpoint{
			{
				Addresses:  []string{addr},
				Conditions: discoveryv1.EndpointConditions{Ready: &ready},
			},
		},
		Ports: []discoveryv1.EndpointPort{
			{
				Name:     &portName,
				Port:     &port,
				Protocol: &proto,
			},
		},
	}
}

func TestEndpointsSyncKey(t *testing.T) {
	tests := []struct {
		name    string
		obj     interface{}
		want    string
		wantErr bool
	}{
		{
			name: "endpoint slice with service-name label",
			obj: &discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "svc1-abcde",
					Labels:    map[string]string{discoveryv1.LabelServiceName: "svc1"},
				},
			},
			want: "ns1/svc1",
		},
		{
			name: "endpoint slice without service-name label",
			obj: &discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1-abcde"},
			},
			wantErr: true,
		},
		{
			name: "tombstone wrapping an endpoint slice",
			obj: cache.DeletedFinalStateUnknown{
				Key: "ns1/svc1-abcde",
				Obj: &discoveryv1.EndpointSlice{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "ns1",
						Name:      "svc1-abcde",
						Labels:    map[string]string{discoveryv1.LabelServiceName: "svc1"},
					},
				},
			},
			want: "ns1/svc1",
		},
		{
			name:    "unexpected object type",
			obj:     "not-an-endpointslice",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := endpointsSyncKey(tt.obj)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got key %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("expected key %q, got %q", tt.want, got)
			}
		})
	}
}

func TestPatchEndpoints(t *testing.T) {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP},
			},
		},
	}

	normalBackend := &ingress.Backend{
		Name:      "ns1-svc1-80",
		Service:   &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"}},
		Port:      intstr.FromInt(80),
		Endpoints: []ingress.Endpoint{{Address: "10.0.0.1", Port: "8080"}},
	}

	serviceUpstreamBackend := &ingress.Backend{
		Name:      "ns1-svc1-80-su",
		Service:   &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"}},
		Port:      intstr.FromInt(80),
		Endpoints: []ingress.Endpoint{{Address: "10.0.0.100", Port: "80"}}, // ClusterIP-style endpoint
	}

	canaryBackend := &ingress.Backend{
		Name:                 "ns1-svc1-80-canary",
		Service:              &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"}},
		Port:                 intstr.FromInt(80),
		NoServer:             true,
		Endpoints:            []ingress.Endpoint{{Address: "10.0.0.2", Port: "8080"}},
		TrafficShapingPolicy: ingress.TrafficShapingPolicy{Weight: 20, WeightTotal: 100, Header: "canary"},
	}

	unrelatedBackend := &ingress.Backend{
		Name:      "ns2-other-80",
		Service:   &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns2", Name: "other"}},
		Port:      intstr.FromInt(80),
		Endpoints: []ingress.Endpoint{{Address: "10.0.1.1", Port: "8080"}},
	}

	servers := []*ingress.Server{
		{
			Hostname: "app.example.com",
			Locations: []*ingress.Location{
				{Path: "/", Backend: normalBackend.Name, Ingress: &ingress.Ingress{ParsedAnnotations: &annotations.Ingress{}}},
				{Path: "/su", Backend: serviceUpstreamBackend.Name, Ingress: &ingress.Ingress{ParsedAnnotations: &annotations.Ingress{ServiceUpstream: true}}},
			},
		},
	}

	tcpEndpoints := []ingress.L4Service{
		{
			Port: 6379,
			Backend: ingress.L4Backend{
				Name:      "svc1",
				Namespace: "ns1",
				Port:      intstr.FromString("http"),
				Protocol:  corev1.ProtocolTCP,
			},
			Endpoints: []ingress.Endpoint{{Address: "10.0.0.1", Port: "8080"}},
		},
	}

	n := &NGINXController{
		cfg: &Configuration{},
		runningConfig: &ingress.Configuration{
			Backends:     []*ingress.Backend{normalBackend, serviceUpstreamBackend, canaryBackend, unrelatedBackend},
			Servers:      servers,
			TCPEndpoints: tcpEndpoints,
		},
		store: &fakeEndpointsStore{
			services: map[string]*corev1.Service{
				"ns1/svc1": svc,
			},
			slices: map[string][]*discoveryv1.EndpointSlice{
				"ns1/svc1": {readyEndpointSlice("svc1", "10.0.0.9", 8080, "http", corev1.ProtocolTCP)},
			},
		},
	}

	pcfg, _, matched, err := n.patchEndpoints("ns1", "svc1")
	if !matched {
		t.Fatalf("expected patchEndpoints to match backends for ns1/svc1")
	}
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	byName := make(map[string]*ingress.Backend, len(pcfg.Backends))
	for _, b := range pcfg.Backends {
		byName[b.Name] = b
	}

	want := []ingress.Endpoint{{Address: "10.0.0.9", Port: "8080"}}

	if got := byName[normalBackend.Name].Endpoints; !reflect.DeepEqual(got, want) {
		t.Errorf("normal backend: expected endpoints %+v, got %+v", want, got)
	}

	if got := byName[serviceUpstreamBackend.Name]; got != serviceUpstreamBackend {
		t.Errorf("service-upstream backend must not be replaced by a different pointer")
	}
	if !reflect.DeepEqual(byName[serviceUpstreamBackend.Name].Endpoints, serviceUpstreamBackend.Endpoints) {
		t.Errorf("service-upstream backend endpoints must be untouched")
	}

	if got := byName[canaryBackend.Name].Endpoints; !reflect.DeepEqual(got, want) {
		t.Errorf("canary backend: expected endpoints %+v, got %+v", want, got)
	}
	if got := byName[canaryBackend.Name].TrafficShapingPolicy; got != canaryBackend.TrafficShapingPolicy {
		t.Errorf("canary backend TrafficShapingPolicy must be preserved, got %+v", got)
	}

	if got := byName[unrelatedBackend.Name]; got != unrelatedBackend {
		t.Errorf("unrelated backend must not be replaced by a different pointer")
	}

	if len(pcfg.TCPEndpoints) != 1 || !reflect.DeepEqual(pcfg.TCPEndpoints[0].Endpoints, want) {
		t.Errorf("expected TCP endpoint to be patched to %+v, got %+v", want, pcfg.TCPEndpoints)
	}

	if !reflect.DeepEqual(pcfg.Servers, servers) {
		t.Errorf("patchEndpoints must not modify Servers")
	}
}

func TestPatchEndpointsNoMatch(t *testing.T) {
	n := &NGINXController{
		cfg: &Configuration{},
		runningConfig: &ingress.Configuration{
			Backends: []*ingress.Backend{
				{
					Name:    "ns2-other-80",
					Service: &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns2", Name: "other"}},
					Port:    intstr.FromInt(80),
				},
			},
		},
		store: &fakeEndpointsStore{},
	}

	pcfg, _, matched, err := n.patchEndpoints("ns1", "svc1")
	if matched {
		t.Fatalf("expected no match, got pcfg %+v", pcfg)
	}
	if err != nil {
		t.Errorf("expected no error for a Service that is genuinely not referenced, got %v", err)
	}
	if pcfg != nil {
		t.Errorf("expected nil pcfg when no backend matches")
	}
}

// TestSyncEndpointsDoesNotReplaceServers is a regression test for the "reload
// swallowing" bug: syncEndpoints must only ever replace Backends/TCP/UDP
// endpoints in runningConfig, never the full Configuration. Assigning the full
// Configuration would also silently adopt Servers from a stale snapshot,
// making a later, required syncIngress reload get skipped by its own
// Equal(...) early exit.
func TestSyncEndpointsDoesNotReplaceServers(t *testing.T) {
	listener, err := tryListen("tcp", fmt.Sprintf(":%v", nginx.StatusPort))
	if err != nil {
		t.Fatalf("creating tcp listener: %s", err)
	}
	defer listener.Close()

	server := &httptest.Server{
		Listener: listener,
		//nolint:gosec // Ignore not configured ReadHeaderTimeout in testing
		Config: &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusCreated)
			}),
		},
	}
	defer server.Close()
	server.Start()

	oldServers := []*ingress.Server{{Hostname: "old.example.com"}}

	backend := &ingress.Backend{
		Name:      "ns1-svc1-80",
		Service:   &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"}},
		Port:      intstr.FromInt(80),
		Endpoints: []ingress.Endpoint{{Address: "10.0.0.1", Port: "8080"}},
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP}},
		},
	}

	n := &NGINXController{
		cfg:                &Configuration{SyncRateLimit: 1000},
		syncRateLimiter:    flowcontrol.NewTokenBucketRateLimiter(1000, 100),
		syncEndpointsQueue: task.NewTaskQueue(func(interface{}) error { return nil }),
		runningConfig: &ingress.Configuration{
			Backends: []*ingress.Backend{backend},
			Servers:  oldServers,
		},
		store: &fakeEndpointsStore{
			services: map[string]*corev1.Service{"ns1/svc1": svc},
			slices: map[string][]*discoveryv1.EndpointSlice{
				"ns1/svc1": {readyEndpointSlice("svc1", "10.0.0.9", 8080, "http", corev1.ProtocolTCP)},
			},
		},
	}

	err = n.syncEndpoints(task.Element{Key: "ns1/svc1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !reflect.DeepEqual(n.runningConfig.Servers, oldServers) {
		t.Fatalf("syncEndpoints must not modify Servers, got %+v", n.runningConfig.Servers)
	}

	want := []ingress.Endpoint{{Address: "10.0.0.9", Port: "8080"}}
	if got := n.runningConfig.Backends[0].Endpoints; !reflect.DeepEqual(got, want) {
		t.Errorf("expected endpoints %+v, got %+v", want, got)
	}
}

// TestMergeEndpointsPatchDropsStaleBase covers the race where syncIngress
// replaces n.runningConfig (a full rebuild picking up e.g. a new Ingress)
// while an endpoints patch computed from the old configuration is in flight.
// Merging that patch must be a no-op: it must not overwrite the newer
// configuration with data derived from the stale snapshot.
func TestMergeEndpointsPatchDropsStaleBase(t *testing.T) {
	base := &ingress.Configuration{
		Backends: []*ingress.Backend{{Name: "ns1-svc1-80"}},
	}

	current := &ingress.Configuration{
		Backends: []*ingress.Backend{{Name: "ns1-svc1-80"}, {Name: "ns1-svc2-80"}},
		Servers:  []*ingress.Server{{Hostname: "new.example.com"}},
	}

	n := &NGINXController{runningConfig: current}

	patch := &ingress.Configuration{
		Backends: []*ingress.Backend{{Name: "ns1-svc1-80", Endpoints: []ingress.Endpoint{{Address: "10.0.0.9", Port: "80"}}}},
	}

	n.mergeEndpointsPatch(patch, base, "ns1/svc1")

	if n.runningConfig != current {
		t.Fatalf("mergeEndpointsPatch must not replace the runningConfig pointer")
	}
	if len(n.runningConfig.Backends) != 2 {
		t.Errorf("mergeEndpointsPatch must not apply a patch computed from a stale base, got Backends %+v", n.runningConfig.Backends)
	}
}

// TestPostConfigurationPatchAbortsOnStaleBase is a regression test for
// finding 1: if runningConfig has already been replaced (by a concurrent
// syncIngress full rebuild) by the time postConfigurationPatch is about to
// POST, it must abort BEFORE POSTing the now-stale pcfg - not POST stale
// Backends to Lua and only notice the staleness afterwards in
// mergeEndpointsPatch, which would leave Lua holding data nothing will ever
// correct.
func TestPostConfigurationPatchAbortsOnStaleBase(t *testing.T) {
	listener, err := tryListen("tcp", fmt.Sprintf(":%v", nginx.StatusPort))
	if err != nil {
		t.Fatalf("creating tcp listener: %s", err)
	}
	defer listener.Close()

	var requests int
	server := &httptest.Server{
		Listener: listener,
		//nolint:gosec // Ignore not configured ReadHeaderTimeout in testing
		Config: &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				w.WriteHeader(http.StatusCreated)
			}),
		},
	}
	defer server.Close()
	server.Start()

	base := &ingress.Configuration{Backends: []*ingress.Backend{{Name: "ns1-svc1-80"}}}
	// runningConfig now points somewhere else: a concurrent full rebuild
	// already replaced it while our patch (computed from base) was in flight.
	current := &ingress.Configuration{Backends: []*ingress.Backend{{Name: "ns1-svc1-80"}, {Name: "ns1-svc2-80"}}}

	n := &NGINXController{
		cfg:           &Configuration{},
		runningConfig: current,
	}

	patch := &ingress.Configuration{
		Backends: []*ingress.Backend{{Name: "ns1-svc1-80", Endpoints: []ingress.Endpoint{{Address: "10.0.0.9", Port: "80"}}}},
	}

	err = n.postConfigurationPatch(patch, base, "ns1/svc1")
	if err == nil {
		t.Fatalf("expected postConfigurationPatch to return an error for a stale base")
	}
	if requests != 0 {
		t.Errorf("expected no HTTP request to be made for a stale base, got %d", requests)
	}
}

// TestPatchEndpointsSkipsCustomDefaultBackend is a regression test for
// finding 2: a synthetic custom-default-backend-* Backend inherits .Service
// from the primary upstream but holds the Endpoints of the actual
// default-backend Service (see getBackendServers). Matching it by Service
// ns/name would overwrite its Endpoints with the primary Service's Pods, so
// patchEndpoints must leave it untouched.
func TestPatchEndpointsSkipsCustomDefaultBackend(t *testing.T) {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP},
			},
		},
	}

	primaryBackend := &ingress.Backend{
		Name:      "ns1-svc1-80",
		Service:   &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"}},
		Port:      intstr.FromInt(80),
		Endpoints: []ingress.Endpoint{{Address: "10.0.0.1", Port: "8080"}},
	}

	// Inherits .Service from primaryBackend (see getBackendServers), but its
	// Endpoints actually belong to a different, custom default-backend
	// Service - not ns1/svc1.
	customDefaultBackend := &ingress.Backend{
		Name:      customDefaultBackendPrefix + "ns1-errors",
		Service:   &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"}},
		Port:      intstr.FromInt(80),
		Endpoints: []ingress.Endpoint{{Address: "10.9.9.9", Port: "8080"}},
	}

	n := &NGINXController{
		cfg: &Configuration{},
		runningConfig: &ingress.Configuration{
			Backends: []*ingress.Backend{primaryBackend, customDefaultBackend},
		},
		store: &fakeEndpointsStore{
			services: map[string]*corev1.Service{"ns1/svc1": svc},
			slices: map[string][]*discoveryv1.EndpointSlice{
				"ns1/svc1": {readyEndpointSlice("svc1", "10.0.0.9", 8080, "http", corev1.ProtocolTCP)},
			},
		},
	}

	pcfg, _, matched, err := n.patchEndpoints("ns1", "svc1")
	if !matched {
		t.Fatalf("expected patchEndpoints to match the primary backend for ns1/svc1")
	}
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	byName := make(map[string]*ingress.Backend, len(pcfg.Backends))
	for _, b := range pcfg.Backends {
		byName[b.Name] = b
	}

	if got := byName[primaryBackend.Name].Endpoints; !reflect.DeepEqual(got, []ingress.Endpoint{{Address: "10.0.0.9", Port: "8080"}}) {
		t.Errorf("primary backend: expected patched endpoints, got %+v", got)
	}

	if got := byName[customDefaultBackend.Name]; got != customDefaultBackend {
		t.Errorf("custom-default-backend must not be replaced by a different pointer")
	}
	if !reflect.DeepEqual(byName[customDefaultBackend.Name].Endpoints, customDefaultBackend.Endpoints) {
		t.Errorf("custom-default-backend endpoints must be untouched, got %+v", byName[customDefaultBackend.Name].Endpoints)
	}
}

// TestPatchL4EndpointsClearsStaleOnScaleToZero is a regression test for
// finding 3: when a stream Service scales to zero active Endpoints,
// patchL4Endpoints must clear the stale Endpoints (so the stream POST stops
// routing to dead IPs) rather than leaving them untouched.
func TestPatchL4EndpointsClearsStaleOnScaleToZero(t *testing.T) {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080), Protocol: corev1.ProtocolTCP},
			},
		},
	}

	tcpEndpoints := []ingress.L4Service{
		{
			Port: 6379,
			Backend: ingress.L4Backend{
				Name:      "svc1",
				Namespace: "ns1",
				Port:      intstr.FromString("http"),
				Protocol:  corev1.ProtocolTCP,
			},
			Endpoints: []ingress.Endpoint{{Address: "10.0.0.1", Port: "8080"}}, // stale, Pod is gone
		},
	}

	n := &NGINXController{
		cfg: &Configuration{},
		store: &fakeEndpointsStore{
			services: map[string]*corev1.Service{"ns1/svc1": svc},
			slices:   map[string][]*discoveryv1.EndpointSlice{"ns1/svc1": {}}, // no active Endpoints
		},
	}

	newTCP, matched, referenced, err := n.patchL4Endpoints(tcpEndpoints, "ns1", "svc1", corev1.ProtocolTCP)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !referenced {
		t.Fatalf("expected the TCP L4Service to be referenced")
	}
	if !matched {
		t.Fatalf("expected patchL4Endpoints to report a change when clearing stale Endpoints")
	}
	if len(newTCP) != 1 || len(newTCP[0].Endpoints) != 0 {
		t.Errorf("expected stale Endpoints to be cleared, got %+v", newTCP)
	}
}

// TestPatchEndpointsResolutionError is a regression test for finding 4: a
// transient error resolving a referenced Backend's Endpoints must not be
// silently swallowed as "Service not used by any Ingress backend" - it must
// be surfaced as an error so the caller's task queue retries.
func TestPatchEndpointsResolutionError(t *testing.T) {
	backend := &ingress.Backend{
		Name:    "ns1-svc1-80",
		Service: &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"}},
		Port:    intstr.FromInt(80),
	}

	n := &NGINXController{
		cfg: &Configuration{},
		runningConfig: &ingress.Configuration{
			Backends: []*ingress.Backend{backend},
		},
		// fakeEndpointsStore.GetService returns an error for any key not in
		// its services map - simulating a transient store error.
		store: &fakeEndpointsStore{},
	}

	pcfg, _, matched, err := n.patchEndpoints("ns1", "svc1")
	if matched {
		t.Fatalf("expected no successful match, got pcfg %+v", pcfg)
	}
	if err == nil {
		t.Fatalf("expected patchEndpoints to surface the resolution error instead of silently dropping the update")
	}
}

// TestResyncEndpointsMergesOnlyEndpoints covers the periodic full endpoints
// resync: it must POST and merge the freshly rebuilt Backends/TCPEndpoints/
// UDPEndpoints, but - like syncEndpoints - must never assign the whole
// Configuration into runningConfig, which would resurrect the
// reload-swallowing bug (see TestSyncEndpointsDoesNotReplaceServers).
func TestResyncEndpointsMergesOnlyEndpoints(t *testing.T) {
	listener, err := tryListen("tcp", fmt.Sprintf(":%v", nginx.StatusPort))
	if err != nil {
		t.Fatalf("creating tcp listener: %s", err)
	}
	defer listener.Close()

	server := &httptest.Server{
		Listener: listener,
		//nolint:gosec // Ignore not configured ReadHeaderTimeout in testing
		Config: &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
			}),
		},
	}
	defer server.Close()
	server.Start()

	oldServers := []*ingress.Server{{Hostname: "old.example.com"}}

	n := &NGINXController{
		cfg:             &Configuration{ListenPorts: &ngx_config.ListenPorts{Default: 80}},
		syncRateLimiter: flowcontrol.NewTokenBucketRateLimiter(1000, 100),
		runningConfig: &ingress.Configuration{
			Backends: []*ingress.Backend{{Name: "stale-backend"}},
			Servers:  oldServers,
			// Match getStreamServices' empty-configmap result (a non-nil
			// empty slice) so the stream POST is not exercised here; that
			// path is covered by TestPatchL4EndpointsClearsStaleOnScaleToZero.
			TCPEndpoints: []ingress.L4Service{},
			UDPEndpoints: []ingress.L4Service{},
		},
		store: &fakeIngressStore{ingresses: []*ingress.Ingress{}},
	}

	if err := n.resyncEndpoints(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !reflect.DeepEqual(n.runningConfig.Servers, oldServers) {
		t.Fatalf("resyncEndpoints must not modify Servers, got %+v", n.runningConfig.Servers)
	}

	if len(n.runningConfig.Backends) != 1 || n.runningConfig.Backends[0].Name != defUpstreamName {
		t.Errorf("expected Backends to be replaced by the freshly rebuilt default backend, got %+v", n.runningConfig.Backends)
	}
}
