#!/usr/bin/env bash
# Check 10: a ValidatingAdmissionPolicy keeps users from writing GPU claims
# and claim templates while the DRA control plane keeps working.
#
# Which identities write ResourceClaims (Kubernetes release-1.36 sources):
#  - kube-scheduler (user system:kube-scheduler; OpenShift's scheduler uses
#    the same user name):
#      pkg/scheduler/framework/plugins/dynamicresources/dynamicresources.go:1602-1606
#        // The finalizer needs to be added in a normal update.
#        ... claim.Finalizers = append(claim.Finalizers, resourceapi.Finalizer)
#        ... ResourceClaims(claim.Namespace).Update(ctx, claim, ...)
#      i.e. an UPDATE of the main resource (matched by this policy!), and
#      status writes via UpdateStatus/Patch(..., "status") (lines 973, 1058,
#      1323, 1631) on the status subresource (not matched: resourceRules
#      listing "resourceclaims" do not match "resourceclaims/status").
#  - resourceclaim controller in kube-controller-manager:
#      cmd/kube-controller-manager/app/resource.go:81
#        client, err := controllerContext.NewClient("resource-claim-controller")
#      -> user system:serviceaccount:kube-system:resource-claim-controller
#      (OpenShift runs KCM with use-service-account-credentials=true).
#      pkg/controller/resourceclaim/controller.go: Create (1058, claims from
#      templates), UpdateStatus (1136, 1509, 1533), Update to drop the
#      finalizer (1520, 1541), Delete of unused generated claims (1562).
#  - garbage collector: cmd/kube-controller-manager/app/core.go:687
#        controllerContext.NewClient("generic-garbage-collector")
#      deletes generated claims owned by deleted pods.
#  - namespace controller: cmd/kube-controller-manager/app/core.go:568
#        controllerContext.NewClientConfig("namespace-controller")
#      deletes claims when a namespace is deleted.
#  - DRA drivers write status.devices through the status subresource only.
#  - kubelet (system:node:<name>) only reads claims; it is exempted anyway as
#    the brief requests.
# All KCM identities are covered by the group system:serviceaccounts:kube-system.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
phase0_init vap 10

NS_OFF="${NS}-off"
SA=phase0-controller
SA_USER="system:serviceaccount:${NS}:${SA}"
POLICY=phase0-gpu-claim-protection
DENY_MSG="GPU claims are managed by the GPU portal controller"

vap_manifest() {
  cat <<YAML
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: ${POLICY}
  labels:
    ${TEST_LABEL_KEY}: "true"
spec:
  failurePolicy: Fail
  matchConstraints:
    namespaceSelector:
      matchLabels:
        opengpuaas/enabled: "true"
    resourceRules:
    - apiGroups: ["resource.k8s.io"]
      apiVersions: ["*"]
      operations: ["CREATE", "UPDATE", "DELETE"]
      resources: ["resourceclaims", "resourceclaimtemplates"]
  validations:
  - expression: >-
      request.userInfo.username == '${SA_USER}' ||
      (has(request.userInfo.groups) && 'system:serviceaccounts:kube-system' in request.userInfo.groups) ||
      request.userInfo.username.startsWith('system:kube-') ||
      request.userInfo.username.startsWith('system:node:')
    message: "${DENY_MSG}"
    reason: Forbidden
YAML
}

vap_binding_manifest() {
  cat <<YAML
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: ${POLICY}
  labels:
    ${TEST_LABEL_KEY}: "true"
spec:
  policyName: ${POLICY}
  validationActions: ["Deny"]
YAML
}

# Impersonated requests are authorized as the impersonated user, so the SA
# needs RBAC on claims and templates (cluster-admin only needs `impersonate`).
sa_rbac_manifest() {
  cat <<YAML
apiVersion: v1
kind: ServiceAccount
metadata:
  name: ${SA}
  namespace: ${NS}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: ${SA}
  namespace: ${NS}
rules:
- apiGroups: ["resource.k8s.io"]
  resources: ["resourceclaims", "resourceclaimtemplates"]
  verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: ${SA}
  namespace: ${NS}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: ${SA}
subjects:
- kind: ServiceAccount
  name: ${SA}
  namespace: ${NS}
YAML
}

delete_policy() {
  "$OC" delete validatingadmissionpolicybinding "$POLICY" --ignore-not-found >&3 2>&1 || true
  "$OC" delete validatingadmissionpolicy "$POLICY" --ignore-not-found >&3 2>&1 || true
}
# The policy goes first so that nothing it matches can block namespace cleanup.
phase0_cleanup() { delete_policy; cleanup_ns "$NS" "$NS_OFF"; }

# Leftovers from an aborted run.
delete_policy
create_ns "$NS" opengpuaas/enabled=true
create_ns "$NS_OFF"
sa_rbac_manifest | apply_manifest

vap_manifest | apply_manifest
vap_binding_manifest | apply_manifest

policy_typechecked() {
  local gen obs
  gen="$("$OC" get validatingadmissionpolicy "$POLICY" -o jsonpath='{.metadata.generation}')"
  obs="$("$OC" get validatingadmissionpolicy "$POLICY" -o jsonpath='{.status.observedGeneration}')"
  [ -n "$gen" ] && [ "$gen" = "$obs" ]
}
create_claim() {   # create_claim <ns> <name> [oc args...]
  local ns="$1" name="$2"; shift 2
  claim_manifest "$ns" "$name" | "$OC" create "$@" -f -
}
policy_enforced() {  # a server-side dry run is admitted through the VAP
  local out
  out="$(create_claim "$NS" probe --dry-run=server 2>&1)" && return 1
  printf '%s' "$out" | grep -q "$DENY_MSG"
}

