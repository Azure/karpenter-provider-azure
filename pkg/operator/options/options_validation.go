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

package options

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"go.uber.org/multierr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/karpenter-provider-azure/pkg/consts"
	"github.com/Azure/karpenter-provider-azure/pkg/utils"
)

func (o *Options) Validate() error {
	validate := validator.New()
	return multierr.Combine(
		o.validateRequiredFields(),
		o.validateVNETGUID(),
		o.validateKubeletIdentityClientID(),
		o.validateEndpoint(),
		o.validateNetworkingOptions(),
		o.validateVMMemoryOverheadPercent(),
		o.validateVnetSubnetID(),
		o.validateProvisionMode(),
		o.validateUseSIG(),
		o.ValidateTestOnlyACLImage(),
		o.validateAdminUsername(),
		o.validateAdditionalTags(),
		o.validateDiskEncryptionSetID(),
		o.validateClusterDNSIP(),
		o.validateComputeRecommendationMode(),
		validate.Struct(o),
	)
}

// TestOnlyACLImageResourceID parses an immutable SIG version without exposing its ID in errors.
func (o *Options) TestOnlyACLImageResourceID() (*arm.ResourceID, error) {
	id, err := arm.ParseResourceID(o.TestOnlyACLImageID)
	if err != nil || id == nil || !strings.EqualFold(id.ResourceType.String(), "Microsoft.Compute/galleries/images/versions") ||
		id.Parent == nil || id.Parent.Parent == nil || uuid.Validate(id.SubscriptionID) != nil ||
		!regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(id.Name) {
		return nil, fmt.Errorf("test-only-acl-image-id must be a full SIG image version resource ID with an explicit numeric version")
	}
	// Restrict header values and reject queries, fragments, escapes, or extra path components.
	expected := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Compute/galleries/%s/images/%s/versions/%s",
		id.SubscriptionID, id.ResourceGroupName, id.Parent.Parent.Name, id.Parent.Name, id.Name)
	if !strings.EqualFold(expected, o.TestOnlyACLImageID) {
		return nil, fmt.Errorf("test-only-acl-image-id must be a full SIG image version resource ID")
	}
	for _, value := range []string{id.ResourceGroupName, id.Parent.Parent.Name, id.Parent.Name} {
		if !regexp.MustCompile(`^[A-Za-z0-9_.-]+$`).MatchString(value) {
			return nil, fmt.Errorf("test-only-acl-image-id contains an unsupported resource name")
		}
	}
	return id, nil
}

// ValidateTestOnlyACLImage validates the CI-only override independently of cluster configuration.
func (o *Options) ValidateTestOnlyACLImage() error {
	if o.TestOnlyACLImageID == "" {
		if o.TestOnlyACLImageArchitecture != "" || o.TestOnlyACLImageFIPSMode != "" {
			return fmt.Errorf("ACL candidate image metadata requires test-only-acl-image-id")
		}
		return nil
	}
	if !o.IsAKSMachineAPIMode() || !o.UseSIG {
		return fmt.Errorf("test-only-acl-image-id requires an AKS Machine API provision mode and use-sig")
	}
	if _, err := o.TestOnlyACLImageResourceID(); err != nil {
		return err
	}
	if o.TestOnlyACLImageArchitecture != "amd64" && o.TestOnlyACLImageArchitecture != "arm64" {
		return fmt.Errorf("test-only-acl-image-architecture must be amd64 or arm64")
	}
	if o.TestOnlyACLImageFIPSMode != "Disabled" && o.TestOnlyACLImageFIPSMode != "FIPS" {
		return fmt.Errorf("test-only-acl-image-fips-mode must be Disabled or FIPS")
	}
	return nil
}

func (o *Options) validateClusterDNSIP() error {
	if o.DNSServiceIP != "" {
		if _, err := netip.ParseAddr(o.DNSServiceIP); err != nil {
			return fmt.Errorf("dns-service-ip is invalid %w", err)
		}
	}
	return nil
}

func (o *Options) validateVNETGUID() error {
	if o.VnetGUID != "" && uuid.Validate(o.VnetGUID) != nil {
		return fmt.Errorf("vnet-guid %s is malformed", o.VnetGUID)
	}
	return nil
}

func (o *Options) validateKubeletIdentityClientID() error {
	if o.KubeletIdentityClientID != "" && uuid.Validate(o.KubeletIdentityClientID) != nil {
		return fmt.Errorf("kubelet-identity-client-id %s is malformed", o.KubeletIdentityClientID)
	}
	return nil
}

