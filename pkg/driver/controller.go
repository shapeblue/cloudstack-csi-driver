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
	"fmt"
	"math/rand"
	"strconv"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/protosanitizer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/klog/v2"

	"github.com/cloudstack/cloudstack-csi-driver/pkg/cloud"
	"github.com/cloudstack/cloudstack-csi-driver/pkg/util"
)

// onlyVolumeCapAccessMode is the only volume capability access
// mode possible for CloudStack: SINGLE_NODE_WRITER, since a
// CloudStack volume can only be attached to a single node at
// any given time.
var onlyVolumeCapAccessMode = csi.VolumeCapability_AccessMode{
	Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
}

type controllerServer struct {
	csi.UnimplementedControllerServer
	// connector is the CloudStack client interface
	connector cloud.Interface

	// A map storing all volumes with ongoing operations so that additional operations
	// for that same volume (as defined by VolumeID/volume name) return an Aborted error
	volumeLocks *util.VolumeLocks

	// A map storing all volumes/snapshots with ongoing operations.
	operationLocks *util.OperationLock
}

// NewControllerServer creates a new Controller gRPC server.
func NewControllerServer(connector cloud.Interface) csi.ControllerServer {
	return &controllerServer{
		connector:      connector,
		volumeLocks:    util.NewVolumeLocks(),
		operationLocks: util.NewOperationLock(),
	}
}

func (cs *controllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(6).Info("CreateVolume: called", "args", protosanitizer.StripSecrets(*req))

	// Check arguments.

	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume name missing in request")
	}
	name := req.GetName()

	volCaps := req.GetVolumeCapabilities()
	if len(volCaps) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume capabilities missing in request")
	}
	if !isValidVolumeCapabilities(volCaps) {
		return nil, status.Error(codes.InvalidArgument, "Volume capabilities not supported. Only SINGLE_NODE_WRITER supported.")
	}

	if req.GetParameters() == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume parameters missing in request")
	}
	diskOfferingID := req.GetParameters()[DiskOfferingKey]
	if diskOfferingID == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Missing parameter %v", DiskOfferingKey)
	}

	if acquired := cs.volumeLocks.TryAcquire(name); !acquired {
		logger.Error(errors.New(util.ErrVolumeOperationAlreadyExistsVolumeName), "failed to acquire volume lock", "volumeName", name)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, name)
	}
	defer cs.volumeLocks.Release(name)

	// Check if this is a volume from snapshot
	var snapshotID string
	if src := req.GetVolumeContentSource(); src != nil {
		if snap := src.GetSnapshot(); snap != nil {
			snapshotID = snap.GetSnapshotId()
		}
	}

	// Check if a volume with that name already exists, e.g. because an earlier
	// attempt timed out after CloudStack had started creating it.
	vol, err := cs.connector.GetVolumeByName(ctx, name)
	switch {
	case err == nil && snapshotID != "":
		return cs.adoptRestoredVolume(ctx, req, vol, snapshotID)
	case err == nil:
		return existingVolumeResponse(req, vol, diskOfferingID)
	case !errors.Is(err, cloud.ErrNotFound):
		return nil, status.Errorf(codes.Internal, "CloudStack error: %v", err)
	}

	// We have to create the volume.

	// Determine volume size using requested capacity range.
	sizeInGB, err := determineSize(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if snapshotID != "" {
		return cs.createVolumeFromSnapshot(ctx, req, name, snapshotID, sizeInGB)
	}

	// Determine zone using topology constraints.
	var zoneID string
	topologyRequirement := req.GetAccessibilityRequirements()
	if topologyRequirement == nil || topologyRequirement.GetRequisite() == nil { //nolint:nestif
		// No topology requirement. Use random zone.
		zones, err := cs.connector.ListZonesID(ctx)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		n := len(zones)
		if n == 0 {
			return nil, status.Error(codes.Internal, "No zone available")
		}
		zoneID = zones[rand.Intn(n)] //nolint:gosec
	} else {
		reqTopology := topologyRequirement.GetRequisite()
		if len(reqTopology) > 1 {
			return nil, status.Error(codes.InvalidArgument, "Too many topology requirements")
		}
		t, err := NewTopology(reqTopology[0])
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "Cannot parse topology requirements")
		}
		zoneID = t.ZoneID
	}

	logger.Info("Creating new volume",
		"name", name,
		"size", sizeInGB,
		"offering", diskOfferingID,
		"zone", zoneID,
	)

	volID, err := cs.connector.CreateVolume(ctx, diskOfferingID, zoneID, name, sizeInGB)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Cannot create volume %s: %v", name, err.Error())
	}

	// Record that this volume has no source snapshot, so a retry asking for a
	// restore under the same name is not answered with it. Best effort: the
	// volume is usable without the tag.
	if tagErr := cs.connector.TagVolume(ctx, volID, map[string]string{SourceSnapshotTag: NoSourceSnapshot}); tagErr != nil {
		logger.Error(tagErr, "Cannot tag new volume", "volumeID", volID)
	}

	resp := &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      volID,
			CapacityBytes: util.GigaBytesToBytes(sizeInGB),
			VolumeContext: req.GetParameters(),
			ContentSource: req.GetVolumeContentSource(),
			AccessibleTopology: []*csi.Topology{
				Topology{ZoneID: zoneID}.ToCSI(),
			},
		},
	}

	return resp, nil
}

