package compute

import (
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"slices"
	"strings"
	"sync"
)

type LibvirtCloudService struct {
	Scheduler   LibvirtScheduler
	Definitions []LibvirtCloud
	Nodes       *NodeService
	VMs         *VirtualMachineService
	Pools       *VolumePoolService
	Volumes     *VolumeService
	Manager     *VirtualMachineManager
	locatorOnce sync.Once
	locator     *machineLocator
}

type CloudOffer struct {
	Zone           string   `json:"zone"`
	Image          string   `json:"image"`
	InstanceType   string   `json:"instance_type"`
	Networks       []string `json:"networks" nullable:"false"`
	StorageClasses []string `json:"storage_classes" nullable:"false"`
}

type StorageAvailability struct {
	Zone           string   `json:"zone"`
	StorageClasses []string `json:"storage_classes" nullable:"false"`
}

// Storage availability is independent of boot image compatibility: standalone
// volumes remain usable even when no image can boot in a particular zone.
func (s *LibvirtCloudService) StorageAvailability(c LibvirtCloud) ([]StorageAvailability, error) {
	byZone := map[string]map[string]bool{}
	for _, h := range c.Hosts {
		pools, err := s.Pools.List(VolumePoolListOptions{NodeIds: []string{h.Node}})
		if err != nil {
			return nil, err
		}
		if byZone[h.Zone] == nil {
			byZone[h.Zone] = map[string]bool{}
		}
		for _, pool := range pools {
			for id, b := range h.Storage {
				if b.Pool == pool.Name {
					byZone[h.Zone][id] = true
				}
			}
		}
	}
	result := []StorageAvailability{}
	for _, zone := range c.Zones {
		a := StorageAvailability{Zone: zone.ID, StorageClasses: []string{}}
		for _, class := range c.StorageClasses {
			if byZone[zone.ID][class.ID] {
				a.StorageClasses = append(a.StorageClasses, class.ID)
			}
		}
		result = append(result, a)
	}
	return result, nil
}

// Offers filters catalog choices using observed architecture and launch
// capabilities. It does not download images or reserve transient free capacity.
func (s *LibvirtCloudService) Offers(c LibvirtCloud) ([]CloudOffer, error) {
	result := []CloudOffer{}
	for _, h := range c.Hosts {
		_, err := s.Nodes.Get(h.Node, NodeGetOptions{NoPins: true})
		if err != nil {
			return nil, err
		}
		pools, err := s.Pools.List(VolumePoolListOptions{NodeIds: []string{h.Node}})
		if err != nil {
			return nil, err
		}
		availablePools := map[string]bool{}
		for _, pool := range pools {
			availablePools[pool.Name] = true
		}
		for _, id := range c.Images {
			image, err := s.Manager.images.ForCloud(c.ID).Get(id)
			if err != nil {
				return nil, err
			}
			caps, err := s.VMs.Capabilities(h.Node, image.Arch)
			if err != nil {
				continue
			}
			if image.Arch != caps.Arch || (len(image.BackendPolicy) == 0 && !image.Compatible(caps)) {
				continue
			}
			minimumDisk := image.MinimumDiskBytes
			if !image.Managed() {
				source, err := s.Volumes.Get(image.SourcePath, h.Node)
				if err != nil || source.Metadata.Hidden || source.AttachedTo != "" {
					continue
				}
				minimumDisk = max(minimumDisk, source.Size.Bytes())
			} else {
				if s.Manager.images.ManagedSources == nil {
					continue
				}
				binding, err := s.Manager.images.ManagedSources.Bind(h.Node, image)
				if err != nil {
					continue
				}
				state, _ := s.Manager.images.ManagedSources.Status(binding, image)
				if state == "failed" {
					continue
				}
				if state == "ready" {
					source, err := s.Manager.images.ManagedSources.ready(binding, image)
					if err != nil {
						continue
					}
					minimumDisk = max(minimumDisk, source.Size.Bytes())
				}
			}
			for _, t := range c.InstanceTypes {
				if t.MemoryBytes < image.MinimumMemoryBytes || t.BootDiskBytes < minimumDisk || (len(image.BackendPolicy) == 0 && caps.MaxVCPUs > 0 && uint(t.VCPUs) > caps.MaxVCPUs) {
					continue
				}
				offer := CloudOffer{Zone: h.Zone, Image: id, InstanceType: t.ID, Networks: []string{}, StorageClasses: []string{}}
				for _, n := range c.Networks {
					if b, ok := h.Networks[n.ID]; ok {
						nic := b.Interface(n.ID)
						if len(image.BackendPolicy) != 0 {
							backend, ok := s.VMs.VirtualMachineRepository.(BackendMachineRepository)
							if !ok {
								continue
							}
							binding, err := s.VMs.SnapshotCreationBinding(h.Node)
							if err != nil {
								continue
							}
							vm := &VirtualMachine{NodeId: h.Node, Arch: image.Arch, VCpus: t.VCPUs, Memory: NewSize(t.MemoryBytes, SizeUnitB), Interfaces: []*VirtualMachineAttachedInterface{nic}, Config: &VirtualMachineConfig{}}
							if err := backend.ResolveHardware(vm, image.BackendPolicy, binding); err != nil {
								continue
							}
						}
						if err := s.VMs.ValidateNetwork(h.Node, nic); err != nil {
							continue
						}
						offer.Networks = append(offer.Networks, n.ID)
					}
				}
				for _, sc := range c.StorageClasses {
					if b, ok := h.Storage[sc.ID]; ok && availablePools[b.Pool] {
						required := map[string]uint64{b.Pool: t.BootDiskBytes}
						fits := true
						for _, disk := range image.DataDisks {
							if addStorage(required, b.Pool, disk.SizeBytes) != nil {
								fits = false
							}
						}
						// Image disks are mandatory; suppress offers that cannot hold them.
						if len(image.DataDisks) > 0 && storageFits(HostInventory{Pools: pools}, required) != nil {
							fits = false
						}
						if fits {
							offer.StorageClasses = append(offer.StorageClasses, sc.ID)
						}
					}
				}
				if len(offer.Networks) > 0 && len(offer.StorageClasses) > 0 {
					result = append(result, offer)
				}
			}
		}
	}
	return result, nil
}

