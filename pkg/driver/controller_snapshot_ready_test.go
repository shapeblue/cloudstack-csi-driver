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
)

func TestIsSnapshotReady(t *testing.T) {
	cases := map[string]bool{
		"Allocated":        false,
		"Creating":         false,
		"CreatedOnPrimary": false,
		"BackingUp":        false,
		"Copying":          false,
		"Error":            false,
		"Destroying":       false,
		"Destroyed":        false,
		"BackedUp":         true,
		"":                 true,
	}
	for state, want := range cases {
		if got := isSnapshotReady(state); got != want {
			t.Errorf("isSnapshotReady(%q) = %v, want %v", state, got, want)
		}
	}
}

// listStateConnector returns one snapshot in a given CloudStack state.
type listStateConnector struct {
	cloud.Interface

	state string
}

func (c *listStateConnector) ListSnapshots(context.Context, string, string) ([]*cloud.Snapshot, error) {
	return []*cloud.Snapshot{{
		ID: "snap-1", VolumeID: "vol-1", Size: 1 << 30, State: c.state, CreatedAt: "2025-07-07T16:13:06-0700",
	}}, nil
}

func TestListSnapshotsReportsFailedSnapshotsNotReady(t *testing.T) {
	for _, state := range []string{"Error", "Destroyed"} {
		cs := NewControllerServer(&listStateConnector{state: state})
		resp, err := cs.ListSnapshots(context.Background(), &csi.ListSnapshotsRequest{SnapshotId: "snap-1"})
		if err != nil {
			t.Fatalf("ListSnapshots failed: %v", err)
		}
		if got := resp.GetEntries()[0].GetSnapshot().GetReadyToUse(); got {
			t.Errorf("snapshot in state %s reported ReadyToUse=true", state)
		}
	}
}