// existingVolumeResponse returns an existing volume with the requested name if
// it suits the request.
func existingVolumeResponse(req *csi.CreateVolumeRequest, vol *cloud.Volume, diskOfferingID string) (*csi.CreateVolumeResponse, error) {
	if src := vol.Tags[SourceSnapshotTag]; src != "" && src != NoSourceSnapshot {
		return nil, status.Errorf(codes.AlreadyExists, "Volume %v already exists but was restored from snapshot %s", req.GetName(), src)
	}
	if ok, message := checkVolumeSuitable(vol, diskOfferingID, req.GetCapacityRange(), req.GetAccessibilityRequirements()); !ok {
		return nil, status.Errorf(codes.AlreadyExists, "Volume %v already exists but does not satisfy request: %s", req.GetName(), message)
	}

	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      vol.ID,
			CapacityBytes: vol.Size,
			VolumeContext: req.GetParameters(),
			AccessibleTopology: []*csi.Topology{
				Topology{ZoneID: vol.ZoneID}.ToCSI(),
			},
		},
	}, nil
}

func checkVolumeSuitable(vol *cloud.Volume,
	diskOfferingID string, capRange *csi.CapacityRange, topologyRequirement *csi.TopologyRequirement,
) (bool, string) {
	if vol.DiskOfferingID != diskOfferingID {
		return false, fmt.Sprintf("Disk offering %s; requested disk offering %s", vol.DiskOfferingID, diskOfferingID)
	}

	if capRange != nil {
		if capRange.GetLimitBytes() > 0 && vol.Size > capRange.GetLimitBytes() {
			return false, fmt.Sprintf("Disk size %v bytes > requested limit size %v bytes", vol.Size, capRange.GetLimitBytes())
		}
		if capRange.GetRequiredBytes() > 0 && vol.Size < capRange.GetRequiredBytes() {
			return false, fmt.Sprintf("Disk size %v bytes < requested required size %v bytes", vol.Size, capRange.GetRequiredBytes())
		}
	}

	if topologyRequirement != nil && topologyRequirement.GetRequisite() != nil {
		reqTopology := topologyRequirement.GetRequisite()
		if len(reqTopology) > 1 {
			return false, "Too many topology requirements"
		}
		t, err := NewTopology(reqTopology[0])
		if err != nil {
			return false, "Cannot parse topology requirements"
		}
		if t.ZoneID != vol.ZoneID {
			return false, fmt.Sprintf("Volume in zone %s, requested zone is %s", vol.ZoneID, t.ZoneID)
		}
	}

	return true, ""
}

// cloudStackStateError is the state of a failed CloudStack volume or snapshot.
const cloudStackStateError = "Error"

// isSnapshotReady reports whether a CloudStack snapshot can be used to restore a
// volume. Snapshots still being created or backed up are not ready; the
// snapshotter then calls CreateSnapshot again until they are. Failed and
// destroyed snapshots can never be restored, so they are not ready either
// (ListSnapshots reports them for pre-provisioned VolumeSnapshotContents).
// An empty state (not reported) is treated as ready to keep the previous behavior.
func isSnapshotReady(state string) bool {
	switch state {
	case "Allocated", "Creating", "CreatedOnPrimary", "BackingUp", "Copying",
		cloudStackStateError, "Destroying", "Destroyed":
		return false
	default:
		return true
	}
}

