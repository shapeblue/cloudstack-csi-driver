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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeAPI answers one CloudStack list command with the given items, the way
// the CloudStack API does: {"<command>response": {"count": n, "<key>": [...]}}.
func fakeAPI(t *testing.T, command, key string, items []map[string]any) Interface {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if got := r.Form.Get("command"); got != command {
			t.Errorf("command = %q, want %q", got, command)
		}
		w.Header().Set("Content-Type", "application/json")
		body := map[string]any{"count": len(items)}
		if len(items) > 0 {
			body[key] = items
		}
		if err := json.NewEncoder(w).Encode(map[string]any{command + "response": body}); err != nil {
			t.Fatal(err)
		}
	}))
	t.Cleanup(srv.Close)

	return New(&Config{APIURL: srv.URL, APIKey: "key", SecretKey: "secret"})
}

func snap(id, name, state string) map[string]any {
	return map[string]any{"id": id, "name": name, "state": state, "volumeid": "vol-1"}
}

// CloudStack keeps failed (Error) and deleted (Destroyed) snapshots listed.
// Deleted ones are ignored; a failed one is returned (its ID may already be
// recorded by the snapshotter) unless another snapshot has the name.
func TestGetSnapshotByNameFailedAndDeletedSnapshots(t *testing.T) {
	cases := []struct {
		name    string
		items   []map[string]any
		wantID  string
		wantErr error
	}{
		{"only an Error snapshot", []map[string]any{snap("s-err", "snap-1", "Error")}, "s-err", nil},
		{"only a Destroyed snapshot", []map[string]any{snap("s-del", "snap-1", "Destroyed")}, "", ErrNotFound},
		{"Error snapshot and its replacement", []map[string]any{snap("s-err", "snap-1", "Error"), snap("s-new", "snap-1", "BackedUp")}, "s-new", nil},
		{"other names are not matches", []map[string]any{snap("s-other", "snap-10", "BackedUp")}, "", ErrNotFound},
		{"one usable snapshot", []map[string]any{snap("s-1", "snap-1", "BackedUp")}, "s-1", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := fakeAPI(t, "listSnapshots", "snapshot", c.items).GetSnapshotByName(context.Background(), "snap-1")
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}

				return
			}
			if err != nil || got.ID != c.wantID {
				t.Fatalf("got %+v, %v; want %s", got, err, c.wantID)
			}
		})
	}

	_, err := fakeAPI(t, "listSnapshots", "snapshot", []map[string]any{snap("a", "snap-1", "BackedUp"), snap("b", "snap-1", "BackedUp")}).
		GetSnapshotByName(context.Background(), "snap-1")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("two usable snapshots with one name: err = %v, want an error other than not found", err)
	}
}

func vol(id, name, state string) map[string]any {
	return map[string]any{"id": id, "name": name, "state": state}
}

// A restore that fails inside CloudStack leaves its volume in Destroy state
// under the requested name, and each failed retry adds another one (seen on
// CloudStack 4.22). The next retry must not adopt or trip over them.
func TestGetVolumeByNameIgnoresDestroyedVolumes(t *testing.T) {
	cases := []struct {
		name    string
		items   []map[string]any
		wantID  string
		wantErr error
	}{
		{"one destroyed volume", []map[string]any{vol("v-d1", "pvc-1", "Destroy")}, "", ErrNotFound},
		{"two destroyed volumes", []map[string]any{vol("v-d1", "pvc-1", "Destroy"), vol("v-d2", "pvc-1", "Expunging")}, "", ErrNotFound},
		{"destroyed volumes and a live one", []map[string]any{vol("v-d1", "pvc-1", "Destroy"), vol("v-ok", "pvc-1", "Ready"), vol("v-d2", "pvc-1", "Destroy")}, "v-ok", nil},
		{"restore still running", []map[string]any{vol("v-c", "pvc-1", "Creating")}, "v-c", nil},
		{"other names are not matches", []map[string]any{vol("v-o", "pvc-10", "Ready")}, "", ErrNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := fakeAPI(t, "listVolumes", "volume", c.items).GetVolumeByName(context.Background(), "pvc-1")
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}

				return
			}
			if err != nil || got.ID != c.wantID {
				t.Fatalf("got %+v, %v; want %s", got, err, c.wantID)
			}
		})
	}
}

