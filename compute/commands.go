package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"subuk/vmango/tasks"
)

func VMRef(node, id string) tasks.ResourceRef {
	return tasks.ResourceRef{Kind: "machine", Scope: node, ID: id}
}
func VolumeRef(node, path string) tasks.ResourceRef {
	return tasks.ResourceRef{Kind: "volume", Scope: node, ID: path}
}

// InfrastructureCommand is a private, versioned desired command. Read models
// and command payloads are deliberately separate from the public task schema.
// Version 5 requires explicit network bindings and attachment ownership.
// Older commands remain historical and require a fresh request, never replay.
const InfrastructureCommandVersion = 5

// New create commands carry the complete list of requested interfaces.
// Other operations retain their existing payloads and idempotency keys.
const machineCreateInterfacesVersion = 6

// Only newly prepared machine adoptions may acquire their attached volumes.
const machineAdoptionVolumesVersion = 7

func supportedCommandVersion(version int) bool {
	return version == InfrastructureCommandVersion || version == machineCreateInterfacesVersion || version == machineAdoptionVolumesVersion
}

type InfrastructureCommand struct {
	CandidateSettings     map[string]VirtualMachineManagerNodeSettings `json:",omitempty"`
	CandidatePolicies     map[string]json.RawMessage                   `json:",omitempty"`
	AdoptionConfigDrive   *string                                      `json:",omitempty"`
	AdoptionNetworks      map[string]string                            `json:",omitempty"`
	AdoptionPolicyRef     string                                       `json:",omitempty"`
	AdoptionPolicy        json.RawMessage                              `json:",omitempty"`
	NamespaceID           NamespaceID
	Label                 string                     `json:",omitempty"`
	AcceptedVolumes       map[string]string          `json:",omitempty"`
	Assignment            *AssignmentPlan            `json:",omitempty"`
	CreationBindings      map[string]json.RawMessage `json:",omitempty"`
	CloudID               string
	Catalog               *LibvirtCloud      `json:",omitempty"`
	CreateSpec            *MachineCreateSpec `json:",omitempty"`
	VolumeSpec            *CloudVolumeSpec   `json:",omitempty"`
	InstanceType          string
	StorageClass          string
	AcceptedScopes        map[string]string       `json:",omitempty"`
	AcceptedImageSources  map[string]string       `json:",omitempty"`
	AcceptedImageBindings map[string]ImageBinding `json:",omitempty"`
	AcceptedKeys          []*Key                  `json:",omitempty"`
	SelectedType          *InstanceType           `json:",omitempty"`
	Adoption              *MachineMetadata        `json:",omitempty"`
	NewDisk               *DataDiskSpec           `json:",omitempty"`
	Version               int
	Node                  string
	VM                    string
	Machine               *VirtualMachine `json:",omitempty"`
	Defaults              ImageDefaults
	Clones                []VirtualMachineManagerClonedVolumeParams
	NewVolumes            []VirtualMachineManagerCreatedVolumeParams
	Start                 bool
	KeyIDs                []string
	DeleteVolumes         bool
	Disks                 []*VirtualMachineAttachedVolume
	Disk                  *VirtualMachineAttachedVolume    `json:",omitempty"`
	Interface             *VirtualMachineAttachedInterface `json:",omitempty"`
	InterfaceCount        int
	MAC                   string
	Path                  string
	CreateVolume          *VolumeCreateParams `json:",omitempty"`
	CloneVolume           *VolumeCloneParams  `json:",omitempty"`
	Size                  Size
	Settings              VirtualMachineManagerNodeSettings
	Images                []Image                 `json:",omitempty"`
	ImageBindings         map[string]ImageBinding `json:",omitempty"`
	AutoImageSizes        []bool                  `json:",omitempty"`
}

