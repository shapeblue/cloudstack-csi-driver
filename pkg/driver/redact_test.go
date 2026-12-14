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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudstack/cloudstack-csi-driver/pkg/cloud"
)

const (
	testAPIKey    = "TESTAPIKEY0123456789"
	testSecretKey = "TESTSECRET"
)

// droppingServer closes every connection without answering, like a CloudStack
// endpoint or proxy that goes away in the middle of a request.
func droppingServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("response writer cannot be hijacked")

			return
		}
		if conn, _, err := hj.Hijack(); err == nil {
			conn.Close()
		}
	}))
	t.Cleanup(srv.Close)

	return srv
}

// A network error during a CloudStack GET request contains the signed request
// URL. The controller returns it in its error; redactError must remove the API
// key and the signature and keep the gRPC code.
func TestNetworkErrorDoesNotExposeSignedRequest(t *testing.T) {
	srv := droppingServer(t)
	cs := NewControllerServer(cloud.New(&cloud.Config{APIURL: srv.URL + "/client/api", APIKey: testAPIKey, SecretKey: testSecretKey}))

	_, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:          "pvc-redact",
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30},
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
		Parameters: map[string]string{DiskOfferingKey: "offering"},
	})
	if err == nil {
		t.Fatal("CreateVolume succeeded against a server that drops connections")
	}
	// Without redaction the error carries the signed request.
	if !strings.Contains(err.Error(), "apiKey="+testAPIKey) || !strings.Contains(err.Error(), "signature=") {
		t.Fatalf("test setup: expected the signed request in the raw error, got: %v", err)
	}

	got := redactError(err)
	for _, secret := range []string{testAPIKey, "signature=", "apiKey="} {
		if strings.Contains(got.Error(), secret) {
			t.Errorf("redacted error still contains %q: %v", secret, got)
		}
	}
	if status.Code(got) != status.Code(err) {
		t.Errorf("code = %v, want %v", status.Code(got), status.Code(err))
	}
	if !strings.Contains(got.Error(), srv.URL+"/client/api?<redacted>") {
		t.Errorf("redacted error should still name the endpoint: %v", got)
	}
}

func TestRedactError(t *testing.T) {
	cases := []struct {
		in   error
		want string
		code codes.Code
	}{
		{nil, "", codes.OK},
		{status.Error(codes.NotFound, "volume vol-1 not found"), "volume vol-1 not found", codes.NotFound},
		{
			status.Error(codes.Internal, `CloudStack error: Get "https://cs.example/client/api?apiKey=K&command=listVolumes&signature=S%3D": EOF`),
			`CloudStack error: Get "https://cs.example/client/api?<redacted>": EOF`, codes.Internal,
		},
		{
			errors.New(`Post "https://cs.example/client/api?APIKEY=K&Signature=S": dial tcp: i/o timeout`),
			`Post "https://cs.example/client/api?<redacted>": dial tcp: i/o timeout`, codes.Unknown,
		},
		{status.Error(codes.Internal, "see https://example.org/docs?page=2"), "see https://example.org/docs?page=2", codes.Internal},
	}
	for _, c := range cases {
		got := redactError(c.in)
		if c.in == nil {
			if got != nil {
				t.Errorf("redactError(nil) = %v", got)
			}

			continue
		}
		if st := status.Convert(got); st.Message() != c.want || st.Code() != c.code {
			t.Errorf("redactError(%v) = %v %q, want %v %q", c.in, st.Code(), st.Message(), c.code, c.want)
		}
	}
}
