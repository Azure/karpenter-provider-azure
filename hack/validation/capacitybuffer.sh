#!/usr/bin/env bash
set -euo pipefail

# Validates the CapacityBuffer chart compatibility and CRD packaging contract.
#
# This complements, rather than duplicates, runtime tests:
# - feature-gate rendering is safe for defaults, explicit boolean values,
#   and legacy Helm values that do not contain the newly added key;
# - public and generated self-hosted values remain default-disabled;
# - CapacityBuffer and PodTemplate RBAC is present only when the gate is enabled;
# - both CRD delivery paths contain exactly one v1beta1 CapacityBuffer CRD; and
# - every packaged CRD is byte-for-byte identical to the pinned Karpenter core CRD
#   (ignoring the karpenter-crd chart's additionalAnnotations block).
# Runtime provisioning and lifecycle behavior belongs in the CapacityBuffer E2E suite.

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$repo_root"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

disabled_render="$tmp_dir/disabled.yaml"
explicitly_disabled_render="$tmp_dir/explicitly-disabled.yaml"
enabled_render="$tmp_dir/enabled.yaml"
legacy_render="$tmp_dir/legacy.yaml"
new_gates_render="$tmp_dir/new-gates.yaml"
legacy_repair_render="$tmp_dir/legacy-repair.yaml"
budget_aware_repair_render="$tmp_dir/budget-aware-repair.yaml"
legacy_chart="$tmp_dir/karpenter"
standalone_crd_render="$tmp_dir/standalone-crds.yaml"
main_crd_render="$tmp_dir/main-crds.yaml"
helm_stderr="$tmp_dir/helm.stderr"

run_helm() {
    local output="$1"
    shift
    if ! helm "$@" >"$output" 2>"$helm_stderr"; then
        cat "$helm_stderr" >&2
        return 1
    fi
}

run_helm /dev/null lint charts/karpenter
run_helm /dev/null lint charts/karpenter-crd

# Public and generated self-hosted values remain opt-in. The dedicated E2E
# suite enables the gate and temporary RBAC dynamically when it runs in-cluster.
[[ "$(yq eval '.settings.featureGates.capacityBuffer' charts/karpenter/values.yaml)" == "false" ]] || {
    echo "expected the public chart to default CapacityBuffer to false"
    exit 1
}
[[ "$(yq eval '.settings.featureGates.capacityBuffer' karpenter-values-template.yaml)" == "false" ]] || {
    echo "expected generated self-hosted values to default CapacityBuffer to false"
    exit 1
}

# Render the chart feature gate using the supported Helm value shapes.
run_helm "$disabled_render" template karpenter charts/karpenter --namespace karpenter
run_helm "$explicitly_disabled_render" template karpenter charts/karpenter --namespace karpenter \
    --set settings.featureGates.capacityBuffer=false
run_helm "$enabled_render" template karpenter charts/karpenter --namespace karpenter \
    --set settings.featureGates.capacityBuffer=true
cp -LR charts/karpenter "$legacy_chart"
yq eval -i 'del(
    .settings.featureGates.capacityBuffer,
    .settings.featureGates.reservedCapacity,
    .settings.featureGates.spotToSpotConsolidation,
    .settings.featureGates.nodeRepair,
    .settings.featureGates.nodeOverlay,
    .settings.featureGates.staticCapacity,
    .settings.featureGates.terminateFirstDrift,
    .settings.featureGates.terminateFirstRepair,
    .settings.featureGates.podDeletionCostManagement,
    .settings.legacyNodeRepair
)' "$legacy_chart/values.yaml"
run_helm "$legacy_render" template karpenter "$legacy_chart" --namespace karpenter
run_helm "$new_gates_render" template karpenter charts/karpenter --namespace karpenter \
    --set settings.featureGates.nodeRepair=true \
    --set settings.featureGates.terminateFirstDrift=true \
    --set settings.featureGates.terminateFirstRepair=true \
    --set settings.featureGates.podDeletionCostManagement=true
run_helm "$legacy_repair_render" template karpenter charts/karpenter --namespace karpenter \
    --set settings.featureGates.nodeRepair=true \
    --set settings.legacyNodeRepair=true
run_helm "$budget_aware_repair_render" template karpenter charts/karpenter --namespace karpenter \
    --set settings.featureGates.nodeRepair=true \
    --set settings.legacyNodeRepair=false

# Render both supported CRD delivery paths.
run_helm "$standalone_crd_render" template karpenter-crd charts/karpenter-crd
run_helm "$main_crd_render" template karpenter charts/karpenter --namespace karpenter \
    --include-crds

feature_gates() {
    yq eval-all 'select(.kind == "Deployment") | .spec.template.spec.containers[] | .env[] | select(.name == "FEATURE_GATES") | .value' "$1"
}