func NewCommand(kind string, c InfrastructureCommand) tasks.Command {
	c.Version = InfrastructureCommandVersion
	if c.CreateSpec != nil {
		c.Version = machineCreateInterfacesVersion
	}
	if len(c.KeyIDs) == 0 {
		c.KeyIDs = nil
	}
	if c.Machine != nil && c.Machine.Config != nil {
		if len(c.Machine.Config.Userdata) == 0 {
			c.Machine.Config.Userdata = nil
		}
		if len(c.Machine.Config.Keys) == 0 {
			c.Machine.Config.Keys = nil
		}
	}

	payload, _ := json.Marshal(c)
	refs := []tasks.ResourceRef{}
	if c.CreateSpec != nil {
		refs = append(refs, tasks.ResourceRef{Kind: "machine-request", Scope: c.CloudID, ID: c.CreateSpec.Name})
	}
	if c.CloudID != "" && usesCloudCapacity(kind) {
		refs = append(refs, tasks.ResourceRef{Kind: "cloud", Scope: c.CloudID, ID: "capacity", ReadOnly: true})
	}
	if c.VM != "" && c.Node != "" {
		refs = append(refs, VMRef(c.Node, c.VM))
	}
	if c.Path != "" {
		refs = append(refs, VolumeRef(c.Node, c.Path))
	}
	if c.Disk != nil {
		refs = append(refs, VolumeRef(c.Node, c.Disk.Path))
	}
	return tasks.Command{NamespaceID: string(c.NamespaceID), CloudID: c.CloudID, Kind: kind, Payload: payload, Resources: refs}
}

type CommandHandler struct {
	Workloads          *WorkloadService
	Clouds             *LibvirtCloudService
	Manager            *VirtualMachineManager
	VMs                *VirtualMachineService
	Volumes            *VolumeService
	Nodes              *NodeService
	Keys               *KeyService
	CloudInitTemplates *CloudInitTemplateService
	Scopes             map[string]string
}

func (h *CommandHandler) LockRefs(_ string, refs []tasks.ResourceRef) []tasks.ResourceRef {
	result := append([]tasks.ResourceRef(nil), refs...)
	for i := range result {
		if canonical := h.Scopes[result[i].Scope]; canonical != "" && (result[i].Kind == "machine" || result[i].Kind == "volume") {
			result[i].Scope = canonical
		}
	}
	return result
}

func (h *CommandHandler) destination(node, pool, name string) (tasks.ResourceRef, error) {
	path, err := h.Volumes.ResolvePath(node, pool, name)
	return VolumeRef(node, path), err
}

