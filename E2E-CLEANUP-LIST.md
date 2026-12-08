# E2E Infrastructure Cleanup — Remaining Backlog

Backlog of items found during the December 2026 three-lane audit of the E2E **infra** code
(`test/e2e/infrastructure/**`, non-test files: vcenter client, WCP/DCLI clients, Veeam client,
ssh/dcli command runners, supervisor/kubectl/testbed helpers).

The top five ranked items were implemented on branch `bryanv/e2e-infra-cleanup`:
dead-code sweep (~1,200 lines + `antchfx/htmlquery` dep), kubeconfig/secret hygiene, the
correctness-bug cluster (apiserver global cache, Veeam credential leak, namespace-create
idempotency, content-library association error swallowing), panic/shell-quoting hardening,
and the copyright-header/godoc/logging compliance pass. **Everything below is what is left.**

All paths are relative to the repo root. `test/e2e` is its **own Go module** — build/test from
inside it: `cd test/e2e && go build ./... && go vet ./... && gofmt -l . && go test ./infrastructure/... ./redact/...`.
Note `.golangci.yml` disables most linters (`revive`, `gosec`, `godoclint`, `forbidigo`) for
`test/e2e`, so nothing below is lint-enforced.

See also `E2E-FINDINGS-HANDOFF.md` for a separate earlier audit covering the shared framework
layers and spec files (different scope; overlapping ground rules).

## A. Correctness / robustness

1. **No context propagation on the exec path — a hung call hangs the suite forever.**
   `WorkloadManagementAPI` (test/e2e/infrastructure/vsphere/wcp/api.go) has no `ctx` parameters;
   `DCLICommandRunner` (vsphere/dcli/command_runner.go) and `SSHCommandRunner`
   (vsphere/ssh/command_runner.go) likewise. `session.CombinedOutput`
   (ssh/command_runner.go `RunCommand`) has no deadline; the retry loops wrap
   `wait.PollUntilContextTimeout` around `context.Background()`, so Ginkgo node timeouts and
   Ctrl-C cannot cancel an in-flight SSH dial or DCLI run.
   Staged fix: (a) bound `CombinedOutput` with a deadline that closes the session,
   (b) thread `ctx` into `RunDCLICommand`, (c) add `ctx` across the WCP interface + all
   call sites (wcpframework, vmservice, supervisor, vcenter). Effort **M–L** · Risk **med**.

2. **`zone.go` `DeleteZoneBindingsWithSupervisor`: blocking `time.Sleep(1800s)` per zone**
   (wcp/zone.go, with the `bugzilla-vcf 3493084` TODO). Serial, un-cancellable, the single
   biggest suite-runtime tax in the package. Replace with `Eventually` polling an observable
   (`ListVSphereZones` / supervisor `ConfigStatus`) with an upper-bound timeout; at minimum
   make the duration a tunable package var. Effort **S–M** · Risk **low-med**.

3. **`zone.go` `DeleteZonesFromNamespace` has a broken contract:** takes `ctx` and ignores it,
   returns `error` but can only ever return `nil` (Gomega `Expect` aborts the spec instead).
   Its helpers call `ListZonesByNamespace(context.Background(), …)`. Drop the fiction — return
   real errors or drop the return, and use `ctx`. Effort **S** · Risk **low**.

4. **Weak zone-binding assertions.** `waitUpdateNamespaceWithZonesReady` asserts
   `len(items) == len(zones)+1`, assuming a default `zone-1` binding and never checking *which*
   zones are present; `UpdateNamespaceWithZones` asserts a magic `>= 2`. Compare the zone-name
   set against expected ∪ existing. Effort **S** · Risk **low**.

5. **`FetchContentLibraryIDByName` (wcp/dcli_client.go):** returns `("", nil)` as a not-found
   sentinel (callers must string-check), and one transient per-entry `get` failure aborts the
   whole scan even though the wanted library may be a later entry. Return a wrapped not-found
   error, tolerate non-NotFound per-entry errors. Callers: `vmservice/util.go`,
   `vmservice/viadmin/contentlibraries.go`. Effort **S** · Risk **low-med**.

6. **Gomega assertions inside client code / panics where errors fit.**
   `CreateVMClass` validates inputs with `Expect`; `NewWCPAPIClientFromKubeconfigFile` turns a
   constructor failure into `Expect` (and ignores `ctx`). Any non-spec caller gets panic-based
   failure. Related, broader decision: standardize the vcenter package's mixed
   `Expect`/error-return failure strategy (helpers returning `error` can still abort the spec
   transitively, e.g. `isDatastoreTypeEnabledOnCluster` → `getWCPClusterConfig`); document the
   Ginkgo-node requirement or convert to error returns. Effort **S** (dcli) / **M** (vcenter
   standardization) · Risk **low / med**.