if wait_for 60 policy_typechecked; then
  warnings="$("$OC" get validatingadmissionpolicy "$POLICY" -o jsonpath='{.status.typeChecking.expressionWarnings}')"
  info 10 "policy type-checked (observedGeneration current), warnings: ${warnings:-none}"
else
  info 10 "policy status.observedGeneration not set within 60s"
fi
run "$OC" get validatingadmissionpolicy "$POLICY" -o yaml || true
if ! wait_for 60 policy_enforced; then
  fail 10 "policy not enforced within 60s (server dry-run of a claim not denied)"
  phase0_finish
fi

out=""
# --- users are denied in labelled namespaces, allowed elsewhere
if capture out create_claim "$NS" admin-claim; then
  fail 10 "cluster-admin created a claim in labelled namespace ${NS}"
elif printf '%s' "$out" | grep -q "$DENY_MSG"; then
  pass 10 "cluster-admin claim CREATE in labelled namespace denied by the policy"
else
  fail 10 "cluster-admin claim CREATE failed, but not with the policy message"
fi
if capture out create_claim "$NS_OFF" admin-claim; then
  pass 10 "cluster-admin claim CREATE in unlabelled namespace ${NS_OFF} allowed"
else
  fail 10 "cluster-admin claim CREATE in unlabelled namespace denied"
fi

# --- the controller identity is allowed
if capture out create_claim "$NS" sa-claim --as="$SA_USER"; then
  pass 10 "claim CREATE as ${SA_USER} allowed"
else
  fail 10 "claim CREATE as ${SA_USER} denied"
  phase0_finish
fi

# --- scheduler (finalizer UPDATE + status) and resourceclaim controller work
pod_manifest "$NS" consumer sa-claim yes | apply_manifest
if wait_for 120 pod_running "$NS" consumer && claim_allocated "$NS" sa-claim; then
  pass 10 "pod Running and claim allocated: scheduler writes not blocked"
else
  fail 10 "pod not Running/claim not allocated within 120s (scheduler blocked?)"
  run "$OC" get events -n "$NS" --sort-by=.lastTimestamp || true
fi
dump_claim "$NS" sa-claim

run "$OC" delete pod consumer -n "$NS" --wait=true --timeout=60s || true
if wait_for 90 claim_not_allocated "$NS" sa-claim; then
  pass 10 "after pod deletion the resourceclaim controller deallocated the claim"
else
  fail 10 "claim still allocated 90s after pod deletion (controller blocked?)"
fi

# --- DELETE
if capture out "$OC" delete resourceclaim sa-claim -n "$NS" --wait=false; then
  fail 10 "cluster-admin deleted a claim in labelled namespace"
elif printf '%s' "$out" | grep -q "$DENY_MSG"; then
  pass 10 "cluster-admin claim DELETE denied by the policy"
else
  fail 10 "cluster-admin claim DELETE failed, but not with the policy message"
fi
if capture out "$OC" delete resourceclaim sa-claim -n "$NS" --wait=false --as="$SA_USER"; then
  pass 10 "claim DELETE as ${SA_USER} allowed"
else
  fail 10 "claim DELETE as ${SA_USER} denied"
fi

# --- ResourceClaimTemplates
create_template() {   # create_template <name> [oc args...]
  local name="$1"; shift
  claim_template_manifest "$NS" "$name" | "$OC" create "$@" -f -
}
if capture out create_template gpu-template; then
  fail 10-template "cluster-admin created a ResourceClaimTemplate in labelled namespace"
elif printf '%s' "$out" | grep -q "$DENY_MSG"; then
  pass 10-template "cluster-admin ResourceClaimTemplate CREATE denied by the policy"
else
  fail 10-template "cluster-admin template CREATE failed, but not with the policy message"
fi

if capture out create_template gpu-template --as="$SA_USER"; then
  pod_manifest "$NS" tmpl-consumer gpu-template yes template | apply_manifest
  generated_name() {
    "$OC" get pod tmpl-consumer -n "$NS" -o jsonpath='{.status.resourceClaimStatuses[0].resourceClaimName}' 2>/dev/null
  }
  generated_exists() { local g; g="$(generated_name)"; [ -n "$g" ] && claim_exists "$NS" "$g"; }
  if wait_for 60 generated_exists; then
    gen="$(generated_name)"
    info 10-template "resourceclaim controller generated claim ${gen} from the template (kube-system SA exemption needed; anyone who can reference a template gets claims)"
    if wait_for 120 pod_running "$NS" tmpl-consumer; then
      info 10-template "pod using the generated claim is Running (device $(claim_device "$NS" "$gen"))"
    else
      info 10-template "pod using the generated claim not Running within 120s"
    fi
    dump_claim "$NS" "$gen"
    run "$OC" delete pod tmpl-consumer -n "$NS" --wait=true --timeout=60s || true
    if wait_for 90 claim_gone "$NS" "$gen"; then
      pass 10-template "generated claim ${gen} deleted after the pod went (GC/controller not blocked)"
    else
      fail 10-template "generated claim ${gen} still present 90s after pod deletion"
    fi
  else
    info 10-template "no claim generated from the template within 60s"
    run "$OC" get events -n "$NS" --sort-by=.lastTimestamp || true
  fi
else
  fail 10-template "ResourceClaimTemplate CREATE as ${SA_USER} denied"
fi

phase0_finish