func (h *CommandHandler) prepare(command tasks.Command) (tasks.Command, error) {
	var c InfrastructureCommand
	if err := json.Unmarshal(command.Payload, &c); err != nil || !supportedCommandVersion(c.Version) {
		return command, ErrInvalid
	}
	if h.Clouds != nil {
		var err error
		command, c, err = h.prepareCloud(command, c)
		if err != nil {
			return command, err
		}
		if c.CreateSpec != nil || c.VolumeSpec != nil || c.NewDisk != nil || command.Kind == "machine.adopt" || command.Kind == "machine.change-type" {
			return command, nil
		}
	}
	if c.Node == "" {
		return command, ErrInvalid
	}
	add := func(ref tasks.ResourceRef) { command.Resources = append(command.Resources, ref) }
	destination := func(pool, name string) error {
		ref, err := h.destination(c.Node, pool, name)
		if err == nil {
			add(ref)
		}
		return err
	}
	if command.Kind == "machine.create" {
		if c.Machine == nil || c.Machine.Id != c.VM || c.Machine.NodeId != c.Node {
			return command, ErrInvalid
		}
		if c.Machine.Arch == ArchUnknown && len(c.Clones) == 0 {
			node, err := h.Nodes.Get(c.Node, NodeGetOptions{NoPins: true})
			if err != nil {
				return command, err
			}
			c.Machine.Arch = node.CpuArch
		}
		if c.Machine.Config != nil {
			for _, id := range c.KeyIDs {
				key, err := h.Keys.Get(id)
				if err != nil {
					return command, err
				}
				c.Machine.Config.Keys = append(c.Machine.Config.Keys, key)
			}
		}
		images := h.Manager.images.ForCloud(c.CloudID)
		c.ImageBindings = map[string]ImageBinding{}
		if images != nil {
			seen := map[string]bool{}
			for _, clone := range c.Clones {
				if clone.ImageID == "" || seen[clone.ImageID] {
					continue
				}
				i, err := images.Get(clone.ImageID)
				if err != nil {
					return command, err
				}
				seen[i.ID] = true
				c.Images = append(c.Images, i)
				if i.Managed() {
					if images.ManagedSources == nil {
						return command, fmt.Errorf("managed image storage is unavailable")
					}
					b, err := images.imageBinding(c.Node, i)
					if err != nil {
						return command, err
					}
					c.ImageBindings[i.ID] = b
				}
			}
		}
		for _, clone := range c.Clones {
			c.AutoImageSizes = append(c.AutoImageSizes, clone.ImageID != "" && clone.NewSize.Value == 0)
		}
		manager := h.Manager
		if len(c.Images) > 0 {
			manager = manager.withImages(images.Snapshot(c.Images, c.ImageBindings, true))
		}
		vm, clones, err := manager.PrepareCreation(c.Machine, c.Clones, c.NewVolumes, c.Defaults)
		if err != nil {
			return command, err
		}
		c.Machine, c.Clones, c.KeyIDs = vm, clones, nil
		// Shared-image followers stay queued rather than consuming workers
		// waiting for a transfer. Unrelated artifacts/nodes can still run.
		for _, binding := range c.ImageBindings {
			command.ExecutionGroups = append(command.ExecutionGroups, "image:"+artifactKey(binding))
		}
		c.Settings = h.Manager.settings[c.Node]
		for _, clone := range clones {
			ref := VolumeRef(c.Node, clone.OriginalPath)
			ref.ReadOnly = clone.ImageID != ""
			add(ref)
			if clone.ImageID == "" || c.ImageBindings[clone.ImageID].Path == "" {
				source, err := h.Volumes.Get(clone.OriginalPath, c.Node)
				if err != nil {
					return command, err
				}
				if source.BackingStore != nil {
					base := VolumeRef(c.Node, source.BackingStore.Path)
					base.ReadOnly = true
					add(base)
				}
			}
			if err := destination(clone.NewPool, clone.NewName); err != nil {
				return command, err
			}
		}
		for _, disk := range c.NewVolumes {
			if err := destination(disk.Pool, disk.Name); err != nil {
				return command, err
			}
		}
		for _, disk := range vm.Volumes {
			add(VolumeRef(c.Node, disk.Path))
		}
		if vm.Config != nil {
			if err := destination(c.Settings.CdPool, vm.Name+c.Settings.CdSuffix); err != nil {
				return command, err
			}
		}
	} else if strings.HasPrefix(command.Kind, "machine.") {
		vm, err := h.VMs.Get(c.VM, c.Node)
		if err != nil {
			return command, err
		}
		// Every VM command protects its complete current disk set. This also
		// excludes volume mutations while start, deletion or config changes run.
		for _, disk := range vm.Volumes {
			add(VolumeRef(c.Node, disk.Path))
		}
		switch command.Kind {
		case "machine.delete":
			c.Disks = vm.Volumes
		case "machine.start":
			if vm.IsRunning() {
				return command, ErrConflict
			}
		case "machine.reboot", "machine.shutdown", "machine.poweroff":
			if !vm.IsRunning() {
				return command, ErrConflict
			}
		case "machine.attach-disk":
			if vm.State != StateStopped {
				return command, ErrConflict
			}
			if c.Disk == nil || c.Disk.Alias == "configdrive" {
				return command, ErrInvalid
			}
			if err := h.VMs.ResolveDiskAttachment(vm, c.Disk); err != nil {
				return command, err
			}
			if err := ValidateVolumeAttachment(c.Disk); err != nil {
				return command, err
			}
			if err := h.Volumes.ValidateAttachable(c.Disk.Path, c.Node, h.Manager.images); err != nil {
				return command, err
			}
		case "machine.detach-disk":
			if vm.State != StateStopped {
				return command, ErrConflict
			}
			if vm.AttachmentInfo(c.Path) == nil {
				return command, ErrNotFound
			}
		case "machine.attach-interface":
			c.InterfaceCount = len(vm.Interfaces)
			if vm.State != StateStopped {
				return command, ErrConflict
			}
			if c.Interface == nil {
				return command, ErrInvalid
			}
			if err := h.VMs.ResolveInterfaceAttachment(vm, c.Interface); err != nil {
				return command, err
			}
			if err := ValidateInterface(c.Interface); err != nil {
				return command, err
			}
		case "machine.detach-interface":
			c.InterfaceCount = len(vm.Interfaces)
			if vm.State != StateStopped {
				return command, ErrConflict
			}
			found := false
			for _, iface := range vm.Interfaces {
				if strings.EqualFold(iface.Mac, c.MAC) {
					c.MAC = iface.Mac
					found = true
				}
			}
			if !found {
				return command, ErrInterfaceNotFound
			}
		default:
			return command, ErrInvalid
		}
	} else {
		switch command.Kind {
		case "volume.create":
			if c.CreateVolume == nil {
				return command, ErrInvalid
			}
			if err := validateVolumeCreate(*c.CreateVolume); err != nil {
				return command, err
			}
			if err := h.Volumes.ValidateCreate(*c.CreateVolume); err != nil {
				return command, err
			}
			if err := destination(c.CreateVolume.Pool, c.CreateVolume.Name); err != nil {
				return command, err
			}
		case "volume.clone":
			if c.CloneVolume == nil {
				return command, ErrInvalid
			}
			p := c.CloneVolume
			source, err := h.Volumes.Get(p.OriginalPath, c.Node)
			if err != nil {
				return command, err
			}
			if source.Metadata.Hidden {
				return command, ErrVolumeNotFound
			}
			if source.AttachedTo != "" {
				return command, ErrConflict
			}
			if p.NewSize.Value == 0 {
				p.NewSize = source.Size
			}
			if p.Format == VolumeFormatUnknown {
				p.Format = source.Format
			}
			create := VolumeCreateParams{NodeId: c.Node, Name: p.NewName, Pool: p.NewPool, Size: p.NewSize, Format: p.Format}
			if err := validateVolumeCreate(create); err != nil {
				return command, err
			}
			p.CloneMode = p.CloneMode.Effective()
			p.SourceIdentity = source.Identity
			if err := validateCloneSource(*p, source); err != nil {
				return command, err
			}
			if p.NewSize.Bytes() < source.Size.Bytes() {
				return command, ErrInvalid
			}
			if err := h.Volumes.ValidateCreate(create); err != nil {
				return command, err
			}
			add(VolumeRef(c.Node, p.OriginalPath))
			if source.BackingStore != nil {
				base := VolumeRef(c.Node, source.BackingStore.Path)
				base.ReadOnly = true
				add(base)
			}
			if err := destination(p.NewPool, p.NewName); err != nil {
				return command, err
			}
		case "volume.adopt":
			if _, err := h.Volumes.adoptableVolume(c.Node, c.Path, c.AcceptedVolumes[VolumePolicyKey(c.Node, c.Path)]); err != nil {
				return command, err
			}
		case "volume.resize", "volume.delete":
			v, err := h.Volumes.Get(c.Path, c.Node)
			if err != nil {
				return command, err
			}
			if v.Metadata.Hidden {
				return command, ErrVolumeNotFound
			}
			if v.Metadata.Protected || v.AttachedTo != "" {
				return command, ErrConflict
			}
			if command.Kind == "volume.resize" {
				b, err := sizeBytes(c.Size)
				if err != nil || b == 0 || b < v.Size.Bytes() {
					return command, ErrInvalid
				}
			}
		default:
			return command, ErrInvalid
		}
	}
	payload, err := json.Marshal(c)
	command.Payload = payload
	return command, err
}

