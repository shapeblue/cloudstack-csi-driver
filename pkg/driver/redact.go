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
	"regexp"

	"google.golang.org/grpc/status"
)

// signedQuery matches the query string of a signed CloudStack API request
// (it carries apiKey and signature). Go's HTTP client puts the full request
// URL into its errors, so a network error during a GET request contains the
// API key and a signature that stays valid until the request expires.
var signedQuery = regexp.MustCompile(`(?i)\?[^\s"']*\b(?:apikey|signature)=[^\s"']*`)

// redactError removes signed CloudStack request parameters from an error
// before it leaves the driver: gRPC errors become Kubernetes events that every
// user of the namespace can read, and they are logged. The gRPC code is kept.
func redactError(err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		// Not a gRPC status: grpc-go would turn it into Unknown with this text.
		return status.Error(st.Code(), redactText(err.Error()))
	}
	msg := redactText(st.Message())
	if msg == st.Message() {
		return err
	}
	p := st.Proto()
	p.Message = msg

	return status.ErrorProto(p)
}

func redactText(s string) string {
	return signedQuery.ReplaceAllString(s, "?<redacted>")
}
