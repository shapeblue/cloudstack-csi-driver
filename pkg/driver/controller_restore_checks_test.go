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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudstack/cloudstack-csi-driver/pkg/cloud"
	"github.com/cloudstack/cloudstack-csi-driver/pkg/cloud/fake"
	"github.com/cloudstack/cloudstack-csi-driver/pkg/util"
)

// restoreCheckConnector wraps the fake connector: it reports a snapshot size,
// counts restores and resizes, and can fail resizes.
type restoreCheckConnector struct {
	cloud.Interface

	snapshotSize int64
	restores     int
	resizes      int
	failResize   bool
}

func (c *restoreCheckConnector) GetSnapshotByID(ctx context.Context, id string) (*cloud.Snapshot, error) {
	snap, err := c.Interface.GetSnapshotByID(ctx, id)
	if err != nil || c.snapshotSize == 0 {
		return snap, err
	}
	sized := *snap
	sized.Size = c.snapshotSize

	return &sized, nil
}

func (c *restoreCheckConnector) CreateVolumeFromSnapshot(ctx context.Context, zoneID, name, projectID, snapshotID string, sizeInGB int64) (*cloud.Volume, error) {
	c.restores++

	return c.Interface.CreateVolumeFromSnapshot(ctx, zoneID, name, projectID, snapshotID, sizeInGB)
}

func (c *restoreCheckConnector) ExpandVolume(ctx context.Context, volumeID string, newSizeInGB int64) error {
	c.resizes++
	if c.failResize {
		return status.Error(codes.Internal, "resize failed")
	}

	return c.Interface.ExpandVolume(ctx, volumeID, newSizeInGB)
}

func TestCreateVolumeFromSnapshotLargerThanLimitFailsBeforeRestoring(t *testing.T) {
	conn := &restoreCheckConnector{Interface: fake.New(), snapshotSize: util.GigaBytesToBytes(2)}
	cs := NewControllerServer(conn)
	req := restoreRequest(t, cs, "pvc-limit", 1)
	req.CapacityRange.LimitBytes = util.GigaBytesToBytes(1)

	_, err := cs.CreateVolume(context.Background(), req)
	if got := status.Code(err); got != codes.OutOfRange {
		t.Errorf("CreateVolume code = %v, want OutOfRange (err: %v)", got, err)
	}
	if conn.restores != 0 {
		t.Errorf("snapshot was restored %d times; want 0", conn.restores)
	}
}

// stateConnector reports a fixed CloudStack state for volumes looked up by name.
type stateConnector struct {
	*restoreCheckConnector

	state string
}

func (c *stateConnector) GetVolumeByName(ctx context.Context, name string) (*cloud.Volume, error) {
	vol, err := c.restoreCheckConnector.GetVolumeByName(ctx, name)
	if err == nil {
		vol.State = c.state
	}

	return vol, err
}

func TestCreateVolumeRetryWaitsForRestoreInProgress(t *testing.T) {
	cases := map[string]codes.Code{
		"Creating":  codes.Aborted,
		"Allocated": codes.Aborted,
		"Destroy":   codes.AlreadyExists,
		"Error":     codes.AlreadyExists,
	}
	for state, want := range cases {
		inner := &restoreCheckConnector{Interface: fake.New()}
		cs := NewControllerServer(inner)
		req := restoreRequest(t, cs, "pvc-state-"+state, 1)
		if _, err := cs.CreateVolume(context.Background(), req); err != nil {
			t.Fatalf("first CreateVolume failed: %v", err)
		}

		// The retry finds the volume in the given state and asks for more space.
		cs = NewControllerServer(&stateConnector{restoreCheckConnector: inner, state: state})
		req.CapacityRange = &csi.CapacityRange{RequiredBytes: util.GigaBytesToBytes(2)}
		_, err := cs.CreateVolume(context.Background(), req)
		if got := status.Code(err); got != want {
			t.Errorf("state %s: CreateVolume code = %v, want %v (err: %v)", state, got, want, err)
		}
		if inner.resizes != 0 {
			t.Errorf("state %s: volume resized %d times; want 0", state, inner.resizes)
		}
		if _, err := inner.GetVolumeByName(context.Background(), req.GetName()); err != nil {
			t.Errorf("state %s: volume no longer exists: %v", state, err)
		}
	}
}

