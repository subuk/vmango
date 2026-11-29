package placement

import (
	"subuk/vmango/compute"
	"testing"
)

func testType() compute.InstanceType {
	return compute.InstanceType{ID: "small", Name: "Small", VCPUs: 4, MemoryBytes: 2 << 30, MemoryRequestBytes: 2 << 30, BootDiskBytes: 10 << 30}
}
func testPhysicalCPUs(n int) []compute.NodeCpu {
	r := make([]compute.NodeCpu, n)
	for i := range r {
		r[i] = compute.NodeCpu{CoreId: i, Online: true, TopologyKnown: true}
	}
	return r
}
func testInventory() compute.HostInventory {
	return compute.HostInventory{Host: compute.CloudHost{Node: "a", CPUOvercommit: 1, CPUReserve: 1, MemoryReserveBytes: 1 << 30}, Node: &compute.Node{Cpus: testPhysicalCPUs(8), Numas: []compute.NodeNuma{{Memory: compute.NewSize(16, compute.SizeUnitG)}}}}
}
func TestSchedulingAccountsInactiveLegacyAndAppliedRequests(t *testing.T) {
	i := testInventory()
	legacy := &compute.VirtualMachine{Id: "legacy", Name: "legacy", VCpus: 4, Memory: compute.NewSize(4, compute.SizeUnitG), State: compute.StateStopped}
	managed := &compute.VirtualMachine{Id: "managed", Name: "managed", VCpus: 4, Memory: compute.NewSize(4, compute.SizeUnitG), Metadata: &compute.MachineMetadata{CPURequest: 1, MemoryRequestBytes: 4 << 30}}
	i.Host.CPUOvercommit = 2
	i.Host.CPUReserve = 2
	i.Machines = []*compute.VirtualMachine{legacy, managed}
	fit, err := (Scheduler{}).Fit(i, testType(), "")
	if err != nil || fit.FreeCPU != 0 || fit.FreeMemory != 5<<30 {
		t.Fatalf("incorrect request accounting: %+v %v", fit, err)
	}
	legacy.VCpus = 5
	if _, err := (Scheduler{}).Fit(i, testType(), ""); err == nil {
		t.Fatal("inactive legacy domain was not counted")
	}
	managed.Metadata.MemoryRequestBytes = 1
	if _, err := (Scheduler{}).Fit(i, testType(), ""); err == nil {
		t.Fatal("invalid persisted memory requests accepted")
	}
}
func TestTypeAdmissionReplacesCurrentRequests(t *testing.T) {
	i := testInventory()
	i.Machines = []*compute.VirtualMachine{{Id: "current", VCpus: 6, Memory: compute.NewSize(12, compute.SizeUnitG)}}
	if _, err := (Scheduler{}).Fit(i, testType(), ""); err == nil {
		t.Fatal("expected insufficient CPU")
	}
	if fit, err := (Scheduler{}).Fit(i, testType(), "current"); err != nil || fit.FreeCPU != 3 || fit.FreeMemory != 13<<30 {
		t.Fatalf("old allocation was double counted: %+v %v", fit, err)
	}
}
func TestPlacementPreferenceAndDeterministicTieBreak(t *testing.T) {
	a := compute.PlacementCandidate{Inventory: compute.HostInventory{Host: compute.CloudHost{Node: "a"}}, FreeCPU: 8}
	b := compute.PlacementCandidate{Inventory: compute.HostInventory{Host: compute.CloudHost{Node: "b"}}, Preferred: 1, FreeCPU: 2}
	h, err := (Scheduler{}).Choose([]compute.PlacementCandidate{a, b})
	if err != nil || h.Node != "b" {
		t.Fatal(h, err)
	}
	b.Preferred = 0
	b.FreeCPU = 8
	h, _ = (Scheduler{}).Choose([]compute.PlacementCandidate{b, a})
	if h.Node != "a" {
		t.Fatal("tie-break is unstable")
	}
}
func TestCPUOvercommit(t *testing.T) {
	for _, ratio := range []int{0, 1, 4} {
		i := testInventory()
		i.Host.CPUOvercommit = ratio
		effective := ratio
		if effective == 0 {
			effective = 4
		}
		typ := testType()
		typ.VCPUs = 7 * effective
		if fit, err := (Scheduler{}).Fit(i, typ, ""); err != nil || fit.FreeCPU != 0 {
			t.Fatalf("ratio %d: %+v %v", ratio, fit, err)
		}
		typ.VCPUs++
		if _, err := (Scheduler{}).Fit(i, typ, ""); err == nil {
			t.Fatalf("ratio %d exceeded capacity", ratio)
		}
	}
}

