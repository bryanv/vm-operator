# Implementation Plan: VM Backup Reconcile Allocation Reduction

- **Spec**: [spec.md](spec.md)
- **Epic**: `-`  <!-- No vmop id assigned; file it before merge. -->
- **Date**: 2026-12-02
- **Benchmark baseline**: `897e5be57`

## Summary

Stop encoding PVC and classic disk backup metadata on every reconcile just to discover that it did not change: compute the intended JSON, compare it against the *decoded* stored `ExtraConfig` value, and encode only on mismatch. Pair that with demoting two full-payload log lines and computing the backup version lazily. Stored bytes and write behavior stay compatible with today.

## Technical context

- Root Go module; `compress/gzip` and `encoding/base64` via `pkg/util/enc.go`; govmomi `object.VirtualDeviceList`.
- **API version(s) touched**: none. No CRD, no `api/` type, no `ExtraConfig` key added or redefined.
- **Modules touched**: `pkg/providers/vsphere/virtualmachine/` (backup step), `pkg/providers/vsphere/` (backup step entry point, benchmark), `pkg/providers/vsphere/resources/` (reconfigure log).
- **New dependencies**: none.

## Constitution check

| Rule | Result |
|------|--------|
| API and CRD compatibility | OK. Nothing in `api/` or `config/crd/` changes; no CRD regeneration needed. |
| Partner-facing contract | OK. The stored `ExtraConfig` payload format for every key in `pkg/backup/api/backup_types.go` is untouched — still gzip plus base64 of canonical JSON/YAML. Only the *decision procedure* changes, not the bytes written. |
| Provider boundary | OK. All logic stays in `pkg/providers/vsphere/`; no vSphere API call moves out of the provider, and no business logic lands in `controllers/`. |
| VM update reconcile order | OK. Step 8 ("Reconcile backup state") stays in position; the order of the other eleven steps is untouched. |
| Conditions gate nothing | OK. `VirtualMachineBackupUpToDateCondition` semantics, reasons, and the `ErrBackingUp` no-requeue signal are unchanged. |
| Feature gates | OK, and no new gate. Rationale in the spec: a deterministic reordering of an identical computation with an unchanged write set. Existing `pkgcfg.FromContext(ctx)` gating of `VMIncrementalRestore` is preserved, and it is still read from the context. |
| E2E sync | OK. No new cluster-observable behavior, so no new E2E scenario; existing `test/e2e/vmservice/` backup key presence and decodability assertions cover the preserved contract. Stated explicitly in the spec. |
| Errors | OK. Encoding and decoding failures keep being wrapped and returned; the corrupt-payload case is handled by rewriting rather than by a new error path. |
| Logging | OK, improved: full payloads move to `V(4)`, summary information stays at `Info`. |
| Copyright, references | OK. No new Go files in this change; no internal URLs. Ticket placeholder is `-` because none is assigned. |

## Project structure

```
pkg/providers/vsphere/virtualmachine/backup.go                      # disk-data compare, log demotion, lazy version
pkg/providers/vsphere/virtualmachine/backup_test.go                 # steady-state and mismatch unit tests
pkg/providers/vsphere/vmprovider_vm.go                              # reconcileBackupState: lazy BackupVersion
pkg/providers/vsphere/resources/vm.go                               # Reconfigure spec-string log demotion
pkg/providers/vsphere/vmprovider_vm_allocations_test.go             # benchmark A/B only, no edits expected
```

No new package, no new file, no generated artifact.

## Design

### P1 — compare decoded content, encode only on mismatch

`getDesiredDiskDataForBackup` stops returning encoded values. It returns the **canonical JSON** it would store for the PVC disk data and for the classic disk data, and leaves encoding to the caller. An empty result still means "no disks of this class", exactly as today.

A new helper, `isDiskDataBackupUpToDate(storedValue, desiredJSON string) (bool, error)`, decides whether a disk-data key needs a write:

- Take the stored `ExtraConfig` value and decode it with `pkgutil.TryToDecodeBase64Gzip`. That decoder is deliberately lenient — it base64-decodes as many layers as it can and returns the input verbatim when it is not gzip — so a payload written as plain text compares equal on content instead of tripping a rewrite.
- Compare the decoded content to the desired JSON string.
- A decode error means the stored payload is unusable: treat it as stale and rewrite, which is the same observable outcome as today's byte mismatch.
- Empty desired JSON with a non-empty stored value still produces an `OptionValue` whose `Value` is `""`, which is how a key is removed today.

`pkgutil.EncodeGzipBase64` is then called only on the mismatch path, so a steady-state reconcile encodes nothing. The same helper is used at both call sites — the PVC disk data key and, under `VMIncrementalRestore`, the classic disk data key — so both keys get the same comparison rule.

