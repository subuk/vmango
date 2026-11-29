package api

import (
	"context"
	"github.com/danielgtaylor/huma/v2"
	"subuk/vmango/compute"
)

type apiDeleteVMInput struct {
	Cloud string `path:"cloud"`
	SubmissionInput
	VM            string `path:"vm"`
	DeleteVolumes bool   `query:"delete_volumes" default:"false" doc:"Explicit opt-in to deleting attached disks."`
}
type apiActionInput struct {
	Cloud string `path:"cloud"`
	SubmissionInput
	VM   string `path:"vm"`
	Body struct {
		Action string `json:"action" enum:"start,reboot,shutdown,poweroff" doc:"shutdown requests graceful guest shutdown; poweroff is libvirt Destroy, a hard power-off."`
	}
}
type apiAttachDiskInput struct {
	Cloud string `path:"cloud"`
	SubmissionInput
	VM   string `path:"vm"`
	Body apiDisk
}
type apiDetachDiskInput struct {
	Cloud string `path:"cloud"`
	SubmissionInput
	VM     string `path:"vm"`
	Volume string `path:"volume" doc:"Volume ID, not the guest device name."`
}
type apiAttachInterfaceInput struct {
	Cloud string `path:"cloud"`
	SubmissionInput
	VM   string `path:"vm"`
	Body compute.InterfaceSpec
}
type apiDetachInterfaceInput struct {
	Cloud string `path:"cloud"`
	SubmissionInput
	VM  string `path:"vm"`
	MAC string `path:"mac"`
}

func (e *Environ) apiGetVM(ctx context.Context, cloud, id string) (*apiResult[apiVMDetail], error) {
	v, err := e.getWorkloadMachine(ctx, cloud, id)
	if err != nil {
		return nil, apiError(err)
	}
	out := apiVMDetail{APIVMFields: e.machineDTO(cloud, v)}
	if e.clouds != nil {
		if choices, err := e.clouds.MachineCatalog(cloud, v); err == nil {
			out.Catalog = &apiMachineCatalog{Networks: choices.Networks, StorageClasses: choices.StorageClasses}
		}
	}
	return &apiResult[apiVMDetail]{Body: out}, nil
}

func (e *Environ) registerVMOperations(api huma.API) {
	const path = "/clouds/{cloud}/machines/{vm}"
	registerAPI(api, "GET", path, "get-vm", "Get virtual machine", func(ctx context.Context, in *apiVMInput) (*apiResult[apiVMDetail], error) {
		return e.apiGetVM(ctx, in.Cloud, in.VM)
	})
	registerAPI(api, "DELETE", path, "delete-vm", "Queue VM deletion; attached disk deletion requires delete_volumes=true", func(ctx context.Context, in *apiDeleteVMInput) (*apiAccepted, error) {
		return e.submitTask(ctx, in.IdempotencyKey, "machine.delete", compute.InfrastructureCommand{CloudID: in.Cloud, VM: in.VM, DeleteVolumes: in.DeleteVolumes})
	})
	registerAPI(api, "POST", path+"/actions", "vm-action", "Queue a start, reboot, graceful shutdown or hard power-off", func(ctx context.Context, in *apiActionInput) (*apiAccepted, error) {
		return e.submitMachine(ctx, in.IdempotencyKey, "machine."+in.Body.Action, compute.MachineRequest{CloudID: in.Cloud, VM: in.VM})
	})
	registerAPI(api, "POST", path+"/disks/attach", "attach-disk", "Queue disk attachment", func(ctx context.Context, in *apiAttachDiskInput) (*apiAccepted, error) {
		volume, err := e.clouds.VolumeAddress(in.Cloud, in.Body.VolumeID)
		if err != nil {
			return nil, apiError(err)
		}
		return e.submitTask(ctx, in.IdempotencyKey, "machine.attach-disk", compute.InfrastructureCommand{CloudID: in.Cloud, VM: in.VM, Node: volume.Host, Disk: in.Body.domain(volume.Path)})
	})
	registerAPI(api, "DELETE", path+"/disks/{volume}", "detach-disk", "Queue disk detachment without deletion", func(ctx context.Context, in *apiDetachDiskInput) (*apiAccepted, error) {
		volume, err := e.clouds.VolumeAddress(in.Cloud, in.Volume)
		if err != nil {
			return nil, apiError(err)
		}
		return e.submitTask(ctx, in.IdempotencyKey, "machine.detach-disk", compute.InfrastructureCommand{CloudID: in.Cloud, VM: in.VM, Node: volume.Host, Path: volume.Path})
	})
	registerAPI(api, "POST", path+"/interfaces", "attach-interface", "Queue network interface attachment", func(ctx context.Context, in *apiAttachInterfaceInput) (*apiAccepted, error) {
		return e.submitTask(ctx, in.IdempotencyKey, "machine.attach-interface", compute.InfrastructureCommand{CloudID: in.Cloud, VM: in.VM, Interface: &compute.VirtualMachineAttachedInterface{NetworkName: in.Body.Network}})
	})
	registerAPI(api, "DELETE", path+"/interfaces/{mac}", "detach-interface", "Queue network interface detachment", func(ctx context.Context, in *apiDetachInterfaceInput) (*apiAccepted, error) {
		return e.submitTask(ctx, in.IdempotencyKey, "machine.detach-interface", compute.InfrastructureCommand{CloudID: in.Cloud, VM: in.VM, MAC: in.MAC})
	})
}
