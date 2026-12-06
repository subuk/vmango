//go:build acceptance

package acceptance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"libvirt.org/go/libvirtxml"
	"subuk/vmango/compute"
	"subuk/vmango/tasks"
)

// Replace the disposable stopped VM's disks with external volumes in the run's
// private pool. The config-drive copy contains real initialization data.
func testExternalVolumeAdoption(t *testing.T, root, pool, vm, otherVM string, vir func(...string) string, request func(string, string, any, int) []byte, command func(string, string, any) []byte) {
	t.Helper()
	const volumes = "/api/v1/clouds/acceptance/volumes/"
	machine := "/api/v1/clouds/acceptance/machines/" + vm
	vir("metadata", vm, "--config", "--uri", "https://vmango.org/xmlns/scheduler/1", "--remove")
	var domain libvirtxml.Domain
	if err := domain.Unmarshal(vir("dumpxml", vm, "--inactive")); err != nil {
		t.Fatal(err)
	}
	if len(domain.Devices.Disks) != 2 {
		t.Fatal("expected a root disk and a config drive")
	}
	expected := map[string]string{}
	configTarget := ""
	var isoPath string
	for i := range domain.Devices.Disks {
		d := &domain.Devices.Disks[i]
		name := "external-root.qcow2"
		if d.Alias != nil && d.Alias.Name == "ua-configdrive" {
			name = "external-config.iso"
			configTarget = d.Target.Dev
			copyPath := filepath.Join(root, name)
			vir("vol-download", "--pool", pool, d.Source.File.File, copyPath)
			vir("vol-create-as", pool, name, "8M", "--format", "raw")
			vir("vol-upload", "--pool", pool, name, copyPath)
		} else {
			vir("vol-create-as", pool, name, "8M", "--format", "qcow2")
		}
		path := strings.TrimSpace(vir("vol-path", "--pool", pool, name))
		d.Source.File.File = path
		if d.Target.Dev == configTarget {
			isoPath = path
		}
		id := (compute.VolumeAddress{Host: "acceptance", Path: path}).ID()
		expected[id] = path
	}
	if configTarget == "" {
		t.Fatal("missing external config drive")
	}
	xml, err := domain.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	definition := filepath.Join(root, "external-machine.xml")
	if err := os.WriteFile(definition, []byte(xml), 0600); err != nil {
		t.Fatal(err)
	}
	vir("define", definition)
	adoption := map[string]string{"hardware_profile": "boot", "config_drive": configTarget}
	// The second disposable VM belongs to another namespace. Read-only sharing
	// still blocks adoption of the entire disk set.
	vir("attach-disk", otherVM, isoPath, "vdz", "--targetbus", "virtio", "--mode", "readonly", "--config")
	request("POST", machine+"/adopt", adoption, 409)
	for id := range expected {
		var detail struct{ Owned bool }
		if err := json.Unmarshal(request("GET", "/api/v1/administration/clouds/acceptance/volumes/"+id, nil, 200), &detail); err != nil || detail.Owned {
			t.Fatalf("rejected adoption claimed a disk: %s (%v)", id, err)
		}
	}
	vir("detach-disk", otherVM, "vdz", "--config")
	command("POST", machine+"/adopt", adoption)
	for id := range expected {
		var detail struct{ Owned bool }
		if err := json.Unmarshal(request("GET", volumes+id, nil, 200), &detail); err != nil || !detail.Owned {
			t.Fatalf("machine adoption did not own volume %s: %v", id, err)
		}
	}
	var accepted struct {
		StatusURL string `json:"status_url"`
	}
	if err := json.Unmarshal(command("DELETE", machine+"?delete_volumes=true", nil), &accepted); err != nil {
		t.Fatal(err)
	}
	var task tasks.Task
	if err := json.Unmarshal(request("GET", accepted.StatusURL, nil, 200), &task); err != nil {
		t.Fatal(err)
	}
	if len(task.RetainedVolumes) != 0 {
		t.Fatalf("adopted volumes retained: %+v", task.RetainedVolumes)
	}
	listing := strings.Fields(vir("vol-list", "--pool", pool))
	for id, path := range expected {
		request("GET", volumes+id, nil, 404)
		if slices.Contains(listing, path) {
			t.Fatalf("adopted volume still present in libvirt: %s", path)
		}
	}
	t.Log("one machine adoption claimed the external root and config drive, and explicit VM deletion removed both")
}
