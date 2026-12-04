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

package interruption

import (
	"fmt"
	"strings"
	"time"
)

// preemptDeadline only accepts mandatory Preempt. PreemptionScheduled still
// includes advisories during producer rollout, even when the dedicated advisory
// condition exists. The presence of both conditions is not proof of advisory-only.
func preemptDeadline(message string, now time.Time) (time.Time, bool, error) {
	message = strings.Join(strings.Fields(message), " ")
	for _, status := range []string{"Started", "Scheduled"} {
		suffix, ok := strings.CutPrefix(message, "Preempt "+status)
		if !ok || (!strings.HasPrefix(suffix, ":") && suffix != "." && !strings.HasPrefix(suffix, ". ")) {
			continue
		}
		if status == "Started" {
			return now, true, nil
		}
		raw, hasDate := strings.CutPrefix(suffix, ":")
		raw, _, _ = strings.Cut(strings.TrimSpace(raw), ".")
		zone := raw[strings.LastIndex(raw, " ")+1:]
		if !hasDate || (zone != "GMT" && zone != "UTC") {
			return now, true, fmt.Errorf("mandatory Spot notice has no UTC deadline; initiating immediate termination")
		}
		deadline, err := time.ParseInLocation("Mon, 2 Jan 2006 15:04:05 MST", raw, time.UTC)
		if err != nil {
			return now, true, fmt.Errorf("mandatory Spot notice has an invalid deadline; initiating immediate termination")
		}
		return deadline, true, nil
	}
	return time.Time{}, false, nil
}
