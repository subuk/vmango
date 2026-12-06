package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"subuk/vmango/tasks"
)

type CloudVolumeSpec struct {
	Name         string `json:"name"`
	Zone         string `json:"zone"`
	StorageClass string `json:"storage_class"`
	SizeBytes    uint64 `json:"size_bytes"`
}

func (h *CommandHandler) prepareCloud(command tasks.Command, c InfrastructureCommand) (tasks.Command, InfrastructureCommand, error) {
	var cloud LibvirtCloud
	var err error
	if c.CloudID != "" {
		cloud, err = h.Clouds.Get(c.CloudID)
	} else {
		cloud, _, err = h.Clouds.ForNode(c.Node)
	}
	if err != nil {
		return command, c, err
	}
	if c.Catalog == nil {
		c.Catalog = &cloud
	}
	cloud = *c.Catalog
	// Disk requests carry their submitted host in Node for fingerprinting. Always
	// resolve the VM independently before comparing locality; Node cannot bypass
	// cloud-wide discovery for either disk action.
	diskAddress := command.Kind == "machine.attach-disk" || command.Kind == "machine.detach-disk"
	if diskAddress && c.Node != "" {
		if _, ok := cloud.Host(c.Node); !ok {
			return command, c, ErrUnknownNode
		}
	}
	if c.VM != "" && (c.Node == "" || diskAddress) {
		vm, err := h.Clouds.GetMachine(context.Background(), cloud.ID, c.VM)
		if err != nil {
			return command, c, err
		}
		if diskAddress && c.Node != "" && c.Node != vm.NodeId {
			return command, c, invalid("volume_id", "The disk and machine must belong to the same host.")
		}
		c.Node = vm.NodeId
		command.Resources = append(command.Resources, VMRef(c.Node, c.VM))
	}
	if c.Node != "" {
		if _, ok := cloud.Host(c.Node); !ok {
			return command, c, ErrUnknownNode
		}
	}
	c.CloudID = cloud.ID
	if usesCloudCapacity(command.Kind) {
		command.ExecutionGroups = append(command.ExecutionGroups, "cloud:"+cloud.ID)
		command.Resources = append(command.Resources, tasks.ResourceRef{Kind: "cloud", Scope: cloud.ID, ID: "capacity", ReadOnly: true})
	}
	if c.AcceptedScopes == nil {
		c.AcceptedScopes = map[string]string{}
		for _, host := range cloud.Hosts {
			c.AcceptedScopes[host.Node] = h.Scopes[host.Node]
		}
	}
	if c.CreateSpec != nil {
		if command.Kind != "machine.create" {
			return command, c, ErrInvalid
		}
		if err = h.Clouds.ValidateCreate(cloud, *c.CreateSpec); err != nil {
			return command, c, err
		}
		image, err := h.Manager.images.ForCloud(cloud.ID).Get(c.CreateSpec.Image)
		if err != nil {
			return command, c, err
		}
		if c.CreateSpec.UserDataTemplate != nil {
			if h.CloudInitTemplates == nil {
				return command, c, ErrUnavailable
			}
			userData, err := h.CloudInitTemplates.Resolve(*c.CreateSpec.UserDataTemplate)
			if err != nil {
				return command, c, err
			}
			// Store accepted content rather than a mutable catalog reference. The
			// task service has already fingerprinted the original submission.
			c.CreateSpec.UserData = userData
			c.CreateSpec.UserDataTemplate = nil
		}
		c.Images = []Image{image}
		c.AcceptedImageSources = map[string]string{}
		c.AcceptedImageBindings = map[string]ImageBinding{}
		for _, host := range cloud.Hosts {
			if host.Zone != c.CreateSpec.Zone {
				continue
			}
			if _, ok := host.Storage[c.CreateSpec.StorageClass]; !ok {
				continue
			}
			if image.Managed() {
				if h.Manager.images.ManagedSources == nil {
					return command, c, ErrUnavailable
				}
				binding, bindErr := h.Manager.images.ManagedSources.Bind(host.Node, image)
				if bindErr == nil {
					c.AcceptedImageBindings[host.Node] = binding
				}
			} else {
				source, sourceErr := h.Volumes.Get(image.SourcePath, host.Node)
				if sourceErr == nil && !source.Metadata.Hidden && source.AttachedTo == "" {
					c.AcceptedImageSources[host.Node] = source.Identity
				}
			}
		}
		if image.Managed() && len(c.AcceptedImageBindings) == 0 || !image.Managed() && len(c.AcceptedImageSources) == 0 {
			return command, c, invalid("image", "No eligible host has an available image source.")
		}
		for _, id := range c.CreateSpec.KeyIDs {
			key, err := h.Keys.Get(id)
			if err != nil {
				return command, c, err
			}
			c.AcceptedKeys = append(c.AcceptedKeys, key)
		}
		c.CreateSpec.KeyIDs = nil
		c.CreationBindings = map[string]json.RawMessage{}
		c.CandidatePolicies = map[string]json.RawMessage{}
		c.CandidateSettings = map[string]VirtualMachineManagerNodeSettings{}
		backend, hasPolicyBackend := h.VMs.VirtualMachineRepository.(BackendMachineRepository)
		selectedType, err := cloud.InstanceType(c.CreateSpec.InstanceType)
		if err != nil {
			return command, c, err
		}
		var policyErrors []string
		matchedBindings := false
		for _, host := range cloud.Hosts {
			if host.Zone != c.CreateSpec.Zone {
				continue
			}
			if _, ok := host.Storage[c.CreateSpec.StorageClass]; !ok {
				continue
			}
			interfaces, err := host.bindInterfaces(c.CreateSpec.Interfaces)
			if err != nil {
				continue
			}
			matchedBindings = true
			binding, err := h.VMs.SnapshotCreationBinding(host.Node)
			if err != nil {
				policyErrors = append(policyErrors, host.Node+": "+safePolicyFailure(err))
				continue
			}
			c.CreationBindings[host.Node] = binding
			c.CandidateSettings[host.Node] = h.Manager.settings[host.Node]
			if len(image.BackendPolicy) != 0 {
				if !hasPolicyBackend {
					return command, c, ErrUnavailable
				}
				vm := &VirtualMachine{NodeId: host.Node, Name: c.CreateSpec.Name, Arch: image.Arch, VCpus: selectedType.VCPUs, Memory: NewSize(selectedType.MemoryBytes, SizeUnitB), Config: &VirtualMachineConfig{Hostname: c.CreateSpec.Name, Userdata: []byte(c.CreateSpec.UserData), Keys: c.AcceptedKeys}, Metadata: &MachineMetadata{Cloud: cloud.ID, Image: image.ID}, Interfaces: interfaces}
				if err := backend.ResolveHardware(vm, image.BackendPolicy, binding); err != nil {
					policyErrors = append(policyErrors, host.Node+": "+safePolicyFailure(err))
					continue
				}
				c.CandidatePolicies[host.Node] = append(json.RawMessage(nil), vm.AppliedPolicy...)
			}
		}
		if !matchedBindings {
			return command, c, invalid("interfaces", "No host in the selected zone binds every requested network and the storage class.")
		}
		if len(image.BackendPolicy) != 0 && len(c.CandidatePolicies) == 0 {
			return command, c, invalid("hardware_profile", "No host supports the selected image policy: "+strings.Join(policyErrors, "; "))
		}
		command.Resources = append(command.Resources, tasks.ResourceRef{Kind: "machine-request", Scope: cloud.ID, ID: c.CreateSpec.Name})
		for _, disk := range c.CreateSpec.ExistingDisks {
			if err := h.Volumes.ValidateAttachable(disk.Path, disk.Host, h.Manager.images.ForCloud(cloud.ID)); err != nil {
				return command, c, err
			}
			command.Resources = append(command.Resources, VolumeRef(disk.Host, disk.Path))
		}
	} else if c.VolumeSpec != nil {
		v := c.VolumeSpec
		if command.Kind != "volume.create" || !resourceName.MatchString(v.Name) || v.SizeBytes == 0 || !hasEntry(cloud.Zones, v.Zone) || !hasStorageClass(cloud.StorageClasses, v.StorageClass) {
			return command, c, ErrInvalid
		}
	} else if c.NewDisk != nil {
		if command.Kind != "machine.create-disk" || c.NewDisk.Name == "configdrive" || !resourceName.MatchString(c.NewDisk.Name) || c.NewDisk.SizeBytes == 0 {
			return command, c, ErrInvalid
		}
		if err = h.VMs.RequireManaged(c.VM, c.Node); err != nil {
			return command, c, err
		}
		vm, err := h.VMs.Get(c.VM, c.Node)
		if err != nil {
			return command, c, err
		}
		if vm.State != StateStopped {
			return command, c, ErrConflict
		}
		if _, ok := mustHost(cloud, c.Node).Storage[c.NewDisk.StorageClass]; !ok {
			return command, c, invalid("storage_class", "Storage class is unavailable on this host.")
		}
		for _, disk := range vm.Volumes {
			command.Resources = append(command.Resources, VolumeRef(c.Node, disk.Path))
		}
	} else if command.Kind == "machine.adopt" || command.Kind == "machine.change-type" {
		vm, err := h.VMs.Get(c.VM, c.Node)
		if err != nil {
			return command, c, err
		}
		host, ok := cloud.Host(c.Node)
		if !ok {
			return command, c, ErrInvalid
		}
		if command.Kind == "machine.adopt" {
			plan, err := h.machineVolumePlan(vm, c)
			if err != nil {
				return command, c, err
			}
			if c.AcceptedVolumes != nil && !maps.Equal(c.AcceptedVolumes, plan.identities) {
				return command, c, fmt.Errorf("%w: machine disks changed during adoption preparation", ErrConflict)
			}
			c.Version, c.AcceptedVolumes = machineAdoptionVolumesVersion, plan.identities
			if _, ok := h.VMs.VirtualMachineRepository.(MachineAttachmentRepository); !ok && len(vm.Volumes) != 0 {
				return command, c, ErrUnavailable
			}
			if backend, ok := h.VMs.VirtualMachineRepository.(BackendMachineRepository); ok {
				hasExternal := slices.ContainsFunc(vm.Volumes, func(d *VirtualMachineAttachedVolume) bool { return !d.Managed })
				if vm.Metadata != nil && backend.ValidateAppliedPolicy(vm) == nil && !hasExternal && len(plan.claims) == 0 {
					return command, c, fmt.Errorf("%w: machine already has an applied policy", ErrConflict)
				}
				if c.AdoptionPolicyRef == "" {
					return command, c, invalid("hardware_profile", "Select an explicit compatible hardware profile for adoption.")
				}
				if attachments, ok := h.VMs.VirtualMachineRepository.(MachineAttachmentRepository); ok {
					records, e := AdoptionAttachments(vm, host, c.AdoptionConfigDrive, c.AdoptionNetworks)
					if e != nil {
						return command, c, e
					}
					if e = attachments.PrepareAdoptionAttachments(vm, records); e != nil {
						return command, c, e
					}
					if vm.Metadata == nil || vm.Metadata.Cloud == "" {
						vm.Metadata = &MachineMetadata{Cloud: cloud.ID, Zone: host.Zone, CPURequest: vm.VCpus, MemoryRequestBytes: vm.Memory.Bytes()}
					}
					copy := *vm.Metadata
					copy.Attachments = records
					vm.Metadata = &copy
				}
				c.AdoptionPolicy, err = backend.PrepareAdoption(vm, cloud.ID, c.AdoptionPolicyRef)
				if err != nil {
					return command, c, err
				}
			} else {
				if vm.Metadata != nil {
					return command, c, fmt.Errorf("%w: machine is already managed", ErrConflict)
				}
				if _, ok := h.VMs.VirtualMachineRepository.(MachineAdoptionRepository); !ok {
					return command, c, ErrUnavailable
				}
			}
			if vm.Metadata != nil {
				copyMetadata := *vm.Metadata
				c.Adoption = &copyMetadata
			} else {
				c.Adoption = &MachineMetadata{Cloud: cloud.ID, Zone: host.Zone, CPURequest: vm.VCpus, MemoryRequestBytes: vm.Memory.Bytes()}
			}
		} else {
			if err := h.VMs.RequireManaged(c.VM, c.Node); err != nil {
				return command, c, err
			}
			if vm.Metadata == nil || vm.State != StateStopped {
				return command, c, fmt.Errorf("%w: type changes require a stopped managed machine", ErrConflict)
			}
			t, err := cloud.InstanceType(c.InstanceType)
			if err != nil {
				return command, c, err
			}
			c.SelectedType = &t
		}
		for _, d := range vm.Volumes {
			command.Resources = append(command.Resources, VolumeRef(c.Node, d.Path))
		}
	} else {
		if command.Kind == "machine.create" && (c.Machine == nil || c.Machine.Metadata == nil) {
			return command, c, invalid("image", "Create machines through the cloud catalog.")
		}
		if err = h.checkCloudMutation(command.Kind, &c); err != nil {
			return command, c, err
		}
		if command.Kind == "volume.create" {
			b, ok := mustHost(cloud, c.Node).Storage[c.StorageClass]
			if !ok {
				return command, c, invalid("storage_class", "Storage class is unavailable on this host.")
			}
			if c.CreateVolume == nil {
				return command, c, ErrInvalid
			}
			c.CreateVolume.Pool = b.Pool
			c.CreateVolume.Format = b.Format
			c.CreateVolume.Cloud = cloud.ID
			c.CreateVolume.StorageClass = c.StorageClass
		}
		if command.Kind == "volume.clone" {
			b, ok := mustHost(cloud, c.Node).Storage[c.StorageClass]
			if !ok {
				return command, c, invalid("storage_class", "Storage class is unavailable on this host.")
			}
			if c.CloneVolume == nil {
				return command, c, ErrInvalid
			}
			c.CloneVolume.NewPool = b.Pool
			c.CloneVolume.Format = b.Format
			c.CloneVolume.Cloud = cloud.ID
			c.CloneVolume.StorageClass = c.StorageClass
			class, err := cloud.StorageClass(c.StorageClass)
			if err != nil {
				return command, c, err
			}
			c.CloneVolume.CloneMode = class.CloneMode
		}
		if command.Kind == "machine.attach-interface" {
			if c.Interface == nil {
				return command, c, ErrInvalid
			}
			b, ok := mustHost(cloud, c.Node).Networks[c.Interface.NetworkName]
			if !ok {
				return command, c, invalid("network", "Logical network is unavailable on this host.")
			}
			vm, err := h.VMs.Get(c.VM, c.Node)
			if err != nil {
				return command, c, err
			}
			nic := b.Interface(c.Interface.NetworkName)
			nic.Mac = c.Interface.Mac
			if c.Interface.Model != "" || c.Interface.AccessVlan != 0 {
				return command, c, invalid("network", "NIC model and VLAN inputs are unsupported; select a hardware profile and configure the host network infrastructure.")
			}
			if len(vm.AppliedPolicy) != 0 {
				if err := h.VMs.ResolveInterfaceAttachment(vm, nic); err != nil {
					return command, c, err
				}
			}
			c.Interface = nic
		}
	}
	command.Payload, err = json.Marshal(c)
	return command, c, err
}
func mustHost(c LibvirtCloud, node string) CloudHost { h, _ := c.Host(node); return h }
func (h *CommandHandler) checkCloudMutation(kind string, c *InfrastructureCommand) error {
	if c.CloudID == "" {
		return invalid("cloud", "This queued command predates the cloud catalog. Inspect its task and submit a new cloud command.")
	}
	if kind == "machine.create" && (c.Machine == nil || c.Machine.Metadata == nil) {
		return invalid("image", "Create machines through the cloud catalog.")
	}

	for node, scope := range c.AcceptedScopes {
		if h.Scopes[node] != scope {
			return fmt.Errorf("accepted cloud host connection changed; inspect the task and submit again")
		}
	}
	if c.Node == "" {
		return nil
	}
	if kind != "machine.create" && len(kind) > 8 && kind[:8] == "machine." {
		if err := h.VMs.RequireManaged(c.VM, c.Node); err != nil {
			return err
		}
	}
	if kind == "volume.create" || kind == "volume.clone" {
		var pool string
		var bytes uint64
		if c.CreateVolume != nil {
			pool = c.CreateVolume.Pool
			bytes = c.CreateVolume.Size.Bytes()
		}
		if c.CloneVolume != nil {
			pool = c.CloneVolume.NewPool
			bytes = c.CloneVolume.NewSize.Bytes()
			if bytes == 0 {
				v, err := h.Volumes.Get(c.CloneVolume.OriginalPath, c.Node)
				if err != nil {
					return err
				}
				bytes = v.Size.Bytes()
			}
		}
		if pool != "" {
			pools, err := h.Clouds.Pools.List(VolumePoolListOptions{NodeIds: []string{c.Node}})
			if err != nil {
				return err
			}
			if err = storageFits(HostInventory{Pools: pools}, map[string]uint64{pool: bytes}); err != nil {
				return err
			}
		}
	}
	if kind == "volume.resize" || kind == "volume.delete" {
		v, err := h.Volumes.Get(c.Path, c.Node)
		if err != nil {
			return err
		}
		if v.Metadata.Hidden {
			return ErrVolumeNotFound
		}
		if err := h.Volumes.requireOwned(v); err != nil {
			return err
		}
		if kind == "volume.resize" {
			pools, err := h.Clouds.Pools.List(VolumePoolListOptions{NodeIds: []string{c.Node}})
			if err != nil {
				return err
			}
			if c.Size.Bytes() > v.Size.Bytes() {
				return storageFits(HostInventory{Pools: pools}, map[string]uint64{v.Pool: c.Size.Bytes() - v.Size.Bytes()})
			}
		}
	}
	return nil
}