func (s *LibvirtCloudService) Get(id string) (LibvirtCloud, error) {
	for _, c := range s.Definitions {
		if c.ID == id {
			return c, nil
		}
	}
	return LibvirtCloud{}, ErrNotFound
}

func (s *LibvirtCloudService) ListVolumes(cloudID string, attachable bool, hostFilter ...string) (VolumeInventory, error) {
	c, err := s.Get(cloudID)
	if err != nil {
		return VolumeInventory{}, err
	}
	nodes := []string{}
	filter := ""
	if len(hostFilter) > 0 {
		filter = hostFilter[0]
		if filter != "" {
			if _, _, err := s.ForHost(c.ID, filter); err != nil {
				return VolumeInventory{}, err
			}
		}
	}
	for _, h := range c.Hosts {
		if filter == "" || filter == h.Node {
			nodes = append(nodes, h.Node)
		}
	}
	if len(nodes) == 0 {
		return VolumeInventory{Volumes: []*Volume{}, UnavailableHosts: []string{}}, nil
	}
	result, err := s.Volumes.ListInventory(VolumeListOptions{NodeIds: nodes})
	if err != nil {
		return VolumeInventory{}, err
	}
	sources := map[string]bool{}
	if attachable && s.Manager != nil && s.Manager.images != nil {
		sources, err = s.Manager.images.ForCloud(c.ID).SourcePaths()
		if err != nil {
			return VolumeInventory{}, err
		}
	}
	visible := []*Volume{}
	for _, v := range result.Volumes {
		if !v.Metadata.Hidden && (!attachable || (v.AttachedTo == "" && !sources[v.Path])) {
			visible = append(visible, v)
		}
	}
	result.Volumes = visible
	if result.UnavailableHosts == nil {
		result.UnavailableHosts = []string{}
	}
	return result, nil
}
func (s *LibvirtCloudService) ForNode(node string) (LibvirtCloud, CloudHost, error) {
	for _, c := range s.Definitions {
		if h, ok := c.Host(node); ok {
			return c, h, nil
		}
	}
	return LibvirtCloud{}, CloudHost{}, fmt.Errorf("%w: host is not assigned to a cloud", ErrInvalid)
}

