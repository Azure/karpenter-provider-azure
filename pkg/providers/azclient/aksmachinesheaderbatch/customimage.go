/*
Portions Copyright (c) Microsoft Corporation.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package aksmachinesheaderbatch

import (
	"context"
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

type customImageHeadersKey struct{}

// WithCustomImageHeaders preserves request-scoped image selection across asynchronous batching.
// The SDK's HTTP-header context has no public getter, so capture these headers before enqueueing.
func WithCustomImageHeaders(ctx context.Context, headers http.Header) context.Context {
	headers = headers.Clone()
	ctx = context.WithValue(ctx, customImageHeadersKey{}, headers)
	return policy.WithHTTPHeader(ctx, headers)
}

func customImageHeaders(ctx context.Context) http.Header {
	headers, _ := ctx.Value(customImageHeadersKey{}).(http.Header)
	return headers.Clone()
}
