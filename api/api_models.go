package api

import (
	"encoding/json"
	"sort"
	"subuk/vmango/compute"
	"subuk/vmango/libvirt/hardware"
)

type APIDiskFields = apiDisk

type apiReadDisk struct {
	APIDiskFields
	DeviceID string `json:"device_id,omitempty"`
	Source   string `json:"source,omitempty"`
	Format   string `json:"format,omitempty"`
	Purpose  string `json:"purpose,omitempty"`
	Managed  bool   `json:"managed"`
}

type apiDisk struct {
	VolumeID string `json:"volume_id" minLength:"1" doc:"Compound host/path volume identifier returned by cloud discovery."`
	Alias    string `json:"alias,omitempty"`
	Device   string `json:"device,omitempty" enum:"disk,cdrom" default:"disk"`
	Bus      string `json:"bus,omitempty" enum:"virtio,scsi,ide,sata"`
}

type apiInterface struct {
	Network string `json:"network" minLength:"1"`
	MAC     string `json:"mac,omitempty"`
}

type apiReadInterface struct {
	DeviceID    string                  `json:"device_id,omitempty"`
	Binding     *compute.NetworkBinding `json:"binding,omitempty"`
	Managed     bool                    `json:"managed"`
	Network     string                  `json:"network"`
	MAC         string                  `json:"mac,omitempty"`
	Model       string                  `json:"model,omitempty"`
	VLAN        uint                    `json:"vlan,omitempty"`
	IPAddresses []string                `json:"ip_addresses" nullable:"false"`
}
type apiVCPUPin struct {
	VCPU     uint   `json:"vcpu"`
	HostCPUs []uint `json:"host_cpus" nullable:"false"`
}
type apiCPUPinning struct {
	_        struct{}     `nullable:"true"`
	Emulator []uint       `json:"emulator" nullable:"false"`
	VCPUs    []apiVCPUPin `json:"vcpus" nullable:"false"`
}
type apiConfiguredKey struct {
	Fingerprint string `json:"fingerprint"`
	Comment     string `json:"comment"`
}

type apiLibvirtMachineHardware struct {
	Presentation      *hardware.PresentationObservation `json:"presentation,omitempty"`
	Storage           *hardware.StorageObservation      `json:"storage,omitempty"`
	Firmware          *hardware.FirmwareBinding         `json:"firmware,omitempty"`
	CPU               *hardware.CPUObservation          `json:"cpu,omitempty"`
	SimpleCPUTopology bool                              `json:"simple_cpu_topology"`
	GuestSystem       *hardware.GuestSystemObservation  `json:"guest_system,omitempty"`
	Applied           hardware.PlatformBinding          `json:"applied"`
	Profile           hardware.Profile                  `json:"profile"`
	Version           int                               `json:"version"`
	Devices           []hardware.Device                 `json:"devices" nullable:"false"`
}
type apiVM struct {
	LibvirtObserved    *hardware.ObservedHardware `json:"libvirt_observed,omitempty"`
	LibvirtHardware    *apiLibvirtMachineHardware `json:"libvirt_hardware,omitempty"`
	AdoptionRequired   bool                       `json:"adoption_required,omitempty"`
	NamespaceID        compute.NamespaceID        `json:"namespace_id,omitempty"`
	BackendName        string                     `json:"backend_name,omitempty"`
	Cloud              string                     `json:"cloud"`
	Zone               string                     `json:"zone"`
	InstanceType       string                     `json:"instance_type"`
	Image              string                     `json:"image"`
	Managed            bool                       `json:"managed"`
	MemoryRequestBytes uint64                     `json:"memory_request_bytes"`

	Node           string              `json:"node"`
	ID             string              `json:"id"`
	Name           string              `json:"name"`
	Arch           string              `json:"arch"`
	State          string              `json:"state" enum:"unknown,stopped,running"`
	VCPUs          int                 `json:"vcpus"`
	MemoryBytes    uint64              `json:"memory_bytes"`
	Firmware       string              `json:"firmware"`
	DiskController string              `json:"disk_controller"`
	GuestAgent     bool                `json:"guest_agent"`
	Autostart      bool                `json:"autostart"`
	Hugepages      bool                `json:"hugepages"`
	Graphics       string              `json:"graphics"`
	VideoModel     string              `json:"video_model"`
	Disks          []apiReadDisk       `json:"disks" nullable:"false"`
	Interfaces     []apiReadInterface  `json:"interfaces" nullable:"false"`
	GraphicsListen string              `json:"graphics_listen"`
	CPUPinning     *apiCPUPinning      `json:"cpu_pinning"`
	ConfiguredKeys *[]apiConfiguredKey `json:"configured_keys" doc:"Null means unavailable; an empty array means a known empty key configuration."`
	IPAddresses    []string            `json:"ip_addresses" nullable:"false"`
}

