import { StorageClassDescription } from "../components/StorageClassDescription";
import { WorkspaceLink as RouterLink } from "../app/Workspace";
import { useRequest } from "../app/Workspace";
import { useEffect, useState } from "react";
import {
    Accordion,
    AccordionDetails,
    AccordionSummary,
    Alert,
    Box,
    Button,
    Checkbox,
    CircularProgress,
    FormControlLabel,
    Link,
    MenuItem,
    Stack,
    TextField,
    Typography,
} from "@mui/material";
import { useParams, useSearchParams } from "react-router";
import { APIError, type TaskReference } from "../api/client";
import {
    esc,
    useResource,
    useMachine,
    type Key,
    type VM,
    type VolumeList,
} from "../api/hooks";
import type { components } from "../api/schema";
import {
    bytes,
    ErrorMessage,
    PageTitle,
    QueryState,
} from "../components/common";
import { fieldError, OperationDialog } from "../components/OperationDialog";
import { ResourceTasks } from "./Tasks";
import { Summary } from "../components/Information";
import { useResourceBusy } from "../api/tasks";
import { CloudInitInput, type CloudInitSelection } from "./CloudInitTemplates";

export type Cloud = components["schemas"]["ApiCloud"];
const GiB = 2 ** 30;
type Entry = { id: string; name: string };
function Choice({
    label,
    value,
    entries,
    set,
    explicit = false,
}: {
    label: string;
    value: string;
    entries: Entry[];
    set: (value: string) => void;
    explicit?: boolean;
}) {
    if (entries.length === 1 && !explicit)
        return (
            <Typography>
                {label}: {entries[0].name}
            </Typography>
        );
    return (
        <TextField
            select
            required
            label={label}
            value={entries.some((e) => e.id === value) ? value : ""}
            onChange={(e) => set(e.target.value)}
        >
            <MenuItem value="">Choose {label.toLowerCase()}</MenuItem>
            {entries.map((e) => (
                <MenuItem key={e.id} value={e.id}>
                    {e.name}
                </MenuItem>
            ))}
        </TextField>
    );
}
function validOrFirst(value: string, entries: Entry[]) {
    return entries.some((e) => e.id === value) ? value : entries[0]?.id || "";
}

