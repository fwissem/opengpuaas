# OpenGPUaaS build and verification entry points. Run `make help`.

MODULE := github.com/fwissem/opengpuaas

STATICCHECK_VERSION ?= v0.8.2
GOLANGCI_LINT_VERSION ?= v2.15.0
SHELLCHECK_VERSION ?= v0.11.0
# sha256 of the Linux amd64 tarball of that release (the GitHub release asset digest for v0.11.0); see shellcheck-install.
SHELLCHECK_SHA256 ?= 8c3be12b05d5c177a04c29e3c78ce89ac86f1595681cab149b65b97c4e227198
GOVULNCHECK_VERSION ?= v1.10.0
SETUP_ENVTEST_VERSION ?= v0.24.1
ENVTEST_K8S_VERSION ?= 1.36.2
CONTROLLER_GEN_VERSION ?= v0.23.0

GOEXE := $(shell go env GOEXE)
GOOS := $(shell go env GOOS)
LOCALBIN ?= $(CURDIR)/bin
# Parallelism of golangci-lint: the machines running it are shared.
LINT_PROCS ?= 2

STATICCHECK := $(LOCALBIN)/staticcheck$(GOEXE)
GOLANGCI_LINT := $(LOCALBIN)/golangci-lint$(GOEXE)
SHELLCHECK := $(LOCALBIN)/shellcheck
GOVULNCHECK := $(LOCALBIN)/govulncheck$(GOEXE)
SETUP_ENVTEST := $(LOCALBIN)/setup-envtest$(GOEXE)
CONTROLLER_GEN := $(LOCALBIN)/controller-gen$(GOEXE)

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -s -w -X $(MODULE)/internal/version.Version=$(VERSION) -X $(MODULE)/internal/version.Commit=$(COMMIT)

# The race detector needs cgo, which is not available on a plain Windows setup.
ifeq ($(GOOS),windows)
RACE :=
else
RACE := -race
endif

# Dependencies are vendored. Only the tools and vendor targets override this.
# The caller's other flags stay (GOFLAGS=-p=1 on a machine short of memory).
export GOFLAGS := $(strip -mod=vendor $(filter-out -mod=%,$(GOFLAGS)))

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help.
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "  %-16s %s\n", $$1, $$2}'

# The quick checks (test level L0) come first, the expensive ones after; a
# failure of a quick check stops the run; the expensive checks are independent
# and all run (KEEP_GOING), their failures listed at the end, exit non-zero if
# any failed; nothing is retried. Each check prints its duration on a "timing:"
# line, also appended to TIMINGS_FILE when it is set (CI: the job summary).
FAST_CHECKS := fmt-check generate-check vet scripts-check fast-tests lint
FULL_CHECKS := govulncheck test-unit test-envtest test-openshift-ai

.PHONY: verify
verify: ## Run every check (needs make tools first): make fast, then the expensive checks.
	@$(MAKE) --no-print-directory run-timed CHECKS="$(FAST_CHECKS)" && \
	$(MAKE) --no-print-directory run-timed CHECKS="$(FULL_CHECKS)" KEEP_GOING=1

.PHONY: fast
fast: ## Run the quick checks (L0) before anything expensive.
	@$(MAKE) --no-print-directory run-timed CHECKS="$(FAST_CHECKS)"

.PHONY: verify-after-fast
verify-after-fast: ## Run the expensive checks of make verify, once make fast passed on the same tree (CI).
	@$(MAKE) --no-print-directory run-timed CHECKS="$(FULL_CHECKS)" KEEP_GOING=1

.PHONY: run-timed
run-timed:
	@failed=""; for c in $(CHECKS); do \
		s=$$(date +%s); \
		if $(MAKE) --no-print-directory $$c; then r=ok; else r=FAILED; fi; \
		line="timing: $$c $$r $$(( $$(date +%s) - s ))s"; echo "$$line"; \
		if [ -n "$(TIMINGS_FILE)" ]; then echo "$$line" >> "$(TIMINGS_FILE)"; fi; \
		[ $$r = ok ] || { [ -n "$(KEEP_GOING)" ] || exit 1; failed="$$failed $$c"; }; \
	done; \
	[ -z "$$failed" ] || { echo "FAILED checks:$$failed"; exit 1; }

.PHONY: fmt-check
fmt-check: ## Fail if gofmt would change any file.
	@out="$$(gofmt -l api cmd hack internal test)"; \
	if [ -n "$$out" ]; then echo "gofmt needed for:"; echo "$$out"; exit 1; fi

# controller-gen only loads this module's own packages. It works with the
# vendored dependencies (the default GOFLAGS=-mod=vendor), so generating needs
# no network access.
.PHONY: generate
generate: guides ## Generate deepcopy code for the API types and copy the guides the portal embeds.
	$(CONTROLLER_GEN) object paths=./api/v1alpha1/...

# Edit docs/user and docs/admin only. Numbered parts preserve the old reading order.
.PHONY: guides
guides: ## Build complete guides and embed all topics from docs/user and docs/admin.
	bash hack/guides.sh

.PHONY: manifests
manifests: ## Generate the CRD manifests into deploy/base/crd.
	$(CONTROLLER_GEN) crd paths=./api/v1alpha1/... output:crd:artifacts:config=deploy/base/crd

# Compares file contents before and after generating, so it also works on a
# working tree with uncommitted changes (a plain git status check would not).
.PHONY: generate-check
generate-check: ## Fail if generated code or CRDs are stale.
	@before="$$(find api deploy/base/crd docs/user-guide.md docs/admin-guide.md internal/portal/ui/docs -type f | sort | xargs cksum)"; \
	$(MAKE) --no-print-directory generate manifests >/dev/null || { echo "make generate manifests failed"; exit 1; }; \
	after="$$(find api deploy/base/crd docs/user-guide.md docs/admin-guide.md internal/portal/ui/docs -type f | sort | xargs cksum)"; \
	if [ "$$before" != "$$after" ]; then \
		echo "generated files are stale, run make generate manifests:"; \
		git status --porcelain -- api deploy/base/crd internal/portal/ui/docs; exit 1; \
	fi

