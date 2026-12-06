package compute

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func testType() InstanceType {
	return InstanceType{ID: "small", Name: "Small", VCPUs: 4, MemoryBytes: 2 << 30, MemoryRequestBytes: 2 << 30, BootDiskBytes: 10 << 30}
}
func testPhysicalCPUs(n int) []NodeCpu {
	r := make([]NodeCpu, n)
	for i := range r {
		r[i] = NodeCpu{CoreId: i, Online: true, TopologyKnown: true}
	}
	return r
}
func testInventory() HostInventory {
	return HostInventory{Host: CloudHost{Node: "a", CPUOvercommit: 1, CPUReserve: 1, MemoryReserveBytes: 1 << 30}, Node: &Node{Cpus: testPhysicalCPUs(8), Numas: []NodeNuma{{Memory: NewSize(16, SizeUnitG)}}}}
}
func TestPlacementCapabilitiesRejectUnknownAndEmptyLabels(t *testing.T) {
	c := LibvirtCloud{Hosts: []CloudHost{{Labels: map[string]string{"rack": "one"}}}}
	if c.ValidatePlacement(Placement{Required: map[string]string{"rack": "two"}}) != nil {
		t.Fatal("known label rejected")
	}
	for _, p := range []Placement{{Required: map[string]string{"node": "raw-node"}}, {Preferred: map[string]string{"rack": ""}}} {
		if c.ValidatePlacement(p) == nil {
			t.Fatal("unsupported label accepted")
		}
	}
}
func TestInstanceTypeRejectsMemoryOverselling(t *testing.T) {
	c := LibvirtCloud{Cloud: Cloud{ID: "local", Name: "Local", Zones: []CatalogEntry{{"z", "Zone"}}, Networks: []CatalogEntry{{"n", "Network"}}, StorageClasses: []StorageClass{{ID: "s", Name: "Storage"}}, InstanceTypes: []InstanceType{testType()}, Images: []string{"ubuntu"}}, Hosts: []CloudHost{{Node: "a", Zone: "z"}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.InstanceTypes[0].MemoryRequestBytes--
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "memory overselling is not supported yet") {
		t.Fatal(err)
	}
}

type inventoryNodes struct {
	mu sync.Mutex
	NodeRepository
	reads []string
	fail  string
}

func (r *inventoryNodes) Get(node string, _ NodeGetOptions) (*Node, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads = append(r.reads, node)
	if node == r.fail {
		return nil, fmt.Errorf("connection lost")
	}
	return testInventory().Node, nil
}

type inventoryVMs struct {
	mu sync.Mutex
	VirtualMachineRepository
	strict []bool
	nodes  []string
}

func (r *inventoryVMs) List(o VirtualMachineListOptions) ([]*VirtualMachine, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.strict = append(r.strict, o.Strict)
	r.nodes = append(r.nodes, o.NodeIds...)
	return []*VirtualMachine{{Id: "inactive", State: StateStopped, VCpus: 2, Memory: NewSize(2, SizeUnitG)}}, nil
}

type inventoryPools struct {
	VolumePoolRepository
	fail bool
}

func (r inventoryPools) List(VolumePoolListOptions) ([]*VolumePool, error) {
	if r.fail {
		return nil, fmt.Errorf("storage lost")
	}
	return []*VolumePool{{Name: "pool", Free: NewSize(100, SizeUnitG)}}, nil
}
func TestCloudInventoryExcludesFailedHostsEntirely(t *testing.T) {
	c := LibvirtCloud{Hosts: []CloudHost{{Node: "one", Zone: "z1"}, {Node: "two", Zone: "z2"}}}
	nodes := &inventoryNodes{}
	vms := &inventoryVMs{}
	s := LibvirtCloudService{Nodes: NewNodeService(nodes), VMs: NewVirtualMachineService(vms), Pools: NewVolumePoolService(inventoryPools{})}
	result, err := s.Inventory(c)
	if err != nil || len(result) != 2 || len(nodes.reads) != 2 || len(vms.strict) != 2 || !vms.strict[0] || !vms.strict[1] {
		t.Fatalf("incomplete inventory: %+v %v", result, err)
	}
	nodes.fail = "two"
	if inv, err := s.Inventory(c); err != nil || len(inv) != 1 || inv[0].Host.Node != "one" || len(inv[0].Machines) == 0 {
		t.Fatal("failed host treated as empty")
	}
	nodes.fail = ""
	s.Pools = NewVolumePoolService(inventoryPools{fail: true})
	if _, err := s.Inventory(c); err == nil {
		t.Fatal("storage failure ignored")
	}
}
func TestStorageAdmissionAggregatesSharedPools(t *testing.T) {
	i := HostInventory{Pools: []*VolumePool{{Name: "same", Free: NewSize(10, SizeUnitG)}}}
	required := map[string]uint64{}
	_ = addStorage(required, "same", 6<<30)
	_ = addStorage(required, "same", 5<<30)
	if storageFits(i, required) == nil {
		t.Fatal("shared pool capacity double used")
	}
	if storageFits(i, map[string]uint64{"missing": 1}) == nil {
		t.Fatal("missing pool accepted")
	}
}

type missingCloudImageBackend struct{ ManagedImageBackend }

func (missingCloudImageBackend) BindImage(node, scope, pool, name string, bytes uint64) (ImageBinding, error) {
	return ImageBinding{Node: node, Scope: scope, Pool: pool, PoolID: "id", Name: name, Path: "/pool/source"}, nil
}
func (missingCloudImageBackend) InspectImage(ImageBinding) (*Volume, string, error) {
	return nil, "", ErrNotFound
}

type missingCloudArtifacts struct{}

func (missingCloudArtifacts) Get(string) (ImageArtifact, error) {
	return ImageArtifact{}, ErrArtifactNotFound
}
func (missingCloudArtifacts) Put(string, ImageArtifact) error {
	return fmt.Errorf("unexpected mutation")
}

type cloudImageVMBackend struct{ provisioningVMs }

func (cloudImageVMBackend) Capabilities(node string, arch Arch) (VirtualMachineCapabilities, error) {
	return VirtualMachineCapabilities{Arch: arch, MaxVCPUs: 16, DiskBuses: []DeviceBus{DeviceBusVirtio}, NICModels: []string{"virtio"}, Graphics: []GraphicType{GraphicTypeVnc}, VideoModels: []VideoModel{VideoModelNone}}, nil
}
func TestMissingRetrievableImageCanBePlacedAndSharesStorageBudget(t *testing.T) {
	image := Image{CloudID: "c", ID: "image", Arch: ArchAmd64, Defaults: ImageDefaults{Initialization: "none"}, Download: &ImageDownload{URL: "https://example.org/source", SHA256: strings.Repeat("a", 64), Format: VolumeFormatRaw, SizeBytes: 32 << 20}}
	images := NewImageService(pinnedImages{image})
	images.Preflight = true
	images.ManagedSources = NewManagedImageService(missingCloudImageBackend{}, missingCloudArtifacts{}, map[string]ImageBinding{"a": {Scope: "a", Pool: "pool"}}, ImageTransferLimits{MaxBytes: 1 << 30})
	volumes := &provisioningVolumes{failAt: -1}
	manager := NewVirtualMachineManager(NewVirtualMachineService(&cloudImageVMBackend{}), NewVolumeService(volumes), nil, nil, images)
	s := LibvirtCloudService{Scheduler: singleHostScheduler{}, Manager: manager, Volumes: manager.volumes}
	host := CloudHost{Node: "a", Zone: "z", Networks: map[string]NetworkBinding{"lan": {Network: "net"}}, Storage: map[string]StorageBinding{"fast": {Pool: "pool", Format: VolumeFormatRaw}}}
	cloud := LibvirtCloud{Cloud: Cloud{ID: "c", StorageClasses: []StorageClass{{ID: "fast"}}, InstanceTypes: []InstanceType{testType()}}, Hosts: []CloudHost{host}}
	i := testInventory()
	i.Host = host
	i.Node.CpuArch = ArchAmd64
	i.Pools = []*VolumePool{{Name: "pool", Free: NewSize(100, SizeUnitG)}}
	spec := MachineCreateSpec{MachineCreateOptions: MachineCreateOptions{Name: "new", Image: "image", InstanceType: "small", Zone: "z", Interfaces: []InterfaceSpec{{Network: "lan"}}, StorageClass: "fast"}}
	command, err := s.ResolveCreate(cloud, spec, images, []HostInventory{i})
	if err != nil || command.Node != "a" || len(volumes.created) != 0 {
		t.Fatalf("missing downloadable image rejected or provisioned early: %+v %v", command, err)
	}
	i.Pools[0].Free = NewSize(testType().BootDiskBytes, SizeUnitB)
	if _, err := s.ResolveCreate(cloud, spec, images, []HostInventory{i}); err == nil {
		t.Fatal("image preparation space was not included alongside the boot disk")
	}

	// Compressed download bytes must not replace the extracted storage budget.
	image.Download.ArchiveFormat = "tar.gz"
	image.Download.ArchiveMember = "disk.raw"
	image.Download.ExtractedSizeBytes = 64 << 20
	for _, hint := range []uint64{64 << 20, 0} {
		image.Download.ExtractedSizeBytes = hint
		archived := images.Snapshot([]Image{image}, nil, true)
		needed := hint
		if needed == 0 {
			needed = images.ManagedSources.limits.MaxBytes
		}
		for _, enough := range []bool{false, true} {
			free := testType().BootDiskBytes + needed
			if !enough {
				free--
			}
			i.Pools[0].Free = NewSize(free, SizeUnitB)
			_, err := s.ResolveCreate(cloud, spec, archived, []HostInventory{i})
			if (err == nil) != enough {
				t.Fatalf("archive storage hint=%d free=%d: %v", hint, free, err)
			}
		}
	}
}

type hiddenCloudVolume struct{ VolumeRepository }

func (hiddenCloudVolume) Get(path, node string) (*Volume, error) {
	return &Volume{Path: path, NodeId: node, Metadata: VolumeMetadata{Hidden: true, Protected: true}}, nil
}
func TestHiddenSourcePoliciesPrecedeOwnershipChecks(t *testing.T) {
	volumes := NewVolumeService(hiddenCloudVolume{})
	h := CommandHandler{Volumes: volumes}
	if err := h.checkCloudMutation("volume.delete", &InfrastructureCommand{CloudID: "cloud", Node: "host", Path: "/private"}); err != ErrVolumeNotFound {
		t.Fatalf("hidden source exposed through ownership check: %v", err)
	}
	if err := volumes.Resize("/private", "host", NewSize(2, SizeUnitG)); err != ErrVolumeNotFound {
		t.Fatal(err)
	}
}

type ownershipMemory map[string]VolumeOwnership

func (m ownershipMemory) Get(key string) (VolumeOwnership, error) {
	o, ok := m[key]
	if !ok {
		return o, ErrNotFound
	}
	return o, nil
}
func (m ownershipMemory) Put(key string, o VolumeOwnership) error { m[key] = o; return nil }

func (m ownershipMemory) PutAll(records map[string]VolumeOwnership) error {
	for key, record := range records {
		m[key] = record
	}
	return nil
}

type recyclableVolume struct {
	VolumeRepository
	volume  Volume
	deleted bool
}

func (r *recyclableVolume) Get(string, string) (*Volume, error) { v := r.volume; return &v, nil }
func (r *recyclableVolume) Delete(string, string) error         { r.deleted = true; return nil }
func TestDeletedVolumeDoesNotTransferOwnershipToRecreatedPath(t *testing.T) {
	backend := &recyclableVolume{volume: Volume{NodeId: "host", Path: "/disk", Pool: "pool", Identity: "pool-uuid/path-key"}}
	s := NewVolumeService(backend)
	s.Ownership = ownershipMemory{}
	if err := s.recordOwnership(&backend.volume, "cloud", "class"); err != nil {
		t.Fatal(err)
	}
	if !s.Owned(&backend.volume) {
		t.Fatal("confirmed creation was not owned")
	}
	if err := s.Delete("/disk", "host"); err != nil {
		t.Fatal(err)
	}
	if !backend.deleted || s.Owned(&backend.volume) {
		t.Fatal("recreated backend path inherited deleted disk ownership")
	}
}

// Storage planning fixtures use a single eligible host. Physical admission and
// scoring are exercised in the libvirt placement package.
type singleHostScheduler struct{}

func (singleHostScheduler) Fit(i HostInventory, _ InstanceType, _ string) (PlacementCandidate, error) {
	return PlacementCandidate{Inventory: i}, nil
}
func (singleHostScheduler) Choose(c []PlacementCandidate) (CloudHost, error) {
	if len(c) != 1 {
		return CloudHost{}, ErrUnavailable
	}
	return c[0].Inventory.Host, nil
}
