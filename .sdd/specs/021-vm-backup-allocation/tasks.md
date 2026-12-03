# Tasks: VM Backup Reconcile Allocation Reduction

- **Spec**: [spec.md](spec.md)
- **Plan**: [plan.md](plan.md)
- **Epic**: `-`
- **Ticket tags**: no `vmop` id is assigned to this change, so no task line carries a `[vmop-NNN]` tag. File the epic and its stories, then add the tags and update the headers here, in `spec.md`, and in `.sdd/INDEX.md` before merge (see `sdd-standards.md`).

## Phase 1 — Foundational

- [x] T001 Refactor `getDesiredDiskDataForBackup` to return the canonical JSON it would store for the PVC and classic disk data instead of the gzip-plus-base64 value, keeping the `VMIncrementalRestore` gate on the classic result and the "no disks of this class means empty" contract (`pkg/providers/vsphere/virtualmachine/backup.go`).
- [x] T002 [P] Add `isDiskDataBackupUpToDate`, which decodes the stored `ExtraConfig` value with `pkgutil.TryToDecodeBase64Gzip` and compares the decoded content to the desired JSON; a decode error reports the payload as stale so it is rewritten, matching today's byte-mismatch outcome (`pkg/providers/vsphere/virtualmachine/backup.go`).

## Phase 2 — Compare before encoding

- [x] T003 Use the new helper for the PVC disk data key: skip the write when the stored payload's decoded content already equals the desired JSON, and call `pkgutil.EncodeGzipBase64` only on the mismatch path; an empty desired value against a non-empty stored value still emits the `Value: ""` option that removes the key (`pkg/providers/vsphere/virtualmachine/backup.go`).
- [x] T004 Apply the same comparison and lazy encoding to the classic disk data key under `VMIncrementalRestore`, so neither disk-data key is encoded in steady state (`pkg/providers/vsphere/virtualmachine/backup.go`).

## Phase 3 — Remaining steady-state cost

- [x] T005 Demote the full-payload logs: emit only the `ExtraConfig` key names at `Info` and move the `ExtraConfigToUpdate` payload to `V(4)` (`pkg/providers/vsphere/virtualmachine/backup.go`), and move the reconfigure config-spec string log to `V(4)` (`pkg/providers/vsphere/resources/vm.go`).
- [x] T006 Compute `BackupVersion` lazily so the timestamp is formatted only when a backup write is actually issued, keeping the value shared by the `BackupVersion` key, the annotation, and the condition message, and unchanged in format (`pkg/providers/vsphere/vmprovider_vm.go`, `pkg/providers/vsphere/virtualmachine/backup.go`).

## Phase 4 — Tests

- [x] T007 [P] Unit: a steady-state VM — stored disk-data payload already content-equal — issues no write for either disk-data key (`pkg/providers/vsphere/virtualmachine/backup_test.go`).
- [x] T008 [P] Unit: a corrupt, undecodable stored disk-data payload is rewritten (`pkg/providers/vsphere/virtualmachine/backup_test.go`).
- [x] T009 [P] Unit: a stored payload held as plain text whose decoded content already matches produces no write (`pkg/providers/vsphere/virtualmachine/backup_test.go`).
- [x] T010 [P] Unit: an access-mode change on an attached PVC rewrites the PVC disk data key (`pkg/providers/vsphere/virtualmachine/backup_test.go`).
- [x] T011 [P] Unit: removing a disk rewrites the disk data, up to and including removing the key when no disk of that class remains (`pkg/providers/vsphere/virtualmachine/backup_test.go`).
- [x] T012 Run the whole backup suite under both parameterizations, "Brownfield Backup" and "With Incremental Restore", with no existing spec modified (`pkg/providers/vsphere/virtualmachine/backup_test.go`).

## Phase Final — Validation and record

- [x] T013 Validate the package: `go test ./pkg/providers/vsphere/...` and `go build ./...` clean on the branch.
- [x] T014 Run `BenchmarkCreateOrUpdateVirtualMachineUpdatePath` with `-benchmem` on this branch and on `897e5be57` using that commit's methodology — alternating five samples of `100x` per version, medians compared — and confirm a measurable steady-state reduction (`pkg/providers/vsphere/vmprovider_vm_allocations_test.go`).
- [x] T015 Record the benchmark A/B results (both sub-benchmarks, base and branch medians for bytes and allocations per operation, and the delta) in this spec (see `spec.md` Results). Status flips to `Implemented` in the final PR.

## Benchmark A/B results (T015)

Methodology per `897e5be57`: identical harnesses, alternating five samples of `100x` per version with `-benchmem -v`, Go on darwin/arm64 (Apple M5 Max), base `897e5be57` vs branch `bryanv/vm-backup-alloc-reduction`. Medians:

- Baseline case: base 1,228,689 B/op / 15,152 allocs/op; branch 1,230,184 B/op / 15,146 allocs/op. Bytes are within run-to-run noise (≈+0.1%), allocations −6/op. Expected: the baseline fixture has no PVC disk data, so the change short-circuits on the empty-payload path.
- GuestNetwork10PVCs case: base 4,663,393 B/op / 48,217 allocs/op; branch 3,613,804 B/op / 48,199 allocs/op. Saves 1,049,589 B/op (22.5%) and 18 allocs/op. The byte saving matches the ~1.08 MB/update gzip+base64 encoding claim from the `897e5be57` profile. The allocation *count* barely moves because the removed work is a handful of large buffers (gzip window/hash, base64 string), not many small objects.
- Runtime deltas are within noise (<1%) and do not establish a speed improvement; these are allocation-churn measurements.

## CPU profile comparison (follow-up to T015)

CPU profiles of the GuestNetwork10PVCs case, 2000 measured updates per version (single run each):

- Total CPU samples: base 14.72 s vs branch 13.73 s (≈11.6 s wall, all threads) — about −6.7%.
- GC marking (`runtime.gcDrain`, cumulative): 3.30 s (22.4% of samples) vs 2.33 s (17.0%) — roughly 0.5 ms of GC CPU saved per update.
- Allocator (`runtime.mallocgc`, cumulative): 0.24 s vs 0.13 s.
- No `compress/flate`, `gzip`, or `base64` symbols appear in either profile: the removed encode was allocation-heavy (a default-level flate compressor allocates on the order of a megabyte of window/hash tables per writer) but not CPU-heavy by itself, so the CPU saving materializes entirely as reduced GC work.
- Interpretation: per-reconcile wall-clock latency is unchanged; the win is reclaimed CPU capacity (GC runs concurrently on other Ps) and steadier latency under fleet-wide reconcile load.
- Caveat: single profile pair; the A/B medians above are the reliable numbers, while the CPU delta is mechanistically tied to the measured allocation cut but measured once.