**Why decoded-content equality is the right basis.** The desired payload is `json.Marshal` of structs and slices only, with no maps, and the iteration order comes from `deviceList.SelectByType` over the vSphere device list. Both are deterministic, so for a given VM state the intended JSON is a single canonical string, and gzip of that string is a single value. Decoded-content equality therefore implies byte equality of the intended encoded value. Byte equality of the *stored* value adds nothing beyond that, and it is the one thing that is not stable: gzip output depends on the encoder, so a Go toolchain change can rewrite every backed-up VM in a fleet once, purely as churn. This change removes encoder drift as a comparison basis on purpose.

### P0 — cheaper logs and a lazy backup version

- `backup.go` logs the whole `ecToUpdate` slice at `Info` whenever it writes. The full payload — gzip plus base64 blobs — moves to `V(4)`; the `Info` line keeps the key names, which is the part worth reading at default verbosity.
- `resources/vm.go` `Reconfigure` logs the config spec rendered to a string at `Info`. For a backup write that string contains the same encoded payloads, so it moves to `V(4)`.
- `reconcileBackupState` builds `BackupVersion` eagerly with `fmt.Sprint(time.Now().UnixMilli())` on every reconcile, and it is only ever needed when a write is issued. It is computed lazily instead, only once a write has been decided. The value's format, and the ordering guarantee that it is stamped after the decision and before the reconfigure, are unchanged; the annotation, the `BackupVersion` key, and the condition message all still read the same value.

### Deferred follow-ups

Recorded here so the next change in this area starts from this point rather than re-profiling:

- **P2 — skip the steady-state decodes.** A process-local decode cache keyed by the hash of the stored payload would remove the remaining per-reconcile decodes: the VM resource YAML, the additional-resources YAML, and the disk-data payload introduced above. It adds no external surface. It depends on the mutation fix below, since a cache must not be invalidated by an in-place edit of the object it was derived from.
- **Prerequisite for P2 — fix the shared disk-list mutation.** `GetAttachedDiskUUIDToPVC` in `pkg/providers/vsphere/vmprovider_utils.go` applies `slices.DeleteFunc` to `info.Disks`, which is the slice stored in the context's `VolumeInfo`; the caller's view is silently rewritten. Fix that first.
- **P3 — codec pooling.** `sync.Pool` reuse of the gzip and base64 buffers in `pkg/util/enc.go`, only if a re-profile after P1 and P2 still shows the codec hot.
- **PVC read reduction.** `GetAttachedDiskUUIDToPVC` issues a `Get` per attached disk; batch or cache it.

## Compatibility

- Stored bytes stay gzip plus base64 of the same canonical JSON/YAML, so the restore and registration plane and VADP partners see no change, and the decoded shape documented in `pkg/backup/api/backup_types.go` is unchanged.
- A verbatim restore simulation of the kind in `test/e2e/vmservice/vmservice/backuprestore/alarm.go` — take a saved payload, put it back as-is, let the operator reconcile — still produces no rewrite: the decoded content equals the desired content, which is precisely the new comparison.
- Cross-Go-version gzip byte drift no longer causes a one-time fleet-wide rewrite of every backed-up VM. That is a stability improvement, not a behavior loss: the rewritten bytes carried no information the stored ones did not.

## Test strategy

- **Unit** (`testlabels.Controller`, existing suite in `pkg/providers/vsphere/virtualmachine/backup_test.go`, run under both the "Brownfield Backup" and "With Incremental Restore" entries): the existing specs must pass unmodified. Add the five cases from the spec's acceptance criteria — steady state writes nothing, corrupt stored payload rewrites, plain-text-but-content-equal stored payload does not write, an access-mode change rewrites, and a disk removal produces a key-removal write.
- **Benchmark**: `BenchmarkCreateOrUpdateVirtualMachineUpdatePath` in `pkg/providers/vsphere/vmprovider_vm_allocations_test.go`, `GuestNetwork10PVCs` sub-benchmark in particular, measured against `897e5be57` with the methodology that commit used: alternate the two versions, five samples of `100x` each per version, `-benchmem`, and compare medians.
- **Integration**: no new `testlabels.EnvTest` coverage; the backup step is covered by the unit suite and the provider suites already exercise it.
- **E2E**: none new, per the spec. The existing backup key presence and decodability assertions in `test/e2e/vmservice/` are the contract check and are re-run by the normal suite.

## Rollout

- No feature flag, so nothing to default, gate, or remove. The change ships active.
- No schema upgrade or backfill: existing stored payloads are read by the new comparison as-is, and a payload that predates the change is either content-equal (no write) or genuinely stale (written, as it would be today).
- No partner-facing communication needed; release note is a performance note in the operator's own terms.

## Risks

- Comparing on decoded content changes which mismatches trigger a write in exactly one situation: bytes differ but decoded content is identical. The new behavior writes less, which is the intent; the accepted trade-off is that a payload whose bytes differ while its content matches is no longer refreshed. Nothing reads those bytes as a fingerprint.
- The corrupt-payload path rewrites, which is the same observable outcome as the current byte-mismatch path, so it adds no new failure mode.
- The benchmark reduction is bounded by the disk-data share of the step; if a future profile shows the remaining YAML decodes dominate, that is P2, not an expansion of this change's scope.
