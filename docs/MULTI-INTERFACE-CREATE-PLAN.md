# Create a machine with multiple network interfaces

Status: implemented for the workload API, create form, and libvirt backend.

## Agreed behavior

Each entry describes one NIC. Two entries may use the same logical network.
The backend assigns a distinct MAC within the VM to each NIC, both at VM
creation and on subsequent attachment. The assigned MAC appears in machine
details and identifies the NIC for detachment. In the create form, choosing
the same network again requires an explicit selection, even when it is the
only available network.

## API contract

Replace the top-level `network` field of `POST /api/v1/clouds/{cloud}/machines`
with a required, ordered `interfaces` array. For example, the following request
creates three NICs on two networks.

```json
{
  "name": "router",
  "image": "linux",
  "instance_type": "small",
  "zone": "west",
  "storage_class": "standard",
  "interfaces": [
    {"network": "public"},
    {"network": "private"},
    {"network": "private"}
  ],
  "start": true
}
```

- Require at least one entry, including for single-NIC creates. Each entry
  accepts only a logical `network` ID. Reject the former top-level `network`
  field, including when supplied alongside `interfaces`. Report invalid
  entries by index.
- Use the same input shape for attaching one NIC to an existing VM with
  `POST /api/v1/clouds/{cloud}/machines/{vm}/interfaces`. The entire body is
  `{"network":"private"}`. Reject client-supplied `mac` on both write paths.
- Preserve the requested device order through provisioning. Guest interface
  names, addresses, and default routes remain guest configuration. Keep the
  current attach and detach endpoints and the asynchronous create response.

## Implementation steps

1. Update the HTTP and domain create types, the attach input, OpenAPI, and
   in-tree callers. Carry the ordered list through the provider boundary
   and into durable create commands. Use the task versioning mechanism to
   ensure a worker cannot silently interpret an incompatible stored payload
   as a request for zero interfaces. Cover recovery and idempotent retries.
2. Use the same host-binding logic in candidate preparation
   (`compute/cloud_commands.go`) and final placement
   (`compute/cloud_service.go`). A candidate must bind every requested
   network on that one host and satisfy existing zone, storage, image, and
   placement requirements. Resolve each occurrence into a separate NIC.
   Apply the image hardware profile to the full device list. When no host can
   supply the combination, report the reason before provisioning any disks.
3. Verify libvirt creation, metadata, and readback for multiple NICs. Preserve
   each logical network and associate it with its NIC's MAC, including when
   several NICs share a binding. Check generated addresses against all NICs
   in the create request and against existing NICs on subsequent attachment.
   Exercise both standard XML interfaces and the socket-vmnet path.
4. Replace the single network control with ordered rows in
   `ui/src/features/MachineForm.tsx`. Keep the current first-row default.
   “Add interface” appends an unselected row with a selectable placeholder,
   including for a single-option catalog. Allow removing extra rows and
   require all rows to be filled before submission. Derive compatibility
   from a single catalog offer that covers the selected networks and storage.
   If a catalog change invalidates a selection, ask the user to reselect it.
5. Regenerate the public schema and UI types, update the create example in
   the API documentation, and verify the behavior below.

## Verification

- API and durable commands: accept one NIC, several NICs, and a repeated
  network. Reject the old top-level field, missing, null or empty lists, an
  invalid network in the second row, and explicit MACs on create or attach.
  Verify retry with the same key and recovery of a persisted create task.
- Placement: two hosts that each bind only part of the request must fail
  without allocating volumes. When one host binds all networks, verify its
  selection and the host-specific bindings for every NIC.
- Libvirt: read back the logical networks and distinct MACs after creation
  and after attaching another NIC. Detach one of two NICs in the same
  network by MAC and verify that the other survives.
  Distinguish XML coverage from any live hypervisor checks in the results.
- UI: exercise single- and multi-network catalogs, explicit repeat selection,
  row removal, incompatible combinations, and the ordered request payload.
  Run the UI tests and check the rendered form in a browser.
- Run `make api-types`, `make`, `make test`, `make ui-test`, and
  `git diff --check`. Provider-specific Linode design is a separate task.