.PHONY: vet
vet: ## Run go vet, including the e2e package in both MIG modes.
	go vet ./...
	go vet -tags e2e ./test/e2e/...
	go vet -tags e2e,dynamic ./test/e2e/...
	go vet -tags e2e,managedpool ./test/e2e/...
	go vet -tags e2e,labelerprobe ./test/e2e/...
	go vet -tags e2e,realcard ./test/e2e/...

.PHONY: staticcheck
staticcheck: ## Run staticcheck alone (fast local loop; make lint runs the same checks).
	$(STATICCHECK) ./...
	$(STATICCHECK) -tags e2e ./test/e2e/...
	$(STATICCHECK) -tags e2e,dynamic ./test/e2e/...

.PHONY: lint
lint: ## Run golangci-lint (.golangci.yml), including the e2e package in both MIG modes.
	GOMAXPROCS=$(LINT_PROCS) $(GOLANGCI_LINT) run --concurrency $(LINT_PROCS) ./...
	GOMAXPROCS=$(LINT_PROCS) $(GOLANGCI_LINT) run --concurrency $(LINT_PROCS) --build-tags e2e ./test/e2e/...
	GOMAXPROCS=$(LINT_PROCS) $(GOLANGCI_LINT) run --concurrency $(LINT_PROCS) --build-tags e2e,dynamic ./test/e2e/...
	GOMAXPROCS=$(LINT_PROCS) $(GOLANGCI_LINT) run --concurrency $(LINT_PROCS) --build-tags e2e,managedpool ./test/e2e/...
	GOMAXPROCS=$(LINT_PROCS) $(GOLANGCI_LINT) run --concurrency $(LINT_PROCS) --build-tags e2e,realcard ./test/e2e/...

