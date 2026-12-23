//
// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.
//

package cloud

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/apache/cloudstack-go/v2/cloudstack"
	"k8s.io/klog/v2"

	"github.com/cloudstack/cloudstack-csi-driver/pkg/util"
)

func mapVolume(vol *cloudstack.Volume) *Volume {
	return &Volume{
		ID:               vol.Id,
		Name:             vol.Name,
		Size:             vol.Size,
		DiskOfferingID:   vol.Diskofferingid,
		DomainID:         vol.Domainid,
		ProjectID:        vol.Projectid,
		ZoneID:           vol.Zoneid,
		VirtualMachineID: vol.Virtualmachineid,
		DeviceID:         strconv.FormatInt(vol.Deviceid, 10),
		State:            vol.State,
		Tags:             mapTags(vol.Tags),
	}
}

func mapTags(tags []cloudstack.Tags) map[string]string {
	if len(tags) == 0 {
		return nil
	}
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		m[t.Key] = t.Value
	}

	return m
}

func (c *client) GetVolumeByID(ctx context.Context, volumeID string) (*Volume, error) {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("CloudStack API call", "command", "GetVolumeByID", "params", map[string]string{
		"id": volumeID,
	})

	volume, count, err := c.Volume.GetVolumeByID(volumeID)
	if err != nil {
		if count == 0 {
			return nil, ErrNotFound
		}

		return nil, err
	}

	return mapVolume(volume), nil
}

// GetVolumeByName returns the usable volume with this name. CloudStack keeps a
// volume whose creation failed (for example a restore from a snapshot) in
// Destroy state under the same name until it is expunged, and every failed
// retry adds another one, so destroyed volumes are ignored.
func (c *client) GetVolumeByName(ctx context.Context, name string) (*Volume, error) {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("CloudStack API call", "command", "ListVolumes", "params", map[string]string{
		"name": name,
	})
	if name == "" {
		return nil, errors.New("invalid volume name: empty string")
	}
	p := c.Volume.NewListVolumesParams()
	p.SetName(name)
	if c.projectID != "" {
		p.SetProjectid(c.projectID)
	}
	l, err := c.Volume.ListVolumes(p)
	if err != nil {
		return nil, err
	}

	var found *cloudstack.Volume
	for _, vol := range l.Volumes {
		// The name filter of listVolumes is not guaranteed to be exact.
		if vol.Name != name || isDestroyedVolumeState(vol.State) {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("more than one volume named %q: %s and %s", name, found.Id, vol.Id)
		}
		found = vol
	}
	if found == nil {
		return nil, ErrNotFound
	}

	return mapVolume(found), nil
}

// isDestroyedVolumeState reports whether a volume in this state is deleted or
// being deleted.
func isDestroyedVolumeState(state string) bool {
	switch state {
	case "Destroy", "Expunging", "Expunged":
		return true
	default:
		return false
	}
}

func (c *client) CreateVolume(ctx context.Context, diskOfferingID, zoneID, name string, sizeInGB int64) (string, error) {
	logger := klog.FromContext(ctx)
	p := c.Volume.NewCreateVolumeParams()
	p.SetDiskofferingid(diskOfferingID)
	p.SetZoneid(zoneID)
	p.SetName(name)
	p.SetSize(sizeInGB)
	// There is no create function that uses the client default project id option
	if c.projectID != "" {
		p.SetProjectid(c.projectID)
	}
	logger.V(2).Info("CloudStack API call", "command", "CreateVolume", "params", map[string]string{
		"diskofferingid": diskOfferingID,
		"zoneid":         zoneID,
		"name":           name,
		"size":           strconv.FormatInt(sizeInGB, 10),
	})
	vol, err := c.Volume.CreateVolume(p)
	if err != nil {
		return "", err
	}

	return vol.Id, nil
}

func (c *client) DeleteVolume(ctx context.Context, id string) error {
	logger := klog.FromContext(ctx)
	p := c.Volume.NewDeleteVolumeParams(id)
	logger.V(2).Info("CloudStack API call", "command", "DeleteVolume", "params", map[string]string{
		"id": id,
	})
	_, err := c.Volume.DeleteVolume(p)

	// Errors are returned as they are. CloudStack uses the same error code for
	// "no such volume" and for refusals such as "volume is attached", so the
	// caller checks whether the volume still exists before treating a failed
	// delete as done.
	return err
}