// ForHost resolves an observed host only within the requested cloud.
func (s *LibvirtCloudService) ForHost(cloudID, node string) (LibvirtCloud, CloudHost, error) {
	c, err := s.Get(cloudID)
	if err != nil {
		return LibvirtCloud{}, CloudHost{}, err
	}
	h, ok := c.Host(node)
	if !ok {
		return LibvirtCloud{}, CloudHost{}, ErrNotFound
	}
	return c, h, nil
}
func (s *LibvirtCloudService) Inventory(c LibvirtCloud) ([]HostInventory, error) {
	reads, failures := visitCloudHosts(c, func(host CloudHost) (HostInventory, error) {
		node, err := s.Nodes.Get(host.Node, NodeGetOptions{NoPins: true})
		if err != nil {
			return HostInventory{}, err
		}
		machines, err := s.VMs.List(VirtualMachineListOptions{NodeIds: []string{host.Node}, Strict: true})
		if err != nil {
			return HostInventory{}, err
		}
		pools, err := s.Pools.List(VolumePoolListOptions{NodeIds: []string{host.Node}})
		if err != nil {
			return HostInventory{}, err
		}
		return HostInventory{Host: host, Node: node, Machines: machines, Pools: pools}, nil
	})
	result := []HostInventory{}
	for n, inventory := range reads {
		if failures[n] == nil {
			result = append(result, inventory)
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("%w: no host inventory is available", ErrUnavailable)
	}
	return result, nil
}
func (s *LibvirtCloudService) ValidateCreate(c LibvirtCloud, spec MachineCreateSpec) error {
	if err := ValidateCloudInitUserData(spec.UserData); err != nil {
		return err
	}
	if spec.UserDataTemplate != nil && spec.UserData != "" {
		return invalid("user_data_template", "Select a template or provide custom user-data, not both.")
	}
	if spec.Hostname != "" {
		if _, err := GuestHostname(spec.Hostname, "", ""); err != nil {
			return err
		}
	}
	if !resourceName.MatchString(spec.Name) {
		return invalid("name", "Invalid machine name.")
	}
	if !hasEntry(c.Zones, spec.Zone) || !hasStorageClass(c.StorageClasses, spec.StorageClass) {
		return invalid("zone", "Select a configured zone and storage class.")
	}
	if len(spec.Interfaces) == 0 {
		return invalid("interfaces", "Select at least one network interface.")
	}
	for i, nic := range spec.Interfaces {
		if !hasEntry(c.Networks, nic.Network) {
			return invalid(fmt.Sprintf("interfaces[%d].network", i), "Select a configured network.")
		}
	}
	if !slices.Contains(c.Images, spec.Image) {
		return invalid("image", "Image is not in this cloud catalog.")
	}
	t, err := c.InstanceType(spec.InstanceType)
	if err != nil {
		return err
	}
	image, err := s.Manager.images.ForCloud(c.ID).Get(spec.Image)
	if err != nil {
		return err
	}
	if image.Defaults.Initialization == "none" && (spec.UserData != "" || spec.UserDataTemplate != nil) {
		return invalid("user_data", "This image disables cloud-init initialization.")
	}
	if t.MemoryBytes < image.MinimumMemoryBytes || t.BootDiskBytes < image.MinimumDiskBytes {
		return invalid("instance_type", "Instance resources do not meet the image minimum.")
	}
	if err = c.ValidatePlacement(spec.Placement); err != nil {
		return err
	}
	seen := map[string]bool{"root": true}
	for _, d := range image.DataDisks {
		seen[d.Name] = true
	}
	for _, d := range spec.Disks {
		if d.Name == "configdrive" {
			return invalid("new_disks", "The configdrive name is reserved for the generated configuration artifact.")
		}
		if !resourceName.MatchString(d.Name) || seen[d.Name] || !hasStorageClass(c.StorageClasses, d.StorageClass) || d.SizeBytes == 0 {
			return invalid("new_disks", "Invalid additional disk, duplicate name or name reserved by the image.")
		}
		seen[d.Name] = true
	}
	owner := ""
	paths := map[string]bool{}
	for _, d := range spec.ExistingDisks {
		h, ok := c.Host(d.Host)
		if !ok || h.Zone != spec.Zone || d.Path == "" || paths[d.Path] || (owner != "" && owner != d.Host) {
			return invalid("existing_disks", "Local disks must belong to one host in the selected zone.")
		}
		owner = d.Host
		paths[d.Path] = true
	}
	return nil
}
func storageFits(i HostInventory, required map[string]uint64) error {
	for pool, bytes := range required {
		found := false
		for _, p := range i.Pools {
			if p.Name == pool {
				found = true
				if bytes > p.Free.Bytes() {
					return fmt.Errorf("pool %s needs %d bytes; available %d", pool, bytes, p.Free.Bytes())
				}
			}
		}
		if !found {
			return fmt.Errorf("pool %s is unavailable", pool)
		}
	}
	return nil
}
func addStorage(required map[string]uint64, pool string, bytes uint64) error {
	if ^uint64(0)-required[pool] < bytes {
		return fmt.Errorf("storage size overflow")
	}
	required[pool] += bytes
	return nil
}

func (s *LibvirtCloudService) ResolveCreate(c LibvirtCloud, spec MachineCreateSpec, images *ImageService, inventory []HostInventory, bindings ...map[string]json.RawMessage) (InfrastructureCommand, error) {
	return s.resolveCreate(s.Manager, c, spec, images, inventory, bindings...)
}

func (s *LibvirtCloudService) resolveCreate(manager *VirtualMachineManager, c LibvirtCloud, spec MachineCreateSpec, images *ImageService, inventory []HostInventory, bindings ...map[string]json.RawMessage) (InfrastructureCommand, error) {
	t, err := c.InstanceType(spec.InstanceType)
	if err != nil {
		return InfrastructureCommand{}, err
	}
	image, err := images.ForCloud(c.ID).Get(spec.Image)
	if err != nil {
		return InfrastructureCommand{}, err
	}
	candidates := []PlacementCandidate{}
	commands := map[string]InfrastructureCommand{}
	reasons := []string{}
	for _, i := range inventory {
		h := i.Host
		if h.Zone != spec.Zone {
			continue
		}
		command, err := func() (InfrastructureCommand, error) {
			for key, value := range spec.Placement.Required {
				if h.Labels[key] != value {
					return InfrastructureCommand{}, fmt.Errorf("required placement label %s does not match", key)
				}
			}
			for _, d := range spec.ExistingDisks {
				if d.Host != h.Node {
					return InfrastructureCommand{}, fmt.Errorf("local disks belong to another host")
				}
			}
			for _, existing := range i.Machines {
				if existing.Name == spec.Name {
					return InfrastructureCommand{}, fmt.Errorf("machine name already exists on host")
				}
			}
			fit, err := s.Scheduler.Fit(i, t, "")
			if err != nil {
				return InfrastructureCommand{}, err
			}
			// Backend policy validates architecture jointly with acceleration. A
			// host CPU architecture alone cannot rule out explicit emulation.
			if len(image.BackendPolicy) == 0 && i.Node.CpuArch != image.Arch {
				return InfrastructureCommand{}, fmt.Errorf("image architecture is incompatible")
			}

			storage, ok := h.Storage[spec.StorageClass]
			if !ok {
				return InfrastructureCommand{}, fmt.Errorf("storage class is not bound on host")
			}
			interfaces, err := h.bindInterfaces(spec.Interfaces)
			if err != nil {
				return InfrastructureCommand{}, err
			}

			vm := &VirtualMachine{Id: uuid.NewString(), Name: spec.Name, NodeId: h.Node, Arch: image.Arch, VCpus: t.VCPUs, Memory: NewSize(t.MemoryBytes, SizeUnitB), Config: &VirtualMachineConfig{Hostname: spec.Name, Userdata: []byte(spec.UserData)}, Interfaces: interfaces, Metadata: &MachineMetadata{Cloud: c.ID, Zone: h.Zone, InstanceType: t.ID, Image: image.ID, CPURequest: t.VCPUs, MemoryRequestBytes: t.MemoryBytes, MinimumMemoryBytes: image.MinimumMemoryBytes}}
			if spec.Hostname != "" {
				vm.Config.Hostname = spec.Hostname
			}
			class, err := c.StorageClass(spec.StorageClass)
			if err != nil {
				return InfrastructureCommand{}, err
			}
			clones := []VirtualMachineManagerClonedVolumeParams{{CloneMode: class.CloneMode, Cloud: c.ID, StorageClass: spec.StorageClass, ImageID: image.ID, NewName: vm.Name + "_root", NewPool: storage.Pool, NewSize: NewSize(t.BootDiskBytes, SizeUnitB), NewFormat: storage.Format, Alias: "root", DeviceType: DeviceTypeDisk}}
			newDisks := []VirtualMachineManagerCreatedVolumeParams{}
			required := map[string]uint64{storage.Pool: t.BootDiskBytes}
			for _, d := range image.DataDisks {
				if err = addStorage(required, storage.Pool, d.SizeBytes); err != nil {
					return InfrastructureCommand{}, err
				}
				newDisks = append(newDisks, VirtualMachineManagerCreatedVolumeParams{Cloud: c.ID, StorageClass: spec.StorageClass, Name: vm.Name + "_" + d.Name, Pool: storage.Pool, Format: storage.Format, Size: NewSize(d.SizeBytes, SizeUnitB), DeviceType: DeviceTypeDisk, DeviceBus: ordinaryBus(image), Alias: d.Name, ImageDisk: true})
			}
			for _, d := range spec.Disks {
				for _, requiredDisk := range image.DataDisks {
					if d.Name == requiredDisk.Name {
						return InfrastructureCommand{}, invalid("new_disks", "Additional disk name is reserved by the image.")
					}
				}
				b, ok := h.Storage[d.StorageClass]
				if !ok {
					return InfrastructureCommand{}, fmt.Errorf("additional disk storage class %s is unavailable", d.StorageClass)
				}
				if err = addStorage(required, b.Pool, d.SizeBytes); err != nil {
					return InfrastructureCommand{}, err
				}
				newDisks = append(newDisks, VirtualMachineManagerCreatedVolumeParams{Cloud: c.ID, StorageClass: d.StorageClass, Name: vm.Name + "_" + d.Name, Pool: b.Pool, Format: b.Format, Size: NewSize(d.SizeBytes, SizeUnitB), DeviceType: DeviceTypeDisk, DeviceBus: ordinaryBus(image), Alias: d.Name})
			}
			for _, d := range spec.ExistingDisks {
				if err = s.Volumes.ValidateAttachable(d.Path, h.Node, images.ForCloud(c.ID)); err != nil {
					return InfrastructureCommand{}, err
				}
				vm.Volumes = append(vm.Volumes, &VirtualMachineAttachedVolume{Path: d.Path, DeviceType: DeviceTypeDisk, DeviceBus: ordinaryBus(image)})
			}
			if image.Managed() {
				b, err := images.imageBinding(h.Node, image)
				if err != nil {
					return InfrastructureCommand{}, err
				}
				state, cause := images.ManagedSources.Status(b, image)
				if state == "failed" {
					return InfrastructureCommand{}, fmt.Errorf("image preparation: %s", cause)
				}
				if state != "ready" {
					needed := image.Download.SizeBytes
					if image.Download.ArchiveFormat != "" {
						needed = image.Download.ExtractedSizeBytes
					}
					if needed == 0 {
						needed = images.ManagedSources.limits.MaxBytes
					}
					if err = addStorage(required, b.Pool, needed); err != nil {
						return InfrastructureCommand{}, err
					}
				}
			}
			if len(image.BackendPolicy) == 0 && image.Defaults.Initialization != "none" {
				if err = addStorage(required, manager.settings[h.Node].CdPool, 8<<20); err != nil {
					return InfrastructureCommand{}, err
				}
			}
			if err = storageFits(i, required); err != nil {
				return InfrastructureCommand{}, err
			}
			candidateManager := manager.withImages(images)
			if len(bindings) != 0 {
				candidateManager.creationBindings = bindings[0]
				if len(bindings) > 1 {
					candidateManager.appliedPolicies = bindings[1]
					if len(image.BackendPolicy) != 0 {
						if _, ok := candidateManager.appliedPolicies[h.Node]; !ok {
							return InfrastructureCommand{}, fmt.Errorf("host has no accepted backend plan")
						}
					}
				}
			}
			prepared, clones, err := candidateManager.PrepareCreation(vm, clones, newDisks, ImageDefaults{})
			if err != nil {
				return InfrastructureCommand{}, err
			}
			if len(image.BackendPolicy) != 0 && prepared.Config != nil {
				if err := addStorage(required, candidateManager.settings[h.Node].CdPool, 8<<20); err != nil {
					return InfrastructureCommand{}, err
				}
				if err := storageFits(i, required); err != nil {
					return InfrastructureCommand{}, err
				}
			}
			for key, value := range spec.Placement.Preferred {
				if h.Labels[key] == value {
					fit.Preferred++
				}
			}
			candidates = append(candidates, fit)
			return InfrastructureCommand{Node: h.Node, VM: vm.Id, Machine: prepared, Clones: clones, NewVolumes: newDisks, Start: spec.Start, KeyIDs: spec.KeyIDs}, nil
		}()
		if err != nil {
			reasons = append(reasons, h.Node+": "+err.Error())
			continue
		}
		commands[h.Node] = command
	}
	host, err := s.Scheduler.Choose(candidates)
	if err != nil {
		return InfrastructureCommand{}, invalid("placement", "No suitable host: "+strings.Join(reasons, "; "))
	}
	return commands[host.Node], nil
}

func ordinaryBus(image Image) DeviceBus {
	if len(image.BackendPolicy) != 0 {
		return DeviceBusUnknown
	}
	return DeviceBusVirtio
}