func (o *Options) validateNetworkingOptions() error {
	if o.NetworkPlugin != consts.NetworkPluginAzure && o.NetworkPlugin != consts.NetworkPluginNone {
		return fmt.Errorf("network-plugin %v is invalid. network-plugin must equal 'azure' or 'none'", o.NetworkPlugin)
	}
	if o.NetworkPluginMode != consts.NetworkPluginModeOverlay && o.NetworkPluginMode != consts.NetworkPluginModeNone {
		return fmt.Errorf("network-plugin-mode %s is invalid. network-plugin-mode must equal 'overlay' or ''", o.NetworkPluginMode)
	}
	if o.NetworkDataplane != consts.NetworkDataplaneAzure && o.NetworkDataplane != consts.NetworkDataplaneCilium && o.NetworkDataplane != consts.NetworkDataplaneNone {
		return fmt.Errorf("network dataplane %s is not a valid network dataplane, valid dataplanes are ('azure', 'cilium')", o.NetworkDataplane)
	}

	if o.NetworkPlugin == consts.NetworkPluginNone && o.NetworkPluginMode != consts.NetworkPluginModeNone {
		return fmt.Errorf("network-plugin-mode '%s' is invalid when network-plugin is 'none'. network-plugin-mode must be empty", o.NetworkPluginMode)
	}
	return nil
}

func (o *Options) validateVnetSubnetID() error {
	_, err := utils.GetVnetSubnetIDComponents(o.SubnetID)
	if err != nil {
		return fmt.Errorf("vnet-subnet-id is invalid: %w", err)
	}
	return nil
}

func (o *Options) validateEndpoint() error {
	if o.ClusterEndpoint == "" {
		return nil
	}
	if !isValidURL(o.ClusterEndpoint) {
		return fmt.Errorf("\"%s\" not a valid clusterEndpoint URL", o.ClusterEndpoint)
	}
	return nil
}

func (o *Options) validateVMMemoryOverheadPercent() error {
	if o.VMMemoryOverheadPercent < 0 {
		return fmt.Errorf("vm-memory-overhead-percent cannot be negative")
	}
	return nil
}