// createVolumeFromSnapshot restores snapshotID into a new volume of at least sizeInGB.
func (cs *controllerServer) createVolumeFromSnapshot(ctx context.Context, req *csi.CreateVolumeRequest, name, snapshotID string, sizeInGB int64) (*csi.CreateVolumeResponse, error) {
	logger := klog.FromContext(ctx)
	logger.Info("Creating volume from snapshot", "snapshotID", snapshotID)
	logger.V(5).Info("CreateVolume from snapshot", "request", protosanitizer.StripSecrets(req))

	snapshot, err := cs.connector.GetSnapshotByID(ctx, snapshotID)
	if errors.Is(err, cloud.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "Snapshot %v not found", snapshotID)
	} else if err != nil {
		// Error with CloudStack
		return nil, status.Errorf(codes.Internal, "Error %v", err)
	}

	logger.Info("PVC created with", "size", sizeInGB)
	snapshotSizeGiB := util.RoundUpBytesToGB(snapshot.Size)
	if snapshotSizeGiB > sizeInGB {
		logger.Info("Snapshot size is greater than the request PVC, creating volume from snapshot of size", "snapshot size:", snapshotSizeGiB)
		sizeInGB = snapshotSizeGiB
	}

	// The volume can't be smaller than the snapshot, so the snapshot size may
	// push it above the requested limit, which determineSize checked earlier.
	if limit := req.GetCapacityRange().GetLimitBytes(); limit > 0 && util.GigaBytesToBytes(sizeInGB) > limit {
		return nil, status.Errorf(codes.OutOfRange, "Snapshot %s needs a volume of %d GB, above the requested limit of %d bytes",
			snapshotID, sizeInGB, limit)
	}

	// CloudStack restores a snapshot only in the snapshot's zone. Check that
	// zone against the topology request before creating anything, as a retry
	// of this request would (adoptRestoredVolume). ResourceExhausted lets the
	// provisioner pick another node when the volume binds on first use.
	if !zoneAllowed(req.GetAccessibilityRequirements(), snapshot.ZoneID) {
		return nil, status.Errorf(codes.ResourceExhausted, "Snapshot %s is in zone %s, which the requested topology does not allow", snapshotID, snapshot.ZoneID)
	}

	// A restore larger than the snapshot needs a resize afterwards. Check the
	// size against CloudStack's maximum first: otherwise the snapshot would be
	// copied from secondary storage on every retry, only for the resize to fail.
	if sizeInGB > snapshotSizeGiB {
		if maxErr := cs.checkMaxCustomDiskSize(ctx, sizeInGB); maxErr != nil {
			return nil, maxErr
		}
	}

	volFromSnapshot, err := cs.connector.CreateVolumeFromSnapshot(ctx, snapshot.ZoneID, name, snapshot.ProjectID, snapshotID, sizeInGB)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Cannot create volume from snapshot %s: %v", snapshotID, err.Error())
	}

	// Record the source snapshot so retries can tell this restore apart from a
	// same-name volume with other content. Best effort, as for new volumes: a
	// retry adopts an untagged volume and tags it again.
	if tagErr := cs.connector.TagVolume(ctx, volFromSnapshot.ID, map[string]string{SourceSnapshotTag: snapshotID}); tagErr != nil {
		logger.Error(tagErr, "Cannot record source snapshot on restored volume", "volumeID", volFromSnapshot.ID)
	}

	// CloudStack creates the volume at the snapshot's size and ignores a larger
	// requested size, so grow it here to satisfy the PVC request. If that
	// fails, the volume is kept: the retry adopts it and only resizes.
	if growErr := cs.growVolumeFromSnapshot(ctx, volFromSnapshot, snapshotID, sizeInGB); growErr != nil {
		return nil, growErr
	}

	return restoredVolumeResponse(req, volFromSnapshot), nil
}