func (h *CommandHandler) executeCloud(ctx context.Context, command tasks.Command, c InfrastructureCommand, p *tasks.Execution) error {
	for node, scope := range c.AcceptedScopes {
		if h.Scopes[node] != scope {
			return fmt.Errorf("accepted host connection changed")
		}
	}
	if c.Catalog == nil {
		return ErrInvalid
	}
	cloud := *c.Catalog
	inventoryCloud := cloud
	if c.Node != "" {
		inventoryCloud.Hosts = []CloudHost{mustHost(cloud, c.Node)}
	}
	var inventory []HostInventory
	if c.CreateSpec != nil {
		if c.Version == InfrastructureCommandVersion && c.CreateSpec.LegacyNetwork != "" {
			c.CreateSpec.Interfaces = []InterfaceSpec{{Network: c.CreateSpec.LegacyNetwork}}
		}
		images := h.Manager.images.ForCloud(cloud.ID).Snapshot(c.Images, nil, true)
		images.AcceptedSources = c.AcceptedImageSources
		images.AcceptedBindings = c.AcceptedImageBindings
		var resolved InfrastructureCommand
		var prepared tasks.Command
		local := *h
		if err := p.Stage("prepare-machine", nil, false, func() error {
			var err error
			inventory, err = h.Clouds.Inventory(inventoryCloud)
			if err != nil {
				return err
			}
			local.Manager = h.Manager.withImages(images)
			local.Manager.settings = c.CandidateSettings
			resolved, err = h.Clouds.resolveCreate(local.Manager, cloud, *c.CreateSpec, images, inventory, c.CreationBindings, c.CandidatePolicies)
			if err != nil {
				return err
			}
			resolved.CloudID = cloud.ID
			resolved.NamespaceID, resolved.Label = c.NamespaceID, c.Label
			resolved.Machine.NamespaceID, resolved.Machine.Label = c.NamespaceID, c.Label
			if c.CreateSpec.Hostname != "" && resolved.Machine.Config != nil {
				resolved.Machine.Config.Hostname = c.CreateSpec.Hostname
			}
			for i := range resolved.Clones {
				if c.Label != "" {
					resolved.Clones[i].Label = c.Label + "_" + resolved.Clones[i].Alias
				}
			}
			for i := range resolved.NewVolumes {
				if c.Label != "" {
					resolved.NewVolumes[i].Label = c.Label + "_" + resolved.NewVolumes[i].Alias
				}
			}
			resolved.Catalog = &cloud
			resolved.AcceptedScopes = c.AcceptedScopes
			if resolved.Machine.Config != nil {
				resolved.Machine.Config.Keys = c.AcceptedKeys
			}
			prepared, err = local.Prepare(NewCommand("machine.create", resolved))
			if err != nil {
				return err
			}
			return p.AcceptPlan(prepared)
		}); err != nil {
			return err
		}
		return local.Execute(ctx, prepared, p)
	}
	if err := p.Stage("prepare-resources", nil, false, func() error { var err error; inventory, err = h.Clouds.Inventory(inventoryCloud); return err }); err != nil {
		return err
	}
	if c.VolumeSpec != nil {
		v := c.VolumeSpec
		var selected *CloudHost
		for _, i := range inventory {
			if i.Host.Zone != v.Zone {
				continue
			}
			b, ok := i.Host.Storage[v.StorageClass]
			if !ok {
				continue
			}
			if storageFits(i, map[string]uint64{b.Pool: v.SizeBytes}) != nil {
				continue
			}
			if selected == nil || i.Host.Node < selected.Node {
				host := i.Host
				selected = &host
			}
		}
		if selected == nil {
			return invalid("storage_class", "No host has the selected storage class and sufficient capacity.")
		}
		b := selected.Storage[v.StorageClass]
		resolved := InfrastructureCommand{NamespaceID: c.NamespaceID, Label: c.Label, CloudID: cloud.ID, Catalog: &cloud, AcceptedScopes: c.AcceptedScopes, Node: selected.Node, StorageClass: v.StorageClass, CreateVolume: &VolumeCreateParams{NodeId: selected.Node, Name: v.Name, Pool: b.Pool, Size: NewSize(v.SizeBytes, SizeUnitB), Format: b.Format, Cloud: cloud.ID, StorageClass: v.StorageClass}}
		prepared, err := h.Prepare(NewCommand("volume.create", resolved))
		if err != nil {
			return err
		}
		if err = p.Protect(prepared.Resources); err != nil {
			return err
		}
		return h.Execute(ctx, prepared, p)
	}
	ref := VMRef(c.Node, c.VM)
	vm, err := h.VMs.Get(c.VM, c.Node)
	if err != nil {
		return err
	}
	if command.Kind != "machine.adopt" {
		if err := h.VMs.RequireManaged(c.VM, c.Node); err != nil {
			return err
		}
	}
	if c.NewDisk != nil {
		if err := h.VMs.RequireManaged(c.VM, c.Node); err != nil {
			return err
		}
		if vm.Metadata == nil || vm.State != StateStopped {
			return ErrConflict
		}
		d := c.NewDisk
		b, ok := mustHost(cloud, c.Node).Storage[d.StorageClass]
		if !ok {
			return ErrInvalid
		}
		for _, i := range inventory {
			if i.Host.Node == c.Node {
				if err = storageFits(i, map[string]uint64{b.Pool: d.SizeBytes}); err != nil {
					return err
				}
			}
		}
		attachment := &VirtualMachineAttachedVolume{Alias: d.Name, DeviceType: DeviceTypeDisk}
		if err := h.VMs.ResolveDiskAttachment(vm, attachment); err != nil {
			return err
		}
		if len(vm.AppliedPolicy) == 0 {
			attachment.DeviceBus = DeviceBusVirtio
		}
		params := VolumeCreateParams{NamespaceID: c.NamespaceID, Label: d.Name, NodeId: c.Node, Name: vm.Name + "_" + d.Name, Pool: b.Pool, Format: b.Format, Size: NewSize(d.SizeBytes, SizeUnitB), Cloud: cloud.ID, StorageClass: d.StorageClass}
		path, err := h.Volumes.ResolvePath(c.Node, b.Pool, params.Name)
		if err != nil {
			return err
		}
		if err = p.Protect([]tasks.ResourceRef{VolumeRef(c.Node, path), ref}); err != nil {
			return err
		}
		var volume *Volume
		if err = p.Stage("create-volume", &ref, true, func() error {
			var err error
			volumes := h.Volumes
			if h.Workloads != nil {
				_, _, scoped, scopeErr := h.Workloads.Bind(WorkloadContext{Namespace: c.NamespaceID, Cloud: c.CloudID}, h.Manager)
				if scopeErr != nil {
					return scopeErr
				}
				volumes = scoped
			}
			volume, err = volumes.Create(params)
			if err != nil {
				return err
			}
			return p.Effect(VolumeRef(c.Node, volume.Path), "created")
		}); err != nil {
			return err
		}
		return p.Stage("attach-disk", &ref, true, func() error {
			manager := h.Manager
			if h.Workloads != nil {
				scoped, _, _, scopeErr := h.Workloads.Bind(WorkloadContext{Namespace: c.NamespaceID, Cloud: c.CloudID}, h.Manager)
				if scopeErr != nil {
					return scopeErr
				}
				manager = scoped
			}
			if err := manager.AttachVolume(c.VM, c.Node, &VirtualMachineAttachedVolume{Managed: true, Path: volume.Path, Alias: d.Name, DeviceType: DeviceTypeDisk, DeviceBus: attachment.DeviceBus}); err != nil {
				return err
			}
			return p.Effect(VolumeRef(c.Node, volume.Path), "attached")
		})
	}
	if command.Kind == "machine.adopt" {
		if vm.Metadata != nil && len(c.AdoptionPolicy) == 0 {
			return fmt.Errorf("%w: already managed", ErrConflict)
		}
		m := c.Adoption
		if m == nil {
			return ErrInvalid
		}
		m.CPURequest = vm.VCpus
		m.MemoryRequestBytes = vm.Memory.Bytes()
		backend, legacyOK := h.VMs.VirtualMachineRepository.(MachineAdoptionRepository)
		policyBackend, policyOK := h.VMs.VirtualMachineRepository.(BackendMachineRepository)
		if len(c.AdoptionPolicy) != 0 && !policyOK || len(c.AdoptionPolicy) == 0 && !legacyOK {
			return ErrUnavailable
		}
		if attachments, ok := h.VMs.VirtualMachineRepository.(MachineAttachmentRepository); ok {
			if err := attachments.PrepareAdoptionAttachments(vm, m.Attachments); err != nil {
				return err
			}
		}
		if len(c.AdoptionPolicy) != 0 {
			if err := policyBackend.ValidateAdoptionPolicy(vm, c.AdoptionPolicy); err != nil {
				return err
			}
		}
		if c.Version == machineAdoptionVolumesVersion {
			plan, err := h.machineVolumePlan(vm, c)
			if err != nil {
				return err
			}
			if !maps.Equal(plan.identities, c.AcceptedVolumes) {
				return fmt.Errorf("%w: accepted machine disks changed", ErrConflict)
			}
		}
		if err := p.Stage("adopt-machine", &ref, true, func() error {
			if h.Workloads != nil {
				if c.Assignment == nil {
					return ErrInvalid
				}
				if err := h.Workloads.ApplyAssignmentWithEffects(*c.Assignment, p.Effect); err != nil {
					return err
				}
			}
			if len(c.AdoptionPolicy) != 0 {
				if err := policyBackend.AdoptWithPolicy(c.VM, c.Node, m, c.AdoptionPolicy); err != nil {
					return err
				}
			} else if err := backend.Adopt(c.VM, c.Node, m); err != nil {
				return err
			}
			return p.Effect(ref, "adopted")
		}); err != nil {
			return err
		}
		if c.Version != machineAdoptionVolumesVersion {
			return nil
		}
		return h.claimAdoptedVolumes(c, p)
	}
	if c.SelectedType == nil || vm.Metadata == nil || vm.State != StateStopped {
		return fmt.Errorf("%w: type change requires a stopped managed machine", ErrConflict)
	}
	t := *c.SelectedType
	if err = p.Stage("admit-instance-type", &ref, false, func() error {
		if vm.Cpupin != nil && t.VCPUs != vm.VCpus {
			return invalid("instance_type", "Changing the vCPU count with explicit CPU pinning is unsupported; keep a compatible instance type.")
		}
		if t.MemoryBytes < vm.Metadata.MinimumMemoryBytes {
			return invalid("instance_type", "Memory is below the applied image minimum.")
		}
		found := false
		for _, i := range inventory {
			if i.Host.Node == c.Node {
				found = true
				if _, err := h.Clouds.Scheduler.Fit(i, t, vm.Id); err != nil {
					return err
				}
			}
		}
		if !found {
			return ErrUnknownNode
		}
		if len(vm.AppliedPolicy) != 0 {
			backend, ok := h.VMs.VirtualMachineRepository.(BackendMachineRepository)
			if !ok {
				return ErrUnavailable
			}
			requested := *vm
			requested.VCpus = t.VCPUs
			requested.Memory = NewSize(t.MemoryBytes, SizeUnitB)
			return backend.ValidateResourceChange(vm, &requested)
		}
		caps, err := h.VMs.Capabilities(c.Node, vm.Arch)
		if err != nil {
			return err
		}
		if caps.MaxVCPUs > 0 && uint(t.VCPUs) > caps.MaxVCPUs {
			return invalid("instance_type", "Too many vCPUs for the current host.")
		}
		return nil
	}); err != nil {
		return err
	}
	if h.Workloads != nil {
		local := *h
		_, local.VMs, _, err = h.Workloads.Bind(WorkloadContext{Namespace: c.NamespaceID, Cloud: c.CloudID}, h.Manager)
		if err != nil {
			return err
		}
		h = &local
	}
	return p.Stage("change-instance-type", &ref, true, func() error {
		current, err := h.VMs.Get(c.VM, c.Node)
		if err != nil {
			return err
		}
		if current.State != StateStopped || current.Metadata == nil {
			return ErrConflict
		}
		before := *current
		current.VCpus = t.VCPUs
		current.Memory = NewSize(t.MemoryBytes, SizeUnitB)

		metadata := *current.Metadata
		metadata.InstanceType = t.ID
		metadata.CPURequest = t.VCPUs
		metadata.MemoryRequestBytes = t.MemoryBytes
		current.Metadata = &metadata
		if backend, ok := h.VMs.VirtualMachineRepository.(BackendMachineRepository); ok {
			if err := backend.ValidateResourceChange(&before, current); err != nil {
				return err
			}
		}
		if err = h.VMs.SaveResources(current); err != nil {
			return err
		}
		if err = p.Effect(ref, "instance-type-changed"); err != nil {
			return err
		}
		actual, err := h.VMs.Get(c.VM, c.Node)
		if err != nil {
			return err
		}
		if actual.Autostart != before.Autostart || actual.VCpus != t.VCPUs || actual.Memory.Bytes() != t.MemoryBytes || actual.Metadata == nil || actual.Metadata.CPURequest != t.VCPUs || actual.Metadata.InstanceType != t.ID {
			return fmt.Errorf("instance type change was not confirmed")
		}
		return nil
	})
}

// usesCloudCapacity includes allocation changes and storage mutations, whose
// uncertain outcomes must fence further admission. Power operations only change
// runtime state: stopped and unmanaged machines already count in inventory.
func usesCloudCapacity(kind string) bool {
	switch kind {
	case "machine.create", "machine.delete", "machine.adopt", "machine.change-type", "machine.create-disk",
		"volume.create", "volume.clone", "volume.resize", "volume.delete":
		return true
	default:
		return false
	}
}

func safePolicyFailure(err error) string {
	var validation *ValidationError
	if errors.As(err, &validation) {
		return validation.Message
	}
	return "Backend capabilities could not be checked; inspect the host in Administration."
}
