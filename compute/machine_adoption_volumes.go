package compute

import (
	"fmt"
	"maps"
	"slices"
	"subuk/vmango/tasks"
)

// Inspect persistent and live attachments across the host, including read-only media.
// A live-only disk cannot be represented in the accepted persistent hardware plan.
func (s StorageDependencyState) checkAdoptionAttachments(vm string, paths map[string]bool) error {
	for path, users := range s.Attachments {
		if slices.Contains(users, vm) {
			if _, selected := paths[path]; !selected {
				return &DependencyConflictError{Message: "Live and persistent disk attachments differ. Reconcile them before adopting this machine."}
			}
		}
	}
	for path := range paths {
		users := s.Attachments[path]
		if !slices.Contains(users, vm) {
			return &DependencyConflictError{Message: "An attached volume could not be confirmed on this machine. Reload the machine before adoption."}
		}
		if len(users) != 1 {
			return &DependencyConflictError{Message: "A volume is also attached to another machine. Detach the shared volume before adoption."}
		}
		if err := s.ValidateUnreferenced([]string{path}); err != nil {
			return err
		}
	}
	return nil
}

type machineVolumePlan struct {
	identities map[string]string
	claims     map[string]VolumeOwnership
}

func (h *CommandHandler) machineVolumePlan(vm *VirtualMachine, c InfrastructureCommand) (machineVolumePlan, error) {
	plan := machineVolumePlan{identities: map[string]string{}, claims: map[string]VolumeOwnership{}}
	paths := map[string]bool{}
	if len(vm.Volumes) > 0 && h.Volumes == nil {
		return plan, ErrUnavailable
	}
	for _, disk := range vm.Volumes {
		if _, seen := paths[disk.Path]; seen {
			continue
		}
		v, err := h.Volumes.Get(disk.Path, vm.NodeId)
		if err != nil {
			return plan, err
		}
		if v.Metadata.Hidden {
			return plan, ErrVolumeNotFound
		}
		if h.Workloads != nil {
			if err := h.Workloads.CheckVolume(WorkloadContext{Namespace: c.NamespaceID, Cloud: c.CloudID}, v, true); err != nil {
				return plan, err
			}
			if v.OwnerVM != "" && v.OwnerVM != vm.Id {
				return plan, ErrVolumeNotFound
			}
		}
		if v.Metadata.Protected {
			return plan, &DependencyConflictError{Message: "A protected volume is attached. Detach it before adopting this machine."}
		}
		if v.Path != disk.Path || v.NodeId != vm.NodeId || v.Identity == "" {
			return plan, fmt.Errorf("%w: cannot confirm attached volume identity", ErrConflict)
		}
		key := VolumePolicyKey(vm.NodeId, disk.Path)
		plan.identities[key] = v.Identity
		paths[v.Path] = true
		_, owned, err := h.Volumes.ownershipFor(v)
		if err != nil {
			return plan, err
		}
		if !owned {
			plan.claims[key] = VolumeOwnership{Cloud: c.CloudID, Node: v.NodeId, Pool: v.Pool, Path: v.Path, Identity: v.Identity}
		}
	}
	if h.Volumes == nil || h.Volumes.Dependencies == nil {
		if len(paths) != 0 {
			return plan, ErrUnavailable
		}
		return plan, nil
	}
	state, err := h.Volumes.Dependencies.InspectDependencies(vm.NodeId)
	if err != nil {
		return plan, err
	}
	return plan, state.checkAdoptionAttachments(vm.Id, paths)
}

func (h *CommandHandler) claimAdoptedVolumes(c InfrastructureCommand, p *tasks.Execution) error {
	ref := VMRef(c.Node, c.VM)
	current, err := h.VMs.Get(c.VM, c.Node)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(current.Volumes, func(d *VirtualMachineAttachedVolume) bool { return !d.Managed }) {
		return fmt.Errorf("%w: machine adoption did not confirm disk management", ErrConflict)
	}
	plan, err := h.machineVolumePlan(current, c)
	if err != nil {
		return err
	}
	if !maps.Equal(plan.identities, c.AcceptedVolumes) {
		return fmt.Errorf("%w: accepted machine disks changed", ErrConflict)
	}
	if len(plan.claims) == 0 {
		return nil
	}
	return p.Stage("adopt-attached-volumes", &ref, true, func() error {
		if err := h.Volumes.Ownership.PutAll(plan.claims); err != nil {
			return err
		}
		for _, key := range slices.Sorted(maps.Keys(plan.claims)) {
			v := plan.claims[key]
			if err := p.Effect(VolumeRef(v.Node, v.Path), "adopted"); err != nil {
				return err
			}
		}
		return nil
	})
}