7. **`DcliError` is matched by substring-scattered string comparison.** Raw vAPI error text is
   substring-matched in `runIgnoringAlreadyExists` and `namespaces.go`; a typed
   `IsNotFound()` / `IsAlreadyExists()` predicate pair on `DcliError` (the associate-CL fix in
   this branch already demonstrates the `errors.As` + `Response()` pattern) should replace the
   scattered checks. Effort **S** · Risk **low**.

8. **Admin credentials cross the VCSA/DCLI execution plane as argv.**
   `vcenter/sso.go` `addAdminCredentialsToCommand` and `dcli/command_runner.go`
   `addDCLIParameters` splice `--password '…'` / `+password '…'` into remote shell commands —
   visible in the appliance process list, and a credential containing `'` breaks/injects the
   command. Logs are correctly redacted (`test/e2e/redact`); this is the execution plane.
   Investigate `dir-cli`/`dcli` stdin / password-file options in current VCF builds; otherwise
   document and reject credentials containing `'`. Effort **M** · Risk **med** (touches
   user-provisioning most specs depend on).

9. **`ssh.GetGatewayHost` over-rejects proxies.** Any `HTTP_PROXY` containing `://` is rejected,
   including a plain `http://gw:3128` whose host genuinely *is* the squid gateway; only
   `socks5h://127.0.0.1:x` local tunnels need rejection. Parse the host for `http`/`https`
   schemes instead. Effort **S** · Risk **low** (behavior change — call out in PR).

10. **`ssh.CommandRunner.Close()` is not idempotent** — a second call returns joined
    channel-closed errors. Use `sync.Once` or document. Effort **S** · Risk **low**.

11. **Veeam client robustness nits** (veeam/):
    - `legacyAPI()` tests `strings.HasPrefix(apiVersion, "1.0-")` but `SupportedAPIVersions`
      contains no `1.0-*` — dead branch; delete or add 1.0 intentionally.
    - `baseURL` detects an explicit port via `strings.Contains(server, ":")`, which misparses
      bare IPv6 literals (`fe80::1` → `https://fe80::1`); use `net.SplitHostPort`/`url.Parse`.
    - `Timeout: 2 * time.Minute` unnamed; `ConnectError.Error()` renders `(server "")` for
      `ErrorKindNotConfigured`.
    - Raw `"GET"/"POST"/"DELETE"` string literals in operations.go while client.go uses
      `http.Method*`.
    Effort **S** · Risk **low**.

12. **`testbed/creds.go` hardens nothing:** six exported mutable `var`s with baked-in lab
    default passwords (`Admin!23`, `vmware`, …), read once at init, process-wide mutable.
    Godoc was added on this branch; remaining option is strict mode — drop the `Admin!23`
    default and fail fast when the value is actually used. Many suites rely on the defaults
    today. Effort **M** · Risk **med**.

13. **`test/e2e/framework/kubectl.go` logs kubectl invocations via `fmt.Printf` with no
    redaction** (out of the audited scope, reachable from `kubectl/auth.go` & `cluster.go`).
    No secret-bearing args flow there today (`config` / `auth can-i`), but the `redact` package
    doc says it applies to any E2E helper. Effort **S** · Risk **low**.

14. **`kubectl/plugin.go` leftovers:** child `PATH` is *only* `filepath.Dir(kubectlPath)`, so
    any secondary binary the plugin shells out to fails silently — append the parent `PATH`.
    Two tracked TODOs remain: plugin download helper, and non-`vsphere.local` domain support
    (the `@vsphere.local` suffix is hardcoded). Effort **S** · Risk **low**.

15. **`supervisor.APIServerSSHPort` / `vcenter.VCSSHPort` / `vmservice/consts.SshPort` define
    port 22 three times.** One shared constant ends the drift risk. Effort **S** · Risk **low**.

## B. Deduplication / simplification

16. **`vcenter/storage.go` four-way duplication** of the get-or-create-policy preamble
    (`ProfileIDByName` → tolerate-not-found → else return) and ~90%-identical
    `GetOrCreateEncryptionStoragePolicy` / `GetOrCreateEZTStoragePolicy`. Add an
    `isPbmProfileNotFound(err)` choke point (govmomi returns an untyped
    `no pbm profile found` error, so string matching is currently unavoidable — centralize it)
    and a shared `getOrCreateProfile(ctx, client, name, buildSpec)`. Effort **M** · Risk **low**.

17. **vcenter redundant alias API pairs:** `NewVimClientFromKubeconfig` vs
    `NewVimClientFromKubeconfigFile` (pure forward, both used); `GetVCPNIDFromKubeconfig(File)`;
    `GetClusterMoIDFromKubeconfig` vs `…FromKubeconfigFile` (identical bodies, both used).
    Keep one name per operation; update in-repo call sites. Effort **S** · Risk **low**.