func TestCreateVolumeRetryInOtherZoneIsNotResized(t *testing.T) {
	conn := &restoreCheckConnector{Interface: fake.New()}
	cs := NewControllerServer(conn)
	req := restoreRequest(t, cs, "pvc-zone", 1)
	if _, err := cs.CreateVolume(context.Background(), req); err != nil {
		t.Fatalf("first CreateVolume failed: %v", err)
	}

	// The retry asks for more space in another zone, and resizing fails.
	conn.failResize = true
	req.CapacityRange = &csi.CapacityRange{RequiredBytes: util.GigaBytesToBytes(2)}
	req.AccessibilityRequirements = &csi.TopologyRequirement{
		Requisite: []*csi.Topology{Topology{ZoneID: "another-zone"}.ToCSI()},
	}
	_, err := cs.CreateVolume(context.Background(), req)
	if got := status.Code(err); got != codes.ResourceExhausted {
		t.Errorf("CreateVolume code = %v, want ResourceExhausted (err: %v)", got, err)
	}
	if conn.resizes != 0 {
		t.Errorf("volume resized %d times; want 0 for a volume in another zone", conn.resizes)
	}
	if _, err := conn.GetVolumeByName(context.Background(), req.GetName()); err != nil {
		t.Errorf("volume was deleted: %v", err)
	}
}

func TestCreateVolumeRetryKeepsVolumeWhenResizeFails(t *testing.T) {
	conn := &restoreCheckConnector{Interface: fake.New()}
	cs := NewControllerServer(conn)
	req := restoreRequest(t, cs, "pvc-keep", 1)
	if _, err := cs.CreateVolume(context.Background(), req); err != nil {
		t.Fatalf("first CreateVolume failed: %v", err)
	}

	conn.failResize = true
	req.CapacityRange = &csi.CapacityRange{RequiredBytes: util.GigaBytesToBytes(2)}
	if _, err := cs.CreateVolume(context.Background(), req); err == nil {
		t.Fatal("CreateVolume succeeded although the resize failed")
	}
	if _, err := conn.GetVolumeByName(context.Background(), req.GetName()); err != nil {
		t.Fatalf("adopted volume was deleted after a failed resize: %v", err)
	}

	// Once resizing works again, the retry reuses and grows the same volume.
	conn.failResize = false
	resp, err := cs.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if got, want := resp.GetVolume().GetCapacityBytes(), util.GigaBytesToBytes(2); got != want {
		t.Errorf("capacity = %d, want %d", got, want)
	}
	if conn.restores != 1 {
		t.Errorf("snapshot restored %d times; want 1", conn.restores)
	}
}

// maxCheckConnector adds a maximum custom disk size to restoreCheckConnector.
type maxCheckConnector struct {
	*restoreCheckConnector

	maxGB int64
}

func (c *maxCheckConnector) GetMaxCustomDiskSizeGB(context.Context) (int64, error) {
	return c.maxGB, nil
}

func TestCreateVolumeRetryAboveMaxSizeKeepsVolume(t *testing.T) {
	inner := &restoreCheckConnector{Interface: fake.New()}
	cs := NewControllerServer(&maxCheckConnector{restoreCheckConnector: inner, maxGB: 1024})
	req := restoreRequest(t, cs, "pvc-max-retry", 1)
	if _, err := cs.CreateVolume(context.Background(), req); err != nil {
		t.Fatalf("first CreateVolume failed: %v", err)
	}

	req.CapacityRange = &csi.CapacityRange{RequiredBytes: util.GigaBytesToBytes(2000)}
	_, err := cs.CreateVolume(context.Background(), req)
	if got := status.Code(err); got != codes.OutOfRange {
		t.Errorf("CreateVolume code = %v, want OutOfRange (err: %v)", got, err)
	}
	if inner.resizes != 0 {
		t.Errorf("volume resized %d times; want 0", inner.resizes)
	}
	if _, err := inner.GetVolumeByName(context.Background(), req.GetName()); err != nil {
		t.Errorf("existing volume was deleted: %v", err)
	}
}

