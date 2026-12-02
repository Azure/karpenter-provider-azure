// Portions Copyright (c) Microsoft Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package options

import (
	"testing"

	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
)

func TestSpotRepairConfiguration(t *testing.T) {
	for _, tt := range []struct{ enabled, legacy, nodeRepair, terminateFirst, valid bool }{
		{false, false, true, true, true},
		{true, true, true, true, true},
		{true, false, false, true, true},
		{true, false, true, false, true},
		{true, false, true, true, false},
	} {
		core := &coreoptions.Options{LegacyNodeRepair: tt.legacy}
		core.FeatureGates.NodeRepair, core.FeatureGates.TerminateFirstRepair = tt.nodeRepair, tt.terminateFirst
		err := (&Options{EnableSpotInterruption: tt.enabled}).ValidateSpotRepair(core)
		if (err == nil) != tt.valid {
			t.Errorf("settings %+v: %v", tt, err)
		}
	}
}
