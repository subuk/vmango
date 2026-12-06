package compute_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rs/zerolog"
	"subuk/vmango/compute"
	"subuk/vmango/filesystem"
	"subuk/vmango/tasks"
)

// The v5 store was serialized by the command handler and repository at
// 3cd90ff. It contains a queued create and a running namespace assignment.
func TestRecoverLibvirtV5TasksThroughCloudRegistry(t *testing.T) {
	_, libvirt, machines, _ := namespaceCommandFixture(t)
	path := filepath.Join(t.TempDir(), "tasks")
	raw, err := os.ReadFile("testdata/libvirt-tasks-v5.json")
	if err != nil {
		t.Fatal(err)
	}
	// Create the directory and snapshot with the service account's ownership
	// and permissions, then replace only the snapshot contents with v5 bytes.
	seed, err := filesystem.NewTaskRepository(path)
	if err != nil {
		t.Fatal(err)
	}
	err = seed.Update(func(*tasks.Store) error { return nil })
	closeErr := seed.Close()
	if err != nil || closeErr != nil {
		t.Fatal(errors.Join(err, closeErr))
	}
	if err := os.WriteFile(filepath.Join(path, "tasks.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := filesystem.NewTaskRepository(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	before, err := repo.Read()
	if err != nil {
		t.Fatal(err)
	}
	var queued, running tasks.Record
	for _, r := range before.Records {
		switch r.Task.State {
		case tasks.Queued:
			queued = r
		case tasks.Running:
			running = r
		}
	}
	// Today's rack labels would exclude every host from a fresh create.
	for _, host := range libvirt.Clouds.Definitions[0].Hosts {
		host.Labels["rack"] = "moved"
	}
	libvirt.Workloads.Backends = libvirt.Clouds.Registry(libvirt)
	registry := &compute.CloudTaskHandler{Workloads: libvirt.Workloads}
	service := tasks.New(repo, registry, zerolog.Nop())
	original, err := libvirt.Clouds.MachineCommand("machine.create", compute.MachineRequest{CloudID: "c", NamespaceID: "alpha", CreateSpec: &createSpec("web").MachineCreateOptions})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Submit(tasks.Identity{ID: "admin"}, "v5-queued-create", original)
	if !errors.Is(err, tasks.ErrKeyReuse) {
		t.Fatalf("new request representation reused a v5 key: %v", err)
	}
	runCloudService(t, service)
	if got := awaitCloudTask(t, service, queued.Task.ID); got.State != tasks.Succeeded {
		t.Fatal(got)
	}
	vm, err := libvirt.Workloads.ListMachines(t.Context(), compute.WorkloadContext{Cloud: "c", Namespace: "alpha"})
	if err != nil || len(vm.Machines) != 1 || vm.Machines[0].NodeId != "a" || vm.Machines[0].Label != "web" {
		t.Fatal(vm, err)
	}
	after, err := repo.Read()
	if err != nil {
		t.Fatal(err)
	}
	recovered := after.Records[running.Task.ID]
	if recovered.Task.State != tasks.Interrupted || !recovered.Task.OutcomeUncertain || !recovered.Task.BlocksResources || !slices.Equal(recovered.Locks, running.Locks) || !slices.Equal(recovered.Task.Effects, running.Task.Effects) {
		t.Fatal(recovered.Task, recovered.Locks)
	}
	var conflict *tasks.ConflictError
	if err := service.CheckLocks("c", []tasks.ResourceRef{compute.VMRef("a", "existing-vm")}); !errors.As(err, &conflict) || conflict.TaskID != running.Task.ID {
		t.Fatal("lost v5 physical machine lock", err)
	}
	if _, err := machines.Get("existing-vm", "a"); !errors.Is(err, compute.ErrNotFound) {
		t.Fatal("interrupted assignment replayed", err)
	}
}

func TestAcceptedCommandCannotMoveBetweenBackendKinds(t *testing.T) {
	_, libvirt, _, _ := namespaceCommandFixture(t)
	libvirt.Workloads.Backends = libvirt.Clouds.Registry(libvirt)
	router := &compute.CloudTaskHandler{Workloads: libvirt.Workloads}
	command, err := router.Prepare(compute.NewCommand("machine.create", compute.InfrastructureCommand{CloudID: "c", NamespaceID: "alpha", CreateSpec: createSpec("web")}))
	if err != nil || command.BackendKind != compute.LibvirtBackendKind {
		t.Fatal(command.BackendKind, err)
	}
	libvirt.Workloads.Backends[0].Kind = "replacement"
	for _, kind := range []string{compute.LibvirtBackendKind, ""} {
		command.BackendKind = kind
		if err := router.CheckCommandCompatibility(command); !errors.Is(err, compute.ErrConflict) {
			t.Fatal("command routed to replacement backend", kind, err)
		}
	}
}
