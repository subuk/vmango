package compute

// LibvirtScheduler selects physical hosts for the libvirt workload implementation.
type LibvirtScheduler interface {
	Fit(HostInventory, InstanceType, string) (PlacementCandidate, error)
	Choose([]PlacementCandidate) (CloudHost, error)
}

// HostInventory contains backend-normalized, fresh configuration including
// inactive and unmanaged domains. A failed read never produces an empty host.
type HostInventory struct {
	Host     CloudHost
	Node     *Node
	Machines []*VirtualMachine
	Pools    []*VolumePool
}
type PlacementCandidate struct {
	Inventory  HostInventory
	Preferred  int
	FreeCPU    int
	FreeMemory uint64
}