// adoptRestoredVolume handles a CreateVolume retry for a restore whose volume
// already exists from an earlier attempt, for example after the provisioner
// timed out while CloudStack was still copying the snapshot. The volume keeps
// the snapshot's disk offering, so only size and topology are checked, and the
// content source is returned so the provisioner accepts the volume.
func (cs *controllerServer) adoptRestoredVolume(ctx context.Context, req *csi.CreateVolumeRequest, vol *cloud.Volume, snapshotID string) (*csi.CreateVolumeResponse, error) {
	logger := klog.FromContext(ctx)
	logger.Info("Volume from snapshot already exists, reusing it", "volumeID", vol.ID, "snapshotID", snapshotID, "state", vol.State)

	// Only a volume restored from the same snapshot can be reused. Volumes
	// without the tag were created by an older driver version, or the
	// controller stopped before tagging: they are adopted and tagged below.
	src, tagged := vol.Tags[SourceSnapshotTag]
	if tagged && src != snapshotID {
		if src == NoSourceSnapshot {
			return nil, status.Errorf(codes.AlreadyExists, "Volume %v already exists but was not restored from snapshot %s", req.GetName(), snapshotID)
		}

		return nil, status.Errorf(codes.AlreadyExists, "Volume %v already exists but was restored from snapshot %s, not %s", req.GetName(), src, snapshotID)
	}

	// After a controller restart or a CloudStack job timeout the restore may
	// still be running: don't report it as done or resize it, ask for a retry.
	if err := checkRestoredVolumeState(req.GetName(), vol); err != nil {
		return nil, err
	}

	sizeInGB, err := determineSize(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Check what growing can't fix (zone, upper size limit) before resizing,
	// so an incompatible volume is neither resized nor deleted.
	if !zoneAllowed(req.GetAccessibilityRequirements(), vol.ZoneID) {
		// As on the first attempt: lets the provisioner pick a node in the
		// volume's zone, where the next attempt adopts the volume.
		return nil, status.Errorf(codes.ResourceExhausted, "Volume %v already exists in zone %s, which the requested topology does not allow", req.GetName(), vol.ZoneID)
	}
	limitOnly := &csi.CapacityRange{LimitBytes: req.GetCapacityRange().GetLimitBytes()}
	if ok, message := checkVolumeSuitable(vol, vol.DiskOfferingID, limitOnly, nil); !ok {
		return nil, status.Errorf(codes.AlreadyExists, "Volume %v already exists but does not satisfy request: %s", req.GetName(), message)
	}

	// Growing beyond CloudStack's maximum would fail anyway: report OutOfRange
	// and leave the existing volume alone.
	if util.GigaBytesToBytes(sizeInGB) > vol.Size {
		if maxErr := cs.checkMaxCustomDiskSize(ctx, sizeInGB); maxErr != nil {
			return nil, maxErr
		}
	}

	// An earlier attempt may have stopped before the volume was resized. The
	// volume is kept if the resize fails: the next retry resizes it again.
	if growErr := cs.growVolumeFromSnapshot(ctx, vol, snapshotID, sizeInGB); growErr != nil {
		return nil, growErr
	}

	if ok, message := checkVolumeSuitable(vol, vol.DiskOfferingID, req.GetCapacityRange(), nil); !ok {
		return nil, status.Errorf(codes.AlreadyExists, "Volume %v already exists but does not satisfy request: %s", req.GetName(), message)
	}

	if !tagged {
		if tagErr := cs.connector.TagVolume(ctx, vol.ID, map[string]string{SourceSnapshotTag: snapshotID}); tagErr != nil {
			logger.Error(tagErr, "Cannot record source snapshot on adopted volume", "volumeID", vol.ID)
		}
	}

	return restoredVolumeResponse(req, vol), nil
}

// checkRestoredVolumeState accepts a restored volume only once CloudStack has
// finished creating it. A restore still in progress gets Aborted, which the
// provisioner retries; a failed or destroyed volume gets AlreadyExists because
// it can never satisfy the request.
func checkRestoredVolumeState(name string, vol *cloud.Volume) error {
	switch vol.State {
	case "Ready", "":
		return nil
	case "Destroy", "Expunging", "Expunged", cloudStackStateError, "UploadError", "NotUploaded":
		return status.Errorf(codes.AlreadyExists, "Volume %v (%s) already exists in state %s and cannot be used", name, vol.ID, vol.State)
	default:
		return status.Errorf(codes.Aborted, "Volume %v (%s) is still being restored by CloudStack (state %s); retry later", name, vol.ID, vol.State)
	}
}

// checkMaxCustomDiskSize returns OutOfRange if sizeInGB is above CloudStack's
// maximum size for custom disk offerings. If the limit can't be read, the
// request is allowed and CloudStack decides.
func (cs *controllerServer) checkMaxCustomDiskSize(ctx context.Context, sizeInGB int64) error {
	maxGB, err := cs.connector.GetMaxCustomDiskSizeGB(ctx)
	if err != nil {
		klog.FromContext(ctx).Error(err, "Cannot read CloudStack's maximum custom disk size; continuing")

		return nil
	}
	if maxGB > 0 && sizeInGB > maxGB {
		return status.Errorf(codes.OutOfRange, "Requested size %d GB is above CloudStack's maximum custom disk size of %d GB", sizeInGB, maxGB)
	}

	return nil
}

func restoredVolumeResponse(req *csi.CreateVolumeRequest, vol *cloud.Volume) *csi.CreateVolumeResponse {
	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      vol.ID,
			CapacityBytes: vol.Size,
			VolumeContext: req.GetParameters(),
			ContentSource: req.GetVolumeContentSource(),
			AccessibleTopology: []*csi.Topology{
				Topology{ZoneID: vol.ZoneID}.ToCSI(),
			},
		},
	}
}

// growVolumeFromSnapshot resizes a volume created from a snapshot when it is
// smaller than the requested size. A failed resize returns Unavailable: the
// restored volume exists, so the provisioner must keep retrying (and clean up
// if the claim is deleted) rather than give up and leave the volume behind.
func (cs *controllerServer) growVolumeFromSnapshot(ctx context.Context, vol *cloud.Volume, snapshotID string, sizeInGB int64) error {
	logger := klog.FromContext(ctx)

	requiredBytes := util.GigaBytesToBytes(sizeInGB)
	if vol.Size >= requiredBytes {
		return nil
	}

	logger.Info("Volume from snapshot is smaller than requested, resizing",
		"volumeID", vol.ID, "currentBytes", vol.Size, "requestedGB", sizeInGB)

	if expandErr := cs.connector.ExpandVolume(ctx, vol.ID, sizeInGB); expandErr != nil {
		return status.Errorf(codes.Unavailable, "Cannot resize volume %s created from snapshot %s to %d GB: %v",
			vol.ID, snapshotID, sizeInGB, expandErr)
	}
	vol.Size = requiredBytes

	return nil
}

