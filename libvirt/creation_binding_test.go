package libvirt

import (
	libvirtxml "libvirt.org/go/libvirtxml"
	"net/url"
	"strings"
	"subuk/vmango/compute"
	"testing"
)

func TestCreationBindingUsesLoopbackListener(t *testing.T) {
	repo := &VirtualMachineRepository{settings: map[string]NodeSettings{"host": {}}}
	binding, err := repo.SnapshotCreationBinding("host")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(binding), `"GraphicsListen":`) {
		t.Fatalf("snapshot contains obsolete graphics listener: %s", binding)
	}
	for _, raw := range [][]byte{binding, []byte(`{"GraphicsListen":"127.0.0.1","Emulator":""}`)} {
		vm := &compute.VirtualMachine{Graphic: compute.VirtualMachineGraphic{Type: compute.GraphicTypeVnc}}
		if err := repo.ApplyCreationBinding(vm, raw); err != nil || vm.Graphic.Listen != "127.0.0.1" || !vm.Graphic.BindingResolved {
			t.Fatalf("snapshot %s did not resolve to loopback: %+v %v", raw, vm.Graphic, err)
		}
	}
	if err := repo.ApplyCreationBinding(&compute.VirtualMachine{}, nil); err == nil {
		t.Fatal("missing binding silently read current config")
	}
	for _, address := range []string{"host; touch /tmp/no", "localhost", "127.0.0.1:5900"} {
		if ValidateGraphicsListen(address) == nil {
			t.Fatalf("unsafe listener accepted: %s", address)
		}
	}
}
func TestConsoleListenerTargets(t *testing.T) {
	for _, tt := range []struct{ uri, listen, want string }{
		{"qemu:///session", "", "127.0.0.1"},
		{"qemu:///system", "0.0.0.0", "127.0.0.1"},
		{"qemu:///system", "::", "::1"},
		{"qemu+ssh://user@host/system", "0.0.0.0", "127.0.0.1"},
		{"qemu+ssh://user@host/system", "::1", "::1"},
		{"qemu+ssh://user@host/system", "192.0.2.8", "192.0.2.8"},
		{"qemu+tls://host/system", "0.0.0.0", "127.0.0.1"},
		{"qemu+tls://[2001:db8::1]/system", "::", "::1"},
	} {
		u, _ := url.Parse(tt.uri)
		got, err := graphicsDialHost(tt.listen, u)
		if err != nil || got != tt.want {
			t.Fatalf("%s listen=%s: %s %v", tt.uri, tt.listen, got, err)
		}
	}

}

func TestRemoteLoopbackCannotDialVmangoHost(t *testing.T) {
	for _, address := range []string{"127.0.0.1", "127.0.0.2", "::1"} {
		u, _ := url.Parse("qemu+tls://hypervisor/system")
		target, err := graphicsDialHost(address, u)
		if err != nil || target != address {
			t.Fatalf("remote loopback target lost: %s %v", target, err)
		}
		args := graphicsSSHArguments(u, target, 5900)
		if !strings.Contains(strings.Join(args, " "), "-p 22 -W ") {
			t.Fatalf("remote listener must tunnel through SSH: %v", args)
		}
	}
}
func TestNestedGraphicsListenerAddress(t *testing.T) {
	for _, xml := range []string{
		`<graphics type="vnc" port="5901"><listen type="address" address="::1"/></graphics>`,
		`<graphics type="vnc" port="5901"><listen type="network" network="console" address="::1"/></graphics>`,
	} {
		var graphic libvirtxml.DomainGraphic
		if err := graphic.Unmarshal(xml); err != nil {
			t.Fatal(err)
		}
		if got := graphicsListenerAddress(graphic.VNC.Listen, graphic.VNC.Listeners); got != "::1" {
			t.Fatalf("nested binding lost: %s", got)
		}
	}
}
