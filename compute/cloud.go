package compute

import (
	"fmt"
)

// Cloud describes the catalog owned by a configured cloud.
type Cloud struct {
	ID             string         `json:"id"`
	Name           string         `json:"name"`
	Zones          []CatalogEntry `json:"zones"`
	InstanceTypes  []InstanceType `json:"instance_types"`
	Networks       []CatalogEntry `json:"networks"`
	StorageClasses []StorageClass `json:"storage_classes"`
	Images         []string       `json:"images"`
}

type CatalogEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type InstanceType struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	VCPUs              int    `json:"vcpus"`
	MemoryBytes        uint64 `json:"memory_bytes"`
	MemoryRequestBytes uint64 `json:"memory_request_bytes"`
	BootDiskBytes      uint64 `json:"boot_disk_bytes"`
	Hugepages          bool   `json:"-"`
	Autostart          bool   `json:"-"`
}

// MachineMetadata is an applied snapshot, never reconstructed from today's
// instance type catalog. Limits continue to come from actual VM configuration.
type MachineMetadata struct {
	Attachments  *AttachmentMetadata `json:"attachments,omitempty"`
	Cloud        string              `json:"cloud"`
	Zone         string              `json:"zone"`
	InstanceType string              `json:"instance_type,omitempty"`
	Image        string              `json:"image,omitempty"`
	// CPURequest is retained only for historical XML compatibility, never admission.
	CPURequest         int    `json:"cpu_request"`
	MemoryRequestBytes uint64 `json:"memory_request_bytes"`
	MinimumMemoryBytes uint64 `json:"minimum_memory_bytes,omitempty"`
}

type Placement struct {
	Required  map[string]string `json:"required,omitempty"`
	Preferred map[string]string `json:"preferred,omitempty"`
}
type DataDiskSpec struct {
	Name         string `json:"name"`
	StorageClass string `json:"storage_class"`
	SizeBytes    uint64 `json:"size_bytes"`
}

// InterfaceSpec selects the logical network for one new NIC.
type InterfaceSpec struct {
	Network string `json:"network" minLength:"1"`
}

type MachineCreateOptions struct {
	Hostname         string                `json:"hostname,omitempty"`
	Name             string                `json:"name"`
	Image            string                `json:"image"`
	InstanceType     string                `json:"instance_type"`
	Zone             string                `json:"zone"`
	Interfaces       []InterfaceSpec       `json:"interfaces"`
	StorageClass     string                `json:"storage_class"`
	Placement        Placement             `json:"placement,omitempty"`
	Start            bool                  `json:"start"`
	KeyIDs           []string              `json:"keys,omitempty"`
	UserData         string                `json:"user_data,omitempty"`
	UserDataTemplate *CloudInitTemplateRef `json:"user_data_template,omitempty"`
	Disks            []DataDiskSpec        `json:"new_disks,omitempty"`
}

func invalid(field, message string) error { return &ValidationError{Field: field, Message: message} }
func (c Cloud) InstanceType(id string) (InstanceType, error) {
	for _, t := range c.InstanceTypes {
		if t.ID == id {
			return t, nil
		}
	}
	return InstanceType{}, invalid("instance_type", "Unknown instance type.")
}
func hasEntry(entries []CatalogEntry, id string) bool {
	for _, e := range entries {
		if e.ID == id {
			return true
		}
	}
	return false
}
func (c Cloud) Validate() error {
	if !resourceName.MatchString(c.ID) || c.Name == "" {
		return fmt.Errorf("invalid cloud identity %q", c.ID)
	}
	for _, entries := range [][]CatalogEntry{c.Zones, c.Networks} {
		seen := map[string]bool{}
		for _, e := range entries {
			if !resourceName.MatchString(e.ID) || seen[e.ID] || e.Name == "" {
				return fmt.Errorf("cloud %s: invalid or duplicate catalog identity %q", c.ID, e.ID)
			}
			seen[e.ID] = true
		}
	}
	seen := map[string]bool{}
	for _, class := range c.StorageClasses {
		if !resourceName.MatchString(class.ID) || seen[class.ID] || class.Name == "" {
			return fmt.Errorf("cloud %s: invalid or duplicate storage class %q", c.ID, class.ID)
		}
		seen[class.ID] = true
	}
	seen = map[string]bool{}
	for _, t := range c.InstanceTypes {
		if !resourceName.MatchString(t.ID) || seen[t.ID] || t.VCPUs < 1 || t.VCPUs > 65535 || t.MemoryBytes == 0 || t.BootDiskBytes == 0 {
			return fmt.Errorf("invalid instance type %q", t.ID)
		}
		seen[t.ID] = true
	}
	if len(seen) == 0 || len(c.Images) == 0 {
		return fmt.Errorf("cloud %s needs images and instance types", c.ID)
	}
	images := map[string]bool{}
	for _, id := range c.Images {
		if images[id] || id == "" {
			return fmt.Errorf("duplicate or empty image reference %q", id)
		}
		images[id] = true
	}
	return nil
}

// ValidCatalogID reports whether an identifier can name a configured catalog entry.
func ValidCatalogID(id string) bool { return resourceName.MatchString(id) }
