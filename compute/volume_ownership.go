package compute

import (
	"errors"
	"fmt"
	"subuk/vmango/tasks"
	"time"
)

// VolumeOwnership identifies one volume created or explicitly adopted by Vmango.
type VolumeOwnership struct{ Cloud, StorageClass, Node, Path, Pool, Identity string }
type VolumeOwnershipRepository interface {
	Get(key string) (VolumeOwnership, error)
	Put(key string, value VolumeOwnership) error
	PutAll(map[string]VolumeOwnership) error
}

func ownershipKey(node, path string) string { return node + "\x00" + path }
func (s *VolumeService) recordOwnership(v *Volume, cloud, class string) error {
	if s.Ownership == nil {
		return nil
	}
	if v.Identity == "" {
		return fmt.Errorf("backend did not return volume identity; ownership was not recorded")
	}
	return s.Ownership.Put(ownershipKey(v.NodeId, v.Path), VolumeOwnership{Cloud: cloud, StorageClass: class, Node: v.NodeId, Path: v.Path, Pool: v.Pool, Identity: v.Identity})
}
func (s *VolumeService) ownershipFor(v *Volume) (VolumeOwnership, bool, error) {
	if s.Ownership == nil {
		return VolumeOwnership{}, false, ErrUnavailable
	}
	o, err := s.Ownership.Get(ownershipKey(v.NodeId, v.Path))
	if errors.Is(err, ErrNotFound) {
		return VolumeOwnership{}, false, nil
	}
	if err != nil {
		return VolumeOwnership{}, false, fmt.Errorf("%w: cannot read volume ownership: %w", ErrUnavailable, err)
	}
	return o, o.Path == v.Path && o.Node == v.NodeId && o.Pool == v.Pool && o.Identity != "" && o.Identity == v.Identity, nil
}

func (s *VolumeService) OwnershipFor(v *Volume) (VolumeOwnership, bool) {
	o, owned, _ := s.ownershipFor(v)
	return o, owned
}

func (s *VolumeService) Owned(v *Volume) bool {
	_, owned := s.OwnershipFor(v)
	return owned
}

func (s *VolumeService) requireOwned(v *Volume) error {
	_, owned, err := s.ownershipFor(v)
	if err != nil {
		return err
	}
	if !owned {
		return &AdoptionRequiredError{Message: "Vmango does not own this volume. To take ownership of an eligible detached volume, POST to its /adopt endpoint."}
	}
	return nil
}

func (s *VolumeService) adoptableVolume(node, path, identity string) (*Volume, error) {
	v, err := s.Get(path, node)
	if err != nil {
		return nil, err
	}
	if v.Metadata.Hidden || v.OwnerVM != "" {
		return nil, ErrVolumeNotFound
	}
	if identity == "" || v.Identity != identity || path != v.Path || node != v.NodeId {
		return nil, fmt.Errorf("%w: cannot confirm the accepted volume identity", ErrConflict)
	}
	if v.Metadata.Protected || v.AttachedTo != "" {
		return nil, fmt.Errorf("%w: volume is protected or attached", ErrConflict)
	}
	_, owned, err := s.ownershipFor(v)
	if err != nil {
		return nil, err
	}
	if owned {
		return nil, fmt.Errorf("%w: volume is already owned", ErrConflict)
	}
	if err := s.validateDetachedStorage(node, path); err != nil {
		return nil, err
	}
	return v, nil
}

func ownershipFailure(v *Volume, err error) error {
	return &tasks.DiagnosticError{Details: tasks.Diagnostic{Message: "Volume was created but ownership metadata could not be persisted: " + err.Error(), Operation: "record-volume-ownership", Backend: "filesystem"}, Cause: err, Effects: []tasks.Effect{{Resource: VolumeRef(v.NodeId, v.Path), Action: "created", At: time.Now().UTC()}}}
}