# Every script must parse, and ShellCheck (installed by make tools on Linux
# amd64) must report nothing at style level. SC2181 (check $$? indirectly) is
# excluded: preflight.sh uses it in three places and is owned elsewhere; drop
# the exclusion once they are rewritten. A missing ShellCheck fails, it never skips.
.PHONY: scripts-check
scripts-check: ## Run bash -n and ShellCheck on scripts/*.sh and hack/*.sh, and the tests of the scripts themselves.
	@for f in scripts/*.sh hack/*.sh; do bash -n "$$f" || exit 1; done
	@sc="$(SHELLCHECK)"; [ -x "$$sc" ] || sc="$$(command -v shellcheck)"; \
	if [ -z "$$sc" ]; then \
		echo "shellcheck not found: make tools installs it on Linux amd64; elsewhere install it and put it on PATH (apt install shellcheck, brew install shellcheck, winget install koalaman.shellcheck)"; exit 1; \
	fi; \
	"$$sc" -S style -e SC2181 scripts/*.sh hack/*.sh
	@bash hack/envtest-owned-test.sh
	@bash hack/run-timed-test.sh
	@bash hack/e2e-managedpool-test.sh

# Consistency tests that need no cluster, by package: metric names, policy
# manifests and parameters, cache and client options, event words, guides,
# manifests and rights (the late failures of earlier features). The
# controller's TestMain starts no envtest under OPENGPUAAS_NO_ENVTEST=1, so
# these run in seconds instead of after the whole envtest suite; test-unit and
# test-envtest still run every test. A listed name that matches no test fails.
# Without the manager, collectors fed by it serve nothing here: TestMetricNames
# sees fewer served series than under envtest, which still checks them all.
FAST_TESTS_CONTROLLER := \
	TestMetricNames TestMetricsRegistered TestActivitySourceInfoHelp TestPoolInfo \
	TestPolicyManifestsAgreeWithDeployment TestE2EPolicyListNamesEveryPolicy TestControllerClusterRoleHasNoDeleteCollection \
	TestPolicyMaxWholeCardsPinned TestPolicyMinimumDurationPinned TestPolicyMinStopGracePinned \
	TestPolicyGPUPoolCreateNamesEverySpecField TestPolicyRenewalGuardsDuration TestParamsPolicyBindings \
	TestReservationDeletesReadNoParameter TestDurationRegexOfCRDAndPolicyAgree TestPolicyParamsPresence TestParsePolicyParams \
	TestCacheTransformReservation TestCacheTransformClaim TestReadChangedPredicate TestClientOptionsKeepHistoriesUncached \
	TestHistoryStepSetting TestQueuePredicates TestClaimReleasedPredicate TestSizesPublisherWatchBoundsInformerWait \
	TestMaintenanceEvents TestActionEventsSurviveDroppedWrite
FAST_TESTS_PORTAL := \
	TestJourneyInventory TestEventWords TestEventWordsCoverTheWritersReasons TestEventWordsCoverReasonsFoundInSource \
	TestMetricNamesOfExpressions TestDashboardUsesOnlyProjectMetrics TestAlertsUseOnlyServedMetrics TestAlertRuleNamesItsNamespace \
	TestGuidesEmbeddedCopyIsCurrent TestGuidesSayWhatShips TestInstallDocsSayWhatShips TestAdminGuideLinksLand \
	TestEveryDestructiveWriteConfirms \
	TestBaseShipsNoPublicURL TestPortalDeployment TestProxyDeployment TestProxyHoldsNoRole TestPortalSecurityContext \
	TestPortalOAuthClient TestPortalServicesAndRoute TestNetworkPolicies TestBaseKustomizationsHaveNoPatches \
	TestPortalRole TestPortalRoleAdminAdditions TestPoolsLiteralsMatchPolicies TestPoolsArgIndices \
	TestPortalHasNoResourceQuotaRights TestPortalAdminHasNoNamespaceOrQuotaRights TestPoliciesGuardUserExtra \
	TestFenceSystemNamespacesMatchRule TestControllerRestrictionsSystemNamespaceMatchesRule \
	TestPortalHasNoInstallObjectRight TestLabelerRole
FAST_TESTS_OPERATOR := \
	TestOperatorHoldsEveryGrantedRight TestGrantedRulesAreGranted TestOperatorRulesAreNarrow TestOwnRulesGolden \
	TestGPUPoolRights TestGPUTeamRights TestResourceQuotaRights TestRenderHasNoPortalQuotaProtection \
	TestInstallScriptDeletesTheObsoletePolicies
FAST_TESTS_RELEASECHECK := TestRepositoryFollowUpsParse

.PHONY: fast-tests
fast-tests: ## Run the consistency tests that need no cluster (metrics, policies, cache, events, guides, manifests, rights).
	@set -e; tmp="$$(mktemp -d)"; trap 'rm -rf "$$tmp"' EXIT; \
	run() { pkg=$$1; shift; re="^($$(echo "$$@" | tr ' ' '|'))$$"; bin="$$tmp/$$(basename $$pkg).test$(GOEXE)"; \
		go test -c -o "$$bin" ./$$pkg; \
		listed="$$(cd $$pkg && OPENGPUAAS_NO_ENVTEST=1 "$$bin" -test.list "$$re" 2>&1)" || { printf '%s\n' "$$listed"; exit 1; }; \
		for n in "$$@"; do printf '%s\n' "$$listed" | grep -qx "$$n" || { echo "fast-tests: $$n matches no test in $$pkg"; exit 1; }; done; \
		(cd $$pkg && OPENGPUAAS_NO_ENVTEST=1 "$$bin" -test.count=1 -test.run "$$re") || { echo "FAIL $$pkg"; exit 1; }; \
		echo "ok   $$pkg ($$# tests)"; }; \
	run internal/controller $(FAST_TESTS_CONTROLLER); \
	run internal/portal $(FAST_TESTS_PORTAL); \
	run internal/operator $(FAST_TESTS_OPERATOR); \
	run hack/release-check $(FAST_TESTS_RELEASECHECK)

.PHONY: govulncheck
govulncheck: ## Scan dependencies and code for known vulnerabilities.
	$(GOVULNCHECK) ./...

.PHONY: test-unit
test-unit: ## Run unit tests (envtest excluded; of test/e2e only the files without a build tag).
ifeq ($(GOOS),windows)
	@echo "notice: GOOS=windows, running without -race (needs cgo)"
endif
	go test $(RACE) -count=1 -timeout 20m $$(go list ./... | grep -v -e /internal/controller)

# Gate before a tag, run by a script (hack/release-check): open follow-ups above Low, known limits
# above Low without the owner's acceptance, CI not green for the dev tree, tag commit not the gated tree,
# no pass of make e2e-managedpool on two clusters with that tree and the image to release.
.PHONY: release-check
release-check: ## Gate before a tag. SKIP_CI=1 offline; TAG_COMMIT=<sha> GATED_TREE=<tree id> MANAGEDPOOL_RESULTS=<file>,<file> RELEASE_IMAGE=<digest> (read from the environment) check the tag commit.
	go run ./hack/release-check $(if $(filter 1,$(SKIP_CI)),-skip-ci)

# Run the portal against local test doubles. The browser is supplied by the
# caller, and the reports stay outside the source tree by default.
# Include TestJourneysCI and both TestJourney* and TestCIJourney* harness tests.
.PHONY: journeys
journeys: ## Run browser journeys and harness checks (needs JOURNEYS_BROWSER and npm ci in test/workflows).
	@set -eu; \
	: "$${JOURNEYS_BROWSER:?set JOURNEYS_BROWSER to the browser executable}"; \
	if [ -z "$${JOURNEYS_OUT:-}" ]; then JOURNEYS_OUT=$$(mktemp -d); fi; \
	umask 077; mkdir -p -- "$$JOURNEYS_OUT"; \
	JOURNEYS_OUT=$$(cd -- "$$JOURNEYS_OUT" && pwd); export JOURNEYS_OUT; \
	echo "Journey reports: $$JOURNEYS_OUT"; \
	go test -tags journeys -run '^Test(CI)?Journey' -parallel 2 -timeout 15m -count=1 -v ./internal/portal

# axe-core over every rendered page in both themes (test/a11y/README.md). It
# needs node, Playwright (A11Y_NODE_MODULES) and a Chromium-based browser
# (A11Y_BROWSER) and skips where one is missing. CI runs the journey checks above.
.PHONY: a11y
a11y: ## Check every portal page for critical and serious accessibility violations (local only).
	@log=$$(mktemp); go test -count=1 -v -tags a11y -run TestAccessibility ./internal/portal/ > "$$log" 2>&1; status=$$?; \
	grep -E '^(--- |ok|FAIL|PASS|\s+a11y_test\.go)' "$$log"; rm -f "$$log"; exit $$status

.PHONY: test-envtest
test-envtest: ## Run the envtest suite against a local kube-apiserver and etcd.
ifeq ($(GOOS),windows)
	@echo "notice: GOOS=windows, running without -race (needs cgo)"
endif
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN)/k8s -p path)" \
		bash hack/envtest-owned.sh go test $(RACE) -count=1 -timeout 35m ./internal/controller/... ./internal/billing/
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN)/k8s -p path)" \
		bash hack/envtest-owned.sh go test $(RACE) -count=1 -timeout 10m -tags envtest -run TestNodePatchRefusedOnRecreatedNode ./internal/portal/

# The OpenShift AI option (decision 101) on both API servers of the supported
# OpenShift releases: its policies judge another product's kinds, whose
# schemas an older API server may read differently. About a minute each.
ENVTEST_OPENSHIFT_AI_VERSIONS ?= 1.35.0 $(ENVTEST_K8S_VERSION)
.PHONY: test-openshift-ai
test-openshift-ai: ## Run the OpenShift AI option's policies and helper against a local kube-apiserver, on Kubernetes 1.35 and the default version.
	@set -e; for v in $(ENVTEST_OPENSHIFT_AI_VERSIONS); do \
		echo "== Kubernetes $$v"; \
		assets="$$($(SETUP_ENVTEST) use $$v --bin-dir $(LOCALBIN)/k8s -p path)"; \
		KUBEBUILDER_ASSETS="$$assets" bash hack/envtest-owned.sh go test $(RACE) -count=1 -timeout 10m -tags envtest ./internal/openshiftai/; \
	done

# Build tags of the e2e suite, by the MIG mode of the cluster (decision 26):
# e2e for static MIG (the default: the simulated driver's base and migMode
# Static), e2e,dynamic for dynamic MIG (make sim-mode MODE=dynamic first).
# Static-only files carry e2e && !dynamic, dynamic-only ones e2e && dynamic.
E2E_TAGS ?= e2e
# The static suite takes about 66 minutes on the lab cluster.
E2E_TIMEOUT ?= 120m
# How many scenarios that call t.Parallel() run at once, after the serial
# ones. Each holds at most two of the first pool's eight 20Gi slices.
E2E_PARALLEL ?= 4
# The dynamic smoke subset: reserve, pack, release, quota, whole card.
E2E_DYNAMIC_SMOKE ?= ^(TestAssignmentReservesClaim|TestPackingFillsUsedCardFirst|TestNoCapacityThenRelease|TestTeamQuotaSharedAcrossNamespaces|TestWholeCardsOnOneNode)$$

.PHONY: e2e
e2e: ## Run the whole end-to-end suite against the cluster in KUBECONFIG, on static MIG (E2E_TAGS=e2e).
	go test -tags $(E2E_TAGS) -count=1 -v ./test/e2e/... -timeout $(E2E_TIMEOUT) -parallel $(E2E_PARALLEL)

# The scenarios of the suite that run on one real A100, by the state the card
# must be in, each group with its number. What the card is comes from the
# environment (test/e2e/realcard_test.go): E2E_SLICE_SIZE, E2E_CARD_LAYOUT,
# E2E_GPU_POOL, E2E_GPU_DRIVER, E2E_GPU_MODEL, E2E_DRIVER_VERSION,
# E2E_CUDA_VERSION and E2E_CLUSTER_UID, the uid of the Namespace kube-system of
# the one cluster the run may use. A name without a test, or a wrong number, fails
# make test-unit (test/e2e/realcard_list_test.go), which also says what is left
# out and why.
#
# Only settings and idle change policy parameters, and only outage stops and starts
# the exporter and the controller, and only with E2E_CHANGE_SETTINGS=<that group>,
# which no other group runs with. Whoever starts a
# run saves the parameters and sets these before, and puts them back and compares
# them after it, also after a run that was killed: minimumDuration 1s for every
# group; for small, use, history, idle, outage, whole and wholecard the times of E2E_IDLE_THRESHOLD and
# E2E_IDLE_RELEASE_DELAY with the release On, in idle Off, for the others the
# install's own. The release does nothing, and that is what they show.
# The run refuses to start otherwise, before it writes anything, and says the command.
#
# Every group needs E2E_EXPORTER_READER with E2E_EXPORTER_READER_UID: a
# ServiceAccount, made for the run, that holds cluster-monitoring-view and
# opengpuaas-metrics-reader. It alone reads metrics on a real card; the suite gives
# no account a right to. What the suite makes cluster-wide has the label
# opengpuaas.io/e2e-run (test/e2e/ownership_test.go).
#
# The scenarios of use, history, idle, outage, observe and wholecard (TestUsage*, TestIdle*,
# TestPoolHistoryWritten, U-idle-warning, U-usage-range, TestCard*) put a real load on the card and read it back:
# deploy/components/activity-prometheus, the controller with
# --usage-history-step=30s, E2E_LOAD_IMAGE, and but for observe E2E_IDLE_THRESHOLD
# and E2E_IDLE_RELEASE_DELAY (test/e2e/realcard_usage_test.go).
#
# A name with a slash is a part of a scenario, as one browser journey. Every
# name must run and pass. What a group leaves out is named in its LEFT_OUT and
# is not started; any other skip is red, whatever its reason.
#
# E2E_WORKFLOWS_WORKERS (default 1): each worker needs two free slices of the
# asked size, so at most three in journeys, and only one in history and whole.
#
# small: seven slices of 9728Mi.
E2E_REAL_CARD_SMALL_COUNT := 57
E2E_REAL_CARD_SMALL := \
	TestAssignmentReservesClaim TestBillingRecordLifecycle TestBillingMetricsAgree TestBillingTeamMove \
	TestEndedReservationRenewal TestEndedReservationReclaim TestReleaseStopDelay TestExpiryStopDelay TestExpiryDeletion \
	TestReservationNode TestNoLevelNoGPU TestLifetimeWaitsForApproval \
	TestLifetimeBeyondTeamLimit TestLifetimeNeverExpires TestControllerMetricsShowAssignments \
	TestGPUReservationPolicy TestPortalAdminTeamsAndPools TestPortalAdminPages \
	TestPortalApprovesLifetime TestPortalApproveRefusedOverLimit TestPortalAssignThroughRoute TestPortalAssignThroughRouteAsAdmin TestBillingReportAndExport \
	TestPortalExtendStopsAtMaximum TestPortalRequestLifetime TestPortalPastReservations TestPortalShowsTeamQuota \
	TestPortalAdminReclaimNow TestQueuedThenReserved TestTeamQuotaSharedAcrossNamespaces TestTeamQuotaConcurrent \
	TestTeamDefaultsOverrideAndCap TestQuotaLoweredKeepsRunning TestTeammatesNotShown \
	TestTeamLabelRemovedKeepsRunning TestNamespaceMovedToAnotherTeam TestTeamDisabled \
	TestStaticNoPacking TestPortalAdminPagesLoadQuickly TestPortalUserThroughRoute \
	TestPoolsPageShowsTheDemandRow \
	TestConsumerRestartKeepsDevice TestDeploymentReplacesPodOnSameClaim TestReadableNamesShownRawReachable \
	TestPoolVersionsFromDriver TestGPUPoolsMirrorDriver \
	TestDefaultPools TestDefaultLevelSeesDefaultPools TestPoolDisabled TestMaintenanceScheduledWarnsAndBounds \
	TestMaintenanceStartsAndClears TestMaintenanceNodeShortcut TestUnmanagedNodeLeavesPoolB \
	TestStaticMIGCardOffersNoWholeCard TestPortalPoolsShowsLayout \
	TestUsageUnknown TestPoolHistoryWritten
# settings: as small, one after the other; each changes a policy parameter on its
# way and puts it back. TestReservationNoticesReachTheReceiver needs
# deploy/components/maintenance-webhook and E2E_NOTIFICATIONS=1.
E2E_REAL_CARD_SETTINGS_COUNT := 7
E2E_REAL_CARD_SETTINGS := \
	TestForcedStopCapsGracePeriod TestTimedExtensionStopsAtMaximum TestLevelMaximumLoweredKeepsEndDate \
	TestTeamLabelKeyChange TestMIGModeMismatch TestOpenShiftAIOption TestReservationNoticesReachTheReceiver
# journeys: the browser journeys, on the cut of small. Left out: a second pool
# (U-offline-pool, B-no-access) and a card error (A-observe) cannot be had on one
# real card; U-reserve-whole-card is in whole; U-idle-warning and U-usage-range
# are in history, as the product measures a slice only when it is alone of its size.
E2E_REAL_CARD_JOURNEYS_COUNT := 62
E2E_REAL_CARD_JOURNEYS := \
	TestWorkflows/U-inventory TestWorkflows/U-reserve-slice TestWorkflows/U-add-days TestWorkflows/U-release \
	TestWorkflows/U-full-pool TestWorkflows/U-use-in-pod TestWorkflows/U-help-search TestWorkflows/U-help \
	TestWorkflows/U-add-days-bound TestWorkflows/U-extend-expired TestWorkflows/U-release-with-pods \
	TestWorkflows/U-lifetime-request TestWorkflows/U-ending-soon TestWorkflows/U-ending-amber \
	TestWorkflows/U-past-reservations TestWorkflows/U-billing TestWorkflows/U-limit-table TestWorkflows/U-no-team \
	TestWorkflows/U-theme TestWorkflows/U-sign-out TestWorkflows/U-no-reload-while-typing TestWorkflows/U-show-sizes \
	TestWorkflows/A-home TestWorkflows/A-reservations TestWorkflows/A-pools-and-cards TestWorkflows/A-teams-namespaces \
	TestWorkflows/A-renew TestWorkflows/A-delete TestWorkflows/A-reclaim TestWorkflows/A-make-lifetime \
	TestWorkflows/A-past TestWorkflows/A-pool-settings TestWorkflows/A-price TestWorkflows/A-maintenance \
	TestWorkflows/A-usage TestWorkflows/A-settings TestWorkflows/A-guide TestWorkflows/A-inventory \
	TestWorkflows/T-approve-lifetime TestWorkflows/T-approve-needs-limit TestWorkflows/T-refuse-lifetime \
	TestWorkflows/T-team-quota TestWorkflows/T-team-switches TestWorkflows/T-namespace-labels \
	TestWorkflows/B-own-request TestWorkflows/B-approve-stale TestWorkflows/B-team-quota-invalid \
	TestWorkflows/B-reclaim-no-reason TestWorkflows/B-other-team-namespace TestWorkflows/B-invalid-values \
	TestWorkflows/B-double-click TestWorkflows/B-back-reload TestWorkflows/B-over-quota TestWorkflows/B-no-team-no-level \
	TestWorkflows/B-stale-forms TestWorkflows/B-release-twice TestWorkflows/B-two-tabs TestWorkflows/B-session-expiry \
	TestWorkflows/B-csrf TestWorkflows/B-not-found TestWorkflows/B-rate-limit TestWorkflows/B-admin-routes
E2E_REAL_CARD_JOURNEYS_LEFT_OUT := \
	TestWorkflows/U-offline-pool TestWorkflows/B-no-access TestWorkflows/A-observe \
	TestWorkflows/U-reserve-whole-card TestWorkflows/U-idle-warning TestWorkflows/U-usage-range
# mixed: two slices of 9728Mi (the asked size), one of 19968Mi, one of 40192Mi.
E2E_REAL_CARD_MIXED_COUNT := 9
E2E_REAL_CARD_MIXED := \
	TestNoCapacityThenRelease TestPortalPoolFullMessage TestPortalWaitingList TestDemandFiguresOnMetrics \
	TestEndedReservationRelease TestEndedReservationExpiry TestUnknownSizeRejectedAtApply TestUnknownSizeRejected \
	TestStaticSizesAreCutSlices
# use: the same cut as mixed, no new one; the asked size is 19968Mi, which is
# alone of its size.
# TestCardLeftEmpty is the last scenario here, in history, in idle and in outage:
# nothing is left on the card.
E2E_REAL_CARD_USE_COUNT := 3
E2E_REAL_CARD_USE := TestUsageFigures TestUsageHistoryWritten TestCardLeftEmpty
# history: as use, with the same size and the same environment. A group of its own
# for its time.
E2E_REAL_CARD_HISTORY_COUNT := 5
E2E_REAL_CARD_HISTORY := \
	TestUsageHistoryGoesWithReservation TestUsageHistoryControllerRestart \
	TestWorkflows/U-idle-warning TestWorkflows/U-usage-range TestCardLeftEmpty
# idle: as use, with the same size and the same environment, but the release starts
# Off, and the scenario sets it On. Not in settings: the product measures a slice
# only when it is alone of its size, and scenarios there need two of one size.
E2E_REAL_CARD_IDLE_COUNT := 2
E2E_REAL_CARD_IDLE := TestIdleFlag TestCardLeftEmpty
# outage: as use, and E2E_CHANGE_SETTINGS=outage: the scenario stops and starts the
# exporter of the node and the controller. Its parts, and those of the three groups
# below, must each be seen to pass.
E2E_REAL_CARD_OUTAGE_COUNT := 2
E2E_REAL_CARD_OUTAGE := TestCardOutage TestCardLeftEmpty
E2E_REAL_CARD_OUTAGE_PARTS_COUNT := 9
E2E_REAL_CARD_OUTAGE_PARTS := \
	TestCardOutage/F12_11 TestCardOutage/F12_6b TestCardOutage/F3_4 TestCardOutage/F3_4b TestCardOutage/F12_11b \
	TestCardOutage/F12_1 TestCardOutage/F12_6 TestCardOutage/F12_6c TestCardOutage/F12_6d
# observe: the cut and the size of use, with the install's own idle settings.
E2E_REAL_CARD_OBSERVE_COUNT := 1
E2E_REAL_CARD_OBSERVE := TestCardObserve
E2E_REAL_CARD_OBSERVE_PARTS_COUNT := 3
E2E_REAL_CARD_OBSERVE_PARTS := TestCardObserve/F3_2 TestCardObserve/F3_5 TestCardObserve/F14_1
# layout: the cut of mixed; the asked size is 40192Mi.
E2E_REAL_CARD_LAYOUT_COUNT := 1
E2E_REAL_CARD_LAYOUT := TestCardLayout
E2E_REAL_CARD_LAYOUT_PARTS_COUNT := 4
E2E_REAL_CARD_LAYOUT_PARTS := TestCardLayout/F1_1 TestCardLayout/F1_2 TestCardLayout/F1_3 TestCardLayout/F1_4
# recut: as small; E2E_RECUT_COMMAND and E2E_RECUT_LAYOUT cut the card again.
E2E_REAL_CARD_RECUT_COUNT := 1
E2E_REAL_CARD_RECUT := TestStaticLayoutChangeFlagsReservation
# whole: slicing off; the size and the layout are the whole memory.
# TestUsageHistoryWritten is in use as well: power and temperature are kept for
# a whole card only.
E2E_REAL_CARD_WHOLE_COUNT := 5
E2E_REAL_CARD_WHOLE := \
	TestPoolModeRefusesWrongShape TestWholeCardQuotaCountsCards TestProtectedClassRefused \
	TestUsageHistoryWritten TestWorkflows/U-reserve-whole-card

# wholecard: as whole.
E2E_REAL_CARD_WHOLECARD_COUNT := 1
E2E_REAL_CARD_WHOLECARD := TestCardWhole
E2E_REAL_CARD_WHOLECARD_PARTS_COUNT := 3
E2E_REAL_CARD_WHOLECARD_PARTS := TestCardWhole/F1_5 TestCardWhole/F1_6 TestCardWhole/F3_1

# GROUP when it is one of these words, else nothing: it goes into a shell command.
E2E_REAL_CARD_GROUP = $(if $(filter 1,$(words $(GROUP))),$(filter small settings journeys mixed use history idle outage observe layout recut whole wholecard,$(GROUP)))

# skip and must are how many parts a group leaves out and has: a list that is
# lost must not look like one that is empty. hack/e2e-real-card.sh has the rules.
.PHONY: e2e-real-card
e2e-real-card: ## Run GROUP=small|settings|journeys|mixed|use|history|idle|outage|observe|layout|recut|whole|wholecard of the scenarios for one real A100 on the cluster in KUBECONFIG.
	@left=""; parts=""; skip=0; must=0; case "$(E2E_REAL_CARD_GROUP)" in \
		small) names="$(E2E_REAL_CARD_SMALL)"; want=$(E2E_REAL_CARD_SMALL_COUNT) ;; \
		settings) names="$(E2E_REAL_CARD_SETTINGS)"; want=$(E2E_REAL_CARD_SETTINGS_COUNT) ;; \
		journeys) names="$(E2E_REAL_CARD_JOURNEYS)"; want=$(E2E_REAL_CARD_JOURNEYS_COUNT); left="$(E2E_REAL_CARD_JOURNEYS_LEFT_OUT)"; skip=6 ;; \
		mixed) names="$(E2E_REAL_CARD_MIXED)"; want=$(E2E_REAL_CARD_MIXED_COUNT) ;; \
		use) names="$(E2E_REAL_CARD_USE)"; want=$(E2E_REAL_CARD_USE_COUNT) ;; \
		history) names="$(E2E_REAL_CARD_HISTORY)"; want=$(E2E_REAL_CARD_HISTORY_COUNT) ;; \
		idle) names="$(E2E_REAL_CARD_IDLE)"; want=$(E2E_REAL_CARD_IDLE_COUNT) ;; \
		outage) names="$(E2E_REAL_CARD_OUTAGE)"; want=$(E2E_REAL_CARD_OUTAGE_COUNT); parts="$(E2E_REAL_CARD_OUTAGE_PARTS)"; must=$(E2E_REAL_CARD_OUTAGE_PARTS_COUNT) ;; \
		observe) names="$(E2E_REAL_CARD_OBSERVE)"; want=$(E2E_REAL_CARD_OBSERVE_COUNT); parts="$(E2E_REAL_CARD_OBSERVE_PARTS)"; must=$(E2E_REAL_CARD_OBSERVE_PARTS_COUNT) ;; \
		layout) names="$(E2E_REAL_CARD_LAYOUT)"; want=$(E2E_REAL_CARD_LAYOUT_COUNT); parts="$(E2E_REAL_CARD_LAYOUT_PARTS)"; must=$(E2E_REAL_CARD_LAYOUT_PARTS_COUNT) ;; \
		wholecard) names="$(E2E_REAL_CARD_WHOLECARD)"; want=$(E2E_REAL_CARD_WHOLECARD_COUNT); parts="$(E2E_REAL_CARD_WHOLECARD_PARTS)"; must=$(E2E_REAL_CARD_WHOLECARD_PARTS_COUNT) ;; \
		recut) names="$(E2E_REAL_CARD_RECUT)"; want=$(E2E_REAL_CARD_RECUT_COUNT) ;; \
		whole) names="$(E2E_REAL_CARD_WHOLE)"; want=$(E2E_REAL_CARD_WHOLE_COUNT) ;; \
		*) echo "usage: make e2e-real-card GROUP=small|settings|journeys|mixed|use|history|idle|outage|observe|layout|recut|whole|wholecard"; exit 2 ;; esac; \
	E2E_TIMEOUT="$(E2E_TIMEOUT)" E2E_PARALLEL="$(E2E_PARALLEL)" bash hack/e2e-real-card.sh \
		go "$(E2E_REAL_CARD_GROUP)" "$$want" "$$names" "$$skip" "$$left" "$$must" "$$parts"

# The managed pools need an application installed by the operator, so they are
# not in the suite above. Green only when every expected test ran and passed.
# A release needs it on two clusters: E2E_RESULT_FILE=<new file> keeps the pass for release-check.
.PHONY: e2e-managedpool
e2e-managedpool: ## Run the managed-pool scenario against the cluster in KUBECONFIG (needs E2E_MANAGED_MODELS, see test/e2e/managedpool_test.go).
	bash hack/e2e-managedpool.sh

# sim-mode switches the development cluster's MIG mode: the simulated
# driver's ConfigMaps and DeviceClasses from hack/sim-driver/deploy/overlays/
# <MODE> (only those kinds: the DaemonSets keep the image a private overlay
# set), the application's migMode in the policy parameters (the live
# equivalent of deploy/overlays/dev-dynamic), a restart of the three driver
# DaemonSets, then a wait until every GPUPool of the install pool list (the
# policy parameter pools) has status.migMode MODE (or None: whole GPUs only)
# with MIGModeMismatch False, and at least one is at MODE. That wait is the
# guard: the e2e tests never skip on the wrong mode, they fail.
SIM_NAMESPACE ?= dra-sim-driver
APP_NAMESPACE ?= opengpuaas
SIM_MODE_TIMEOUT ?= 300
# The cluster client: oc, or kubectl (it renders the overlay with kustomize too).
OC ?= oc
# Keeps the ConfigMap and DeviceClass documents of a multi-document YAML.
SIM_KINDS_AWK = /^---$$/ { if (keep) printf "---\n%s", doc; doc = ""; keep = 0; next } \
	{ doc = doc $$0 "\n" } /^kind: (ConfigMap|DeviceClass)$$/ { keep = 1 } \
	END { if (keep) printf "---\n%s", doc }
# Reads name=migMode/MIGModeMismatch lines; prints what keeps the pools of
# the list pools (comma-separated) from mode w: one off w and None, or not
# False, missing, or none at w. The controller writes no MIG status for a
# GPUPool outside the list (the labs keep their own install's A100 pool).
SIM_POOLS_AWK = BEGIN { n = split(pools, p, ","); for (i = 1; i <= n; i++) { gsub(/ /, "", p[i]); if (p[i] != "") need[p[i]] = 1 } } \
	NF && ($$1 in need) { seen[$$1] = 1; if ($$2 == w) hit = 1; if (($$2 != w && $$2 != "None") || $$3 != "False") print } \
	END { for (q in need) if (!(q in seen)) print q "=missing"; if (!hit) print "no listed pool at " w }
.PHONY: sim-mode
sim-mode: ## Switch the development cluster to MODE=static|dynamic (simulated driver and migMode), and wait for the GPUPools.
	@case "$(MODE)" in static) want=Static; ack=false ;; dynamic) want=Dynamic; ack=true ;; \
		*) echo "usage: make sim-mode MODE=static|dynamic"; exit 2 ;; esac; \
	$(OC) kustomize hack/sim-driver/deploy/overlays/$(MODE) | awk '$(SIM_KINDS_AWK)' | $(OC) apply -f - || exit 1; \
	$(OC) -n $(APP_NAMESPACE) patch configmap opengpuaas-policy-params --type merge \
		-p "{\"data\":{\"migMode\":\"$$want\",\"migTechnologyPreviewAcknowledged\":\"$$ack\"}}" || exit 1; \
	for d in a b c; do $(OC) -n $(SIM_NAMESPACE) rollout restart ds/dra-sim-driver-$$d || exit 1; done; \
	for d in a b c; do \
		$(OC) -n $(SIM_NAMESPACE) rollout status ds/dra-sim-driver-$$d --timeout=$(SIM_MODE_TIMEOUT)s || exit 1; \
	done; \
	pools="$$($(OC) -n $(APP_NAMESPACE) get configmap opengpuaas-policy-params -o jsonpath='{.data.pools}')" || exit 1; \
	end=$$(( $$(date +%s) + $(SIM_MODE_TIMEOUT) )); \
	while :; do \
		got="$$($(OC) get gpupools.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}={.status.migMode}/{.status.conditions[?(@.type=="MIGModeMismatch")].status}{" "}{end}')"; \
		bad="$$(printf '%s\n' $$got | awk -F'[=/]' -v w="$$want" -v pools="$$pools" '$(SIM_POOLS_AWK)')"; \
		if [ -z "$$bad" ]; then echo "MIG mode $$want: $$got"; break; fi; \
		if [ "$$(date +%s)" -ge "$$end" ]; then echo "GPUPools not on $$want after $(SIM_MODE_TIMEOUT)s: $$got; pool list $$pools:" $$bad; exit 1; fi; \
		sleep 5; \
	done

.PHONY: e2e-dynamic-smoke
e2e-dynamic-smoke: ## Switch to dynamic MIG, run the dynamic smoke subset, switch back to static (always).
	$(MAKE) --no-print-directory sim-mode MODE=dynamic || { $(MAKE) --no-print-directory sim-mode MODE=static; exit 1; }; \
	go test -tags e2e,dynamic -count=1 -v ./test/e2e/... -timeout $(E2E_TIMEOUT) -parallel $(E2E_PARALLEL) -run '$(E2E_DYNAMIC_SMOKE)'; rc=$$?; \
	$(MAKE) --no-print-directory sim-mode MODE=static || rc=1; exit $$rc

.PHONY: e2e-dynamic
e2e-dynamic: ## Switch to dynamic MIG, run the whole suite on it (before the release audit), switch back to static (always).
	$(MAKE) --no-print-directory sim-mode MODE=dynamic || { $(MAKE) --no-print-directory sim-mode MODE=static; exit 1; }; \
	go test -tags e2e,dynamic -count=1 -v ./test/e2e/... -timeout $(E2E_TIMEOUT) -parallel $(E2E_PARALLEL); rc=$$?; \
	$(MAKE) --no-print-directory sim-mode MODE=static || rc=1; exit $$rc

.PHONY: build
build: ## Build the controller and portal binaries into bin/.
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(LOCALBIN)/controller$(GOEXE) ./cmd/controller
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(LOCALBIN)/portal$(GOEXE) ./cmd/portal

.PHONY: tools
tools: ## Install pinned developer tools into ./bin.
	GOFLAGS=-mod=mod GOBIN=$(LOCALBIN) go install honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION)
	GOFLAGS=-mod=mod GOBIN=$(LOCALBIN) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	GOFLAGS=-mod=mod GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION)
	GOFLAGS=-mod=mod GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)
	GOFLAGS=-mod=mod GOBIN=$(LOCALBIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	@$(MAKE) --no-print-directory shellcheck-install

# ShellCheck is not a Go program: fetched from the official release tarball,
# Linux amd64 only (CI), and checked against SHELLCHECK_SHA256 before it is
# unpacked. SHELLCHECK_SHA256 is the sha256 of that tarball from the checksum
# list published with the SHELLCHECK_VERSION release: update both together.
# Other platforms install ShellCheck from their package manager (winget
# install koalaman.shellcheck, brew install shellcheck, apt install
# shellcheck) or put the binary into ./bin.
SHELLCHECK_TARBALL = $(LOCALBIN)/shellcheck-$(SHELLCHECK_VERSION).linux.x86_64.tar.xz
.PHONY: shellcheck-install
shellcheck-install:
	@if [ "$$(uname -s)-$$(uname -m)" = "Linux-x86_64" ]; then \
		if [ -z "$(SHELLCHECK_SHA256)" ]; then echo "SHELLCHECK_SHA256 is not set: pin the tarball's sha256 in the Makefile"; exit 1; fi; \
		mkdir -p $(LOCALBIN) && \
		curl -fsSL -o "$(SHELLCHECK_TARBALL)" "https://github.com/koalaman/shellcheck/releases/download/$(SHELLCHECK_VERSION)/shellcheck-$(SHELLCHECK_VERSION).linux.x86_64.tar.xz" && \
		echo "$(SHELLCHECK_SHA256)  $(SHELLCHECK_TARBALL)" | sha256sum -c - && \
		tar -xJf "$(SHELLCHECK_TARBALL)" --strip-components=1 -C $(LOCALBIN) shellcheck-$(SHELLCHECK_VERSION)/shellcheck; \
	else echo "notice: ShellCheck is only fetched on Linux amd64; install it with winget (koalaman.shellcheck), brew or apt, or put the binary in $(LOCALBIN)"; fi

.PHONY: vendor
vendor: ## Tidy go.mod and refresh vendor/.
	GOFLAGS=-mod=mod go mod tidy
	GOFLAGS=-mod=mod go mod vendor

.PHONY: secret-scan
secret-scan: ## Scan the working tree with gitleaks if installed.
	@if command -v gitleaks >/dev/null 2>&1; then \
		gitleaks detect --no-git --redact -v --source .; \
	else \
		echo "gitleaks not installed, skipping (CI runs it through its action)"; \
	fi

# Image reference used by the image and push targets. Override it: make image IMG=registry.example.com/opengpuaas:dev
IMG ?= quay.io/example/opengpuaas:dev
CONTAINER_TOOL ?= podman

# The image build copies the whole tree (COPY . .) and embeds directories, so a stray
# untracked or modified file would ship. The image targets refuse a dirty tree; for a
# local experiment: make image ALLOW_DIRTY=1. Outside a git checkout the check cannot
# run, so it fails too. Ignored files are kept out of the build by .containerignore.
# The bundle and catalog targets run tree-clean as the first line of their recipe, which
# starts after every generating prerequisite finished (also under -j), so a stale
# committed bundle is flagged.
ALLOW_DIRTY ?=
.PHONY: tree-clean
tree-clean: ## Fail when git status is not empty or unavailable (ALLOW_DIRTY=1 overrides).
	@if [ "$(ALLOW_DIRTY)" != 1 ]; then \
		st="$$(git status --porcelain)" || { echo "refusing to build: not a git checkout, so the tree cannot be checked (ALLOW_DIRTY=1 overrides)"; exit 1; }; \
		if [ -n "$$st" ]; then \
			echo "refusing to build: the tree has modified or untracked files (commit or remove them, or set ALLOW_DIRTY=1 for a local experiment):"; \
			echo "$$st"; exit 1; \
		fi; \
	fi

.PHONY: image
BUILD_JOBS ?=
# Memory limit for the build container (for example 1800m); empty means no limit.
BUILD_MEMORY ?=
image: tree-clean ## Build the application image with podman from the vendored module (no network needed).
	$(CONTAINER_TOOL) build --file Containerfile --build-arg APP_VERSION=$(VERSION) --build-arg APP_COMMIT=$(COMMIT) --build-arg BUILD_JOBS=$(BUILD_JOBS) $(if $(BUILD_MEMORY),--memory=$(BUILD_MEMORY) --memory-swap=$(BUILD_MEMORY)) --tag $(IMG) .

.PHONY: push
push: ## Push the application image and print its digest.
	$(CONTAINER_TOOL) push --digestfile $(LOCALBIN)/image-digest $(IMG)
	@echo "pushed $(IMG) digest $$(cat $(LOCALBIN)/image-digest)"

# ---------------------------------------------------------------- OLM
# The operator renders the application from deploy/base, embedded as rendered
# by kustomize (kubectl and oc both include it). The OLM bundle is generated
# from hack/bundlegen/release.yaml; tests fail when either copy is stale.
KUSTOMIZE ?= kubectl kustomize
BUNDLE_VERSION ?= $(shell awk '/^version:/ {print $$2}' hack/bundlegen/release.yaml)
BUNDLE_IMG ?= quay.io/fer_wissem/opengpuaas-bundle:v$(BUNDLE_VERSION)
CATALOG_IMG ?= quay.io/fer_wissem/opengpuaas-catalog:v$(BUNDLE_VERSION)

.PHONY: build-operator
build-operator: ## Build the operator binary into bin/.
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(LOCALBIN)/operator$(GOEXE) ./cmd/operator

.PHONY: operator-manifests
operator-manifests: ## Render deploy/base and the OpenShift AI option into the operator's embedded copies.
	$(KUSTOMIZE) deploy/base > internal/operator/manifests/base.yaml
	$(KUSTOMIZE) deploy/components/openshift-ai > internal/operator/manifests/openshift-ai.yaml

.PHONY: bundle
bundle: manifests operator-manifests ## Generate the OLM bundle into bundle/.
	go run ./hack/bundlegen

.PHONY: bundle-final
bundle-final: manifests operator-manifests ## Generate the bundle, refusing placeholder digests (release).
	go run ./hack/bundlegen -final

.PHONY: bundle-image
bundle-image: bundle-final ## Build the bundle image.
	@$(MAKE) --no-print-directory tree-clean
	$(CONTAINER_TOOL) build --file bundle/bundle.Dockerfile --tag $(BUNDLE_IMG) bundle

.PHONY: catalog-final
catalog-final: ## Refuse a catalog whose base image or bundle reference is not pinned by digest (release).
	go run ./hack/bundlegen -check-catalog

.PHONY: catalog-image
catalog-image: catalog-final ## Build the catalog image from catalog/ (after opm render and opm validate).
	@$(MAKE) --no-print-directory tree-clean
	$(CONTAINER_TOOL) build --file catalog/Containerfile --tag $(CATALOG_IMG) catalog