// Detail DTOs are separate from lightweight list rows: supplemental choices are
// discovered only for detail reads, and null denotes unavailable discovery.
type apiMachineCatalog struct {
	_              struct{}               `nullable:"true"`
	Networks       []compute.CatalogEntry `json:"networks" nullable:"false"`
	StorageClasses []compute.StorageClass `json:"storage_classes" nullable:"false"`
}
type APIVMFields = apiVM
type APIVolumeFields = apiVolume

type apiVMDetail struct {
	APIVMFields
	Catalog *apiMachineCatalog `json:"catalog"`
}
type apiVolumeCatalog struct {
	_              struct{}               `nullable:"true"`
	StorageClasses []compute.StorageClass `json:"storage_classes" nullable:"false"`
}
type apiVolumeDetail struct {
	APIVolumeFields
	Catalog *apiVolumeCatalog `json:"catalog"`
}

func vmDTO(kind string, vm *compute.VirtualMachine) apiVM {
	v := apiVM{Node: vm.NodeId, ID: vm.Id, Name: vm.Name, Arch: vm.Arch.String(), State: vm.State.String(), VCPUs: vm.VCpus, MemoryBytes: vm.Memory.Bytes(), Firmware: vm.Firmware, DiskController: vm.DiskController, GuestAgent: vm.GuestAgent, Autostart: vm.Autostart, Hugepages: vm.Hugepages, Graphics: vm.Graphic.Type.String(), GraphicsListen: vm.Graphic.Listen, VideoModel: vm.VideoModel.String(), Disks: []apiReadDisk{}, Interfaces: []apiReadInterface{}, IPAddresses: vm.IpAddressList()}
	if kind == compute.LibvirtBackendKind {
		if plan, err := hardware.DecodePlan(vm.AppliedPolicy); err == nil {
			v.LibvirtHardware = &apiLibvirtMachineHardware{Presentation: plan.Presentation, Storage: plan.Storage, Firmware: plan.Firmware, Profile: plan.Profile, Version: plan.Version, Devices: plan.Devices, Applied: plan.Platform(), GuestSystem: plan.GuestSystem, CPU: plan.CPU, SimpleCPUTopology: plan.SimpleCPUTopology}
		}
		if len(vm.ObservedBackend) > 0 {
			var observed hardware.ObservedHardware
			if json.Unmarshal(vm.ObservedBackend, &observed) == nil {
				v.LibvirtObserved = &observed
			}
		}
	}
	if vm.Cpupin != nil {
		v.CPUPinning = &apiCPUPinning{Emulator: append([]uint{}, vm.Cpupin.Emulator...), VCPUs: []apiVCPUPin{}}
		for id, cpus := range vm.Cpupin.Vcpus {
			v.CPUPinning.VCPUs = append(v.CPUPinning.VCPUs, apiVCPUPin{id, append([]uint{}, cpus...)})
		}
		sort.Slice(v.CPUPinning.VCPUs, func(i, j int) bool { return v.CPUPinning.VCPUs[i].VCPU < v.CPUPinning.VCPUs[j].VCPU })
	}
	if vm.Config != nil {
		keys := []apiConfiguredKey{}
		for _, k := range vm.Config.Keys {
			keys = append(keys, apiConfiguredKey{k.Fingerprint, k.Comment})
		}
		v.ConfiguredKeys = &keys
	}
	for _, d := range vm.Volumes {
		v.Disks = append(v.Disks, apiReadDisk{APIDiskFields: apiDisk{VolumeID: volumeID(vm.NodeId, d.Path), Alias: d.Alias, Device: d.DeviceType.String(), Bus: d.DeviceBus.String()}, DeviceID: d.DeviceID, Source: d.Path, Format: d.Format, Purpose: d.Purpose, Managed: d.Managed})
	}
	for _, n := range vm.Interfaces {
		logical := n.LogicalNetwork
		if logical == "" {
			logical = n.NetworkName
		}
		v.Interfaces = append(v.Interfaces, apiReadInterface{Network: logical, MAC: n.Mac, Model: n.Model, VLAN: n.AccessVlan, IPAddresses: append([]string{}, n.IpAddressList...), DeviceID: n.DeviceID, Binding: n.Binding, Managed: n.Managed})
	}
	return v
}

