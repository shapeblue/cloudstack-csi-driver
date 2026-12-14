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
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/cloudstack/cloudstack-csi-driver/pkg/cloud"
	"github.com/cloudstack/cloudstack-csi-driver/pkg/cloud/fake"
)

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