func (c *client) AttachVolume(ctx context.Context, volumeID, vmID string) (string, error) {
	logger := klog.FromContext(ctx)
	p := c.Volume.NewAttachVolumeParams(volumeID, vmID)
	logger.V(2).Info("CloudStack API call", "command", "AttachVolume", "params", map[string]string{
		"id":               volumeID,
		"virtualmachineid": vmID,
	})
	r, err := c.Volume.AttachVolume(p)
	if err != nil {
		return "", err
	}

	return strconv.FormatInt(r.Deviceid, 10), nil
}

func (c *client) DetachVolume(ctx context.Context, volumeID string) error {
	logger := klog.FromContext(ctx)
	p := c.Volume.NewDetachVolumeParams()
	p.SetId(volumeID)
	logger.V(2).Info("CloudStack API call", "command", "DetachVolume", "params", map[string]string{
		"id": volumeID,
	})
	_, err := c.Volume.DetachVolume(p)

	return err
}

// ExpandVolume expands the volume to new size.
func (c *client) ExpandVolume(ctx context.Context, volumeID string, newSizeInGB int64) error {
	logger := klog.FromContext(ctx)
	volume, _, err := c.Volume.GetVolumeByID(volumeID)
	if err != nil {
		return fmt.Errorf("failed to retrieve volume '%s': %w", volumeID, err)
	}
	if volume.State != "Allocated" && volume.State != "Ready" {
		return fmt.Errorf("volume '%s' is not in 'Allocated' or 'Ready' state to get resized", volumeID)
	}
	currentSize := volume.Size
	currentSizeInGB := util.RoundUpBytesToGB(currentSize)
	volumeName := volume.Name
	p := c.Volume.NewResizeVolumeParams(volumeID)
	p.SetId(volumeID)
	p.SetSize(newSizeInGB)
	logger.V(2).Info("CloudStack API call", "command", "ExpandVolume", "params", map[string]string{
		"name":           volumeName,
		"volumeid":       volumeID,
		"current_size":   strconv.FormatInt(currentSizeInGB, 10),
		"requested_size": strconv.FormatInt(newSizeInGB, 10),
	})
	// Execute the API call to resize the volume.
	_, err = c.Volume.ResizeVolume(p)
	if err != nil {
		// Handle the error accordingly
		return fmt.Errorf("failed to expand volume '%s': %w", volumeID, err)
	}

	return nil
}

func (c *client) CreateVolumeFromSnapshot(ctx context.Context, zoneID, name, projectID, snapshotID string, sizeInGB int64) (*Volume, error) {
	logger := klog.FromContext(ctx)

	p := c.Volume.NewCreateVolumeParams()
	p.SetZoneid(zoneID)
	if projectID != "" {
		p.SetProjectid(projectID)
	}
	p.SetName(name)
	p.SetSize(sizeInGB)
	p.SetSnapshotid(snapshotID)

	logger.V(2).Info("CloudStack API call", "command", "CreateVolume", "params", map[string]string{
		"name":       name,
		"size":       strconv.FormatInt(sizeInGB, 10),
		"snapshotid": snapshotID,
		"zoneid":     zoneID,
	})
	// Execute the API call to create volume from snapshot
	vol, err := c.Volume.CreateVolume(p)
	if err != nil {
		// Handle the error accordingly
		return nil, fmt.Errorf("failed to create volume from snapshot '%s': %w", snapshotID, err)
	}

	return &Volume{
		ID:               vol.Id,
		Name:             vol.Name,
		Size:             vol.Size,
		DiskOfferingID:   vol.Diskofferingid,
		DomainID:         vol.Domainid,
		ProjectID:        vol.Projectid,
		ZoneID:           vol.Zoneid,
		VirtualMachineID: vol.Virtualmachineid,
		DeviceID:         strconv.FormatInt(vol.Deviceid, 10),
		State:            vol.State,
		Tags:             mapTags(vol.Tags),
	}, nil
}

func (c *client) TagVolume(ctx context.Context, volumeID string, tags map[string]string) error {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("CloudStack API call", "command", "CreateTags", "params", map[string]string{
		"resourceids":  volumeID,
		"resourcetype": "Volume",
	}, "tags", tags)
	p := c.Resourcetags.NewCreateTagsParams([]string{volumeID}, "Volume", tags)
	if _, err := c.Resourcetags.CreateTags(p); err != nil {
		return fmt.Errorf("failed to tag volume '%s': %w", volumeID, err)
	}

	return nil
}