// zoneAllowed reports whether a volume in zoneID satisfies the topology
// request: no requisite topology, or one of the requisite zones.
func zoneAllowed(req *csi.TopologyRequirement, zoneID string) bool {
	if len(req.GetRequisite()) == 0 {
		return true
	}
	for _, topo := range req.GetRequisite() {
		if t, err := NewTopology(topo); err == nil && t.ZoneID == zoneID {
			return true
		}
	}

	return false
}

func determineSize(req *csi.CreateVolumeRequest) (int64, error) {
	var sizeInGB int64

	if req.GetCapacityRange() != nil {
		capRange := req.GetCapacityRange()

		required := capRange.GetRequiredBytes()
		sizeInGB = util.RoundUpBytesToGB(required)
		if sizeInGB == 0 {
			sizeInGB = 1
		}

		if limit := capRange.GetLimitBytes(); limit > 0 {
			if util.GigaBytesToBytes(sizeInGB) > limit {
				return 0, fmt.Errorf("after round-up, volume size %v GB exceeds the limit specified of %v bytes", sizeInGB, limit)
			}
		}
	}

	if sizeInGB == 0 {
		sizeInGB = 1
	}

	return sizeInGB, nil
}

func (cs *controllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("DeleteVolume: called", "args", *req)

	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}

	volumeID := req.GetVolumeId()

	if acquired := cs.volumeLocks.TryAcquire(volumeID); !acquired {
		logger.Error(errors.New(util.ErrVolumeOperationAlreadyExistsVolumeID), "failed to acquire volume lock", "volumeID", volumeID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.volumeLocks.Release(volumeID)

	// lock out volumeID for clone and expand operation
	if err := cs.operationLocks.GetDeleteLock(volumeID); err != nil {
		logger.Error(err, "Failed to acquire delete operation lock")

		return nil, status.Error(codes.Aborted, err.Error())
	}
	defer cs.operationLocks.ReleaseDeleteLock(volumeID)

	logger.Info("Deleting volume",
		"volumeID", volumeID,
	)

	err := cs.connector.DeleteVolume(ctx, volumeID)
	if err == nil || errors.Is(err, cloud.ErrNotFound) {
		return &csi.DeleteVolumeResponse{}, nil
	}

	// CloudStack uses the same error code for "no such volume" and for refusals
	// such as "volume is attached". Only treat the delete as done if the volume
	// is really gone; otherwise report why, so nothing is left behind unnoticed.
	vol, getErr := cs.connector.GetVolumeByID(ctx, volumeID)
	switch {
	case errors.Is(getErr, cloud.ErrNotFound):
		return &csi.DeleteVolumeResponse{}, nil
	case getErr != nil:
		return nil, status.Errorf(codes.Internal, "Cannot delete volume %s: %v (checking whether it still exists failed: %v)", volumeID, err, getErr)
	case isVolumeDestroyed(vol.State):
		logger.Info("Volume already destroyed in CloudStack; it will be expunged by CloudStack",
			"volumeID", volumeID, "state", vol.State)

		return &csi.DeleteVolumeResponse{}, nil
	case vol.VirtualMachineID != "":
		return nil, status.Errorf(codes.FailedPrecondition, "Cannot delete volume %s: it is attached to VM %s: %v",
			volumeID, vol.VirtualMachineID, err)
	default:
		return nil, status.Errorf(codes.Internal, "Cannot delete volume %s: %v", volumeID, err)
	}
}

// isVolumeDestroyed reports whether a CloudStack volume has been destroyed and
// only waits for CloudStack to expunge it.
func isVolumeDestroyed(state string) bool {
	switch state {
	case "Destroy", "Expunging", "Expunged":
		return true
	default:
		return false
	}
}

func (cs *controllerServer) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	klog.V(4).Infof("CreateSnapshot")

	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "Snapshot name missing in request")
	}

	volumeID := req.GetSourceVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "SourceVolumeId missing in request")
	}

	volume, err := cs.connector.GetVolumeByID(ctx, volumeID)
	if err != nil {
		if err.Error() == "invalid volume ID: empty string" {
			return nil, status.Error(codes.InvalidArgument, "Invalid volume ID")
		}
		if errors.Is(err, cloud.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "Volume %v not found", volumeID)
		}

		return nil, status.Errorf(codes.Internal, "Error %v", err)
	}

	klog.V(4).Infof("CreateSnapshot of volume: %s", volume.ID)

	// Serialize calls for the same snapshot name. A timed-out call keeps running
	// against CloudStack, so a retry must not race it and create a duplicate.
	if acquired := cs.volumeLocks.TryAcquire(req.GetName()); !acquired {
		return nil, status.Errorf(codes.Aborted, "An operation for snapshot %s is already in progress", req.GetName())
	}
	defer cs.volumeLocks.Release(req.GetName())

	// CreateSnapshot must be idempotent (CSI spec): the snapshotter retries with
	// the same name after timeouts, so return an existing snapshot instead of
	// creating a duplicate in CloudStack.
	snapshot, err := cs.connector.GetSnapshotByName(ctx, req.GetName())
	switch {
	case err == nil:
		if snapshot.VolumeID != volume.ID {
			return nil, status.Errorf(codes.AlreadyExists, "Snapshot %q already exists for a different source volume", req.GetName())
		}
		klog.V(4).Infof("CreateSnapshot: snapshot %s already exists for volume %s, returning it", snapshot.ID, volume.ID)
	case errors.Is(err, cloud.ErrNotFound):
		snapshot, err = cs.connector.CreateSnapshot(ctx, volume.ID, req.GetName())
		if errors.Is(err, cloud.ErrAlreadyExists) {
			return nil, status.Errorf(codes.AlreadyExists, "Snapshot name conflict: already exists for a different source volume")
		} else if err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to create snapshot for volume %s: %v", volume.ID, err.Error())
		}
	default:
		return nil, status.Errorf(codes.Internal, "Failed to look up snapshot %q: %v", req.GetName(), err)
	}

	if snapshot.State == cloudStackStateError {
		// Not replaced by a new snapshot: the snapshotter may already have
		// recorded this ID and would keep it.
		return nil, status.Errorf(codes.Internal, "Snapshot %s of volume %s failed in CloudStack (Error state); delete the VolumeSnapshot and create it again", snapshot.ID, volume.ID)
	}

	t, err := time.Parse("2006-01-02T15:04:05-0700", snapshot.CreatedAt)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to parse snapshot creation time: %v", err)
	}

	ts := timestamppb.New(t)

	resp := &csi.CreateSnapshotResponse{
		Snapshot: &csi.Snapshot{
			SnapshotId:     snapshot.ID,
			SourceVolumeId: volume.ID,
			// CloudStack's virtualsize (0, i.e. unknown, if it reports none).
			// CloudStack 4.22 fills it from the source volume's current size,
			// so after the volume grows it is larger than the snapshot; the
			// size when the snapshot was taken is not in the API.
			SizeBytes:    snapshot.Size,
			CreationTime: ts,
			ReadyToUse:   isSnapshotReady(snapshot.State),
		},
	}

	return resp, nil
}