export function CreateMachine() {
    const [params] = useSearchParams();
    return <CreateMachineForm key={params.get("cloud") || ""} />;
}
function CreateMachineForm() {
    const request = useRequest();
    const clouds = useResource<Cloud[]>("/api/v1/clouds");
    const [params, setParams] = useSearchParams();
    const cloudID = params.get("cloud") || "";
    const setCloud = (id: string) =>
        setParams((previous) => {
            const next = new URLSearchParams(previous);
            next.set("cloud", id);
            return next;
        });
    const cloud =
        clouds.data?.find((c) => c.id === cloudID) || clouds.data?.[0];
    const keys = useResource<Key[]>("/api/v1/keys");
    const volumes = useResource<VolumeList>(
        `/api/v1/clouds/${esc(cloud?.id || "")}/volumes?usage=attachable`,
        !!cloud,
    );
    const [name, setName] = useState("");
    const [hostname, setHostname] = useState("");
    const [zone, setZone] = useState("");
    const [image, setImage] = useState("");
    const [instanceType, setType] = useState("");
    const [interfaces, setInterfaces] = useState<string[]>([]);
    const [storageClass, setStorage] = useState("");
    const [keyIDs, setKeys] = useState<string[]>([]);
    const [cloudInit, setCloudInit] = useState<CloudInitSelection>({});
    const [start, setStart] = useState(true);
    const [required, setRequired] = useState<Record<string, string>>({});
    const [preferred, setPreferred] = useState<Record<string, string>>({});
    const [disks, setDisks] = useState<
        { name: string; storage_class: string; size: string }[]
    >([]);
    const [existing, setExisting] = useState<string[]>([]);
    const [busy, setBusy] = useState(false);
    const [error, setError] = useState<unknown>();
    const [accepted, setAccepted] = useState<TaskReference>();
    const zoneOffers = cloud?.offers.filter((o) => o.zone === zone) || [];
    const imageChoices =
        cloud?.images.filter((i) => zoneOffers.some((o) => o.image === i.id)) ||
        [];
    const typeChoices =
        cloud?.instance_types.filter((t) =>
            zoneOffers.some(
                (o) => o.image === image && o.instance_type === t.id,
            ),
        ) || [];
    const offers = zoneOffers.filter(
        (o) => o.image === image && o.instance_type === instanceType,
    );
    const networks =
        cloud?.networks.filter((n) =>
            offers.some((o) => (o.networks || []).includes(n.id)),
        ) || [];
    const networkChoices = (prefix: string[]) =>
        networks.filter((n) =>
            offers.some((offer) =>
                [n.id, ...prefix].every(
                    (id) => !id || offer.networks?.includes(id),
                ),
            ),
        );
    function reconcileInterfaces(selected: string[]) {
        const result: string[] = [];
        for (const id of selected) {
            result.push(
                networkChoices(result).some((n) => n.id === id) ? id : "",
            );
        }
        return result;
    }
    const storageClasses =
        cloud?.storage_classes.filter((s) =>
            offers.some(
                (o) =>
                    interfaces.every((id) => !id || o.networks?.includes(id)) &&
                    (o.storage_classes || []).includes(s.id),
            ),
        ) || [];
    useEffect(() => {
        setDisks((old) =>
            old.map((d) => ({
                ...d,
                storage_class: storageClasses.some(
                    (c) => c.id === d.storage_class,
                )
                    ? d.storage_class
                    : storageClasses[0]?.id || "",
            })),
        );
    }, [JSON.stringify(storageClasses)]);
    useEffect(() => {
        setExisting([]);
    }, [zone]);
    const selectedType = typeChoices.find((t) => t.id === instanceType);
    const initializationDisabled =
        imageChoices.find((i) => i.id === image)?.defaults?.initialization ===
        "none";
    const imageDisks =
        imageChoices.find((i) => i.id === image)?.data_disks || [];
    const imageDiskNames = new Set(imageDisks.map((d) => d.name));
    const conflictingDisk = disks.some((d) =>
        imageDiskNames.has(d.name.trim()),
    );
    const selectedStorageName = storageClasses.find(
        (s) => s.id === storageClass,
    )?.name;
    const totalNewStorage =
        (selectedType?.boot_disk_bytes || 0) +
        imageDisks.reduce((total, disk) => total + disk.size_bytes, 0) +
        disks.reduce((total, disk) => {
            const size = Number(disk.size);
            return (
                total +
                (Number.isFinite(size) && size > 0 ? Math.round(size * GiB) : 0)
            );
        }, 0);
    const owningHost = volumes.data?.items.find((v) =>
        existing.includes(`${v.node}/${v.id}`),
    )?.node;
    const attachable =
        volumes.data?.items.filter(
            (v) =>
                v.cloud === cloud?.id &&
                v.zone === zone &&
                !v.attached_to &&
                (!owningHost || v.node === owningHost),
        ) || [];

    useEffect(() => {
        if (cloud) {
            setZone((v) => validOrFirst(v, cloud.zones));
            setRequired({});
            setPreferred({});
            setExisting([]);
            setDisks([]);
        }
    }, [cloud?.id]);
    useEffect(() => {
        setImage((v) => validOrFirst(v, imageChoices));
    }, [JSON.stringify(imageChoices.map((i) => i.id))]);
    useEffect(() => {
        setType((v) => validOrFirst(v, typeChoices));
    }, [JSON.stringify(typeChoices.map((i) => i.id))]);
    useEffect(() => {
        setInterfaces((current) => {
            if (!current.length)
                return networks.length ? [networks[0].id] : current;
            return reconcileInterfaces(current);
        });
    }, [JSON.stringify(offers), JSON.stringify(networks)]);
    const validInterfaces =
        interfaces.length > 0 &&
        interfaces.every((id, index) =>
            networkChoices(interfaces.slice(0, index)).some((n) => n.id === id),
        );
    useEffect(() => {
        setStorage((v) => validOrFirst(v, storageClasses));
    }, [JSON.stringify(storageClasses)]);
    const uncertainty = error instanceof APIError && error.uncertain;
    const selectors = (values: Record<string, string>) =>
        Object.fromEntries(
            Object.entries(values).filter(([, v]) => v.trim() !== ""),
        );
    return (
        <Box sx={{ maxWidth: 860 }}>
            <PageTitle title="Create machine" />
            <QueryState query={clouds}>
                {() =>
                    !cloud ? (
                        <Alert severity="info">
                            Configure a cloud catalog before creating machines.
                        </Alert>
                    ) : (
                        <Box
                            component="form"
                            onSubmit={async (e) => {
                                e.preventDefault();
                                if (
                                    busy ||
                                    accepted ||
                                    !validInterfaces ||
                                    !storageClasses.some(
                                        (s) => s.id === storageClass,
                                    ) ||
                                    conflictingDisk ||
                                    (!initializationDisabled &&
                                        cloudInit.pending)
                                )
                                    return;
                                if (
                                    uncertainty &&
                                    !(
                                        error instanceof APIError &&
                                        error.recover
                                    )
                                )
                                    return;
                                setBusy(true);
                                const recover =
                                    error instanceof APIError
                                        ? error.recover
                                        : undefined;
                                setError(undefined);
                                try {
                                    const result = recover
                                        ? ((await recover()) as TaskReference)
                                        : await request<TaskReference>(
                                              `/api/v1/clouds/${esc(cloud.id)}/machines`,
                                              "POST",
                                              {
                                                  name,
                                                  ...(hostname
                                                      ? { hostname }
                                                      : {}),
                                                  zone,
                                                  image,
                                                  instance_type: instanceType,
                                                  interfaces: interfaces.map(
                                                      (network) => ({
                                                          network,
                                                      }),
                                                  ),
                                                  storage_class: storageClass,
                                                  start,
                                                  keys: keyIDs,
                                                  ...(!initializationDisabled &&
                                                  cloudInit.user_data !==
                                                      undefined
                                                      ? {
                                                            user_data:
                                                                cloudInit.user_data,
                                                        }
                                                      : {}),
                                                  ...(!initializationDisabled &&
                                                  cloudInit.user_data_template
                                                      ? {
                                                            user_data_template:
                                                                cloudInit.user_data_template,
                                                        }
                                                      : {}),
                                                  placement: {
                                                      required:
                                                          selectors(required),
                                                      preferred:
                                                          selectors(preferred),
                                                  },
                                                  new_disks: disks.map((d) => ({
                                                      name: d.name,
                                                      storage_class:
                                                          d.storage_class,
                                                      size_bytes: Math.round(
                                                          Number(d.size) * GiB,
                                                      ),
                                                  })),
                                                  existing_disks: existing.map(
                                                      (key) => {
                                                          const v =
                                                              attachable.find(
                                                                  (v) =>
                                                                      `${v.node}/${v.id}` ===
                                                                      key,
                                                              )!;
                                                          return {
                                                              volume_id: v.id,
                                                          };
                                                      },
                                                  ),
                                              },
                                          );
                                    setAccepted(result);
                                } catch (err) {
                                    setError(err);
                                } finally {
                                    setBusy(false);
                                }
                            }}
                        >
                            <Stack spacing={3}>
                                <Box
                                    component="fieldset"
                                    disabled={busy || !!accepted || uncertainty}
                                    sx={{
                                        border: 0,
                                        p: 0,
                                        m: 0,
                                        display: "flex",
                                        flexDirection: "column",
                                        gap: 3,
                                    }}
                                >
                                    <Choice
                                        label="Cloud"
                                        value={cloud.id}
                                        entries={clouds.data || []}
                                        set={setCloud}
                                    />
                                    <TextField
                                        label="Machine name"
                                        name="name"
                                        required
                                        value={name}
                                        onChange={(e) =>
                                            setName(e.target.value)
                                        }
                                        slotProps={{
                                            htmlInput: {
                                                maxLength: 128,
                                            },
                                        }}
                                        {...fieldError(error, "name")}
                                    />
                                    <TextField
                                        label="Guest hostname (optional)"
                                        name="hostname"
                                        value={hostname}
                                        onChange={(e) =>
                                            setHostname(e.target.value)
                                        }
                                        slotProps={{
                                            htmlInput: { maxLength: 253 },
                                        }}
                                        {...fieldError(error, "hostname")}
                                        helperText={
                                            fieldError(error, "hostname")
                                                .helperText ||
                                            "Used by guest initialization. Leave empty to derive a hostname from the machine name."
                                        }
                                    />
                                    <Choice
                                        label="Availability zone"
                                        value={zone}
                                        entries={cloud.zones}
                                        set={setZone}
                                    />
                                    <Choice
                                        label="Image"
                                        value={image}
                                        entries={imageChoices}
                                        set={setImage}
                                    />
                                    <Choice
                                        label="Instance type"
                                        value={instanceType}
                                        entries={typeChoices}
                                        set={setType}
                                    />
                                    {selectedType ? (
                                        <Box
                                            component="section"
                                            aria-label="Selected instance type resources"
                                            aria-live="polite"
                                            sx={{
                                                "& .summary-grid": {
                                                    gridTemplateColumns: {
                                                        xs: "1fr",
                                                        sm: "repeat(3, minmax(0, 1fr))",
                                                    },
                                                    gap: 1.5,
                                                    mb: 1.5,
                                                },
                                                "& .summary-item": { p: 2 },
                                                "& .summary-item .summary-value":
                                                    { fontSize: 22, mb: 0 },
                                            }}
                                        >
                                            <Typography
                                                variant="body2"
                                                color="text.secondary"
                                                sx={{ mb: 1.5 }}
                                            >
                                                Included with{" "}
                                                {selectedType.name}
                                            </Typography>
                                            <Summary
                                                label="Included resources"
                                                items={[
                                                    {
                                                        label: "CPU",
                                                        value: `${selectedType.vcpus} vCPU`,
                                                    },
                                                    {
                                                        label: "Memory",
                                                        value: bytes(
                                                            selectedType.memory_bytes,
                                                        ),
                                                    },
                                                    {
                                                        label: "Boot disk",
                                                        value: bytes(
                                                            selectedType.boot_disk_bytes,
                                                        ),
                                                    },
                                                ]}
                                            />
                                            <Typography
                                                variant="body2"
                                                color="text.secondary"
                                            >
                                                Placement is automatic within
                                                the selected zone. Additional
                                                disks are configured separately
                                                below.
                                            </Typography>
                                        </Box>
                                    ) : (
                                        <Alert severity="warning">
                                            No compatible image and instance
                                            type are available in this zone.
                                        </Alert>
                                    )}
                                    {interfaces.map((network, index) => (
                                        <Stack
                                            key={index}
                                            direction="row"
                                            spacing={1}
                                            sx={{ alignItems: "center" }}
                                        >
                                            <Choice
                                                label={
                                                    index === 0
                                                        ? "Network"
                                                        : `Network for interface ${index + 1}`
                                                }
                                                value={network}
                                                entries={networkChoices(
                                                    interfaces.slice(0, index),
                                                )}
                                                explicit={index > 0 || !network}
                                                set={(value) => {
                                                    const next = [
                                                        ...interfaces,
                                                    ];
                                                    next[index] = value;
                                                    setInterfaces(
                                                        reconcileInterfaces(
                                                            next,
                                                        ),
                                                    );
                                                }}
                                            />
                                            {index > 0 && (
                                                <Button
                                                    aria-label={`Remove interface ${index + 1}`}
                                                    onClick={() =>
                                                        setInterfaces(
                                                            interfaces.filter(
                                                                (_, i) =>
                                                                    i !== index,
                                                            ),
                                                        )
                                                    }
                                                >
                                                    Remove
                                                </Button>
                                            )}
                                        </Stack>
                                    ))}
                                    <Button
                                        disabled={!validInterfaces}
                                        onClick={() =>
                                            setInterfaces([...interfaces, ""])
                                        }
                                    >
                                        Add interface
                                    </Button>
                                    <Choice
                                        label="Storage class"
                                        value={storageClass}
                                        entries={storageClasses}
                                        set={setStorage}
                                    />
                                    <StorageClassDescription
                                        storageClass={storageClasses.find(
                                            (s) => s.id === storageClass,
                                        )}
                                        cloning
                                    />
                                    {imageDisks.length > 0 && (
                                        <Box
                                            component="section"
                                            aria-label="Required image disks"
                                            aria-live="polite"
                                        >
                                            <Typography variant="h6">
                                                Required image disks
                                            </Typography>
                                            <Typography
                                                color="text.secondary"
                                                sx={{ mb: 1 }}
                                            >
                                                Created automatically with this
                                                image in the selected storage
                                                class.
                                            </Typography>
                                            {imageDisks.map((disk) => (
                                                <Typography key={disk.name}>
                                                    {disk.name} ·{" "}
                                                    {bytes(disk.size_bytes)} ·{" "}
                                                    {selectedStorageName}
                                                </Typography>
                                            ))}
                                        </Box>
                                    )}
                                    <TextField
                                        select
                                        label="SSH keys"
                                        value={keyIDs}
                                        slotProps={{
                                            select: { multiple: true },
                                        }}
                                        onChange={(e) =>
                                            setKeys(
                                                typeof e.target.value ===
                                                    "string"
                                                    ? e.target.value.split(",")
                                                    : e.target.value,
                                            )
                                        }
                                    >
                                        {keys.data?.map((k) => (
                                            <MenuItem
                                                key={k.fingerprint}
                                                value={k.fingerprint}
                                            >
                                                {k.comment || k.fingerprint}
                                            </MenuItem>
                                        ))}
                                    </TextField>
                                    <ErrorMessage error={keys.error} />
                                    <CloudInitInput
                                        disabled={initializationDisabled}
                                        onChange={setCloudInit}
                                        conflict={
                                            error instanceof APIError &&
                                            error.status === 409
                                        }
                                    />
                                    <Accordion>
                                        <AccordionSummary>
                                            Additional disks
                                        </AccordionSummary>
                                        <AccordionDetails>
                                            <Stack spacing={2}>
                                                {disks.map((disk, index) => (
                                                    <Stack
                                                        key={index}
                                                        spacing={2}
                                                    >
                                                        <TextField
                                                            required
                                                            label={`Disk ${index + 1} name`}
                                                            value={disk.name}
                                                            error={imageDiskNames.has(
                                                                disk.name.trim(),
                                                            )}
                                                            helperText={
                                                                imageDiskNames.has(
                                                                    disk.name.trim(),
                                                                )
                                                                    ? "This name is reserved for a required image disk. Choose another name."
                                                                    : undefined
                                                            }
                                                            onChange={(e) =>
                                                                setDisks(
                                                                    (old) =>
                                                                        old.map(
                                                                            (
                                                                                d,
                                                                                i,
                                                                            ) =>
                                                                                i ===
                                                                                index
                                                                                    ? {
                                                                                          ...d,
                                                                                          name: e
                                                                                              .target
                                                                                              .value,
                                                                                      }
                                                                                    : d,
                                                                        ),
                                                                )
                                                            }
                                                        />
                                                        <TextField
                                                            required
                                                            label={`Disk ${index + 1} size (GiB)`}
                                                            type="number"
                                                            slotProps={{
                                                                htmlInput: {
                                                                    min: 0.001,
                                                                    step: "any",
                                                                },
                                                            }}
                                                            value={disk.size}
                                                            onChange={(e) =>
                                                                setDisks(
                                                                    (old) =>
                                                                        old.map(
                                                                            (
                                                                                d,
                                                                                i,
                                                                            ) =>
                                                                                i ===
                                                                                index
                                                                                    ? {
                                                                                          ...d,
                                                                                          size: e
                                                                                              .target
                                                                                              .value,
                                                                                      }
                                                                                    : d,
                                                                        ),
                                                                )
                                                            }
                                                        />
                                                        <Choice
                                                            label={`Disk ${index + 1} storage class`}
                                                            value={
                                                                disk.storage_class
                                                            }
                                                            entries={
                                                                storageClasses
                                                            }
                                                            set={(value) =>
                                                                setDisks(
                                                                    (old) =>
                                                                        old.map(
                                                                            (
                                                                                d,
                                                                                i,
                                                                            ) =>
                                                                                i ===
                                                                                index
                                                                                    ? {
                                                                                          ...d,
                                                                                          storage_class:
                                                                                              value,
                                                                                      }
                                                                                    : d,
                                                                        ),
                                                                )
                                                            }
                                                        />
                                                        <Button
                                                            onClick={() =>
                                                                setDisks(
                                                                    (old) =>
                                                                        old.filter(
                                                                            (
                                                                                _,
                                                                                i,
                                                                            ) =>
                                                                                i !==
                                                                                index,
                                                                        ),
                                                                )
                                                            }
                                                        >
                                                            Remove disk{" "}
                                                            {index + 1}
                                                        </Button>
                                                    </Stack>
                                                ))}
                                                <Button
                                                    onClick={() =>
                                                        setDisks((old) => [
                                                            ...old,
                                                            {
                                                                name: `data${old.length + 1}`,
                                                                storage_class:
                                                                    storageClass,
                                                                size: "10",
                                                            },
                                                        ])
                                                    }
                                                >
                                                    Add disk
                                                </Button>
                                                <TextField
                                                    select
                                                    label="Existing local disks"
                                                    value={existing}
                                                    slotProps={{
                                                        select: {
                                                            multiple: true,
                                                        },
                                                    }}
                                                    onChange={(e) =>
                                                        setExisting(
                                                            typeof e.target
                                                                .value ===
                                                                "string"
                                                                ? e.target.value.split(
                                                                      ",",
                                                                  )
                                                                : e.target
                                                                      .value,
                                                        )
                                                    }
                                                >
                                                    {attachable.map((v) => (
                                                        <MenuItem
                                                            key={`${v.node}/${v.id}`}
                                                            value={`${v.node}/${v.id}`}
                                                        >
                                                            {v.name} ·{" "}
                                                            {bytes(
                                                                v.size_bytes,
                                                            )}
                                                        </MenuItem>
                                                    ))}
                                                </TextField>
                                                <Typography color="text.secondary">
                                                    Existing disks constrain
                                                    placement to their owning
                                                    host. Disks from different
                                                    hosts cannot be combined.
                                                </Typography>
                                            </Stack>
                                        </AccordionDetails>
                                    </Accordion>
                                    {selectedType && (
                                        <Box
                                            component="section"
                                            aria-label="New storage summary"
                                            aria-live="polite"
                                        >
                                            <Typography>
                                                Total new storage:{" "}
                                                {bytes(totalNewStorage)}
                                            </Typography>
                                            <Typography
                                                variant="body2"
                                                color="text.secondary"
                                            >
                                                Boot disk, required image disks
                                                and additional new disks.
                                                Existing disks are excluded.
                                            </Typography>
                                        </Box>
                                    )}
                                    {cloud.placement.attributes.length > 0 && (
                                        <Accordion>
                                            <AccordionSummary>
                                                Placement (optional)
                                            </AccordionSummary>
                                            <AccordionDetails>
                                                <Typography sx={{ mb: 2 }}>
                                                    Required labels restrict
                                                    placement. Preferred labels
                                                    guide scoring; they do not
                                                    guarantee a match.
                                                </Typography>
                                                <Stack spacing={2}>
                                                    {cloud.placement.attributes.map(
                                                        (attribute) => (
                                                            <Stack
                                                                key={attribute}
                                                                direction="row"
                                                                spacing={2}
                                                            >
                                                                <TextField
                                                                    label={`Required: ${attribute}`}
                                                                    value={
                                                                        required[
                                                                            attribute
                                                                        ] || ""
                                                                    }
                                                                    onChange={(
                                                                        e,
                                                                    ) =>
                                                                        setRequired(
                                                                            (
                                                                                v,
                                                                            ) => ({
                                                                                ...v,
                                                                                [attribute]:
                                                                                    e
                                                                                        .target
                                                                                        .value,
                                                                            }),
                                                                        )
                                                                    }
                                                                />
                                                                <TextField
                                                                    label={`Preferred: ${attribute}`}
                                                                    value={
                                                                        preferred[
                                                                            attribute
                                                                        ] || ""
                                                                    }
                                                                    onChange={(
                                                                        e,
                                                                    ) =>
                                                                        setPreferred(
                                                                            (
                                                                                v,
                                                                            ) => ({
                                                                                ...v,
                                                                                [attribute]:
                                                                                    e
                                                                                        .target
                                                                                        .value,
                                                                            }),
                                                                        )
                                                                    }
                                                                />
                                                            </Stack>
                                                        ),
                                                    )}
                                                </Stack>
                                            </AccordionDetails>
                                        </Accordion>
                                    )}
                                    <FormControlLabel
                                        control={
                                            <Checkbox
                                                checked={start}
                                                onChange={(e) =>
                                                    setStart(e.target.checked)
                                                }
                                            />
                                        }
                                        label="Start after creation"
                                    />
                                </Box>
                                <ErrorMessage error={error} />
                                {accepted ? (
                                    <Alert severity="info">
                                        Machine creation accepted.{" "}
                                        <Link
                                            component={RouterLink}
                                            to={`/tasks/${accepted.task.id}/`}
                                        >
                                            View progress and results
                                        </Link>
                                    </Alert>
                                ) : (
                                    <Button
                                        type="submit"
                                        variant="contained"
                                        disabled={
                                            busy ||
                                            conflictingDisk ||
                                            (!initializationDisabled &&
                                                !!cloudInit.pending) ||
                                            !selectedType ||
                                            !storageClass ||
                                            !validInterfaces ||
                                            (uncertainty &&
                                                !(
                                                    error instanceof APIError &&
                                                    error.recover
                                                ))
                                        }
                                    >
                                        {busy
                                            ? "Submitting…"
                                            : error instanceof APIError &&
                                                error.recover
                                              ? "Recover submission"
                                              : "Create machine"}
                                    </Button>
                                )}
                                {accepted && (
                                    <ResourceTasks
                                        resource={{
                                            kind: "machine-request",
                                            scope: cloud.id,
                                            id: name,
                                        }}
                                    />
                                )}
                            </Stack>
                        </Box>
                    )
                }
            </QueryState>
        </Box>
    );
}

