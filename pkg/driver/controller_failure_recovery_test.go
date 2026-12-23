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

package driver

import (
	"context"
	"errors"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudstack/cloudstack-csi-driver/pkg/cloud"
	"github.com/cloudstack/cloudstack-csi-driver/pkg/cloud/fake"
	"github.com/cloudstack/cloudstack-csi-driver/pkg/util"
)

// A snapshot that failed after an earlier call returned its ID must not be
// replaced: the snapshotter keeps the first ID it gets, so a new snapshot would
// be orphaned and the VolumeSnapshot would point at the deleted one.
func TestCreateSnapshotDoesNotReplaceAFailedSnapshot(t *testing.T) {
	conn := fake.New()
	cs := NewControllerServer(conn)
	req := &csi.CreateSnapshotRequest{Name: "snap-retry", SourceVolumeId: restoreTestSourceVolume}

	first, err := cs.CreateSnapshot(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := conn.GetSnapshotByID(context.Background(), first.GetSnapshot().GetSnapshotId())
	if err != nil {
		t.Fatal(err)
	}
	failed.State = "Error" // the backup failed after the ID was returned

	_, err = cs.CreateSnapshot(context.Background(), req)
	if status.Code(err) != codes.Internal {
		t.Fatalf("CreateSnapshot after the snapshot failed: %v, want Internal", err)
	}
	got, err := conn.GetSnapshotByName(context.Background(), req.GetName())
	if err != nil || got.ID != failed.ID {
		t.Errorf("snapshot named %s is %+v (%v), want the failed %s and no new one", req.GetName(), got, err, failed.ID)
	}
}

// otherZoneSnapshotConnector reports every snapshot in another zone.
type otherZoneSnapshotConnector struct {
	*restoreCheckConnector
}

func (c *otherZoneSnapshotConnector) GetSnapshotByID(ctx context.Context, id string) (*cloud.Snapshot, error) {
	snap, err := c.restoreCheckConnector.GetSnapshotByID(ctx, id)
	if err != nil {
		return nil, err
	}
	other := *snap
	other.ZoneID = "snapshot-zone"

	return &other, nil
}

// The first attempt must apply the same zone check as a retry: no volume is
// created in a zone the topology request does not allow.
func TestCreateVolumeFromSnapshotInOtherZoneFailsBeforeRestoring(t *testing.T) {
	inner := &restoreCheckConnector{Interface: fake.New()}
	cs := NewControllerServer(&otherZoneSnapshotConnector{inner})
	req := restoreRequest(t, cs, "pvc-other-zone", 1)
	req.AccessibilityRequirements = &csi.TopologyRequirement{
		Requisite: []*csi.Topology{Topology{ZoneID: "node-zone"}.ToCSI()},
	}

	_, err := cs.CreateVolume(context.Background(), req)
	if got := status.Code(err); got != codes.ResourceExhausted {
		t.Errorf("CreateVolume code = %v, want ResourceExhausted (err: %v)", got, err)
	}
	if inner.restores != 0 {
		t.Errorf("snapshot restored %d times; want 0", inner.restores)
	}

	// One of several requisite zones is enough.
	req.AccessibilityRequirements.Requisite = append(req.AccessibilityRequirements.Requisite, Topology{ZoneID: "snapshot-zone"}.ToCSI())
	if _, err := cs.CreateVolume(context.Background(), req); err != nil {
		t.Errorf("CreateVolume with the snapshot's zone among the requisite zones: %v", err)
	}
}

// failTagConnector cannot tag volumes (for example no createTags permission).
type failTagConnector struct {
	*restoreCheckConnector
}

func (c *failTagConnector) TagVolume(context.Context, string, map[string]string) error {
	return errors.New("createTags not allowed")
}

func TestCreateVolumeFromSnapshotSucceedsWhenTaggingFails(t *testing.T) {
	inner := &restoreCheckConnector{Interface: fake.New()}
	cs := NewControllerServer(&failTagConnector{inner})
	req := restoreRequest(t, cs, "pvc-no-tags", 2)

	resp, err := cs.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if got, want := resp.GetVolume().GetCapacityBytes(), util.GigaBytesToBytes(2); got != want {
		t.Errorf("capacity = %d, want %d", got, want)
	}
	if inner.restores != 1 {
		t.Errorf("snapshot restored %d times; want 1", inner.restores)
	}
}

// snapshotSizedRestoreConnector restores at the snapshot's size (1 GB here) and
// ignores the requested size, as CloudStack does.
type snapshotSizedRestoreConnector struct {
	*restoreCheckConnector
}

func (c *snapshotSizedRestoreConnector) CreateVolumeFromSnapshot(ctx context.Context, zoneID, name, projectID, snapshotID string, _ int64) (*cloud.Volume, error) {
	return c.restoreCheckConnector.CreateVolumeFromSnapshot(ctx, zoneID, name, projectID, snapshotID, 1)
}

// When growing a fresh restore fails, the restore is kept and the error is
// retryable: the provisioner keeps going (and cleans up if the claim is
// deleted), and the retry only resizes instead of copying the snapshot again.
func TestCreateVolumeFromSnapshotKeepsRestoreWhenResizeFails(t *testing.T) {
	conn := &restoreCheckConnector{Interface: fake.New(), failResize: true}
	cs := NewControllerServer(&snapshotSizedRestoreConnector{conn})
	req := restoreRequest(t, cs, "pvc-grow-fails", 2)

	_, err := cs.CreateVolume(context.Background(), req)
	if got := status.Code(err); got != codes.Unavailable {
		t.Fatalf("CreateVolume code = %v, want Unavailable (err: %v)", got, err)
	}
	if _, err := conn.GetVolumeByName(context.Background(), req.GetName()); err != nil {
		t.Fatalf("restored volume was deleted after the failed resize: %v", err)
	}

	conn.failResize = false
	resp, err := cs.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got, want := resp.GetVolume().GetCapacityBytes(), util.GigaBytesToBytes(2); got != want {
		t.Errorf("capacity = %d, want %d", got, want)
	}
	if conn.restores != 1 {
		t.Errorf("snapshot restored %d times; want 1", conn.restores)
	}
}

// unsizedSnapshotConnector reports snapshots without a virtualsize, of a source
// volume that still exists (and may have grown since the snapshot).
type unsizedSnapshotConnector struct {
	cloud.Interface
}

func (c *unsizedSnapshotConnector) CreateSnapshot(ctx context.Context, volumeID, name string) (*cloud.Snapshot, error) {
	snap, err := c.Interface.CreateSnapshot(ctx, volumeID, name)
	if err != nil {
		return nil, err
	}
	unsized := *snap
	unsized.Size = 0

	return &unsized, nil
}

func (c *unsizedSnapshotConnector) ListSnapshots(ctx context.Context, volumeID, snapshotID string) ([]*cloud.Snapshot, error) {
	snaps, err := c.Interface.ListSnapshots(ctx, volumeID, snapshotID)
	out := make([]*cloud.Snapshot, 0, len(snaps))
	for _, s := range snaps {
		unsized := *s
		unsized.Size = 0
		out = append(out, &unsized)
	}

	return out, err
}

// The restore size is what CloudStack reports for the snapshot (virtualsize),
// not a separate lookup of the source volume. (CloudStack itself fills
// virtualsize from the volume's current size; see CreateSnapshot.)
func TestSnapshotSizeIsNotTheCurrentVolumeSize(t *testing.T) {
	cs := NewControllerServer(&unsizedSnapshotConnector{fake.New()})
	created, err := cs.CreateSnapshot(context.Background(), &csi.CreateSnapshotRequest{Name: "snap-unsized", SourceVolumeId: restoreTestSourceVolume})
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if got := created.GetSnapshot().GetSizeBytes(); got != 0 {
		t.Errorf("CreateSnapshot SizeBytes = %d, want 0 (unknown)", got)
	}

	list, err := cs.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{SnapshotId: created.GetSnapshot().GetSnapshotId()})
	if err != nil {
		t.Fatalf("ListSnapshots: %v", err)
	}
	if got := list.GetEntries()[0].GetSnapshot().GetSizeBytes(); got != 0 {
		t.Errorf("ListSnapshots SizeBytes = %d, want 0 (unknown)", got)
	}
}
