package compute

import (
	"context"
	"encoding/json"
	"fmt"

	"subuk/vmango/tasks"
)

// CloudBackend supplies observations and builds submissions in its own command
// format. Submissions and accepted plans carry CloudID and NamespaceID in
// their JSON payload. Power commands also carry the target machine's VM ID.
// ListMachines returns authoritative namespace membership in its snapshot.
type CloudBackend interface {
	MachineCommand(kind string, request MachineRequest) (tasks.Command, error)
	DiscoverCloud(context.Context, string) (CloudDiscovery, error)
	ListMachines(context.Context, string) (MachineList, error)
	GetMachine(context.Context, string, string) (*VirtualMachine, error)
	ReadMachineMembership(string, *VirtualMachine) error
}

type MachineRequest struct {
	NamespaceID       NamespaceID
	CloudID           string
	VM                string
	CreateSpec        *MachineCreateOptions
	ExistingVolumeIDs []string
}

type CloudDiscovery struct {
	Offers              []CloudOffer
	Storage             []StorageAvailability
	PlacementAttributes []string
	PlacementModes      []string
	PlacementOperators  []string
	UnavailableHosts    []string
}

type CloudCommands interface {
	tasks.Handler
	tasks.CommandCompatibility
	tasks.LockResolver
}

type ConfiguredCloud struct {
	Cloud
	Kind     string
	Backend  CloudBackend
	Commands CloudCommands
}

// CloudRegistry retains declaration order for catalog discovery.
type CloudRegistry []ConfiguredCloud

func (r CloudRegistry) Get(id string) (ConfiguredCloud, error) {
	for _, cloud := range r {
		if cloud.ID == id {
			return cloud, nil
		}
	}
	return ConfiguredCloud{}, ErrNotFound
}

// CloudTaskHandler routes accepted work using the backend recorded at submission.
// Historical v5 records were produced by the libvirt executor.
type CloudTaskHandler struct {
	Workloads *WorkloadService
}

func (h *CloudTaskHandler) ValidateContext(c tasks.Command) error {
	var scope struct {
		CloudID     string
		NamespaceID NamespaceID
	}
	if json.Unmarshal(c.Payload, &scope) != nil || c.NamespaceID == "" || scope.CloudID != c.CloudID || string(scope.NamespaceID) != c.NamespaceID {
		return invalid("namespace", "command namespace and cloud must match its workload context")
	}
	if err := h.Workloads.Namespaces.Admit(scope.NamespaceID, scope.CloudID); err != nil {
		return err
	}
	_, err := h.Workloads.Backends.Get(scope.CloudID)
	return err
}

// Power operations address an existing machine in the accepted namespace.
func (h *CloudTaskHandler) checkTarget(ctx context.Context, c tasks.Command) error {
	switch c.Kind {
	case "machine.start", "machine.reboot", "machine.shutdown", "machine.poweroff":
		var target struct{ VM string }
		if err := json.Unmarshal(c.Payload, &target); err != nil || target.VM == "" {
			return ErrInvalid
		}
		_, err := h.Workloads.Machine(ctx, WorkloadContext{Namespace: NamespaceID(c.NamespaceID), Cloud: c.CloudID}, target.VM)
		return err
	}
	return nil
}

func (h *CloudTaskHandler) Prepare(c tasks.Command) (tasks.Command, error) {
	if err := h.ValidateContext(c); err != nil {
		return c, err
	}
	b, err := h.Workloads.Backends.Get(c.CloudID)
	if err != nil {
		return c, err
	}
	if b.Commands == nil {
		return c, ErrUnavailable
	}
	if err := h.checkTarget(context.Background(), c); err != nil {
		return c, err
	}
	c, err = b.Commands.Prepare(c)
	c.BackendKind = b.Kind
	return c, err
}

func (h *CloudTaskHandler) accepted(c tasks.Command) (CloudCommands, error) {
	b, err := h.Workloads.Backends.Get(c.CloudID)
	if err != nil {
		return nil, err
	}
	kind := c.BackendKind
	if kind == "" {
		kind = LibvirtBackendKind
	}
	if b.Kind != kind || b.Commands == nil {
		return nil, fmt.Errorf("%w: accepted cloud backend is unavailable", ErrConflict)
	}
	return b.Commands, nil
}

func (h *CloudTaskHandler) CheckCommandCompatibility(c tasks.Command) error {
	b, err := h.accepted(c)
	if err != nil {
		return err
	}
	return b.CheckCommandCompatibility(c)
}

func (h *CloudTaskHandler) Execute(ctx context.Context, c tasks.Command, e *tasks.Execution) error {
	if err := h.ValidateContext(c); err != nil {
		return err
	}
	b, err := h.accepted(c)
	if err != nil {
		return err
	}
	if err := h.checkTarget(ctx, c); err != nil {
		return err
	}
	return b.Execute(ctx, c, e)
}

func (h *CloudTaskHandler) LockRefs(cloud string, refs []tasks.ResourceRef) []tasks.ResourceRef {
	b, err := h.Workloads.Backends.Get(cloud)
	if err != nil || b.Commands == nil {
		return refs
	}
	return b.Commands.LockRefs(cloud, refs)
}
