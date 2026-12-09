include Makefile-az.mk

## Inject the app version into operator.Version
LDFLAGS ?= -ldflags=-X=sigs.k8s.io/karpenter/pkg/operator.Version=$(shell git describe --tags --always | cut -d"v" -f2)

GOFLAGS ?= $(LDFLAGS)

# # CR for local builds of Karpenter
KARPENTER_NAMESPACE ?= kube-system

# Common Directories
# TODO: revisit testing tools (temporarily excluded here, for make verify)
MOD_DIRS = $(shell find . -name go.mod -type f ! -path "./test/*" | xargs dirname)
KARPENTER_CORE_DIR = $(shell go list -m -f '{{ .Dir }}' sigs.k8s.io/karpenter)
KARPENTER_CORE_CRDS = \
	autoscaling.x-k8s.io_capacitybuffers.yaml \
	karpenter.sh_nodeclaims.yaml \
	karpenter.sh_nodeoverlays.yaml \
	karpenter.sh_nodepools.yaml
SUPPORTED_CRDS = karpenter.azure.com_aksnodeclasses.yaml $(KARPENTER_CORE_CRDS)

# TEST_SUITE enables you to select a specific test suite directory to run "make e2etests" or "make test" against
TEST_SUITE ?= "..."
TEST_TIMEOUT ?= "3h"
E2E_EXPECT_DUAL_STACK ?= $(AKS_DUAL_STACK)
# LABEL_FILTER enables filtering tests by Ginkgo labels (e.g., LABEL_FILTER="runner" or LABEL_FILTER="!runner")
LABEL_FILTER ?=

help: ## Display help
	@awk 'BEGIN {FS = ":.*##"; printf "Usage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

presubmit: verify test ## Run all steps in the developer loop

ci-test: test coverage ## Runs tests and submits coverage

ci-non-test: verify licenses vulncheck ## Runs checks other than tests

test: ## Run tests
	ginkgo -vv \
		-cover -coverprofile=coverage.out -output-dir=. -coverpkg=./pkg/... \
		--focus="${FOCUS}" \
		--randomize-all \
		./pkg/...
	go test ./test/pkg/environment/azure ./test/pkg/environment/common

deflake: ## Run randomized, racing, code-covered tests to deflake failures
	for i in $(shell seq 1 5); do make test || exit 1; done

deflake-until-it-fails: ## Run randomized, racing tests until the test fails to catch flakes
	ginkgo \
		--race \
		--focus="${FOCUS}" \
		--randomize-all \
		--until-it-fails \
		-v \
		./pkg/...

e2etests: ## Run the e2e suite against your local cluster
	# Notes:
	# -p: the number of programs, such as build commands or test binaries, that can be run in parallel?
	# -count 1: prevents caching
	# -timeout: If a test binary runs longer than TEST_TIMEOUT, panic
	# -v: verbose output
	cd test && AZURE_CLUSTER_NAME=${AZURE_CLUSTER_NAME} AZURE_ACR_NAME=${AZURE_ACR_NAME} AZURE_RESOURCE_GROUP=${AZURE_RESOURCE_GROUP} AZURE_SUBSCRIPTION_ID=${AZURE_SUBSCRIPTION_ID} AZURE_LOCATION=${AZURE_LOCATION} VNET_RESOURCE_GROUP=${VNET_RESOURCE_GROUP} PROVISION_MODE=${PROVISION_MODE} E2E_EXPECT_DUAL_STACK=${E2E_EXPECT_DUAL_STACK} go test \
		-p 1 \
		-count 1 \
		-timeout ${TEST_TIMEOUT} \
		-v \
		./suites/$(shell echo $(TEST_SUITE) | tr A-Z a-z)/... \
		--ginkgo.focus="${FOCUS}" \
		$(if $(LABEL_FILTER),--ginkgo.label-filter="${LABEL_FILTER}",) \
		--ginkgo.timeout=${TEST_TIMEOUT} \
		--ginkgo.grace-period=3m \
		--ginkgo.vv

upstream-e2etests: tidy download
	AZURE_CLUSTER_NAME=${AZURE_CLUSTER_NAME} AZURE_ACR_NAME=${AZURE_ACR_NAME} AZURE_RESOURCE_GROUP=${AZURE_RESOURCE_GROUP} AZURE_SUBSCRIPTION_ID=${AZURE_SUBSCRIPTION_ID} AZURE_LOCATION=${AZURE_LOCATION} VNET_RESOURCE_GROUP=${VNET_RESOURCE_GROUP} \
	cd $(KARPENTER_CORE_DIR) && go test \
		-count 1 \
		-timeout 1h \
		-v \
		./test/suites/... \
		--ginkgo.focus="${FOCUS}" \
		--ginkgo.timeout=1h \
		--ginkgo.grace-period=5m \
		--ginkgo.vv \
		--default-nodeclass="$(shell pwd)/test/pkg/environment/azure/default_aksnodeclass.yaml" \
		--default-nodepool="$(shell pwd)/test/pkg/environment/azure/default_nodepool.yaml"

