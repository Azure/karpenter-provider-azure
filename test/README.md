# Testing Directory

These test scenarios are designed to be used against a live AKS cluster running karpenter, and validate particular E2E scenarios.

## File Directory
- `/suites`: Ginkgo test suites for particular scenarios live here.
- `/pkg`: Common code re-used across test suites lives here.

## ACL candidate images

Authorized Machine API test clusters can use an unpublished ACL SIG image with arbitrary
gallery and image-definition names. Before starting Karpenter, set these unsupported,
CI-only options on the controller and export the same values for the E2E process:

| Environment variable | Value |
| --- | --- |
| `TEST_ONLY_ACL_IMAGE_ID` | Full `/subscriptions/.../resourceGroups/.../providers/Microsoft.Compute/galleries/.../images/.../versions/x.y.z` resource ID; `latest` is not accepted |
| `TEST_ONLY_ACL_IMAGE_ARCHITECTURE` | `amd64` or `arm64` |
| `TEST_ONLY_ACL_IMAGE_FIPS_MODE` | `Disabled` or `FIPS` |

Karpenter must use `USE_SIG=true` and `PROVISION_MODE=aksmachineapi` or
`aksmachineapiheaderbatch`. The override applies only to ACL NodeClasses with matching
FIPS mode, vTPM and Secure Boot enabled, and no Kata or `spec.versions.nodeImageVersion`.
Other image families are unchanged. The caller must already be authorized to use the image.

Run `make e2etests TEST_SUITE=integration FOCUS="should provision AzureContainerLinux"`.
The test constrains architecture/FIPS and verifies the VM's full image reference, not its
definition-name convention. The E2E variables do not configure an already-running controller.
Configure a candidate before the run and use fresh test nodes: normal version-based drift is
unchanged and cannot distinguish identically named versions in different subscriptions or
resource groups.