18. **ssh + dcli retry-loop duplication:** both run the same
    `PollUntilContextTimeout(context.Background()) + lastErr` pattern (~15 near-identical
    lines). Extract a shared `runWithRetries(ctx, interval, timeout, op)` — fold into item 1.
    Effort **S** · Risk **low**.

19. **`wcp/dcli_client.go` split (now 1.2k lines after the dead-code removal).** Natural seams:
    namespaces, content-library, zones, VM classes, policies, cluster. Wire types
    `StorageSpec`/`ZoneSpec`/`ZoneBindingSpecs` belong in their domain files. Effort **M** ·
    Risk **low** (pure moves; separate PR to keep review noise down).

20. **`shellQuote` implemented twice** — `wcp/dcli_client.go` and `dcli/command_runner.go`.
    Share one helper so a quoting fix lands once. Effort **S** · Risk **low**.

21. **Nine copies of the run-and-parse-ID pattern** (`strings.TrimSpace(string(resp))` after a
    dcli create) — add `runID(cmd) (string, error)` next to `runJSON`. While there, unify the
    three competing command-building idioms in one file (`strings.Join` of prefix+operation vs
    `fmt.Sprintf` vs single-use `strings.Builder`). Effort **S–M** · Risk **low**.

22. **Duplicate / drift-prone constants in dcli_client.go:** `supervisors` and
    `namespaceManagementSupervisors` are byte-identical; `dcliSupervisorSummary` re-derives the
    same path; `"+show-unreleased"` inlined at a call site while a constant exists (variants
    baked into other consts); `"com vmware content trustedcertificates"` inlined twice; status
    strings `"RUNNING"` (with `// TODO Make this an enum.` in namespaces.go), `"READY"`,
    `"WORKLOAD"`, `"NONE"`, `--type HostSystem` all stringly typed. One const block. Effort
    **S** · Risk **low**.

23. **Near-identical method pairs → table-driven helpers:** content-library
    `Delete{Local,Subscribed}ContentLibrary` → one `deleteLibrary(prefix, id, force)`;
    duplicated `--vm-service-spec-*` flag emission; duplicated dedupe-by-ContentLibrary loops →
    generic `uniqueBy` with `slices`. Effort **M** · Risk **low**.

## C. Judgment calls / dead-by-technicality (need an owner decision)

24. **`wcp.DeleteSubscribedContentLibrary`** — **zero callers** repo-wide; kept during this
    sweep only because the work list carve-out said to keep non-force deletes. Confirm deletion
    (interface + impl) or adopt it in cleanup paths. `DeleteComputePolicy` *was* deleted while
    `CreateComputePolicy` is used 6× — tests likely leak compute policies; worth auditing image
    cleanup paths. Effort **S** · Risk **low**.

25. **`wcp.NamespaceCreateInput.ArtifactFolder`** — write-only dead field: never read by the
    client; only `wcpframework/wcp_cluster_proxy.go` (~:91, :202) sets it (its twin on
    `BindZonesForNamespaceInput` was deleted on this branch). Remove field + both assignments
    together. Effort **S** · Risk **low**.

26. **Intentionally-unquoted DCLI args (deliberate leftover):** `--namespace %s` /
    `--cluster %s` style interpolations (~20 sites in dcli_client.go) remain unquoted because
    they are DNS-label / MoID constrained. Quoting them is safe and completes the shell-quoting
    pass if the team wants uniformity over minimality.

27. **Zone package-level pass-through wrappers** `GetZonesBoundWithSupervisor` /
    `ListVSphereZones` (zone.go) shadow the interface-method names and confuse call-site
    reading at the `wcpframework` seam — rename to `Fetch*` or drop the seam. Effort **S** ·
    Risk **low**.

28. **`wcp.ContentLibraryInfo` embeds `Password` fields** (Subscription/Publish info). Nothing
    logs it today; add a "never log `%+v` of this type directly" doc comment next to the type.
    Effort **S** · Risk **low**.

29. **`vcenter/sso.go` end-of-file TODO** — "Similar abstractions for groups." Convert to a
    tracked issue per `constitution.md` format or implement. Effort **S** · Risk **low**.

## Out of scope but observed

- `manifestbuilders` suite currently fails on `main` (unrelated pre-existing:
  `VirtualMachineA5` does not copy vGPU / dynamicDirectPathIO Hardware fields — relevant to the
  in-flight hotplug/vGPU work, not to infra).
- `.golangci.yml` `test/e2e` linter exemptions mean every rule above (headers, godoc, forbidden
  `fmt.Printf`) is review-enforced only. Narrowing those exemptions is a policy decision.
