package compute

import (
	"context"
	"fmt"
	"sort"

	"subuk/vmango/tasks"
)

// LibvirtCloud adds private host bindings. Embedding Cloud preserves the flat
// catalog representation in accepted version 5 provisioning commands.
type LibvirtCloud struct {
	Cloud
	Hosts []CloudHost `json:"hosts"`
}

const LibvirtBackendKind = "libvirt"

func (LibvirtCloud) BackendKind() string { return LibvirtBackendKind }

type StorageBinding struct {
	Pool   string
	Format VolumeFormat
}
type CloudHost struct {
	Node               string
	Zone               string
	Labels             map[string]string
	CPUOvercommit      int
	CPUReserve         int
	MemoryReserveBytes uint64
	Networks           map[string]NetworkBinding
	Storage            map[string]StorageBinding
}

func (h CloudHost) bindInterfaces(specs []InterfaceSpec) ([]*VirtualMachineAttachedInterface, error) {
	if len(specs) == 0 {
		return nil, invalid("interfaces", "Select at least one network interface.")
	}
	interfaces := make([]*VirtualMachineAttachedInterface, 0, len(specs))
	for i, spec := range specs {
		binding, ok := h.Networks[spec.Network]
		if !ok {
			return nil, invalid(fmt.Sprintf("interfaces[%d].network", i), fmt.Sprintf("Network %q is unavailable on host %s.", spec.Network, h.Node))
		}
		interfaces = append(interfaces, binding.Interface(spec.Network))
	}
	return interfaces, nil
}

func (c LibvirtCloud) Host(node string) (CloudHost, bool) {
	for _, h := range c.Hosts {
		if h.Node == node {
			return h, true
		}
	}
	return CloudHost{}, false
}
func (c LibvirtCloud) PlacementAttributes() []string {
	keys := map[string]bool{}
	for _, h := range c.Hosts {
		for k := range h.Labels {
			keys[k] = true
		}
	}
	out := []string{}
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
func (c LibvirtCloud) ValidatePlacement(p Placement) error {
	known := map[string]bool{}
	for _, k := range c.PlacementAttributes() {
		known[k] = true
	}
	for _, selectors := range []map[string]string{p.Required, p.Preferred} {
		for key, value := range selectors {
			if !known[key] || value == "" {
				return invalid("placement", "Unsupported or empty placement label: "+key)
			}
		}
	}
	return nil
}
func (c LibvirtCloud) Validate() error {
	if err := c.Cloud.Validate(); err != nil {
		return err
	}
	if len(c.Zones) == 0 || len(c.Networks) == 0 || len(c.StorageClasses) == 0 || len(c.Hosts) == 0 {
		return fmt.Errorf("libvirt cloud %s requires zones, networks, storage classes and hosts", c.ID)
	}
	for _, class := range c.StorageClasses {
		if !class.CloneMode.Valid() {
			return fmt.Errorf("cloud %s: invalid clone mode for storage class %s", c.ID, class.ID)
		}
	}
	for _, t := range c.InstanceTypes {
		if t.MemoryRequestBytes != t.MemoryBytes {
			return fmt.Errorf("instance type %s: memory overselling is not supported yet; memory requests must equal limits", t.ID)
		}
	}
	seen := map[string]bool{}
	for _, h := range c.Hosts {
		if seen[h.Node] || h.Node == "" || !hasEntry(c.Zones, h.Zone) || h.CPUReserve < 0 || h.CPUOvercommit < 0 {
			return fmt.Errorf("cloud %s: invalid host %q", c.ID, h.Node)
		}
		seen[h.Node] = true
		for id, b := range h.Storage {
			if !hasStorageClass(c.StorageClasses, id) || b.Pool == "" || (b.Format != VolumeFormatRaw && b.Format != VolumeFormatQcow2) {
				return fmt.Errorf("host %s: invalid storage binding %s", h.Node, id)
			}
		}
		for id, b := range h.Networks {
			if !hasEntry(c.Networks, id) || b.Validate() != nil {
				return fmt.Errorf("host %s: invalid network binding %s", h.Node, id)
			}
		}
	}
	return nil
}

type LocalDiskRef struct {
	Host string `json:"host"`
	Path string `json:"volume_id"`
}

// MachineCreateSpec is the accepted libvirt request, including resolved local
// disk addresses. LegacyNetwork is only read when recovering a version 5 task.
type MachineCreateSpec struct {
	MachineCreateOptions
	LegacyNetwork string         `json:"network,omitempty"`
	ExistingDisks []LocalDiskRef `json:"existing_disks,omitempty"`
}

func (s *LibvirtCloudService) MachineCommand(kind string, r MachineRequest) (tasks.Command, error) {
	c := InfrastructureCommand{NamespaceID: r.NamespaceID, CloudID: r.CloudID, VM: r.VM}
	if r.CreateSpec != nil {
		c.CreateSpec = &MachineCreateSpec{MachineCreateOptions: *r.CreateSpec}
	}
	for _, id := range r.ExistingVolumeIDs {
		if c.CreateSpec == nil {
			return tasks.Command{}, ErrInvalid
		}
		address, err := s.VolumeAddress(r.CloudID, id)
		if err != nil {
			return tasks.Command{}, err
		}
		c.CreateSpec.ExistingDisks = append(c.CreateSpec.ExistingDisks, LocalDiskRef{Host: address.Host, Path: address.Path})
	}
	return NewCommand(kind, c), nil
}

func (s *LibvirtCloudService) Registry(commands CloudCommands) CloudRegistry {
	registry := make(CloudRegistry, 0, len(s.Definitions))
	for _, c := range s.Definitions {
		registry = append(registry, ConfiguredCloud{Cloud: c.Cloud, Kind: c.BackendKind(), Backend: s, Commands: commands})
	}
	return registry
}

func (s *LibvirtCloudService) DiscoverCloud(ctx context.Context, id string) (CloudDiscovery, error) {
	c, err := s.Get(id)
	if err != nil {
		return CloudDiscovery{}, err
	}
	if err := ctx.Err(); err != nil {
		return CloudDiscovery{}, err
	}
	offers, storage, unavailable := s.Discover(c)
	return CloudDiscovery{Offers: offers, Storage: storage, PlacementAttributes: c.PlacementAttributes(), PlacementModes: []string{"required", "preferred"}, PlacementOperators: []string{"equals"}, UnavailableHosts: unavailable}, nil
}

func (s *LibvirtCloudService) ReadMachineMembership(cloudID string, vm *VirtualMachine) error {
	if _, _, err := s.ForHost(cloudID, vm.NodeId); err != nil {
		return err
	}
	if repo, ok := s.VMs.VirtualMachineRepository.(MachineNamespaceRepository); ok {
		id, label, err := repo.GetNamespace(vm.Id, vm.NodeId)
		if err != nil {
			return err
		}
		vm.NamespaceID, vm.Label = id, label
	}
	return nil
}
