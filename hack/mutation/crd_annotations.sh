#!/bin/bash
set -euo pipefail

# Let chart users add CRD annotations (for example helm.sh/resource-policy: keep) through
# .Values.additionalAnnotations. Only the karpenter-crd chart templates are changed:
# charts/karpenter/crds symlinks to pkg/apis/crds, and Helm does not template crds/.
for crd in charts/karpenter-crd/templates/*.yaml; do
    awk '{print} /^  annotations:/ && !n {print "    {{- with .Values.additionalAnnotations }}\n      {{- toYaml . | nindent 4 }}\n    {{- end }}"; n++}' \
        "$crd" > "$crd.new"
    mv "$crd.new" "$crd"
done