// After a failed snapshot job, the Error snapshots of the volume with that name
// are deleted; nothing else is.
func TestDeleteFailedSnapshotsOnlyDeletesErrorSnapshotsOfThisVolume(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		var resp any
		switch r.Form.Get("command") {
		case "listSnapshots":
			items := []map[string]any{
				{"id": "err-1", "name": "snap-1", "state": "Error", "volumeid": "vol-1"},
				{"id": "err-other-vol", "name": "snap-1", "state": "Error", "volumeid": "vol-2"},
				{"id": "ok-1", "name": "snap-1", "state": "BackedUp", "volumeid": "vol-1"},
				{"id": "err-other-name", "name": "snap-10", "state": "Error", "volumeid": "vol-1"},
			}
			resp = map[string]any{"listsnapshotsresponse": map[string]any{"count": len(items), "snapshot": items}}
		case "deleteSnapshot":
			deleted = append(deleted, r.Form.Get("id"))
			resp = map[string]any{"deletesnapshotresponse": map[string]any{"jobid": "job-1"}}
		case "queryAsyncJobResult":
			resp = map[string]any{"queryasyncjobresultresponse": map[string]any{"jobstatus": 1, "jobresult": map[string]any{"success": true}}}
		default:
			t.Errorf("unexpected command %q", r.Form.Get("command"))
		}
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			t.Fatal(err)
		}
	}))
	t.Cleanup(srv.Close)
	c, ok := New(&Config{APIURL: srv.URL, APIKey: "key", SecretKey: "secret"}).(*client)
	if !ok {
		t.Fatal("unexpected client type")
	}

	c.deleteFailedSnapshots(context.Background(), "vol-1", "snap-1")
	if len(deleted) != 1 || deleted[0] != "err-1" {
		t.Errorf("deleted %v, want only [err-1]", deleted)
	}
}

// A snapshot job that fails leaves an Error snapshot. CreateSnapshot deletes it
// (its ID was never returned) and returns the error.
func TestCreateSnapshotDeletesItsFailedSnapshot(t *testing.T) {
	var deleted []string
	created := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		var resp any
		switch r.Form.Get("command") {
		case "createSnapshot":
			created = true
			resp = map[string]any{"createsnapshotresponse": map[string]any{"jobid": "job-create", "id": "err-1"}}
		case "queryAsyncJobResult":
			if r.Form.Get("jobid") == "job-create" {
				resp = map[string]any{"queryasyncjobresultresponse": map[string]any{"jobstatus": 2, "jobresult": map[string]any{"errorcode": 530, "errortext": "backup failed"}}}
			} else {
				resp = map[string]any{"queryasyncjobresultresponse": map[string]any{"jobstatus": 1, "jobresult": map[string]any{"success": true}}}
			}
		case "listSnapshots":
			items := []map[string]any{}
			if created { // the failed snapshot exists only after the job ran
				items = append(items, map[string]any{"id": "err-1", "name": "snap-1", "state": "Error", "volumeid": "vol-1"})
			}
			resp = map[string]any{"listsnapshotsresponse": map[string]any{"count": len(items), "snapshot": items}}
		case "deleteSnapshot":
			deleted = append(deleted, r.Form.Get("id"))
			resp = map[string]any{"deletesnapshotresponse": map[string]any{"jobid": "job-delete"}}
		default:
			t.Errorf("unexpected command %q", r.Form.Get("command"))
		}
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			t.Fatal(err)
		}
	}))
	t.Cleanup(srv.Close)

	_, err := New(&Config{APIURL: srv.URL, APIKey: "key", SecretKey: "secret"}).CreateSnapshot(context.Background(), "vol-1", "snap-1")
	if err == nil {
		t.Fatal("CreateSnapshot succeeded, want the job error")
	}
	if len(deleted) != 1 || deleted[0] != "err-1" {
		t.Errorf("deleted %v, want [err-1]", deleted)
	}
}