func volumeID(node, path string) string { return (compute.VolumeAddress{Host: node, Path: path}).ID() }
func (d apiDisk) domain(path string) *compute.VirtualMachineAttachedVolume {
	return &compute.VirtualMachineAttachedVolume{Path: path, Alias: d.Alias, DeviceType: compute.NewDeviceType(d.Device), DeviceBus: compute.NewDeviceBus(d.Bus)}
}
func (n apiInterface) domain() *compute.VirtualMachineAttachedInterface {
	return &compute.VirtualMachineAttachedInterface{NetworkName: n.Network, Mac: n.MAC}
}

type apiVolume struct {
	NamespaceID  compute.NamespaceID `json:"namespace_id,omitempty"`
	BackendName  string              `json:"backend_name,omitempty"`
	Cloud        string              `json:"cloud"`
	Zone         string              `json:"zone"`
	StorageClass string              `json:"storage_class"`
	Owned        bool                `json:"owned"`

	ID         string            `json:"id"`
	Node       string            `json:"node"`
	Name       string            `json:"name"`
	Pool       string            `json:"pool"`
	SizeBytes  uint64            `json:"size_bytes"`
	Format     string            `json:"format"`
	AttachedTo string            `json:"attached_to,omitempty"`
	Protected  bool              `json:"protected"`
	CloneMode  compute.CloneMode `json:"clone_mode" enum:"copy,overlay" doc:"Observed disk dependency, independent of current storage class policy."`
}

func volumeDTO(v *compute.Volume) apiVolume {
	mode := compute.CloneModeCopy
	if v.BackingStore != nil {
		mode = compute.CloneModeOverlay
	}
	return apiVolume{CloneMode: mode, ID: volumeID(v.NodeId, v.Path), Node: v.NodeId, Name: v.Name, Pool: v.Pool, SizeBytes: v.Size.Bytes(), Format: v.Format.String(), AttachedTo: v.AttachedTo, Protected: v.Metadata.Protected}
}

type apiImageDefaults struct {
	Firmware       string `json:"firmware,omitempty" enum:"auto,bios,efi"`
	DiskBus        string `json:"disk_bus,omitempty" enum:"virtio,scsi,ide,sata"`
	DiskController string `json:"disk_controller,omitempty" enum:"virtio-scsi,lsilogic,lsisas1068,vmpvscsi"`
	NICModel       string `json:"nic_model,omitempty" enum:"virtio,e1000,rtl8139"`
	Graphics       string `json:"graphics" enum:"none,vnc,spice"`
	VideoModel     string `json:"video_model" enum:"none,cirrus,qxl,virtio,vmvga"`
	GuestAgent     *bool  `json:"guest_agent,omitempty"`
	Initialization string `json:"initialization,omitempty" enum:"none,nocloud,openstack"`
}

func (e *Environ) machineDTO(cloudID string, vm *compute.VirtualMachine) apiVM {
	configured, _ := e.backends.Get(cloudID)
	d := vmDTO(configured.Kind, vm)
	d.NamespaceID, d.BackendName = vm.NamespaceID, vm.Name
	if vm.Label != "" {
		d.Name = vm.Label
	}
	libvirt := configured.Kind == compute.LibvirtBackendKind
	d.Managed = !libvirt || vm.Metadata != nil
	if libvirt && e.vms != nil {
		if backend, ok := e.vms.VirtualMachineRepository.(compute.BackendMachineRepository); ok && backend.ValidateAppliedPolicy(vm) != nil {
			d.Managed = false
		}
	}
	d.AdoptionRequired = !d.Managed
	if vm.Metadata != nil {
		m := vm.Metadata
		d.Zone = m.Zone
		d.InstanceType = m.InstanceType
		d.Image = m.Image
		d.MemoryRequestBytes = m.MemoryRequestBytes
	} else {
		d.MemoryRequestBytes = vm.Memory.Bytes()
	}
	d.Cloud = cloudID
	// Resource routes follow the host's current cloud and zone; allocation
	// metadata remains an applied snapshot and may predate catalog changes.
	if libvirt && e.clouds != nil {
		if _, h, err := e.clouds.ForHost(cloudID, vm.NodeId); err == nil {
			d.Zone = h.Zone
		}
	}
	return d
}
func (e *Environ) volumeDTO(v *compute.Volume) apiVolume {
	d := volumeDTO(v)
	d.NamespaceID, d.BackendName = v.NamespaceID, v.Name
	if v.Label != "" {
		d.Name = v.Label
	}
	if e.clouds == nil {
		d.Owned = true
		return d
	}
	d.Owned = e.volumes.Owned(v)
	if o, ok := e.volumes.OwnershipFor(v); ok {
		d.Cloud = o.Cloud
		d.StorageClass = o.StorageClass
	}
	if c, h, err := e.clouds.ForNode(v.NodeId); err == nil {
		d.Cloud = c.ID
		d.Zone = h.Zone
	}
	return d
}
