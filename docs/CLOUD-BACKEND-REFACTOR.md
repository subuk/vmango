# Cloud backend refactoring plan

**Status** — Implemented for libvirt. External provider planning belongs to a subsequent stage.

## Goal

A configured cloud selects a backend for inventory and workload operations. The libvirt implementation owns its hosts, scheduler and storage pool bindings. The acceptance criterion is a backend with no hosts, pools or scheduler that can serve discovery, list and get machines, and complete a `machine.create` task through the same application services used by the HTTP handlers. Exercise the current public HTTP contract end to end with libvirt.

The [accepted Administration ADR](https://linear.app/krglv/document/adr-api-areas-namespace-request-context-and-read-only-administration-533b5b18aca6) already treats host inventory as an optional cloud capability. The [multi-cloud product vision](https://linear.app/krglv/document/product-vision-cloud-specific-configuration-cloud-agnostic-user-f381c37acbbc) calls for an independently configured catalog for each cloud.

## Responsibilities

| Owner | Responsibilities |
| --- | --- |
| Cloud definition | Stable ID, display name, backend kind and cloud-owned catalog. The libvirt catalog defines logical storage classes. Libvirt validation enforces the storage selection required by the current create endpoint. |
| Workload services | Resolve the selected cloud, enforce namespace admission and resource membership, validate requests against advertised capabilities, and coordinate durable tasks. Address a machine by cloud ID and machine ID. |
| Backend implementation | Resolve resource addresses, supply authoritative membership and resource identity, describe supported operations, and prepare and execute backend-specific plans. Supply stable lock identities for the resources affected by a mutation. |
| Libvirt implementation | Own host inventory, connection routing, scheduler inputs and scoring, storage and network bindings, disk locality, capacity admission and physical provisioning. |

## Implementation sequence

1. **Separate configuration and validation.** Split the public catalog from typed libvirt configuration. Move hosts, reserves, overcommit and physical bindings into the libvirt definition. Keep catalog identity and reference checks in the common domain. Make required hosts, pools and valid host membership libvirt validation rules. Decode the existing `cloud.host` connection settings into the libvirt definition. Today the Administration snapshot assigns `backend_kind = "libvirt"` in code. Obtain that value from the libvirt implementation. Wire the configured implementations in bootstrap. Move host-based fit, scoring and capacity tests with their implementation. Start from [cloud validation and scheduling](../compute/cloud.go), [configuration decoding](../config/cloud.go) and [bootstrap](../bootstrap/bootstrap.go).

2. **Route reads by cloud and preserve namespace isolation.** Dispatch discovery and machine list/get to the selected backend. The libvirt implementation keeps its host locator, bounded inventory reads and partial-failure reporting. A provider-wide read failure must surface as unavailable. Have workload services check the namespace against authoritative backend membership on reads and mutations. Preserve attachment graph checks and provider-specific locality checks. Keep host information in backend-specific internal detail and use opaque resource IDs at the common boundary. The HTTP projection reads this detail to populate the existing libvirt response fields. Existing libvirt volume IDs must continue to resolve. Update the API projections and UI consumers that currently derive a cloud from a node. See [machine lookup](../compute/machine_locator.go), [workload membership](../compute/workload.go), [volume addressing](../compute/volume_address.go) and [API projections](../api/api_models.go).

3. **Separate workload intent from the accepted backend plan.** Keep the cloud, namespace, requested action and resource references in the common command. Let the backend snapshot the settings needed to execute it and declare its locks and execution groups. For libvirt, take fresh inventory at execution, select the host under capacity admission, and persist the selected plan before provisioning effects. Revalidate membership at execution. Keep interruption, partial-effect and uncertain-outcome handling in the task service. Audit offline namespace tooling that uses the same resource locks. See [cloud commands](../compute/cloud_commands.go), [namespace commands](../compute/namespace_commands.go) and [namespace CLI](../bootstrap/namespace_cli.go).

   Treat stored tasks as a separate compatibility boundary. The current version 5 [command payload](../compute/commands.go) serializes the catalog, including its hosts. Preserve a decoder for supported libvirt snapshots and their recorded physical lock identities before removing fields from the domain model. Verify a queued task accepted before the refactor with a changed catalog after restart. Also verify that interrupted tasks retain recorded effects and uncertainty locks.

4. **Exercise the boundary end to end.** Exercise discovery, machine list/get, creation and shutdown against a test backend without hosts or pools through the workload services and task executor. Verify cross-namespace rejection before effects. Exercise the libvirt HTTP routes with existing request bodies, response fields, volume IDs and public task references. Use the checked-in OpenAPI snapshot and generated frontend types as contract regression checks. Extend the [existing Administration coverage](../api/api_administration_test.go) with workload tests.

## Implemented boundary

[CloudBackend and CloudTaskHandler](../compute/cloud_backend.go) dispatch machine inventory, discovery, creation and power operations by configured cloud. [WorkloadService](../compute/workload.go) enforces namespace membership. The HTTP create request carries opaque volume IDs. The [libvirt adapter](../compute/libvirt_cloud.go) resolves them when constructing its durable command, and [libvirt placement](../libvirt/placement/scheduler.go) owns capacity accounting and host scoring. Host diagnostics, volume operations, attachment management, adoption and consoles still use their existing libvirt implementations.

A private task record stores the accepted backend kind. Recovery binds an older v5 record to libvirt and checks compatibility before scheduling work. The repository keeps the original physical lock identities and reports interrupted mutations for operator review.

## Verification

- [HTTP workload regression](../api/cloud_backend_test.go) exercises a test backend with no hosts, pools or scheduler, including namespace isolation on reads, submission and execution.
- [Upgrade regression](../compute/cloud_backend_test.go) opens a task store generated by revision `3cd90ff`. It verifies idempotent replay and completion of a queued create after a catalog edit, plus retained effects and physical locks for an interrupted assignment.
- Run `make test` for the Go suite, including the HTTP OpenAPI snapshot, then `make ui-test` for the generated client types and frontend suite.
- Run the [libvirt acceptance suite](../acceptance/README.md) on a Linux KVM host for physical provisioning, guest boot, storage and restart checks.