// validateAcceptedImageContext checks stored image identity before any preparation
// mutation. Older accepted images inherit only their command's pinned cloud.
func validateAcceptedImageContext(c InfrastructureCommand) error {
	if len(c.Images) == 0 {
		return nil
	}
	cloud := c.CloudID
	if c.Catalog != nil {
		if cloud != "" && c.Catalog.ID != cloud {
			return invalid("image", "Accepted cloud context is inconsistent; inspect the task and submit again.")
		}
		cloud = c.Catalog.ID
	}
	if c.Machine != nil && c.Machine.Metadata != nil && cloud != "" && c.Machine.Metadata.Cloud != cloud {
		return invalid("image", "Accepted machine cloud context changed; inspect the task and submit again.")
	}
	for _, image := range c.Images {
		if image.CloudID != "" && image.CloudID != cloud {
			return invalid("image", "Accepted image belongs to another cloud; inspect the task and submit again.")
		}
	}
	return nil
}

func (h *CommandHandler) execute(ctx context.Context, command tasks.Command, progress *tasks.Execution) error {
	var c InfrastructureCommand
	if err := json.Unmarshal(command.Payload, &c); err != nil || !supportedCommandVersion(c.Version) {
		return ErrInvalid
	}
	if err := validateAcceptedImageContext(c); err != nil {
		return err
	}
	if h.Clouds != nil {
		if c.CreateSpec != nil || c.VolumeSpec != nil || c.NewDisk != nil || command.Kind == "machine.adopt" || command.Kind == "machine.change-type" {
			return h.executeCloud(ctx, command, c, progress)
		}
		if err := h.checkCloudMutation(command.Kind, &c); err != nil {
			return err
		}
	}
	if command.Kind == "machine.create" {
		if len(c.Images) > 0 {
			manager := h.Manager.withImages(h.Manager.images.ForCloud(c.CloudID).Snapshot(c.Images, c.ImageBindings, false))
			manager.settings = map[string]VirtualMachineManagerNodeSettings{c.Node: c.Settings}
			for _, i := range c.Images {
				if i.Managed() {
					if manager.images.ManagedSources == nil {
						return fmt.Errorf("managed image storage unavailable")
					}
					if err := manager.images.ManagedSources.Ensure(ctx, c.ImageBindings[i.ID], i, progress); err != nil {
						return err
					}
				}
			}
			for n, auto := range c.AutoImageSizes {
				if auto {
					c.Clones[n].NewSize = Size{}
				}
			}
			var err error
			if err = progress.Stage("validate-image-creation", nil, false, func() error {
				c.Machine, c.Clones, err = manager.PrepareCreation(c.Machine, c.Clones, c.NewVolumes, c.Defaults)
				if err == nil && h.Clouds != nil {
					pools, poolErr := h.Clouds.Pools.List(VolumePoolListOptions{NodeIds: []string{c.Node}})
					if poolErr != nil {
						return poolErr
					}
					required := map[string]uint64{}
					for _, d := range c.Clones {
						if e := addStorage(required, d.NewPool, d.NewSize.Bytes()); e != nil {
							return e
						}
					}
					for _, d := range c.NewVolumes {
						if e := addStorage(required, d.Pool, d.Size.Bytes()); e != nil {
							return e
						}
					}
					if c.Machine.Config != nil {
						if e := addStorage(required, c.Settings.CdPool, 8<<20); e != nil {
							return e
						}
					}
					return storageFits(HostInventory{Pools: pools}, required)
				}
				return err
			}); err != nil {
				return err
			}
			return manager.createPrepared(c.Machine, c.Clones, c.NewVolumes, c.Start, c.Settings, progress)
		}
		return h.Manager.createPrepared(c.Machine, c.Clones, c.NewVolumes, c.Start, c.Settings, progress)
	}
	ref := VMRef(c.Node, c.VM)
	if strings.HasPrefix(command.Kind, "volume.") {
		ref = VolumeRef(c.Node, c.Path)
	}
	stage := func(name string, run func() error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return progress.Stage(name, &ref, true, run)
	}
	effect := func(r tasks.ResourceRef, action string) error { return progress.Effect(r, action) }
	checkVM := func(check func(*VirtualMachine) bool) error {
		return stage("verify-machine", func() error {
			vm, err := h.VMs.Get(c.VM, c.Node)
			if err != nil {
				return err
			}
			if !check(vm) {
				return fmt.Errorf("requested machine change is not confirmed by the backend")
			}
			return nil
		})
	}
	switch command.Kind {
	case "machine.delete":
		deletePaths, retained, err := h.planVolumeCleanup(c)
		if err != nil {
			return err
		}
		machineBeforeDelete, err := h.VMs.Get(c.VM, c.Node)
		if err != nil {
			return err
		}
		artifacts := h.VMs.BackendArtifactRefs(machineBeforeDelete)
		if err := stage("delete-machine", func() error {
			if err := h.VMs.Delete(c.VM, c.Node); err != nil {
				return err
			}
			for _, artifact := range artifacts {
				if err := effect(artifact, "deleted"); err != nil {
					return err
				}
			}
			return effect(ref, "deleted")
		}); err != nil {
			return err
		}
		if err := stage("verify-machine-deleted", func() error {
			_, err := h.VMs.Get(c.VM, c.Node)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			return fmt.Errorf("machine still exists")
		}); err != nil {
			return err
		}
		if len(retained) > 0 {
			if err := progress.RetainVolumes(retained); err != nil {
				return err
			}
		}
		for _, path := range deletePaths {
			diskRef := VolumeRef(c.Node, path)
			if err := progress.Stage("delete-attached-volume", &diskRef, true, func() error {
				if err := h.Volumes.Delete(path, c.Node); err != nil {
					return err
				}
				return effect(diskRef, "deleted")
			}); err != nil {
				return err
			}
			if err := h.verifyDeleted(progress, diskRef, c.Node, path); err != nil {
				return err
			}
		}
		return nil
	case "machine.start", "machine.reboot", "machine.shutdown", "machine.poweroff":
		action := strings.TrimPrefix(command.Kind, "machine.")
		if action == "start" {
			if err := progress.Stage("validate-storage-dependencies", &ref, false, func() error { return h.VMs.ValidateStart(c.VM, c.Node) }); err != nil {
				return err
			}
		}
		if err := stage(action+"-machine", func() error {
			if err := h.VMs.Action(c.VM, c.Node, action); err != nil {
				return err
			}
			return effect(ref, action+"-request-completed")
		}); err != nil {
			return err
		}
		if action == "reboot" {
			return nil
		}
		desired := StateStopped
		if action == "start" {
			desired = StateRunning
		}
		if err := checkVM(func(vm *VirtualMachine) bool { return vm.State == desired }); err != nil {
			return err
		}
		return stage("synchronize-autostart", func() error {
			if err := h.VMs.SetAutostart(c.VM, c.Node, action == "start"); err != nil {
				return fmt.Errorf("power operation completed, but autostart synchronization failed: %w", err)
			}
			return effect(ref, "autostart-synchronized")
		})
	case "machine.attach-disk":
		if err := stage("attach-disk", func() error {
			if err := h.Manager.AttachVolume(c.VM, c.Node, c.Disk); err != nil {
				return err
			}
			return effect(VolumeRef(c.Node, c.Disk.Path), "attached")
		}); err != nil {
			return err
		}
		return checkVM(func(vm *VirtualMachine) bool { return vm.AttachmentInfo(c.Disk.Path) != nil })
	case "machine.detach-disk":
		if err := stage("detach-disk", func() error {
			if err := h.VMs.DetachVolume(c.VM, c.Node, c.Path); err != nil {
				return err
			}
			return effect(VolumeRef(c.Node, c.Path), "detached")
		}); err != nil {
			return err
		}
		return checkVM(func(vm *VirtualMachine) bool { return vm.AttachmentInfo(c.Path) == nil })
	case "machine.attach-interface", "machine.detach-interface":
		attach := command.Kind == "machine.attach-interface"
		if err := stage(strings.TrimPrefix(command.Kind, "machine."), func() error {
			var err error
			if attach {
				err = h.VMs.AttachInterface(c.VM, c.Node, c.Interface)
			} else {
				err = h.VMs.DetachInterface(c.VM, c.Node, c.MAC)
			}
			if err != nil {
				return err
			}
			return effect(ref, strings.TrimPrefix(command.Kind, "machine."))
		}); err != nil {
			return err
		}
		return checkVM(func(vm *VirtualMachine) bool {
			found := false
			for _, iface := range vm.Interfaces {
				if attach {
					sameNetwork := iface.NetworkName == c.Interface.NetworkName
					if c.Interface.LogicalNetwork != "" {
						sameNetwork = iface.LogicalNetwork == c.Interface.LogicalNetwork
					}
					found = found || (sameNetwork && strings.EqualFold(iface.Mac, c.Interface.Mac) && iface.Model == c.Interface.Model && iface.AccessVlan == c.Interface.AccessVlan)
				} else {
					found = found || strings.EqualFold(iface.Mac, c.MAC)
				}
			}
			expectedCount := c.InterfaceCount - 1
			if attach {
				expectedCount = c.InterfaceCount + 1
			}
			return found == attach && len(vm.Interfaces) == expectedCount
		})
	case "volume.create", "volume.clone":
		var volume *Volume
		if err := stage(strings.ReplaceAll(command.Kind, ".", "-"), func() error {
			var err error
			if c.CreateVolume != nil {
				volume, err = h.Volumes.Create(*c.CreateVolume)
			} else {
				volume, err = h.Volumes.Clone(*c.CloneVolume)
			}
			if err != nil {
				return err
			}
			return effect(VolumeRef(c.Node, volume.Path), "created")
		}); err != nil {
			return err
		}
		expected := volume.Size.Bytes()
		if c.CreateVolume != nil {
			expected = c.CreateVolume.Size.Bytes()
		} else {
			expected = c.CloneVolume.NewSize.Bytes()
		}
		return h.verifyVolume(progress, c.Node, volume.Path, expected)
	case "volume.resize":
		if err := progress.Stage("validate-storage-dependencies", &ref, false, func() error { return h.Volumes.ValidateUnreferenced(c.Node, []string{c.Path}) }); err != nil {
			return err
		}
		if err := stage("resize-volume", func() error {
			if err := h.Volumes.Resize(c.Path, c.Node, c.Size); err != nil {
				return err
			}
			return effect(ref, "resized")
		}); err != nil {
			return err
		}
		return h.verifyVolume(progress, c.Node, c.Path, c.Size.Bytes())
	case "volume.adopt":
		v, err := h.Volumes.adoptableVolume(c.Node, c.Path, c.AcceptedVolumes[VolumePolicyKey(c.Node, c.Path)])
		if err != nil {
			return err
		}
		if err := stage("adopt-volume", func() error {
			if err := h.Volumes.recordOwnership(v, c.CloudID, ""); err != nil {
				return err
			}
			return effect(ref, "adopted")
		}); err != nil {
			return err
		}
		return stage("verify-volume-ownership", func() error {
			actual, err := h.Volumes.Get(c.Path, c.Node)
			if err != nil {
				return err
			}
			if actual.Identity != v.Identity {
				return fmt.Errorf("%w: adopted volume identity changed", ErrConflict)
			}
			return h.Volumes.requireOwned(actual)
		})
	case "volume.delete":
		if err := progress.Stage("validate-storage-dependencies", &ref, false, func() error { return h.Volumes.validateDetachedStorage(c.Node, c.Path) }); err != nil {
			return err
		}
		if err := stage("delete-volume", func() error {
			if err := h.Volumes.Delete(c.Path, c.Node); err != nil {
				return err
			}
			return effect(ref, "deleted")
		}); err != nil {
			return err
		}
		return h.verifyDeleted(progress, ref, c.Node, c.Path)
	}
	return ErrInvalid
}

