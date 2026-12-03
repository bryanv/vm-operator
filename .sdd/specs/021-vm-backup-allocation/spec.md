# Feature Specification: VM Backup Reconcile Allocation Reduction

- **Feature branch**: `bryanv/vm-backup-alloc-reduction`
  - **Fork**: `bryanv/vm-operator`
  - **PR target**: `vmware-tanzu/vm-operator`
- **Created**: 2026-12-02
- **Status**: In Progress
- **Epic**: `-`  <!-- No vmop id assigned yet; file the epic and update this header and `.sdd/INDEX.md` before merge (see `sdd-standards.md`). -->
- **Baseline**: `897e5be57` — "Reduce allocations in VM update reconciliation", which profiled the steady-state update path and is the comparison point for this change

## Background

Step 8 of the VM update reconcile order, "Reconcile backup state", stores the VM's backup metadata in the VM's `ExtraConfig`. Profiling the steady-state update path at `897e5be57` showed this step costs about 1.34 MB of allocation per update on a VM with two NICs and ten PVC-backed disks. Most of that — a claimed 1.08 MB — is spent encoding the PVC and classic disk metadata (compressing it, then base64-encoding it) on **every** reconcile, before the code even checks whether the stored value already matches. Because the vast majority of reconciles change nothing, that work is thrown away almost every time. Two smaller contributors in the same step decode the stored VM resource YAML and the stored additional-resources YAML on every reconcile in order to compare them.

This is a follow-on to `897e5be57`, which reduced allocation elsewhere in the update path and left the backup step intact. It is an efficiency change only: what a VM's backup data looks like, and when the operator writes it, stays the same.

## Goals

- In steady state — a VM whose disks, resource metadata, and additional resources are unchanged since the last backup — the backup step MUST NOT encode disk metadata in order to decide whether to write. The comparison that decides "nothing changed" MUST be made without producing a new encoded payload.
- Steady-state allocation for the update reconcile path MUST be measurably lower than the `897e5be57` baseline, with the backup step's share reduced accordingly.
- The stored `ExtraConfig` payloads and the operator's write decisions MUST remain compatible with today's behavior for every case that is observable outside the operator:
  - the content stored for a key, once decoded, MUST be identical to what the current code stores;
  - a VM that needs a backup write MUST still get exactly the writes it gets today, and a VM that does not need one MUST still get none;
  - a stored payload that can no longer be decoded MUST still be replaced, and a disk that was removed MUST still result in its key being removed.
- The comparison that suppresses a write MUST be based on the decoded content of the stored payload and the content the operator intends to store, not on the byte-for-byte equality of compressed bytes. Two runs whose intended content is identical MUST NOT cause a rewrite because their compressed bytes differ.

## Non-goals

- **No change to the stored format of any backup `ExtraConfig` key.** Every key documented in `pkg/backup/api/backup_types.go` stays gzip-plus-base64-of-canonical-JSON-or-YAML. The decoded shape is contractual: it is consumed by the restore and registration plane and by external backup vendors (VADP), not just by this operator.
- **No new `ExtraConfig` keys** in this change.
- **No change to `BackupVersion` semantics.** The value stays a decimal string, is parsed with `ParseInt` by the restore-detection check, and is compared numerically by consumers outside this repository. Only *when* it is computed changes.
- **No change to the shared disk-list mutation** in `pkg/providers/vsphere/vmprovider_utils.go` (`slices.DeleteFunc` on the context-stored `VolumeInfo.Disks`). It is a correctness hazard for a later caching step, not for this one; it is recorded as a follow-up in [`plan.md`](plan.md).
- **No MAC-fixup and no recent-task work.** Those are separate efforts (see PR #2044) and are out of scope here.
- No new observability surface: no new metric, condition, status field, or annotation.

## Acceptance criteria

### Platform operator (capacity and stability of the operator itself)

- **Given** a VM whose backup data is already up to date, **When** the update reconcile runs the backup step, **Then** the reconcile performs no `ExtraConfig` write for the disk-data keys and the operator does not encode disk metadata to reach that conclusion.
- **Given** the same steady-state VM, **When** the steady-state update benchmark is run on this change and on `897e5be57` with identical harnesses, **Then** this change reports a measurable steady-state reduction in bytes and allocations per operation.

### VM Operator engineer (behavior preservation)

- **Given** the existing backup unit suite, **When** it runs under both of its current parameterizations — "Brownfield Backup" and "With Incremental Restore" (`VMIncrementalRestore` FSS enabled) — **Then** all specs pass with no test edited to accommodate this change other than additions.
- **Given** a VM whose stored disk-data payload is unreadable (corrupt), **When** the backup step runs, **Then** the key is rewritten with current content, as it is today.
- **Given** a VM whose stored disk-data payload is stored as plain text and whose decoded content already equals the intended content, **When** the backup step runs, **Then** no write is issued for that key.
- **Given** a VM whose attached PVC's access modes changed, **When** the backup step runs, **Then** the PVC disk data key is rewritten.
- **Given** a VM that lost an attached disk since the last backup, **When** the backup step runs, **Then** a write is issued that removes the disk's entry, up to and including removing the key when no disk remains.

### Product contract (E2E)

- This change introduces **no new cluster-observable behavior**: stored payload format, decoded content, and write conditions are unchanged, so **no new E2E scenario is required**. The existing E2E coverage in `test/e2e/vmservice/` already asserts the contract this change must preserve — that the backup keys are present and that their values decode — and is the safety net for the stored-format guarantee.

## Feature flag rationale

None. This change reorders an identical computation so the expensive part runs only when the cheap comparison says it is needed, and the set of writes is unchanged. There is no new behavior to roll out gradually and no new code path to disable, so no `pkgcfg.Features.*` gate is added; the existing `VMIncrementalRestore` gating of the classic-disk and backup-version keys is preserved exactly as it is today.

## Open questions

- None blocking. The benchmark A/B numbers are recorded in [`tasks.md`](tasks.md) by the implementation run rather than specified here.