func TestPhysicalCoreCapacitySMTAndIdentity(t *testing.T) {
	for _, threads := range []int{1, 2} {
		i := testInventory()
		i.Node.Cpus = nil
		i.Host.CPUReserve = 2
		i.Host.CPUOvercommit = 4
		for socket := 0; socket < 2; socket++ {
			for die := 0; die < 2; die++ {
				for core := 0; core < 4; core++ {
					for thread := 0; thread < threads; thread++ {
						i.Node.Cpus = append(i.Node.Cpus, compute.NodeCpu{SocketId: socket, DieId: die, CoreId: core, Online: true, TopologyKnown: true})
					}
				}
			}
		}
		typ := testType()
		typ.VCPUs = 56
		if fit, err := (Scheduler{}).Fit(i, typ, ""); err != nil || fit.FreeCPU != 0 {
			t.Fatalf("SMT %d: %+v %v", threads, fit, err)
		}
		typ.VCPUs++
		if _, err := (Scheduler{}).Fit(i, typ, ""); err == nil {
			t.Fatal("SMT inflated physical capacity")
		}
		i.Node.Cpus[0].TopologyKnown = false
		if _, err := (Scheduler{}).Fit(i, typ, ""); err == nil {
			t.Fatal("missing topology accepted")
		}
	}
	n := &compute.Node{Cpus: []compute.NodeCpu{{CoreId: 0, Online: true, TopologyKnown: true}, {CoreId: 1, Online: false, TopologyKnown: true}}}
	if c, e := n.PhysicalCoreCount(); e != nil || c != 1 {
		t.Fatal(c, e)
	}
}
func TestOvercommittedHostAllowsOnlyCompatibleReductions(t *testing.T) {
	i := testInventory()
	i.Machines = []*compute.VirtualMachine{{Id: "old", VCpus: 10, Memory: compute.NewSize(12, compute.SizeUnitG), Metadata: &compute.MachineMetadata{CPURequest: 1, MemoryRequestBytes: 12 << 30}}, {Id: "external", VCpus: 8, Memory: compute.NewSize(2, compute.SizeUnitG), State: compute.StateStopped}}
	typ := testType()
	typ.VCPUs = 9
	typ.MemoryBytes = 10 << 30
	if _, err := (Scheduler{}).Fit(i, typ, "old"); err != nil {
		t.Fatal("capacity-reducing change rejected", err)
	}
	typ.VCPUs = 11
	if _, err := (Scheduler{}).Fit(i, typ, "old"); err == nil {
		t.Fatal("overcommitted growth accepted")
	}
	typ.VCPUs = 1
	if _, err := (Scheduler{}).Fit(i, typ, ""); err == nil {
		t.Fatal("discounted legacy CPU metadata used")
	}
	i.Host.CPUOvercommit = int(^uint(0) >> 1)
	if _, err := (Scheduler{}).Fit(i, typ, ""); err == nil {
		t.Fatal("overflow accepted")
	}
	i.Host.CPUOvercommit = 1
	i.Host.CPUReserve = 9
	if _, err := (Scheduler{}).Fit(i, typ, ""); err == nil {
		t.Fatal("reserve exceeds cores")
	}
}
