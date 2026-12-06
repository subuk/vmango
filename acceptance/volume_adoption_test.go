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
func testExternalVolumeAdoption(t *testing.T, root, pool, vm string, vir func(...string) string, request func(string, string, any, int) []byte, command func(string, string, any) []byte) {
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
		id := (compute.VolumeAddress{Host: "acceptance", Path: path}).ID()
		expected[id] = path
		command("POST", volumes+id+"/assign", nil)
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
	command("POST", machine+"/adopt", map[string]string{"hardware_profile": "boot", "config_drive": configTarget})
	for id := range expected {
		request("POST", volumes+id+"/adopt", nil, 409)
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
	for _, retained := range task.RetainedVolumes {
		path, ok := expected[retained.VolumeID]
		if !ok || retained.Reason != "unmanaged_attachment" {
			t.Fatalf("unexpected retained volume: %+v", retained)
		}
		volume := volumes + retained.VolumeID
		if body := request("DELETE", volume, nil, 409); !strings.Contains(string(body), "does not own") {
			t.Fatalf("missing ownership explanation: %s", body)
		}
		command("POST", volume+"/adopt", nil)
		var detail struct{ Owned bool }
		if err := json.Unmarshal(request("GET", volume, nil, 200), &detail); err != nil || !detail.Owned {
			t.Fatal("adopted volume does not report ownership", err)
		}
		command("DELETE", volume, nil)
		request("GET", volume, nil, 404)
		if slices.Contains(strings.Fields(vir("vol-list", "--pool", pool)), path) {
			t.Fatalf("deleted volume still present in libvirt: %s", path)
		}
		delete(expected, retained.VolumeID)
	}
	if len(expected) != 0 {
		t.Fatalf("task omitted retained volumes: %v", expected)
	}
	t.Log("adopted VM retained both external volumes and explicit volume adoption enabled API cleanup")
}
