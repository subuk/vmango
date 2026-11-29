package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"subuk/vmango/compute"
	"subuk/vmango/tasks"
)

// An unavailable backend cannot describe any part of its inventory.
type unavailableBackend struct{ *hostlessBackend }

func (unavailableBackend) DiscoverCloud(context.Context, string) (compute.CloudDiscovery, error) {
	return compute.CloudDiscovery{}, compute.ErrUnavailable
}
func (unavailableBackend) ListMachines(context.Context, string) (compute.MachineList, error) {
	return compute.MachineList{}, compute.ErrUnavailable
}

// The fixture addresses machines and images directly by their cloud IDs.
type hostlessBackend struct {
	mu       sync.Mutex
	machines map[string]compute.VirtualMachine
}

func (*hostlessBackend) Get(cloud, id string) (compute.Image, error) {
	if cloud != "remote" || id != "linux" {
		return compute.Image{}, compute.ErrNotFound
	}
	return compute.Image{ID: id, Name: "Linux", CloudID: cloud, Arch: compute.ArchAmd64}, nil
}
func (b *hostlessBackend) List(cloud string) ([]compute.Image, error) {
	image, err := b.Get(cloud, "linux")
	return []compute.Image{image}, err
}
func (*hostlessBackend) DiscoverCloud(context.Context, string) (compute.CloudDiscovery, error) {
	return compute.CloudDiscovery{Offers: []compute.CloudOffer{{Image: "linux", InstanceType: "small"}}}, nil
}
func (b *hostlessBackend) ListMachines(context.Context, string) (compute.MachineList, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var list compute.MachineList
	for _, vm := range b.machines {
		list.Machines = append(list.Machines, &vm)
	}
	return list, nil
}
func (b *hostlessBackend) GetMachine(_ context.Context, _ string, id string) (*compute.VirtualMachine, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	vm, ok := b.machines[id]
	if !ok {
		return nil, compute.ErrNotFound
	}
	return &vm, nil
}
func (b *hostlessBackend) ReadMachineMembership(cloud string, vm *compute.VirtualMachine) error {
	current, err := b.GetMachine(context.Background(), cloud, vm.Id)
	if err == nil {
		vm.NamespaceID = current.NamespaceID
	}
	return err
}
func (*hostlessBackend) MachineCommand(kind string, r compute.MachineRequest) (tasks.Command, error) {
	raw, err := json.Marshal(r)
	return tasks.Command{Kind: kind, NamespaceID: string(r.NamespaceID), CloudID: r.CloudID, Payload: raw}, err
}
func (*hostlessBackend) CheckCommandCompatibility(c tasks.Command) error {
	switch c.Kind {
	case "machine.create", "machine.shutdown":
		return nil
	}
	return compute.ErrInvalid
}
func (b *hostlessBackend) Prepare(c tasks.Command) (tasks.Command, error) {
	var request compute.MachineRequest
	if err := json.Unmarshal(c.Payload, &request); err != nil {
		return c, err
	}
	id := request.VM
	if c.Kind == "machine.create" {
		if request.CreateSpec == nil || request.CreateSpec.Image != "linux" || request.CreateSpec.InstanceType != "small" {
			return c, compute.ErrInvalid
		}
		id = "instance-123"
	}
	c.Resources = []tasks.ResourceRef{{Kind: "machine", Scope: c.CloudID, ID: id}}
	return c, b.CheckCommandCompatibility(c)
}
func (*hostlessBackend) LockRefs(_ string, refs []tasks.ResourceRef) []tasks.ResourceRef { return refs }
func (b *hostlessBackend) Execute(_ context.Context, c tasks.Command, e *tasks.Execution) error {
	ref := c.Resources[0]
	var r compute.MachineRequest
	if err := json.Unmarshal(c.Payload, &r); err != nil {
		return err
	}
	return e.Stage(c.Kind, &ref, true, func() error {
		b.mu.Lock()
		vm := b.machines[ref.ID]
		if c.Kind == "machine.create" {
			vm = compute.VirtualMachine{Id: ref.ID, Name: r.CreateSpec.Name, Memory: compute.NewSize(1, compute.SizeUnitG), State: compute.StateRunning, NamespaceID: r.NamespaceID}
		} else {
			vm.State = compute.StateStopped
		}
		b.machines[ref.ID] = vm
		b.mu.Unlock()
		return e.Effect(ref, c.Kind)
	})
}

