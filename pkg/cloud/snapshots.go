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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

// Snapshot states that GetSnapshotByName ignores.
const (
	snapshotStateError     = "Error"
	snapshotStateDestroyed = "Destroyed"
)

func (c *client) GetSnapshotByID(ctx context.Context, snapshotID string) (*Snapshot, error) {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("CloudStack API call", "command", "GetSnapshotByID", "params", map[string]string{
		"id": snapshotID,
	})

	snapshot, count, err := c.Snapshot.GetSnapshotByID(snapshotID)
	if err != nil {
		if count == 0 {
			return nil, ErrNotFound
		}

		return nil, err
	}

	return &Snapshot{
		ID:        snapshot.Id,
		Name:      snapshot.Name,
		State:     snapshot.State,
		Size:      snapshot.Virtualsize,
		DomainID:  snapshot.Domainid,
		ProjectID: snapshot.Projectid,
		ZoneID:    snapshot.Zoneid,
		VolumeID:  snapshot.Volumeid,
		CreatedAt: snapshot.Created,
	}, nil
}

func (c *client) CreateSnapshot(ctx context.Context, volumeID, name string) (*Snapshot, error) {
	logger := klog.FromContext(ctx)
	p := c.Snapshot.NewCreateSnapshotParams(volumeID)
	p.SetName(name)
	logger.V(2).Info("CloudStack API call", "command", "CreateSnapshot", "params", map[string]string{
		"volumeid": volumeID,
		"name":     name,
	})

	snapshot, err := c.Snapshot.CreateSnapshot(p)
	if err != nil {
		// A failed snapshot job leaves the snapshot listed in Error state. It was
		// created by this call and its ID was never returned, so delete it: the
		// retry can then take the snapshot again.
		c.deleteFailedSnapshots(ctx, volumeID, name)

		return nil, status.Errorf(codes.Internal, "Error %v", err)
	}

	return &Snapshot{
		ID:        snapshot.Id,
		Name:      snapshot.Name,
		State:     snapshot.State,
		Size:      snapshot.Virtualsize,
		DomainID:  snapshot.Domainid,
		ProjectID: snapshot.Projectid,
		ZoneID:    snapshot.Zoneid,
		VolumeID:  snapshot.Volumeid,
		CreatedAt: snapshot.Created,
	}, nil
}

func (c *client) DeleteSnapshot(_ context.Context, snapshotID string) error {
	p := c.Snapshot.NewDeleteSnapshotParams(snapshotID)
	_, err := c.Snapshot.DeleteSnapshot(p)

	// Errors are returned as they are. CloudStack reports an already deleted
	// snapshot with several different messages, so the caller checks whether
	// the snapshot still exists instead of matching error text.
	return err
}

// GetSnapshotByName returns the snapshot with this name. Deleted (Destroyed)
// snapshots are ignored. A failed (Error) snapshot is returned only when no
// other snapshot has the name: its ID may already have been returned to the
// snapshotter, which keeps the first ID it gets, so it must not be replaced.
func (c *client) GetSnapshotByName(ctx context.Context, name string) (*Snapshot, error) {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("CloudStack API call", "command", "ListSnapshots", "params", map[string]string{
		"name": name,
	})
	if name == "" {
		return nil, errors.New("invalid snapshot name: empty string")
	}
	p := c.Snapshot.NewListSnapshotsParams()
	p.SetName(name)
	if c.projectID != "" {
		p.SetProjectid(c.projectID)
	}
	l, err := c.Snapshot.ListSnapshots(p)
	if err != nil {
		return nil, err
	}

	var found, failed *Snapshot
	for _, snapshot := range l.Snapshots {
		// The name filter of listSnapshots is not guaranteed to be exact.
		if snapshot.Name != name || snapshot.State == snapshotStateDestroyed {
			continue
		}
		s := &Snapshot{
			ID:        snapshot.Id,
			Name:      snapshot.Name,
			State:     snapshot.State,
			Size:      snapshot.Virtualsize,
			DomainID:  snapshot.Domainid,
			ProjectID: snapshot.Projectid,
			ZoneID:    snapshot.Zoneid,
			VolumeID:  snapshot.Volumeid,
			CreatedAt: snapshot.Created,
		}
		if snapshot.State == snapshotStateError {
			failed = s

			continue
		}
		if found != nil {
			return nil, fmt.Errorf("more than one snapshot named %q: %s and %s", name, found.ID, s.ID)
		}
		found = s
	}
	if found != nil {
		return found, nil
	}
	if failed != nil {
		return failed, nil
	}

	return nil, ErrNotFound
}

func (c *client) ListSnapshots(ctx context.Context, volumeID, snapshotID string) ([]*Snapshot, error) {
	logger := klog.FromContext(ctx)
	p := c.Snapshot.NewListSnapshotsParams()
	// snapshotID is optional: csi.ListSnapshotsRequest
	if snapshotID != "" {
		p.SetId(snapshotID)
	}
	// volumeID is optional: csi.ListSnapshotsRequest
	if volumeID != "" {
		p.SetVolumeid(volumeID)
	}

	// There is no list function that uses the client default project id option
	if c.projectID != "" {
		p.SetProjectid(c.projectID)
	}

	logger.V(2).Info("CloudStack API call", "command", "ListSnapshots", "params", map[string]string{
		"id":       snapshotID,
		"volumeid": volumeID,
	})
	l, err := c.Snapshot.ListSnapshots(p)
	if err != nil {
		return nil, err
	}
	if l.Count == 0 {
		return []*Snapshot{}, nil
	}
	result := make([]*Snapshot, 0, l.Count)
	for _, snapshot := range l.Snapshots {
		s := &Snapshot{
			ID:        snapshot.Id,
			Name:      snapshot.Name,
			State:     snapshot.State,
			Size:      snapshot.Virtualsize,
			DomainID:  snapshot.Domainid,
			ProjectID: snapshot.Projectid,
			ZoneID:    snapshot.Zoneid,
			VolumeID:  snapshot.Volumeid,
			CreatedAt: snapshot.Created,
		}
		result = append(result, s)
	}

	return result, nil
}

// deleteFailedSnapshots deletes the snapshots of volumeID named name that are in
// Error state, after CreateSnapshot failed. CloudStack keeps them listed after a
// failed attempt. Best effort: errors are only logged.
func (c *client) deleteFailedSnapshots(ctx context.Context, volumeID, name string) {
	logger := klog.FromContext(ctx)
	p := c.Snapshot.NewListSnapshotsParams()
	p.SetName(name)
	p.SetVolumeid(volumeID)
	if c.projectID != "" {
		p.SetProjectid(c.projectID)
	}
	l, err := c.Snapshot.ListSnapshots(p)
	if err != nil {
		logger.Error(err, "Cannot list failed snapshots to clean up", "name", name, "volumeID", volumeID)

		return
	}
	for _, snapshot := range l.Snapshots {
		if snapshot.Name != name || snapshot.Volumeid != volumeID || snapshot.State != snapshotStateError {
			continue
		}
		logger.Info("Deleting the snapshot that failed in CloudStack", "snapshotID", snapshot.Id, "name", name)
		if _, err := c.Snapshot.DeleteSnapshot(c.Snapshot.NewDeleteSnapshotParams(snapshot.Id)); err != nil {
			logger.Error(err, "Cannot delete failed snapshot", "snapshotID", snapshot.Id)
		}
	}
}
