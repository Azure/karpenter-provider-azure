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

package controllers

import (
	"context"

	"github.com/awslabs/operatorpkg/controller"
	"github.com/awslabs/operatorpkg/status"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/clock"

	"sigs.k8s.io/karpenter/pkg/events"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	azurecache "github.com/Azure/karpenter-provider-azure/pkg/cache"
	"github.com/Azure/karpenter-provider-azure/pkg/controllers/node/interruption"
	nodeclaimgarbagecollection "github.com/Azure/karpenter-provider-azure/pkg/controllers/nodeclaim/garbagecollection"
	nodeclasshash "github.com/Azure/karpenter-provider-azure/pkg/controllers/nodeclass/hash"
	nodeclassstatus "github.com/Azure/karpenter-provider-azure/pkg/controllers/nodeclass/status"
	nodeclasstermination "github.com/Azure/karpenter-provider-azure/pkg/controllers/nodeclass/termination"

	instancetypecontroller "github.com/Azure/karpenter-provider-azure/pkg/controllers/instancetype"
	"github.com/Azure/karpenter-provider-azure/pkg/controllers/nodeclaim/inplaceupdate"
	quotacontroller "github.com/Azure/karpenter-provider-azure/pkg/controllers/quota"
	"github.com/Azure/karpenter-provider-azure/pkg/operator/options"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/azclient/azapi"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/imagefamily"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/instance"
	instancetypeprovider "github.com/Azure/karpenter-provider-azure/pkg/providers/instancetype"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/kubernetesversion"
	"github.com/Azure/karpenter-provider-azure/pkg/providers/quota"
)

func NewControllers(
	ctx context.Context,
	mgr manager.Manager,
	clk clock.Clock,
	kubeClient client.Client,
	location string,
	subscriptionID string,
	recorder events.Recorder,
	cloudProvider nodeclaimgarbagecollection.CloudProvider,
	vmInstanceProvider instance.VMProvider,
	aksMachineInstanceProvider instance.AKSMachineProvider,
	kubernetesVersionProvider kubernetesversion.KubernetesVersionProvider,
	nodeImageProvider imagefamily.NodeImageProvider,
	instanceTypesProvider instancetypeprovider.Provider,
	unavailableOfferings *azurecache.UnavailableOfferings,
	quotaProvider quota.Provider,
	inClusterKubernetesInterface kubernetes.Interface,
	managedKubernetesInterface kubernetes.Interface,
	managedDynamicInterface dynamic.Interface,
	subnetsClient azapi.SubnetsAPI,
	diskEncryptionSetsClient azapi.DiskEncryptionSetsAPI,
	capacityReservationGroupsClient azapi.CapacityReservationGroupsAPI,
	capacityReservationsClient azapi.CapacityReservationsAPI,
	parsedDiskEncryptionSetID *arm.ResourceID,
	networkPolicy string,
	networkPlugin string,
) []controller.Controller {
	controllers := []controller.Controller{
		nodeclasshash.NewController(kubeClient),
		nodeclassstatus.NewController(kubeClient, subscriptionID, location, kubernetesVersionProvider, nodeImageProvider, inClusterKubernetesInterface, managedKubernetesInterface, managedDynamicInterface, subnetsClient, diskEncryptionSetsClient, parsedDiskEncryptionSetID, networkPolicy, networkPlugin,
			capacityReservationGroupsClient, capacityReservationsClient, instanceTypesProvider, unavailableOfferings, options.FromContext(ctx).SystemNamespace),
		nodeclasstermination.NewController(kubeClient, recorder),

		nodeclaimgarbagecollection.NewInstance(kubeClient, cloudProvider, clk),
		nodeclaimgarbagecollection.NewNetworkInterface(kubeClient, vmInstanceProvider),

		// TODO: nodeclaim tagging
		inplaceupdate.NewController(kubeClient, vmInstanceProvider, aksMachineInstanceProvider),
		status.NewController[*v1beta1.AKSNodeClass](kubeClient, mgr.GetEventRecorderFor("karpenter")), //nolint:staticcheck,nolintlint // SA1019: will be replaced by mgr.GetEventRecorder once operatorpkg is updated

		instancetypecontroller.NewController(instanceTypesProvider),
		quotacontroller.NewController(quotaProvider, clk),
	}
	if options.FromContext(ctx).EnableSpotInterruption {
		controllers = append(controllers, interruption.NewController(kubeClient, cloudProvider, recorder, clk))
	}
	return controllers
}