func (cs *controllerServer) ListSnapshots(ctx context.Context, req *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	entries := []*csi.ListSnapshotsResponse_Entry{}

	snapshots, err := cs.connector.ListSnapshots(ctx, req.GetSourceVolumeId(), req.GetSnapshotId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to list snapshots: %v", err)
	}

	// Pagination logic
	start := 0
	if req.GetStartingToken() != "" {
		var err error
		start, err = strconv.Atoi(req.GetStartingToken())
		if err != nil || start < 0 || start > len(snapshots) {
			return nil, status.Error(codes.Aborted, "Invalid startingToken")
		}
	}
	maxEntries := int(req.GetMaxEntries())
	end := len(snapshots)
	if maxEntries > 0 && start+maxEntries < end {
		end = start + maxEntries
	}
	nextToken := ""
	if end < len(snapshots) {
		nextToken = strconv.Itoa(end)
	}

	for i := start; i < end; i++ {
		snap := snapshots[i]
		t, _ := time.Parse("2006-01-02T15:04:05-0700", snap.CreatedAt)
		ts := timestamppb.New(t)
		entry := &csi.ListSnapshotsResponse_Entry{
			Snapshot: &csi.Snapshot{
				SnapshotId:     snap.ID,
				SourceVolumeId: snap.VolumeID,
				SizeBytes:      snap.Size, // CloudStack's virtualsize, see CreateSnapshot
				CreationTime:   ts,
				ReadyToUse:     isSnapshotReady(snap.State),
			},
		}
		entries = append(entries, entry)
	}

	return &csi.ListSnapshotsResponse{Entries: entries, NextToken: nextToken}, nil
}

func (cs *controllerServer) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	snapshotID := req.GetSnapshotId()

	if snapshotID == "" {
		return nil, status.Error(codes.InvalidArgument, "Snapshot ID missing in request")
	}

	klog.V(4).Infof("DeleteSnapshot for snapshotID: %s", snapshotID)

	err := cs.connector.DeleteSnapshot(ctx, snapshotID)
	if err == nil || errors.Is(err, cloud.ErrNotFound) {
		// Per CSI spec, return OK if snapshot does not exist
		return &csi.DeleteSnapshotResponse{}, nil
	}

	// CloudStack reports an already deleted snapshot with several different
	// messages. Treat the delete as done only if the snapshot is really gone.
	snap, getErr := cs.connector.GetSnapshotByID(ctx, snapshotID)
	switch {
	case errors.Is(getErr, cloud.ErrNotFound):
		return &csi.DeleteSnapshotResponse{}, nil
	case getErr != nil:
		return nil, status.Errorf(codes.Internal, "Cannot delete snapshot %s: %v (checking whether it still exists failed: %v)", snapshotID, err, getErr)
	case snap.State == "Destroyed":
		return &csi.DeleteSnapshotResponse{}, nil
	default:
		return nil, status.Errorf(codes.Internal, "Cannot delete snapshot %s (state %s): %v", snapshotID, snap.State, err)
	}
}