func (h *CommandHandler) planVolumeCleanup(c InfrastructureCommand) ([]string, []tasks.RetainedVolume, error) {
	if !c.DeleteVolumes {
		return nil, nil, nil
	}
	// Preserve disk order and retain a volume if any of its attachments is external.
	var paths []string
	managed := map[string]bool{}
	for _, disk := range c.Disks {
		if _, seen := managed[disk.Path]; !seen {
			paths = append(paths, disk.Path)
			managed[disk.Path] = disk.Managed
		} else if !disk.Managed {
			managed[disk.Path] = false
		}
	}
	var deletable []string
	var retained []tasks.RetainedVolume
	for _, path := range paths {
		reason := ""
		if !managed[path] {
			reason = "unmanaged_attachment"
		} else if h.Clouds != nil {
			v, err := h.Volumes.Get(path, c.Node)
			if err != nil {
				return nil, nil, err
			}
			_, owned, err := h.Volumes.ownershipFor(v)
			if err != nil {
				return nil, nil, err
			}
			if !owned {
				reason = "volume_not_owned"
			}
		}
		if reason == "" {
			deletable = append(deletable, path)
		} else {
			id := (VolumeAddress{Host: c.Node, Path: path}).ID()
			retained = append(retained, tasks.RetainedVolume{VolumeID: id, Reason: reason})
		}
	}
	return deletable, retained, h.Volumes.ValidateUnreferenced(c.Node, deletable)
}

func (h *CommandHandler) verifyVolume(e *tasks.Execution, node, path string, size uint64) error {
	ref := VolumeRef(node, path)
	return e.Stage("verify-volume", &ref, true, func() error {
		v, err := h.Volumes.Get(path, node)
		if err != nil {
			return err
		}
		if v.Size.Bytes() < size {
			return fmt.Errorf("requested volume size is not confirmed")
		}
		return nil
	})
}
func (h *CommandHandler) verifyDeleted(e *tasks.Execution, ref tasks.ResourceRef, node, path string) error {
	return e.Stage("verify-volume-deleted", &ref, true, func() error {
		_, err := h.Volumes.Get(path, node)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrVolumeNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("volume still exists")
	})
}