export function EditMachine() {
    const { cloud = "", id = "" } = useParams();
    const machine = useMachine(cloud, id);
    return (
        <QueryState query={machine}>
            {(vm) => <EditForm key={`${cloud}/${id}`} vm={vm} />}
        </QueryState>
    );
}
function EditForm({ vm }: { vm: VM }) {
    const request = useRequest();
    const clouds = useResource<Cloud[]>("/api/v1/clouds");
    const blocked = useResourceBusy({
        kind: "machine",
        scope: vm.node,
        id: vm.id,
    });
    const [type, setType] = useState(vm.instance_type || "");
    const [open, setOpen] = useState(false);
    const catalog = clouds.data?.find((c) => c.id === vm.cloud);
    const instanceTypes = catalog?.instance_types || [];
    const selectedType = validOrFirst(type, instanceTypes);
    const cannotChange =
        !vm.managed ||
        vm.state !== "stopped" ||
        !selectedType ||
        !!blocked.task ||
        blocked.unavailable;
    useEffect(() => {
        if (clouds.data) setType(selectedType);
    }, [clouds.data, selectedType]);
    return (
        <Stack spacing={3} sx={{ maxWidth: 760 }}>
            <PageTitle
                title={`Change instance type for ${vm.name}`}
                action={
                    <Button
                        component={RouterLink}
                        to={`/machines/${esc(vm.cloud)}/${esc(vm.id)}/`}
                    >
                        Back to machine
                    </Button>
                }
            />
            <Typography>
                Host: {vm.node} · Cloud: {vm.cloud} · AZ: {vm.zone}
            </Typography>
            <ResourceTasks
                resource={{ kind: "machine", scope: vm.node, id: vm.id }}
            />
            {!vm.managed ? (
                <Alert severity="info">
                    Adopt this machine before changing its configuration.
                </Alert>
            ) : (
                <>
                    <Typography>
                        The machine must be stopped. The change stays on this
                        host, applies its autostart policy and preserves guest
                        devices and all disk sizes. Insufficient host resources
                        cause an error.
                    </Typography>
                    <ErrorMessage error={clouds.error} />
                    {!clouds.data && !clouds.error ? (
                        <Stack
                            direction="row"
                            spacing={1}
                            sx={{ alignItems: "center" }}
                            role="status"
                        >
                            <CircularProgress
                                size={20}
                                aria-label="Loading instance types"
                            />
                            <Typography>Loading instance types…</Typography>
                        </Stack>
                    ) : (
                        <Choice
                            label="Instance type"
                            value={selectedType}
                            entries={instanceTypes.map((type) => ({
                                id: type.id,
                                name: `${type.name} — ${type.vcpus} vCPU, ${bytes(type.memory_bytes)} RAM`,
                            }))}
                            set={setType}
                        />
                    )}
                    <Button
                        variant="contained"
                        disabled={cannotChange}
                        onClick={() => setOpen(true)}
                    >
                        Change instance type
                    </Button>
                </>
            )}
            {open && (
                <OperationDialog
                    disabled={cannotChange}
                    title="Change instance type?"
                    action="Change instance type"
                    onClose={() => setOpen(false)}
                    run={() =>
                        request(
                            `/api/v1/clouds/${esc(vm.cloud)}/machines/${esc(vm.id)}/instance-type`,
                            "POST",
                            { instance_type: selectedType },
                        )
                    }
                >
                    {() => (
                        <Typography>
                            Apply {selectedType} to {vm.name} on {vm.node}. Disk
                            sizes remain unchanged.
                        </Typography>
                    )}
                </OperationDialog>
            )}
        </Stack>
    );
}