benchmark:
	go test -tags=test_performance -run=NoTests -bench=. ./...

coverage:
	go tool cover -html coverage.out -o coverage.html

verify: tidy download ## Verify code. Includes dependencies, linting, formatting, etc
	SKIP_INSTALLED=true make toolchain
	make az-swagger-generate-clients-raw
	go generate ./...
	hack/boilerplate.sh
	# Copy pinned core CRDs and make the local copies writable
	cp -f $(addprefix $(KARPENTER_CORE_DIR)/pkg/apis/crds/,$(KARPENTER_CORE_CRDS)) pkg/apis/crds
	chmod u+w $(addprefix pkg/apis/crds/,$(KARPENTER_CORE_CRDS))
	# Apply provider-specific CRD changes before packaging them
	hack/validation/kubelet.sh
	hack/validation/labels.sh
	hack/validation/requirements.sh
	hack/validation/taints.sh
	hack/mutation/kubectl_get_ux.sh
	# Package the adjusted CRDs, then validate CapacityBuffer chart delivery
	cp -f $(addprefix pkg/apis/crds/,$(SUPPORTED_CRDS)) charts/karpenter-crd/templates
	chmod u+w $(addprefix charts/karpenter-crd/templates/,$(SUPPORTED_CRDS))
	hack/validation/capacitybuffer.sh
	hack/github/dependabot.sh
	$(foreach dir,$(MOD_DIRS),cd $(dir) && golangci-lint-custom run $(newline))
	@git diff --quiet ||\
		{ echo "New file modification detected in the Git working tree. Please check in before commit."; git --no-pager diff --name-only | uniq | awk '{print "  - " $$0}'; \
		if [ "${CI}" = true ]; then\
			exit 1;\
		fi;}
	# TODO: restore codegen if needed; decide on the future of docgen
	#@echo "Validating codegen/docgen build scripts..."
	#@find hack/code hack/docs -name "*.go" -type f -print0 | xargs -0 -I {} go build -o /dev/null {}
	actionlint -oneline

vulncheck: ## Verify code vulnerabilities
	@govulncheck ./pkg/...
	@trivy filesystem --ignore-unfixed --scanners vuln --exit-code 1 go.mod

licenses: download ## Verifies dependency licenses
	LICENSEFILE=$$(mktemp /tmp/licenses-XXXXXX.csv) && \
	go-licenses csv ./... > $$LICENSEFILE && \
	! grep -v -e 'MIT' -e 'Apache-2.0' -e 'BSD-3-Clause' -e 'BSD-2-Clause' -e 'ISC' -e 'MPL-2.0' $$LICENSEFILE

codegen: codegen-prod codegen-test ## Auto generate files based on Azure API responses

codegen-prod: codegen-pricing codegen-allazuresku ## Generate codegen data used in production

codegen-test: codegen-locations codegen-skugen ## Generate codegen test data

codegen-pricing: ## Generate pricing data -- if regenerating, all subs should have same view as the API used is not per-sub
	./hack/codegen.sh pricing

codegen-locations: ## Generate locations data
	./hack/codegen.sh locations

codegen-skugen: ## Generate SKU test fakes - recommended to use the ACS - Test (Standalone) subscription for this
	./hack/codegen.sh skugen

codegen-allazureskus: ## Generate all Azure VM SKU names
	./hack/codegen.sh allazureskus

snapshot: az-login ## Builds and publishes snapshot release
	./hack/release/snapshot.sh

release: az-login ## Builds and publishes stable release
	./hack/release/release.sh

toolchain: ## Install developer toolchain
	./hack/toolchain.sh

tidy: ## Recursively "go mod tidy" on all directories where go.mod exists
	$(foreach dir,$(MOD_DIRS),cd $(dir) && go mod tidy $(newline))

download: ## Recursively "go mod download" on all directories where go.mod exists
	$(foreach dir,$(MOD_DIRS),cd $(dir) && go mod download $(newline))

.PHONY: help presubmit ci-test ci-non-test test deflake deflake-until-it-fails e2etests upstream-e2etests coverage verify vulncheck licenses codegen codegen-pricing codegen-locations codegen-skugen codegen-allazureskus snapshot release toolchain tidy download

define newline


endef

# Announce all explicit targets as they run to allow easier tracing of issues
#
# Every target is preceded by a blank line and a header like this:
# ----- <target> ----
#
# NOTE: This block must be at the very end of the entrypoint Makefile so it's parsed last

ANNOUNCED_TARGETS := $(filter-out FORCE .PHONY,$(shell awk -F: \
    '/^[a-zA-Z0-9_.\/-]+([[:space:]]+[a-zA-Z0-9_.\/-]+)*[[:space:]]*:/ \
    { print $$1 }' $(MAKEFILE_LIST)))

.PHONY: FORCE

$(ANNOUNCED_TARGETS): %: | .announce-%

.announce-%: FORCE
	@printf '\n----- %s -----\n' '$*'

FORCE:
