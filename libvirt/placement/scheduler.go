// Package placement implements host capacity admission and scoring for libvirt.
package placement

import (
	"fmt"
	"sort"
	"strings"
	"subuk/vmango/compute"
)

type Scheduler struct{}

func accounted(vm *compute.VirtualMachine) (int, uint64, error) {
	cpu, mem := vm.VCpus, vm.Memory.Bytes()
	if vm.Metadata != nil {
		mem = vm.Metadata.MemoryRequestBytes
	}
	if cpu < 1 || mem == 0 || mem != vm.Memory.Bytes() {
		return 0, 0, fmt.Errorf("machine %s has invalid scheduling metadata", vm.Id)
	}
	return cpu, mem, nil
}

// Fit counts full configured vCPUs, including stopped and unmanaged domains.
// A replacement that does not grow a constrained resource can reduce an already
// overcommitted host; this never creates a quota or chooses physical CPU IDs.
func (Scheduler) Fit(i compute.HostInventory, t compute.InstanceType, replacing string) (compute.PlacementCandidate, error) {
	r := compute.PlacementCandidate{Inventory: i}
	if i.Node == nil {
		return r, fmt.Errorf("host inventory is unavailable")
	}
	cores, err := i.Node.PhysicalCoreCount()
	if err != nil {
		return r, err
	}
	ratio := i.Host.CPUOvercommit
	if ratio == 0 {
		ratio = 4
	}
	available := cores - i.Host.CPUReserve
	if available < 0 || ratio < 1 || available > int(^uint(0)>>1)/ratio {
		return r, fmt.Errorf("invalid host physical-core capacity/reserve")
	}
	budget := available * ratio
	memory := i.Node.Memory().Bytes()
	if i.Host.MemoryReserveBytes > memory {
		return r, fmt.Errorf("host memory reserve exceeds capacity")
	}
	memory -= i.Host.MemoryReserveBytes
	usedCPU := 0
	usedMemory := uint64(0)
	oldCPU := 0
	oldMemory := uint64(0)
	for _, vm := range i.Machines {
		cpu, mem, err := accounted(vm)
		if err != nil {
			return r, err
		}
		if vm.Id == replacing && replacing != "" {
			if oldCPU != 0 {
				return r, fmt.Errorf("duplicate replacement identity")
			}
			oldCPU, oldMemory = cpu, mem
			continue
		}
		if cpu > int(^uint(0)>>1)-usedCPU || mem > ^uint64(0)-usedMemory {
			return r, fmt.Errorf("host occupancy overflow")
		}
		usedCPU += cpu
		usedMemory += mem
	}
	if t.VCPUs < 1 || t.VCPUs > int(^uint(0)>>1)-usedCPU || t.MemoryBytes == 0 || t.MemoryBytes > ^uint64(0)-usedMemory {
		return r, fmt.Errorf("invalid or overflowing requested resources")
	}
	cpuTotal, memTotal := usedCPU+t.VCPUs, usedMemory+t.MemoryBytes
	if cpuTotal > budget && (oldCPU == 0 || t.VCPUs > oldCPU) || memTotal > memory && (oldMemory == 0 || t.MemoryBytes > oldMemory) {
		return r, fmt.Errorf("insufficient resources on host %s: full-vCPU occupancy %d/%d, memory %d/%d", i.Host.Node, cpuTotal, budget, memTotal, memory)
	}
	r.FreeCPU = budget - cpuTotal
	if memTotal <= memory {
		r.FreeMemory = memory - memTotal
	}
	return r, nil
}

func (Scheduler) Choose(candidates []compute.PlacementCandidate) (compute.CloudHost, error) {
	if len(candidates) == 0 {
		return compute.CloudHost{}, fmt.Errorf("no compatible placement")
	}
	sort.Slice(candidates, func(a, b int) bool {
		x, y := candidates[a], candidates[b]
		if x.Preferred != y.Preferred {
			return x.Preferred > y.Preferred
		}
		if x.FreeCPU != y.FreeCPU {
			return x.FreeCPU > y.FreeCPU
		}
		if x.FreeMemory != y.FreeMemory {
			return x.FreeMemory > y.FreeMemory
		}
		return strings.Compare(x.Inventory.Host.Node, y.Inventory.Host.Node) < 0
	})
	return candidates[0].Inventory.Host, nil
}
