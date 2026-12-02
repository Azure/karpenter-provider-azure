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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestPreemptDeadline(t *testing.T) {
	now := time.Date(2026, 12, 2, 11, 59, 47, 0, time.UTC)
	for _, tt := range []struct {
		name, message      string
		mandatory, warning bool
		delta              time.Duration
	}{
		{name: "advisory", message: "SpotRebalanceRecommendation Advisory."},
		{name: "dated advisory", message: "SpotRebalanceRecommendation Advisory: Wed, 2 Dec 2026 12:00:00 GMT."},
		{name: "scheduled", message: "Preempt Scheduled: Wed, 2 Dec 2026 12:00:00 GMT.", mandatory: true, delta: 13 * time.Second},
		{name: "whitespace and UTC", message: "Preempt  Scheduled:\tWed,  2 Dec 2026 12:00:00 UTC.", mandatory: true, delta: 13 * time.Second},
		{name: "started", message: "Preempt Started.", mandatory: true},
		{name: "started ignores future date", message: "Preempt Started: Wed, 2 Dec 2026 12:00:00 GMT.", mandatory: true},
		{name: "missing date", message: "Preempt Scheduled.", mandatory: true, warning: true},
		{name: "malformed date", message: "Preempt Scheduled: soon", mandatory: true, warning: true},
		{name: "non UTC", message: "Preempt Scheduled: Wed, 2 Dec 2026 12:00:00 PST.", mandatory: true, warning: true},
		{name: "expired", message: "Preempt Scheduled: Wed, 2 Dec 2026 11:59:40 GMT.", mandatory: true, delta: -7 * time.Second},
		{name: "embedded", message: "Other: Preempt Started."},
		{name: "lookalike", message: "Preempt StartedSomething."},
		{name: "unknown", message: "SpotEvictionIncoming"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			deadline, mandatory, err := preemptDeadline(tt.message, now)
			if mandatory != tt.mandatory || (err != nil) != tt.warning {
				t.Fatalf("got mandatory=%t, err=%v", mandatory, err)
			}
			if mandatory && !deadline.Equal(now.Add(tt.delta)) {
				t.Fatalf("deadline=%v, want %v", deadline, now.Add(tt.delta))
			}
		})
	}
}

func TestNoticeWatch(t *testing.T) {
	node := &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: preemptionCondition, Status: corev1.ConditionTrue, Message: "SpotRebalanceRecommendation Advisory."}}}}
	updated := node.DeepCopy()
	updated.Status.Conditions[0].Message = "Preempt Started."
	if !noticePredicate().Update(event.UpdateEvent{ObjectOld: node, ObjectNew: updated}) {
		t.Fatal("mandatory message change must enqueue even with unchanged status and transition time")
	}
	if noticePredicate().Update(event.UpdateEvent{ObjectOld: node, ObjectNew: node.DeepCopy()}) {
		t.Fatal("unchanged notice must not enqueue")
	}
}
