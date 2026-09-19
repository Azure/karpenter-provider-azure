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
	"fmt"
	"os"
	"strings"

	"github.com/blang/semver/v4"
)

const previousSupportedKubernetesVersionEnv = "E2E_PREVIOUS_KUBERNETES_VERSION"

func (*Environment) PreviousSupportedKubernetesVersionOverride(controlPlaneVersion semver.Version) (string, bool, error) {
	configured, ok := os.LookupEnv(previousSupportedKubernetesVersionEnv)
	if !ok {
		return "", false, nil
	}
	candidate, err := semver.ParseTolerant(strings.TrimSpace(configured))
	if err != nil {
		return "", true, fmt.Errorf("parse %s: %w", previousSupportedKubernetesVersionEnv, err)
	}
	if !candidate.LT(controlPlaneVersion) {
		return "", true, fmt.Errorf("%s %q must be before control-plane version %s", previousSupportedKubernetesVersionEnv, configured, controlPlaneVersion)
	}
	return candidate.String(), true, nil
}