[[ "$(feature_gates "$disabled_render")" == *"CapacityBuffer=false"* ]] || {
    echo "expected CapacityBuffer=false in the default FEATURE_GATES value"
    exit 1
}
[[ "$(feature_gates "$explicitly_disabled_render")" == *"CapacityBuffer=false"* ]] || {
    echo "expected CapacityBuffer=false when the chart setting is explicitly disabled"
    exit 1
}
[[ "$(feature_gates "$legacy_render")" == "CapacityBuffer=false,ReservedCapacity=false,SpotToSpotConsolidation=false,NodeRepair=false,NodeOverlay=false,StaticCapacity=false,TerminateFirstDrift=false,TerminateFirstRepair=false,PodDeletionCostManagement=false" ]] || {
    echo "expected all feature gates to default to false when legacy values omit the chart settings"
    exit 1
}
[[ "$(feature_gates "$enabled_render")" == *"CapacityBuffer=true"* ]] || {
    echo "expected CapacityBuffer=true when the chart setting is enabled"
    exit 1
}

[[ "$(feature_gates "$new_gates_render")" == *"NodeRepair=true"* &&
   "$(feature_gates "$new_gates_render")" == *"TerminateFirstDrift=true,TerminateFirstRepair=true,PodDeletionCostManagement=true"* ]] || {
    echo "expected the v1.15 feature gates to render when enabled"
    exit 1
}
for render in "$disabled_render" "$legacy_render" "$legacy_repair_render" "$budget_aware_repair_render"; do
    expected="true"
    if [[ "$render" == "$budget_aware_repair_render" ]]; then
        expected="false"
    fi
    actual="$(yq eval-all 'select(.kind == "Deployment") | .spec.template.spec.containers[] | .env[] | select(.name == "LEGACY_NODE_REPAIR") | .value' "$render")"
    [[ "$actual" == "$expected" ]] || {
        echo "expected LEGACY_NODE_REPAIR=$expected in $render"
        exit 1
    }
done

core_role_json() {
    yq eval-all -o=json 'select(.kind == "ClusterRole" and .metadata.name == "karpenter-core")' "$1"
}

disabled_rules="$(core_role_json "$disabled_render")"
enabled_rules="$(core_role_json "$enabled_render")"
new_gates_rules="$(core_role_json "$new_gates_render")"

jq -e 'any(.rules[]; .apiGroups == ["autoscaling.k8s.io"] and .resources == ["verticalpodautoscalers"] and .verbs == ["get", "list", "watch"])' \
    <<<"$disabled_rules" >/dev/null
for render in "$disabled_render" "$legacy_render"; do
    jq -e 'all(.rules[]; (.resources | index("pods")) == null or (.verbs | index("patch")) == null)' \
        <<<"$(core_role_json "$render")" >/dev/null
done
jq -e 'any(.rules[]; .apiGroups == [""] and .resources == ["pods"] and .verbs == ["delete", "patch"])' \
    <<<"$new_gates_rules" >/dev/null

# Disabled values must not broaden the controller role; enabled values must
# grant the exact read/status permissions used by core.
jq -e 'all(.rules[]; (.apiGroups | index("autoscaling.x-k8s.io")) == null and (.resources | index("podtemplates")) == null)' \
    <<<"$disabled_rules" >/dev/null
jq -e 'any(.rules[]; .apiGroups == ["autoscaling.x-k8s.io"] and .resources == ["capacitybuffers"] and .verbs == ["get", "list", "watch"])' \
    <<<"$enabled_rules" >/dev/null
jq -e 'any(.rules[]; .apiGroups == ["autoscaling.x-k8s.io"] and .resources == ["capacitybuffers/status"] and .verbs == ["update", "patch"])' \
    <<<"$enabled_rules" >/dev/null
jq -e 'any(.rules[]; .apiGroups == [""] and .resources == ["podtemplates"] and .verbs == ["get", "list", "watch"])' \
    <<<"$enabled_rules" >/dev/null

for render in "$standalone_crd_render" "$main_crd_render"; do
    count="$(yq eval-all -o=json 'select(.kind == "CustomResourceDefinition" and .metadata.name == "capacitybuffers.autoscaling.x-k8s.io")' "$render" | jq -s length)"
    [[ "$count" -eq 1 ]] || {
        echo "expected exactly one CapacityBuffer CRD in $render, found $count"
        exit 1
    }
done

core_crd="$(go list -m -f '{{.Dir}}' sigs.k8s.io/karpenter)/pkg/apis/crds/autoscaling.x-k8s.io_capacitybuffers.yaml"
# The module dependency is authoritative. Generated/copied/chart paths must
# retain its API version and exact schema.
for crd in \
    "$core_crd" \
    pkg/apis/crds/autoscaling.x-k8s.io_capacitybuffers.yaml \
    charts/karpenter-crd/templates/autoscaling.x-k8s.io_capacitybuffers.yaml \
    charts/karpenter/crds/autoscaling.x-k8s.io_capacitybuffers.yaml; do
    # Drop the karpenter-crd chart's additionalAnnotations block (hack/mutation/crd_annotations.sh).
    plain="$tmp_dir/$(basename "$crd").plain"
    sed '/{{- with .Values.additionalAnnotations }}/,/{{- end }}/d' "$crd" >"$plain"
    storage_version="$(yq eval '.spec.versions[] | select(.storage == true) | .name' "$plain")"
    [[ "$(yq eval '.spec.group' "$plain")" == "autoscaling.x-k8s.io" && "$storage_version" == "v1beta1" ]] || {
        echo "expected autoscaling.x-k8s.io/v1beta1 storage version in $crd"
        exit 1
    }
    cmp "$core_crd" "$plain"
done
