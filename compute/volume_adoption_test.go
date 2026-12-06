package compute

import (
	"context"
	"errors"
	"slices"
	"subuk/vmango/tasks"
	"testing"
)

func TestVolumeAdoptionRevalidatesAcceptedTarget(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*Volume, *scopedTestAssignments)
		want   error
	}{
		{"identity", func(v *Volume, _ *scopedTestAssignments) { v.Identity = "replacement" }, ErrConflict},
		{"attached", func(v *Volume, _ *scopedTestAssignments) { v.AttachedTo = "vm" }, ErrConflict},
		{"protected", func(v *Volume, _ *scopedTestAssignments) { v.Metadata.Protected = true }, ErrConflict},
		{"hidden", func(v *Volume, _ *scopedTestAssignments) { v.Metadata.Hidden = true }, ErrVolumeNotFound},
		{"private", func(v *Volume, a *scopedTestAssignments) {
			a.records[v.Path] = VolumeAssignment{NamespaceID: "a", OwnerVM: "vm"}
		}, ErrVolumeNotFound},
		{"other namespace", func(v *Volume, a *scopedTestAssignments) { a.records[v.Path] = VolumeAssignment{NamespaceID: "b"} }, ErrNotFound},
		{"unassigned", func(v *Volume, a *scopedTestAssignments) { delete(a.records, v.Path) }, ErrNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			w, _, raw, assignments := scopedFixture(t)
			h := &CommandHandler{Workloads: w, Volumes: w.Libvirt.Volumes, Clouds: w.Libvirt, Scopes: w.Scopes}
			store := ownershipMemory{}
			h.Volumes.Ownership = store
			cmd := NewCommand("volume.adopt", InfrastructureCommand{CloudID: "cloud", NamespaceID: "a", Node: "node", Path: "/pool/a"})
			prepared, err := h.Prepare(cmd)
			if err != nil {
				t.Fatal(err)
			}
			test.change(raw.volumes["/pool/a"], assignments)
			if err := h.Execute(context.Background(), prepared, nil); !errors.Is(err, test.want) {
				t.Fatalf("changed target: got %v, want %v", err, test.want)
			}
			if test.name != "identity" {
				if _, err := h.Prepare(cmd); !errors.Is(err, test.want) {
					t.Fatalf("new submission: got %v, want %v", err, test.want)
				}
			}
			if len(store) != 0 || raw.mutations != 0 {
				t.Fatal("ineligible adoption changed storage")
			}
		})
	}
}

func TestAdoptionRejectsReferencedAndLiveAttachedVolumes(t *testing.T) {
	repo := safetyFixture()
	repo.state.Attachments = map[string][]string{"/live-iso": {"vm"}}
	s := NewVolumeService(repo)
	s.Ownership = ownershipMemory{}
	for _, path := range []string{"/base", "/alias", "/live-iso"} {
		if _, err := s.adoptableVolume("node", path, repo.source.Identity); !errors.Is(err, ErrConflict) {
			t.Fatalf("adopting %s: %v", path, err)
		}
	}
	repo.scanErr = ErrUnavailable
	if _, err := s.adoptableVolume("node", "/free", repo.source.Identity); !errors.Is(err, ErrUnavailable) {
		t.Fatal("incomplete scan allowed adoption", err)
	}
}

func TestVolumeCleanupRequiresManagedAttachmentAndOwnership(t *testing.T) {
	w, _, raw, _ := scopedFixture(t)
	h := CommandHandler{Volumes: w.Libvirt.Volumes, Clouds: w.Libvirt}
	h.Volumes.Ownership = ownershipMemory{}
	if err := h.Volumes.recordOwnership(raw.volumes["/pool/a"], "cloud", "class"); err != nil {
		t.Fatal(err)
	}
	cmd := InfrastructureCommand{Node: "node", Disks: []*VirtualMachineAttachedVolume{
		{Path: "/pool/a", Managed: true}, {Path: "/pool/b", Managed: true},
		{Path: "/shared", Managed: true}, {Path: "/shared", Managed: false},
	}}
	paths, retained, err := h.planVolumeCleanup(cmd)
	if err != nil || len(paths)+len(retained) != 0 {
		t.Fatalf("unexpected default cleanup: %v %v %v", paths, retained, err)
	}
	cmd.DeleteVolumes = true
	paths, retained, err = h.planVolumeCleanup(cmd)
	want := []tasks.RetainedVolume{
		{VolumeID: (VolumeAddress{Host: "node", Path: "/pool/b"}).ID(), Reason: "volume_not_owned"},
		{VolumeID: (VolumeAddress{Host: "node", Path: "/shared"}).ID(), Reason: "unmanaged_attachment"},
	}
	if err != nil || !slices.Equal(paths, []string{"/pool/a"}) || !slices.Equal(retained, want) {
		t.Fatalf("unexpected cleanup: %v %v %v", paths, retained, err)
	}
}