func (cs *controllerServer) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(6).Info("ControllerPublishVolume: called", "args", *req)

	// Check arguments.

	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	volumeID := req.GetVolumeId()

	if req.GetNodeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Node ID missing in request")
	}
	nodeID := req.GetNodeId()

	if req.GetReadonly() {
		return nil, status.Error(codes.InvalidArgument, "Readonly not possible")
	}

	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume capability missing in request")
	}
	if req.GetVolumeCapability().GetAccessMode().GetMode() != onlyVolumeCapAccessMode.GetMode() {
		return nil, status.Error(codes.InvalidArgument, "Access mode not accepted")
	}

	logger.Info("Initiating attaching volume",
		"volumeID", volumeID,
		"nodeID", nodeID,
	)

	// Check volume.
	vol, err := cs.connector.GetVolumeByID(ctx, volumeID)
	if errors.Is(err, cloud.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "Volume %v not found", volumeID)
	} else if err != nil {
		// Error with CloudStack
		return nil, status.Errorf(codes.Internal, "Error %v", err)
	}

	if vol.VirtualMachineID != "" && vol.VirtualMachineID != nodeID {
		logger.Error(nil, "Volume already attached to another node",
			"volumeID", volumeID,
			"nodeID", nodeID,
			"attachedNodeID", vol.VirtualMachineID,
		)

		return nil, status.Error(codes.AlreadyExists, "Volume already assigned to another node")
	}

	if _, err := cs.connector.GetVMByID(ctx, nodeID); errors.Is(err, cloud.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "VM %v not found", nodeID)
	} else if err != nil {
		// Error with CloudStack
		return nil, status.Errorf(codes.Internal, "Error %v", err)
	}

	if vol.VirtualMachineID == nodeID {
		// volume already attached.
		logger.Info("Volume already attached to node",
			"volumeID", volumeID,
			"nodeID", nodeID,
			"deviceID", vol.DeviceID,
		)
		publishContext := map[string]string{
			deviceIDContextKey: vol.DeviceID,
		}

		return &csi.ControllerPublishVolumeResponse{PublishContext: publishContext}, nil
	}

	logger.Info("Attaching volume to node",
		"volumeID", volumeID,
		"nodeID", nodeID,
	)

	deviceID, err := cs.connector.AttachVolume(ctx, volumeID, nodeID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Cannot attach volume %s: %s", volumeID, err.Error())
	}

	logger.Info("Attached volume to node successfully",
		"volumeID", volumeID,
		"nodeID", nodeID,
	)

	publishContext := map[string]string{
		deviceIDContextKey: deviceID,
	}

	return &csi.ControllerPublishVolumeResponse{PublishContext: publishContext}, nil
}

func (cs *controllerServer) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(6).Info("ControllerUnpublishVolume: called", "args", *req)

	// Check arguments.

	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	volumeID := req.GetVolumeId()
	nodeID := req.GetNodeId()

	// Check volume.
	if vol, err := cs.connector.GetVolumeByID(ctx, volumeID); errors.Is(err, cloud.ErrNotFound) {
		// Volume does not exist in CloudStack. We can safely assume this volume is no longer attached
		// The spec requires us to return OK here.
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	} else if err != nil {
		// Error with CloudStack
		return nil, status.Errorf(codes.Internal, "Error %v", err)
	} else if nodeID != "" && vol.VirtualMachineID != nodeID {
		// Volume is present but not attached to this particular nodeID
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}

	// Check VM existence.
	if _, err := cs.connector.GetVMByID(ctx, nodeID); errors.Is(err, cloud.ErrNotFound) {
		// volumes cannot be attached to deleted VMs.
		logger.Error(nil, "VM not found, marking ControllerUnpublishVolume successful",
			"volumeID", volumeID,
			"nodeID", nodeID,
		)

		return &csi.ControllerUnpublishVolumeResponse{}, nil
	} else if err != nil {
		// Error with CloudStack
		return nil, status.Errorf(codes.Internal, "Error %v", err)
	}

	logger.Info("Detaching volume from node",
		"volumeID", volumeID,
		"nodeID", nodeID,
	)

	err := cs.connector.DetachVolume(ctx, volumeID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Cannot detach volume %s: %s", volumeID, err.Error())
	}

	logger.Info("Detached volume from node successfully",
		"volumeID", volumeID,
		"nodeID", nodeID,
	)

	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

