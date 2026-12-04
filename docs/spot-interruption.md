# Separate Spot advisory and mandatory interruption handling

Enable only after nodes publish the dedicated `SpotRebalanceRecommended`
condition. The switch is off by default, preserving the combined-signal policy.

```yaml
settings:
  enableSpotInterruption: true
  legacyNodeRepair: false
  featureGates:
    nodeRepair: true
    terminateFirstRepair: false
```

The corresponding controller environment variable is `ENABLE_SPOT_INTERRUPTION`.
Managed deployments need the image and controller settings rolled out together;
this provider change does not enable them in an existing managed deployment.

| Signal | Legacy mode | Budget-aware mode |
| --- | --- | --- |
| Dedicated rebalance advisory | No proactive action | Stage required replacement capacity, wait for initialization, then drain with a one-minute bound |
| Confirmed mandatory Preempt | Initiate termination promptly | Initiate termination promptly, without waiting for any advisory replacement |

Mandatory handling is independent of the NodeRepair feature gate and its budgets
or do-not-repair veto. It uses the existing termination lifecycle and does not
create or delete replacements itself. Provisioning can use an already launched
replacement or replenish displaced workload capacity. Application readiness is
not guaranteed by node initialization.

## Combined signal during rollout

`PreemptionScheduled` still includes advisories after the additive producer
release. The mandatory path accepts only explicit `Preempt Scheduled/Started`
messages. A dedicated advisory condition being True does not suppress mandatory
Preempt: the events can coexist. Unknown messages cause no destructive action.
The controller watches message changes even if the condition remains True.

Scheduled notices preserve the remaining `NotBefore` time. Started notices and
recognized Scheduled notices with unusable dates initiate immediate cleanup.
Earlier persisted/configured termination deadlines win, including after restart.
Pod grace and PDBs may be overridden to fit this bound. Azure may reclaim the VM
before shutdown finishes; no Kubernetes setting extends its lifetime.

## Compatibility and rollout gates

- Turning on separate handling removes combined-signal repair in both modes.
  Old nodes without the dedicated condition lose proactive advisory handling.
  Confirm producer coverage before enabling, including the node-image/package
  delivery path, rather than relying only on a producer release date.
- Legacy mode intentionally stops acting on advisories. Mandatory Preempt no
  longer waits for the one-minute legacy toleration.
- Switching `LEGACY_NODE_REPAIR` to false changes *all* health repair behavior.
  Existing disruption budgets, do-not-repair, scheduling constraints, quota,
  and replacement initialization failures can prevent or delay advisory repair.
- The health circuit breaker counts advisory conditions too. Widespread advice
  can block proactive replacement; mandatory interruption still proceeds.
- Other health policies can impose shorter drain bounds. Independent legacy
  health repair may force termination earlier than a Spot notice.
- Once an advisory repair command is started, withdrawal does not cancel it.
- A deleted source NodeClaim must release its single-candidate repair queue
  entry. A small queue cleanup adapter handles the upstream object reconciler's
  NotFound behavior and preserves the replacement. This should move upstream.
- Disabling the switch restores the old combined policy. That can again act on
  advisory-only nodes, and cannot undo already initiated deletion.

Validate old/new producer combinations, simultaneous signals, mandatory Preempt
during replacement launch and drain, replacement failure, restart, duplicate
claims, deadline patch conflicts, and disappearance of the old VM. Measure
SIGTERM time, pod recovery, replacement count and leaked NodeClaims in real NAP
validation. Unit/envtest results alone do not prove cloud cleanup timing.

The controlled-signal integration test requires `RUN_SEPARATE_SPOT_TESTS=true`
and the NPD Spot monitor paused on test nodes so it cannot overwrite injected
conditions. Real IMDS delivery must also be tested separately.

Related: https://github.com/Azure/karpenter-provider-azure/issues/2003 and
https://github.com/Azure/karpenter-provider-azure/pull/1942.
