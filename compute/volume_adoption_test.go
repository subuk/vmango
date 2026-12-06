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
	repo.state.AttachedPaths = map[string]bool{"/live-iso": true}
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