func (cs *controllerServer) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(6).Info("ValidateVolumeCapabilities: called", "args", *req)

	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	volCaps := req.GetVolumeCapabilities()
	if len(volCaps) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume capabilities not provided")
	}

	if _, err := cs.connector.GetVolumeByID(ctx, volumeID); errors.Is(err, cloud.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "Volume %v not found", volumeID)
	} else if err != nil {
		// Error with CloudStack
		return nil, status.Errorf(codes.Internal, "Error %v", err)
	}

	if !isValidVolumeCapabilities(volCaps) {
		return &csi.ValidateVolumeCapabilitiesResponse{Message: "Requested VolumeCapabilities are invalid"}, nil
	}

	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeContext:      req.GetVolumeContext(),
			VolumeCapabilities: volCaps,
			Parameters:         req.GetParameters(),
		},
	}, nil
}

func isValidVolumeCapabilities(volCaps []*csi.VolumeCapability) bool {
	for _, c := range volCaps {
		if c.GetAccessMode() != nil && c.GetAccessMode().GetMode() != onlyVolumeCapAccessMode.GetMode() {
			return false
		}
	}

	return true
}

func (cs *controllerServer) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(6).Info("ControllerExpandVolume: called", "args", protosanitizer.StripSecrets(*req))

	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	capRange := req.GetCapacityRange()
	if capRange == nil {
		return nil, status.Error(codes.InvalidArgument, "Capacity range not provided")
	}

	// lock out parallel requests against the same volume ID
	if acquired := cs.volumeLocks.TryAcquire(volumeID); !acquired {
		logger.Error(errors.New(util.ErrVolumeOperationAlreadyExistsVolumeID), "failed to acquire volume lock", "volumeID", volumeID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.volumeLocks.Release(volumeID)

	volSizeBytes := capRange.GetRequiredBytes()
	volSizeGB := util.RoundUpBytesToGB(volSizeBytes)
	maxVolSize := capRange.GetLimitBytes()

	if maxVolSize > 0 && maxVolSize < util.GigaBytesToBytes(volSizeGB) {
		return nil, status.Error(codes.OutOfRange, "Volume size exceeds the limit specified")
	}

	_, err := cs.connector.GetVolumeByID(ctx, volumeID)
	if err != nil {
		if errors.Is(err, cloud.ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "Volume %v not found", volumeID)
		}

		return nil, status.Error(codes.Internal, fmt.Sprintf("GetVolume failed with error %v", err))
	}

	// lock out volumeID for clone and delete operation
	if err := cs.operationLocks.GetExpandLock(volumeID); err != nil {
		logger.Error(err, "failed acquiring expand lock", "volumeID", volumeID)

		return nil, status.Error(codes.Aborted, err.Error())
	}
	defer cs.operationLocks.ReleaseExpandLock(volumeID)

	err = cs.connector.ExpandVolume(ctx, volumeID, volSizeGB)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not resize volume %q to size %v: %v", volumeID, volSizeGB, err)
	}

	logger.Info("Volume successfully expanded",
		"volumeID", volumeID,
		"volumeSize", volSizeGB,
	)

	nodeExpansionRequired := true
	// Node expansion is not required for raw block volumes.
	volCap := req.GetVolumeCapability()
	if volCap != nil && volCap.GetBlock() != nil {
		nodeExpansionRequired = false
	}

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         util.GigaBytesToBytes(volSizeGB),
		NodeExpansionRequired: nodeExpansionRequired,
	}, nil
}

func (cs *controllerServer) ControllerGetCapabilities(ctx context.Context, req *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(6).Info("ControllerGetCapabilities: called", "args", protosanitizer.StripSecrets(*req))

	resp := &csi.ControllerGetCapabilitiesResponse{
		Capabilities: []*csi.ControllerServiceCapability{
			{
				Type: &csi.ControllerServiceCapability_Rpc{
					Rpc: &csi.ControllerServiceCapability_RPC{
						Type: csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
					},
				},
			},
			{
				Type: &csi.ControllerServiceCapability_Rpc{
					Rpc: &csi.ControllerServiceCapability_RPC{
						Type: csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
					},
				},
			},
			{
				Type: &csi.ControllerServiceCapability_Rpc{
					Rpc: &csi.ControllerServiceCapability_RPC{
						Type: csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
					},
				},
			},
			{
				Type: &csi.ControllerServiceCapability_Rpc{
					Rpc: &csi.ControllerServiceCapability_RPC{
						Type: csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
					},
				},
			},
			{
				Type: &csi.ControllerServiceCapability_Rpc{
					Rpc: &csi.ControllerServiceCapability_RPC{
						Type: csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
					},
				},
			},
		},
	}

	return resp, nil
}
