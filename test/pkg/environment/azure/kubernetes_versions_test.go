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

package azure

import (
	"os"
	"testing"

	"github.com/blang/semver/v4"
)

func TestPreviousSupportedKubernetesVersionOverride(t *testing.T) {
	env := new(Environment)
	controlPlaneVersion := semver.MustParse("1.32.3")

	t.Run("absent", func(t *testing.T) {
		original, present := os.LookupEnv(previousSupportedKubernetesVersionEnv)
		if err := os.Unsetenv(previousSupportedKubernetesVersionEnv); err != nil {
			t.Fatalf("unset override: %v", err)
		}
		t.Cleanup(func() {
			if present {
				_ = os.Setenv(previousSupportedKubernetesVersionEnv, original)
			} else {
				_ = os.Unsetenv(previousSupportedKubernetesVersionEnv)
			}
		})

		got, configured, err := env.PreviousSupportedKubernetesVersionOverride(controlPlaneVersion)
		if err != nil || configured || got != "" {
			t.Fatalf("override = (%q, %t, %v), want absent", got, configured, err)
		}
	})

	tests := []struct {
		name       string
		configured string
		want       string
		wantError  bool
	}{
		{name: "older version", configured: "1.32.2", want: "1.32.2"},
		{name: "trims whitespace", configured: " 1.31.9 ", want: "1.31.9"},
		{name: "equal version", configured: "1.32.3", wantError: true},
		{name: "newer version", configured: "1.33.0", wantError: true},
		{name: "empty version", configured: "", wantError: true},
		{name: "invalid version", configured: "not-a-version", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(previousSupportedKubernetesVersionEnv, tt.configured)
			got, configured, err := env.PreviousSupportedKubernetesVersionOverride(controlPlaneVersion)
			if !configured {
				t.Fatal("override was not reported as configured")
			}
			if (err != nil) != tt.wantError {
				t.Fatalf("validation error = %v, wantError %t", err, tt.wantError)
			}
			if got != tt.want {
				t.Fatalf("validated version = %q, want %q", got, tt.want)
			}
		})
	}
}