func (o *Options) validateProvisionMode() error {
	if o.ProvisionMode != consts.ProvisionModeAKSScriptless && o.ProvisionMode != consts.ProvisionModeBootstrappingClient && !o.IsAKSMachineAPIMode() {
		return fmt.Errorf("provision-mode is invalid: %s", o.ProvisionMode)
	}
	switch o.ProvisionMode {
	case consts.ProvisionModeBootstrappingClient:
		if o.NodeBootstrappingServerURL == "" {
			return fmt.Errorf("nodebootstrapping-server-url is required when provision-mode is bootstrappingclient")
		}
	case consts.ProvisionModeAKSMachineAPI, consts.ProvisionModeAKSMachineAPIHeaderBatch:
		if o.AKSMachinesPoolName == "" {
			return fmt.Errorf("aks-machines-pool-name is required when provision-mode is %s", o.ProvisionMode)
		}
		if !o.UseSIG {
			return fmt.Errorf("use-sig is required to be true when provision-mode is %s", o.ProvisionMode)
		}
		if o.ProvisionMode == consts.ProvisionModeAKSMachineAPIHeaderBatch {
			if err := o.validateBatchOptions(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (o *Options) validateBatchOptions() error {
	if o.ProviderBatchMaxSize < 1 || o.ProviderBatchMaxSize > consts.AKSMachineAPIHeaderBatchMaxSize {
		return fmt.Errorf("provider-batch-max-size must be between 1 and %d, got %d", consts.AKSMachineAPIHeaderBatchMaxSize, o.ProviderBatchMaxSize)
	}
	if o.ProviderBatchIdleDuration < 0 {
		return fmt.Errorf("provider-batch-idle-duration must be non-negative, got %s", o.ProviderBatchIdleDuration)
	}
	if o.ProviderBatchMaxDuration < 0 {
		return fmt.Errorf("provider-batch-max-duration must be non-negative, got %s", o.ProviderBatchMaxDuration)
	}
	if o.ProviderBatchMaxDuration < o.ProviderBatchIdleDuration {
		return fmt.Errorf("provider-batch-max-duration (%s) must be >= provider-batch-idle-duration (%s)", o.ProviderBatchMaxDuration, o.ProviderBatchIdleDuration)
	}
	return nil
}

func (o *Options) validateRequiredFields() error {
	if o.ClusterEndpoint == "" {
		return fmt.Errorf("missing field, cluster-endpoint")
	}
	if o.ClusterName == "" {
		return fmt.Errorf("missing field, cluster-name")
	}
	if o.KubeletClientTLSBootstrapToken == "" {
		return fmt.Errorf("missing field, kubelet-bootstrap-token")
	}
	if o.SSHPublicKey == "" {
		return fmt.Errorf("missing field, ssh-public-key")
	}
	if o.SubnetID == "" {
		return fmt.Errorf("missing field, vnet-subnet-id")
	}
	if o.NodeResourceGroup == "" {
		return fmt.Errorf("missing field, node-resource-group")
	}
	return nil
}

func (o *Options) validateUseSIG() error {
	if o.UseSIG {
		if !o.IsAKSMachineAPIMode() {
			// For AKS Machine API modes, we don't need SIGAccessTokenServerURL etc. given AKS Machine API would handle it.
			if o.SIGAccessTokenServerURL == "" {
				return fmt.Errorf("sig-access-token-server-url is required when use-sig is true")
			}
			if !isValidURL(o.SIGAccessTokenServerURL) {
				return fmt.Errorf("sig-access-token-server-url is not a valid URL")
			}
		}

		if o.SIGSubscriptionID == "" {
			return fmt.Errorf("sig-subscription-id is required when use-sig is true")
		}
	}
	return nil
}

func (o *Options) validateAdminUsername() error {
	if len(o.LinuxAdminUsername) > 32 {
		return fmt.Errorf("linux-admin-username cannot be longer than 32 characters")
	}

	// Must start with a letter and only contain letters, numbers, hyphens, and underscores
	match, err := regexp.MatchString("^[A-Za-z][-A-Za-z0-9_]*$", o.LinuxAdminUsername)
	if err != nil {
		return fmt.Errorf("error validating linux-admin-username: %w", err)
	}
	if !match {
		return fmt.Errorf("linux-admin-username must start with a letter and only contain letters, numbers, hyphens, and underscores")
	}

	return nil
}

// validateAdditionalTags checks that additional tags are valid according to Azure's tag rules.
// - Keys must be unique (case-insensitive)
// - Keys must not exceed 512 characters
// - Values must not exceed 256 characters
// - Keys must not contain invalid characters: <, >, %, &, \, ?, /
func (o *Options) validateAdditionalTags() error {
	seen := make(map[string]struct{}, len(o.AdditionalTags))
	for key, value := range o.AdditionalTags {
		if len(key) > 512 {
			return fmt.Errorf("additional-tags key %q exceeds maximum length of 512 characters", key)
		}
		if len(value) > 256 {
			return fmt.Errorf("additional-tags value for key %q exceeds maximum length of 256 characters", key)
		}
		if strings.ContainsAny(key, `<>%&\?/`) {
			return fmt.Errorf("additional-tags key %q contains invalid characters. <, >, %%, &, \\, ?, / are not allowed", key)
		}
		if _, exists := seen[strings.ToLower(key)]; exists {
			return fmt.Errorf("additional-tags key %q is not unique (case-insensitive). Duplicate key found", key)
		}
		seen[strings.ToLower(key)] = struct{}{}
	}

	return nil
}

func isValidURL(u string) bool {
	endpoint, err := url.Parse(u)
	// url.Parse() will accept a lot of input without error; make
	// sure it's a real URL
	return err == nil && endpoint.IsAbs() && endpoint.Hostname() != ""
}

func (o *Options) validateDiskEncryptionSetID() error {
	if o.DiskEncryptionSetID == "" {
		return nil
	}

	// Parse with Azure SDK for validation
	// arm.ParseResourceID will validate the format of the resource ID and extract its components
	parsedID, err := arm.ParseResourceID(o.DiskEncryptionSetID)
	if err != nil {
		return fmt.Errorf("invalid DiskEncryptionSet ID: %w", err)
	}

	// Validate resource type is Microsoft.Compute/diskEncryptionSets
	expectedResourceType := "Microsoft.Compute/diskEncryptionSets"
	if !strings.EqualFold(parsedID.ResourceType.String(), expectedResourceType) {
		return fmt.Errorf("disk-encryption-set-id is invalid: expected resource type '%s' but got '%s'", expectedResourceType, parsedID.ResourceType.String())
	}

	// Validate required fields are not empty
	if parsedID.SubscriptionID == "" {
		return fmt.Errorf("disk-encryption-set-id is invalid: subscription ID must not be empty")
	}
	if parsedID.ResourceGroupName == "" {
		return fmt.Errorf("disk-encryption-set-id is invalid: resource group name must not be empty")
	}
	if parsedID.Name == "" {
		return fmt.Errorf("disk-encryption-set-id is invalid: disk encryption set name must not be empty")
	}

	o.ParsedDiskEncryptionSetID = parsedID
	return nil
}

func (o *Options) validateComputeRecommendationMode() error {
	switch o.ComputeRecommendationMode {
	case consts.ComputeRecommendationModeDisabled,
		consts.ComputeRecommendationModeLog,
		consts.ComputeRecommendationModeEnabled:
		return nil
	default:
		return fmt.Errorf("compute-recommendation-mode %q is invalid, must be one of 'disabled', 'log-only', or 'enabled'", o.ComputeRecommendationMode)
	}
}