type unreadableOwnership struct{ ownershipMemory }

func (unreadableOwnership) Get(string) (VolumeOwnership, error) {
	return VolumeOwnership{}, errors.New("unreadable store")
}

func TestUnavailableOwnershipPreventsAdoptionAndCleanup(t *testing.T) {
	w, _, _, _ := scopedFixture(t)
	h := CommandHandler{Volumes: w.Libvirt.Volumes, Clouds: w.Libvirt}
	h.Volumes.Ownership = unreadableOwnership{ownershipMemory{}}
	cmd := InfrastructureCommand{Node: "node", DeleteVolumes: true, Disks: []*VirtualMachineAttachedVolume{{Path: "/pool/a", Managed: true}}}
	if _, _, err := h.planVolumeCleanup(cmd); !errors.Is(err, ErrUnavailable) {
		t.Fatal("ownership read failure treated as a retained disk", err)
	}
	if _, err := h.Volumes.adoptableVolume("node", "/pool/a", "a"); !errors.Is(err, ErrUnavailable) {
		t.Fatal("ownership read failure allowed adoption", err)
	}
	if err := h.Volumes.Delete("/pool/a", "node"); !errors.Is(err, ErrUnavailable) {
		t.Fatal("ownership read failure reported as missing ownership", err)
	}
}

func TestMachineAdoptionValidatesAllVolumesBeforeClaimingAny(t *testing.T) {
	w, _, raw, assignments := scopedFixture(t)
	h := CommandHandler{Volumes: w.Libvirt.Volumes, Workloads: w}
	for _, path := range []string{"/pool/a", "/pool/b"} {
		assignments.records[path] = VolumeAssignment{NamespaceID: "a"}
	}
	store := ownershipMemory{}
	h.Volumes.Ownership = store
	vm := &VirtualMachine{Id: "vm", NodeId: "node", Volumes: []*VirtualMachineAttachedVolume{{Path: "/pool/a"}, {Path: "/pool/b"}}}
	scan := &safetyVolumes{state: StorageDependencyState{Attachments: map[string][]string{"/pool/a": {"vm"}, "/pool/b": {"vm"}}}}
	h.Volumes.Dependencies = scan
	c := InfrastructureCommand{CloudID: "cloud", NamespaceID: "a"}
	plan, err := h.machineVolumePlan(vm, c)
	if err != nil || len(plan.claims) != 2 || len(store) != 0 {
		t.Fatal("preparing machine adoption", plan, err)
	}
	if err := h.Volumes.recordOwnership(raw.volumes["/pool/a"], "cloud", "standard"); err != nil {
		t.Fatal(err)
	}
	plan, err = h.machineVolumePlan(vm, c)
	if err != nil || len(plan.claims) != 1 || plan.claims[ownershipKey("node", "/pool/b")].Identity != "b" {
		t.Fatal("existing ownership changed", plan, err)
	}
	for _, test := range []struct {
		name    string
		change  func()
		restore func()
		want    error
	}{
		{"shared read-only media", func() { scan.state.Attachments["/pool/b"] = []string{"vm", "other"} }, func() { scan.state.Attachments["/pool/b"] = []string{"vm"} }, ErrConflict},
		{"live-only disk", func() { scan.state.Attachments["/live"] = []string{"vm"} }, func() { delete(scan.state.Attachments, "/live") }, ErrConflict},
		{"unconfirmed disk", func() { delete(scan.state.Attachments, "/pool/b") }, func() { scan.state.Attachments["/pool/b"] = []string{"vm"} }, ErrConflict},
		{"dependent copy", func() { scan.state.Dependencies = []VolumeDependency{{BasePath: "/pool/b", DependentPath: "/other"}} }, func() { scan.state.Dependencies = nil }, ErrConflict},
		{"protected", func() { raw.volumes["/pool/b"].Metadata.Protected = true }, func() { raw.volumes["/pool/b"].Metadata.Protected = false }, ErrConflict},
		{"hidden", func() { raw.volumes["/pool/b"].Metadata.Hidden = true }, func() { raw.volumes["/pool/b"].Metadata.Hidden = false }, ErrVolumeNotFound},
		{"other namespace", func() { assignments.records["/pool/b"] = VolumeAssignment{NamespaceID: "b"} }, func() { assignments.records["/pool/b"] = VolumeAssignment{NamespaceID: "a"} }, ErrNotFound},
		{"incomplete inventory", func() { scan.scanErr = ErrUnavailable }, func() { scan.scanErr = nil }, ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.change()
			defer test.restore()
			if _, err := h.machineVolumePlan(vm, c); !errors.Is(err, test.want) {
				t.Fatalf("got %v, want %v", err, test.want)
			}
			if len(store) != 1 || store[ownershipKey("node", "/pool/a")].StorageClass != "standard" {
				t.Fatal("failed validation modified ownership")
			}
		})
	}
}