func TestCreateVolumeRetryRejectsVolumeFromOtherSource(t *testing.T) {
	cs := NewControllerServer(fake.New())
	req := restoreRequest(t, cs, "pvc-source", 1)
	if _, err := cs.CreateVolume(context.Background(), req); err != nil {
		t.Fatalf("first CreateVolume failed: %v", err)
	}

	// Same name, another snapshot.
	other := restoreRequest(t, cs, "pvc-source-other", 1)
	req.VolumeContentSource = other.GetVolumeContentSource()
	_, err := cs.CreateVolume(context.Background(), req)
	if got := status.Code(err); got != codes.AlreadyExists {
		t.Errorf("restore from another snapshot: code = %v, want AlreadyExists (err: %v)", got, err)
	}

	// Same name as an empty volume, restore requested.
	plain := &csi.CreateVolumeRequest{
		Name:               "pvc-plain",
		CapacityRange:      &csi.CapacityRange{RequiredBytes: util.GigaBytesToBytes(1)},
		VolumeCapabilities: req.GetVolumeCapabilities(),
		Parameters:         req.GetParameters(),
	}
	if _, err := cs.CreateVolume(context.Background(), plain); err != nil {
		t.Fatalf("plain CreateVolume failed: %v", err)
	}
	plain.VolumeContentSource = req.GetVolumeContentSource()
	_, err = cs.CreateVolume(context.Background(), plain)
	if got := status.Code(err); got != codes.AlreadyExists {
		t.Errorf("restore over an empty volume: code = %v, want AlreadyExists (err: %v)", got, err)
	}

	// And the other way round: a restored volume is not returned for an empty-volume request.
	restored := restoreRequest(t, cs, "pvc-restored", 1)
	if _, err := cs.CreateVolume(context.Background(), restored); err != nil {
		t.Fatalf("restore failed: %v", err)
	}
	restored.VolumeContentSource = nil
	restored.Parameters = map[string]string{DiskOfferingKey: "fake-disk-offering"}
	_, err = cs.CreateVolume(context.Background(), restored)
	if got := status.Code(err); got != codes.AlreadyExists {
		t.Errorf("empty-volume request over a restored volume: code = %v, want AlreadyExists (err: %v)", got, err)
	}
}

// untaggedConnector drops volume tags, like volumes created by an older driver version.
type untaggedConnector struct {
	cloud.Interface

	tagged []string // IDs of the volumes TagVolume was called for
}

func (c *untaggedConnector) TagVolume(_ context.Context, volumeID string, _ map[string]string) error {
	c.tagged = append(c.tagged, volumeID)

	return nil
}

func TestCreateVolumeRetryAdoptsAndTagsUntaggedRestore(t *testing.T) {
	conn := &untaggedConnector{Interface: fake.New()}
	cs := NewControllerServer(conn)
	req := restoreRequest(t, cs, "pvc-untagged", 1)
	first, err := cs.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("first CreateVolume failed: %v", err)
	}
	second, err := cs.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if second.GetVolume().GetVolumeId() != first.GetVolume().GetVolumeId() {
		t.Errorf("retry returned %q, want %q", second.GetVolume().GetVolumeId(), first.GetVolume().GetVolumeId())
	}
	id := first.GetVolume().GetVolumeId()
	if len(conn.tagged) != 2 || conn.tagged[0] != id || conn.tagged[1] != id {
		t.Errorf("TagVolume called for %v; want [%s %s] (after the restore and when adopting the untagged volume)", conn.tagged, id, id)
	}
}
