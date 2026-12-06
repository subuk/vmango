package filesystem

import (
	"path/filepath"
	"subuk/vmango/compute"
	"testing"
)

func TestVolumeOwnershipSurvivesRestartAndRevocation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ownership")
	repo, err := NewVolumeOwnershipRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if repo != nil {
			repo.Close()
		}
	})
	if second, err := NewVolumeOwnershipRepository(dir); err == nil {
		second.Close()
		t.Fatal("another writer acquired the ownership store")
	}
	key := "host\x00/pool/disk"
	owned := compute.VolumeOwnership{Cloud: "local", StorageClass: "standard", Node: "host", Path: "/pool/disk", Pool: "pool", Identity: "backend-volume"}
	if err = repo.Put(key, owned); err != nil {
		t.Fatal(err)
	}
	adopted := map[string]compute.VolumeOwnership{}
	for _, path := range []string{"/pool/root", "/pool/config.iso"} {
		adopted[compute.VolumePolicyKey("host", path)] = compute.VolumeOwnership{
			Cloud: "local", Node: "host", Pool: "pool", Path: path, Identity: "id-" + path,
		}
	}
	if err := repo.PutAll(adopted); err != nil {
		t.Fatal(err)
	}
	reopen := func() {
		t.Helper()
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
		repo, err = NewVolumeOwnershipRepository(dir)
		if err != nil {
			t.Fatal(err)
		}
	}
	reopen()
	if got, err := repo.Get(key); err != nil || got != owned {
		t.Fatalf("ownership after restart: %+v, %v", got, err)
	}
	for k, want := range adopted {
		if got, err := repo.Get(k); err != nil || got != want {
			t.Fatalf("adopted volume %q after restart: %+v, %v", k, got, err)
		}
	}
	if err = repo.Put(key, compute.VolumeOwnership{}); err != nil {
		t.Fatal(err)
	}
	reopen()
	if got, err := repo.Get(key); err != nil || got != (compute.VolumeOwnership{}) {
		t.Fatalf("revoked ownership returned after restart: %+v, %v", got, err)
	}
}