func TestHostlessCloudWorkloadAPI(t *testing.T) {
	b := &hostlessBackend{machines: map[string]compute.VirtualMachine{"foreign": {Id: "foreign", NamespaceID: "other", State: compute.StateRunning}}}
	cloud := compute.Cloud{ID: "remote", Name: "Remote", Images: []string{"linux"}, InstanceTypes: []compute.InstanceType{{ID: "small", VCPUs: 1, MemoryBytes: 1 << 30, BootDiskBytes: 1 << 30}}}
	if err := cloud.Validate(); err != nil {
		t.Fatal(err)
	}
	ns := testNamespaceRegistry()
	workloads := &compute.WorkloadService{Namespaces: ns, Backends: compute.CloudRegistry{{Cloud: cloud, Backend: b, Commands: b, Kind: "fixture"}}}
	workloads.Backends = append(workloads.Backends, compute.ConfiguredCloud{Cloud: compute.Cloud{ID: "unavailable"}, Kind: "fixture", Backend: unavailableBackend{b}, Commands: b})
	service := newTestTaskService(t, &compute.CloudTaskHandler{Workloads: workloads})
	cfg := apiTestConfig(t)
	h, err := New(cfg, zerolog.Nop(), nil, nil, nil, nil, nil, nil, nil, compute.NewImageService(b), testAuthService(t, cfg), service, Services{Workloads: workloads, Namespaces: ns})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/clouds/unavailable", "/api/v1/clouds/unavailable/machines"} {
		if w := apiRequest(h, "GET", path, "", true); w.Code != 503 {
			t.Fatalf("unavailable inventory at %s: %d %s", path, w.Code, w.Body)
		}
	}
	const base = "/api/v1/clouds/remote"
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := apiRequest(h, method, base+path, body, true)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w
	}
	var catalog apiCloud
	if err := json.Unmarshal(request("GET", "", "", 200).Body.Bytes(), &catalog); err != nil || len(catalog.Offers) != 1 || catalog.Offers[0].Image != "linux" || len(catalog.Placement.Modes) != 0 {
		t.Fatal(catalog, err)
	}
	created := awaitAPITask(t, h, request("POST", "/machines", `{"name":"web","image":"linux","instance_type":"small","zone":"","interfaces":[{"network":"public"}],"storage_class":"","start":true}`, 202))
	if len(created.Resources) != 1 || created.Resources[0].Scope != "remote" || created.Resources[0].ID != "instance-123" {
		t.Fatal(created.Resources)
	}
	var list apiMachineList
	if err := json.Unmarshal(request("GET", "/machines", "", 200).Body.Bytes(), &list); err != nil || len(list.Items) != 1 || list.Items[0].ID != "instance-123" {
		t.Fatal(list, err)
	}
	var detail apiVMDetail
	if err := json.Unmarshal(request("GET", "/machines/instance-123", "", 200).Body.Bytes(), &detail); err != nil || detail.Cloud != "remote" || detail.Node != "" || !detail.Managed {
		t.Fatal(detail, err)
	}
	request("GET", "/machines/foreign", "", 404)
	const shutdown = `{"action":"shutdown"}`
	request("POST", "/machines/foreign/actions", shutdown, 404)
	awaitAPITask(t, h, request("POST", "/machines/instance-123/actions", shutdown, 202))
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.machines["foreign"].State != compute.StateRunning || b.machines["instance-123"].State != compute.StateStopped {
		t.Fatal(b.machines)
	}
}

func TestQueuedPowerCommandRechecksMachineMembership(t *testing.T) {
	b := &hostlessBackend{machines: map[string]compute.VirtualMachine{"instance": {Id: "instance", NamespaceID: "test", State: compute.StateRunning}}}
	cloud := compute.ConfiguredCloud{Cloud: compute.Cloud{ID: "remote"}, Backend: b, Commands: b, Kind: "fixture"}
	router := &compute.CloudTaskHandler{Workloads: &compute.WorkloadService{Namespaces: testNamespaceRegistry(), Backends: compute.CloudRegistry{cloud}}}
	c, err := b.MachineCommand("machine.shutdown", compute.MachineRequest{NamespaceID: "test", CloudID: "remote", VM: "instance"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := router.Prepare(c)
	if err != nil {
		t.Fatal(err)
	}
	vm := b.machines["instance"]
	vm.NamespaceID = "other"
	b.machines["instance"] = vm
	if err := router.Execute(t.Context(), accepted, nil); !errors.Is(err, compute.ErrNotFound) {
		t.Fatal("accepted action reached a reassigned machine", err)
	}
}
