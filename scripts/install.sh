#!/usr/bin/env bash
# install.sh - install OpenGPUaaS from a private overlay. Idempotent:
# running it again repairs what is missing and never resets a secret.
#
# Usage: scripts/install.sh [--print] [--no-preflight] [--admin-user NAME]...
#                           [--admin-group NAME]... [--plugin-daemonset NAMESPACE/NAME[@UID]]
#                           <overlay dir> [route host]
#        scripts/install.sh --typecheck-only [--apply-crd] [--print] <overlay dir>
#
#   --print             print the plain oc commands each step runs and run
#                       nothing that changes the cluster (the overlay is
#                       still rendered locally to read the namespace)
#   --no-preflight      do not run scripts/preflight.sh first
#   --admin-user NAME   make this user a portal administrator (repeatable)
#   --admin-group NAME  make this group's members portal administrators
#                       (repeatable)
#   --plugin-daemonset NAMESPACE/NAME[@UID]
#                       NVIDIA's GPU plugin, whose DaemonSet the controller
#                       may then read for the GPU stack switch; the preflight
#                       prints it, checked by you (scripts/grant-rights.sh)
#   route host          the host the Route carries (spec.host), when it is
#                       known beforehand, instead of reading it from the Route;
#                       it must be the Route's host either way
#   --typecheck-only    run pass 1 of step 1 only, without the preflight: the
#                       API server type-checks the overlay's policies as
#                       shadow copies bound by nothing, which are deleted
#                       again; no real policy, binding, Deployment,
#                       administrator or secret is written. It creates the
#                       overlay's CustomResourceDefinitions that are missing
#                       and stops, changing nothing, when one would change,
#                       unless --apply-crd. Meant for the install.sh route:
#                       on an operator (OLM) install the CRDs carry other
#                       managers' fields and always read as changed.
#                       It takes no route host and no administrator.
#                       Exit status: 0 clean; 1 the overlay or the API
#                       server's verdict on it (a warning, an apply refused
#                       as invalid, an overlay these checks refuse, a CRD
#                       that would change); 3 no verdict (oc missing, the API
#                       server not reachable, an apply failing for another
#                       reason, a wait that ran out); 2 usage; any other
#                       status (130, 143: interrupted, the shadows deleted)
#                       is no result either. The last line of standard
#                       output is one of
#                         TYPECHECK RESULT=ok N=<policies>
#                         TYPECHECK RESULT=failed POLICIES=<a,b> | CRDS=<a>
#                         TYPECHECK RESULT=crd-changed CRDS=<a,b>
#                         TYPECHECK RESULT=overlay-refused WHY=<why>
#                         TYPECHECK RESULT=noresult WHY=<why>
#                       (none with --print)
#   --apply-crd         with --typecheck-only: update the CRDs that would
#                       change (the first step of an upgrade), then wait up
#                       to 60 s until oc explain serves every field of the
#                       stored version's spec and status, as after a create.
#                       The running controller, portal and bound policies
#                       keep their old version until install.sh runs: use it
#                       on a lab or gate, or right before an install
#
# Needs only oc, logged in as a cluster administrator (the install creates
# cluster-scoped objects).
#
# Steps:
#   0. run scripts/preflight.sh --skip-pull-check on the overlay and stop,
#      before anything is written, on any FAIL (unless --no-preflight; its
#      variables PREFLIGHT_* apply). The pull check creates pods: run the
#      preflight with it by hand. PREFLIGHT_INSTALLING=1: a missing parameter
#      ConfigMap (check 24) warns, since this install re-creates it
#   1. in two passes, after checking that the rendered text holds as many
#      policies and bindings as this script read. Pass 1: the overlay's
#      CustomResourceDefinition (wait until Established), then shadow copies
#      of its ValidatingAdmissionPolicies (<name>-typecheck, labelled
#      opengpuaas.io/typecheck-shadow=true, bound by nothing) and a
#      wait of up to 60 s for the API server's type check of each; the
#      shadows are deleted again (also when the run is interrupted), and
#      the script stops, with no real policy touched, when an expression
#      fails the API server's type check (a bound policy that fails closed
#      would deny every pod or namespace write it matches, cluster-wide) or
#      the result does not arrive. Pass 2: the real policies and their
#      bindings, then the whole rendered overlay; delete the obsolete policy
#      portal-namespace-protection, portal-quota-protection and their
#      bindings, to tidy a leftover 0.1 install (fresh install only; idempotent);
#      delete what an earlier install of the OpenShift AI option in this
#      namespace left, when the overlay does not include
#      deploy/components/openshift-ai (idempotent); and label the namespace
#      openshift.io/cluster-monitoring=true so that the platform Prometheus
#      scrapes the controller and the portal (idempotent). An overlay with
#      deploy/components/user-workload-monitoring (its namespace carries
#      opengpuaas.io/monitoring: user-workload, decision 84) instead removes
#      that label and the platform Prometheus' Role and RoleBinding
#      prometheus-k8s (idempotent) and waits up to 60 s for the token controller
#      to fill the scraper's token Secret (its length is read, never the
#      token)
#   2. bind the given administrators to the ClusterRole opengpuaas-admin with
#      scripts/grant-admin.sh (ClusterRoleBinding opengpuaas-admins)
#   3. create the two Secrets (session key, OAuth client secret) if missing
#   4. wait until a router admitted the Route for its host, failing when a
#      router refuses it (another Route claimed the host first) or when a
#      router that admitted it lets Routes of other namespaces claim the
#      host (IngressController routeAdmission.namespaceOwnership other than
#      Strict), and then clearing the OAuthClient's redirect URIs; otherwise
#      point the OAuthClient at the Route and give it the client secret
#   5. write the portal's public URL (https://<route host>) into the
#      ConfigMap opengpuaas-portal-config and restart the portal
#   6. make sure the service CA issued the four serving certificates (five
#      with the OpenShift AI option)
#   7. wait for the three Deployments (four with the OpenShift AI option, whose
#      webhook and policy bindings are applied only then)
#   8. with --plugin-daemonset, give the controller the right to read that one
#      DaemonSet (scripts/grant-rights.sh, which also checks it before step 1);
#      without, give none and print the command for it
#   9. print the portal URL and the next steps, and a WARNING when no
#      ClusterRoleBinding grants opengpuaas-admin to anyone
#
# Secrets are generated here, passed to oc through a pipe or a private file
# (mode 0600, removed on exit) and never printed or put on a command line.

set -u

usage() {
  echo "usage: $0 [--print] [--no-preflight] [--admin-user NAME]... [--admin-group NAME]... [--plugin-daemonset NAMESPACE/NAME[@UID]] <overlay dir> [route host]" >&2
  echo "       $0 --typecheck-only [--apply-crd] [--print] <overlay dir>   (type-check the policies only; may create, with --apply-crd update, the overlay's CustomResourceDefinitions)" >&2
  exit 2
}
print_only=0
no_preflight=0
typecheck_only=0
apply_crd=0
admin_args=()
plugin_ds=""
while [ $# -gt 0 ]; do
  case "$1" in
    --print) print_only=1; shift ;;
    --no-preflight) no_preflight=1; shift ;;
    --typecheck-only) typecheck_only=1; no_preflight=1; shift ;;
    --apply-crd) apply_crd=1; shift ;;
    --admin-user | --admin-group)
      [ $# -ge 2 ] || usage
      admin_args+=("--${1#--admin-}" "$2")
      shift 2
      ;;
    --plugin-daemonset) [ $# -ge 2 ] && [ -n "$2" ] || usage; plugin_ds="$2"; shift 2 ;;
    --) shift; break ;;
    -*) echo "unknown option: $1" >&2; usage ;;
    *) break ;;
  esac
done
if [ "$apply_crd" -eq 1 ] && [ "$typecheck_only" -eq 0 ]; then
  echo "--apply-crd needs --typecheck-only" >&2
  usage
fi
if [ $# -lt 1 ] || [ $# -gt 2 ] || [ ! -d "$1" ]; then
  usage
fi
# --typecheck-only grants nothing and reads no Route: such arguments would be
# ignored, so they are refused.
if [ "$typecheck_only" -eq 1 ] && { [ $# -gt 1 ] || [ "${#admin_args[@]}" -gt 0 ] || [ -n "$plugin_ds" ]; }; then
  echo "--typecheck-only takes no route host, --admin-user, --admin-group or --plugin-daemonset" >&2
  usage
fi
overlay="$1"
host_arg="${2:-}"

# fail_with CODE RESULT: stop the run. With --typecheck-only the last line of
# standard output is "TYPECHECK RESULT" (not with --print, which gives no
# result) and the exit status CODE (1 a verdict on the overlay, 3 no
# verdict); otherwise the exit status is 1, as it always was.
fail_with() {
  if [ "$typecheck_only" -eq 1 ]; then
    [ "$print_only" -eq 1 ] || echo "TYPECHECK $2"
    exit "$1"
  fi
  exit 1
}
# csv WORD...: the words joined by commas.
csv() { printf '%s' "$*" | tr ' ' ','; }
if [ "$typecheck_only" -eq 1 ]; then
  if [ "$apply_crd" -eq 1 ]; then
    echo "--typecheck-only: pass 1 of step 1 only, without the preflight. It creates the overlay's missing CustomResourceDefinitions and updates those that differ (--apply-crd); no real policy, binding, Deployment, administrator or secret is written. The running controller, portal and bound policies keep their old version until install.sh runs: use it on a lab or gate, or right before an install."
  else
    echo "--typecheck-only: pass 1 of step 1 only, without the preflight. It creates the overlay's missing CustomResourceDefinitions and stops, changing nothing, if one would change (--apply-crd updates it); no real policy, binding, Deployment, administrator or secret is written."
  fi
fi

if ! command -v oc >/dev/null 2>&1; then
  echo "oc not found in PATH" >&2
  fail_with 3 "RESULT=noresult WHY=oc-not-found"
fi

grant_admin="$(dirname "$0")/grant-admin.sh"
[ -f "$grant_admin" ] || { echo "$grant_admin not found" >&2; fail_with 3 "RESULT=noresult WHY=grant-admin-not-found"; }
# Check the administrator names before anything changes (--print reads
# nothing from the cluster).
if [ "${#admin_args[@]}" -gt 0 ]; then
  OC=oc bash "$grant_admin" --print "${admin_args[@]}" >/dev/null || exit 2
fi

grant_rights="$(dirname "$0")/grant-rights.sh"

step() { printf '\n== %s\n' "$1"; }
# Print the command, then run it unless --print was given.
run() {
  printf '+ %s\n' "$*"
  [ "$print_only" -eq 1 ] && return 0
  "$@"
}
# Print text only, for commands that cannot go through run().
show() { printf '+ %s\n' "$1"; }

rendered="$(oc kustomize "$overlay")" || { echo "overlay does not build" >&2; fail_with 3 "RESULT=noresult WHY=overlay-render-failed"; }
ns="$(printf '%s\n' "$rendered" | awk '/^kind: Namespace$/ {k=1; next} k && /^  name:/ {print $2; exit}')"
if [ -z "$ns" ]; then
  echo "no Namespace in the rendered output" >&2
  fail_with 1 "RESULT=overlay-refused WHY=no-namespace"
fi
# The monitoring mode (decision 84): user-workload when the overlay has
# deploy/components/user-workload-monitoring, else the platform monitoring.
monitoring="$(printf '%s\n' "$rendered" | awk '/^---$/ {k=0} /^kind: Namespace$/ {k=1} k && /^    opengpuaas\.io\/monitoring: / {print $2; exit}')"
# The OpenShift AI option (decision 101): on when the overlay has
# deploy/components/openshift-ai. On, its policy bindings and its webhook
# are applied last, once the helper runs (step 7): bound before, the policies
# would refuse the workloads a helper that does not start cannot complete.
# Off, step 1 removes what an earlier install of it left.
# shellcheck source=scripts/openshift-ai.sh
. "$(dirname "$0")/openshift-ai.sh"
oa_load || { echo "deploy/components/openshift-ai does not build: run this script from its repository" >&2; fail_with 3 "RESULT=noresult WHY=overlay-render-failed"; }
openshift_ai=0
option_state="$(oa_state "$rendered")"
case "$option_state" in
  on) openshift_ai=1 ;;
  partial*)
    echo "the overlay has only a part of the OpenShift AI option; missing:${option_state#partial}. Nothing was changed. Include deploy/components/openshift-ai whole, or not at all." >&2
    fail_with 1 "RESULT=overlay-refused WHY=openshift-ai-incomplete" ;;
esac
# oc apply would take over an object that has one of the option's names, and
# an uninstall then delete it.
if [ "$openshift_ai" -eq 1 ] && [ "$typecheck_only" -eq 0 ] && [ "$print_only" -eq 0 ]; then
  oa_look "$ns" || exit 1
  option_taken="$(oa_taken "$ns")"
  if [ -n "$option_taken" ]; then
    echo "names of the OpenShift AI option are taken: $option_taken. Nothing was changed. Delete what is not needed, or remove deploy/components/openshift-ai from the overlay." >&2
    exit 1
  fi
fi

# 0. The preflight (decision 64).
preflight="$(dirname "$0")/preflight.sh"
if [ "$typecheck_only" -eq 1 ]; then
  : # said on the mode's first line
elif [ "$no_preflight" -eq 1 ]; then
  echo "--no-preflight given: the preflight is not run."
elif [ "$print_only" -eq 1 ]; then
  show "$preflight --skip-pull-check $overlay   (stop on any FAIL)"
elif ! PREFLIGHT_INSTALLING=1 bash "$preflight" --skip-pull-check "$overlay"; then
  echo "install.sh: the preflight failed: fix what its FAIL lines name and run install.sh again, or pass --no-preflight to install anyway (docs/install.md, \"Install\")" >&2
  exit 1
fi
# The GPU plugin of --plugin-daemonset, looked at before the first write.
if [ -n "$plugin_ds" ] && [ "$print_only" -eq 0 ]; then
  OC=oc bash "$grant_rights" --print --daemonset "$plugin_ds" "$ns" || { echo "Nothing was changed. Fix --plugin-daemonset, or leave it out." >&2; exit 1; }
fi

session_secret_name=opengpuaas-portal-session
client_secret_name=opengpuaas-portal-oauth-client
config_name=opengpuaas-portal-config
patchfile=""
# secretfile holds a generated Secret value (0600) while step 3 creates the
# Secret: the Windows oc.exe cannot read --from-file=/dev/stdin.
secretfile=""
# shadows_applied is set once pass 1 of step 1 starts applying the shadow
# policies, until they are deleted again: an interrupted run deletes them
# here, best effort (a leftover one is harmless and the next run deletes it).
shadows_applied=0
cleanup() {
  [ -n "$patchfile" ] && rm -f "$patchfile"
  [ -n "$secretfile" ] && rm -f "$secretfile"
  if [ "$shadows_applied" -eq 1 ]; then
    remove_shadows
  fi
  return 0
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# ---------------------------------------------------------------- step 1
step "1. Apply the overlay (namespace, CRD, RBAC, policies, controller, portal)"
# Several policies match every pod write (or every namespace write) in the
# cluster with failurePolicy Fail, and their settings are CEL literals the
# overlay patches. The API server refuses an expression that does not parse
# or whose literals do not type-check, but checks the expressions against the
# schema of the matched kinds only after storing the policy, asynchronously
# (status.typeChecking.expressionWarnings): once bound, such a policy denies
# every request it matches, system pods included. On an upgrade or a change
# of the settings the bindings already exist, so applying a broken policy
# would put it in force at once.
#
# Pass 1 therefore type-checks SHADOW copies: each ValidatingAdmissionPolicy
# of the rendered overlay with its name changed to <name>-typecheck and the
# label opengpuaas.io/typecheck-shadow=true added, nothing else
# changed. No binding names a shadow, so a shadow denies nothing, and the
# real policies are not touched. The CRD comes first: the type checker
# silently skips a matched kind whose schema it cannot resolve, so without
# the GPUReservation schema the policies that match GPUReservations would
# type-check vacuously. The OpenAPI aggregation may still lag a few seconds
# behind Established; the post-install e2e test TestPoliciesTypeChecked,
# which reads the real policies, is the backstop. On an upgrade the new CRD
# is therefore live before the new policies, for up to two minutes (the two
# waits below). Pass 2, only when every shadow type-checked without a
# warning: the real policies and their bindings, then the whole rendered
# overlay.
#
# docs_of MODE KIND...: the documents of the rendered overlay of these
# kinds. MODE docs prints them, shadow prints them renamed and labelled as
# above, names prints their metadata.name and refs their spec.policyName.
# A document it cannot read (no "  name:" line under a block metadata, no
# "  policyName:" line under spec, flow-style labels) makes it print a line
# "DOCS_OF_ERROR <why>" and exit 1: collect stops the install then. Every
# pass reads the overlay rendered once above ($rendered), never the overlay
# again.
# docs_only and docs_skip, when set, are lists of kind/name: docs_of keeps
# only the documents named in docs_only, and leaves out those in docs_skip.
shadow_label=opengpuaas.io/typecheck-shadow
docs_only="" docs_skip=""
docs_of() {
  docs_mode="$1"
  shift
  printf '%s\n' "$rendered" | tr -d '\r' | awk -v mode="$docs_mode" -v kinds=" $* " -v label="$shadow_label" -v only="$docs_only" -v skip="$docs_skip" '
    function fail(why) { print "DOCS_OF_ERROR " why; bad = 1 }
    function flush(   i, key) {
      key = " " kind "/" name " "
      if (n > 0 && index(kinds, " " kind " ") > 0 && (only == "" || index(" " only " ", key) > 0) && index(" " skip " ", key) == 0) {
        if (mode != "docs" && name == "") fail(kind " document without a recognised \"  name:\" line under metadata")
        else if (mode == "refs" && ref == "") fail(kind " " name " without a recognised \"  policyName:\" line under spec")
        else if (mode == "shadow" && badlabels) fail(kind " " name ": metadata.labels is not a block mapping")
        else if (mode == "names") print name
        else if (mode == "refs") print ref
        else {
          print "---"
          for (i = 1; i <= n; i++) {
            if (mode == "shadow" && i == nameline) print "  name: " name "-typecheck"
            else print line[i]
            if (mode == "shadow" && i == labelsline) print "    " label ": \"true\""
            if (mode == "shadow" && i == metaline && labelsline == 0) { print "  labels:"; print "    " label ": \"true\"" }
          }
        }
      }
      n = 0; kind = ""; name = ""; nameline = 0; ref = ""; top = ""; metaline = 0; labelsline = 0; badlabels = 0
    }
    /^---$/ { flush(); next }
    {
      line[++n] = $0
      if (/^[^ #]/) { top = $0; sub(/:.*/, "", top) }
      if (/^kind:/) { kind = $0; sub(/^kind:[[:space:]]*/, "", kind); sub(/[[:space:]]*#.*$/, "", kind); sub(/[[:space:]]+$/, "", kind) }
      else if ($0 == "metadata:") metaline = n
      else if (top == "metadata" && name == "" && /^  name: /) { name = substr($0, 9); nameline = n }
      else if (top == "metadata" && $0 == "  labels:") labelsline = n
      else if (top == "metadata" && /^  labels:/) badlabels = 1
      else if (top == "spec" && ref == "" && /^  policyName: /) ref = substr($0, 15)
    }
    END { flush(); exit bad }'
}
# collect VAR MODE KIND...: docs_of MODE KIND... into VAR; an unreadable
# document stops the install here, before anything changes.
collect() {
  collect_var="$1"
  shift
  if ! collect_out="$(docs_of "$@")"; then
    printf '%s\n' "$collect_out" | sed -n 's/^DOCS_OF_ERROR /cannot read the rendered overlay: /p' >&2
    echo "nothing was changed. Write the overlay's policies and bindings in block style, as in deploy/base." >&2
    fail_with 1 "RESULT=overlay-refused WHY=unreadable-document"
  fi
  printf -v "$collect_var" '%s' "$collect_out"
}
# collect() fills these by name with printf -v; declaring them here lets
# ShellCheck (and a reader) see where they come from.
policies="" crds="" refs="" real_policy_stream="" shadow_stream="" crd_stream="" policy_stream="" params_policy_stream="" params_binding_stream="" one_crd=""
collect policies names ValidatingAdmissionPolicy
[ -n "$policies" ] || { echo "no ValidatingAdmissionPolicy in the rendered output" >&2; fail_with 1 "RESULT=overlay-refused WHY=no-policy"; }
collect crds names CustomResourceDefinition
collect refs refs ValidatingAdmissionPolicyBinding
# The shadows are deleted by their label, so no real policy may carry it
# (an overlay's common labels could add it): step 1b would delete it.
collect real_policy_stream docs ValidatingAdmissionPolicy
if printf '%s
' "$real_policy_stream" | grep -q "$shadow_label"; then
  echo "a ValidatingAdmissionPolicy of the overlay carries the label $shadow_label, which marks the shadow copies this script deletes; nothing was changed. Remove it from the overlay (common labels included)." >&2
  fail_with 1 "RESULT=overlay-refused WHY=reserved-label"
fi
collect shadow_stream shadow ValidatingAdmissionPolicy
collect crd_stream docs CustomResourceDefinition
# Pass 2 applies gpureservation-policy and its creates binding last, apart
# (decision 79): policy_stream is every other policy and binding, but for the
# bindings of the OpenShift AI option (step 7).
docs_skip="ValidatingAdmissionPolicy/gpureservation-policy ValidatingAdmissionPolicyBinding/gpureservation-policy $(printf '%s\n' "$oa_objects" | grep '^ValidatingAdmissionPolicyBinding/' | tr '\n' ' ')"
collect policy_stream docs ValidatingAdmissionPolicy ValidatingAdmissionPolicyBinding
docs_skip="" docs_only="ValidatingAdmissionPolicy/gpureservation-policy"
collect params_policy_stream docs ValidatingAdmissionPolicy
docs_only="ValidatingAdmissionPolicyBinding/gpureservation-policy"
collect params_binding_stream docs ValidatingAdmissionPolicyBinding
docs_only=""
if [ -z "$params_policy_stream" ] || [ -z "$params_binding_stream" ]; then
  echo "the overlay has no ValidatingAdmissionPolicy gpureservation-policy or no binding gpureservation-policy; nothing was changed. Check the overlay." >&2
  fail_with 1 "RESULT=overlay-refused WHY=no-gpureservation-policy"
fi
# shellcheck disable=SC2086 # $policies is a newline-separated list of object names, split on purpose
policy_list=" $(printf '%s ' $policies)"
shadows=""
for p in $policies; do
  case "$p" in
    *-typecheck) echo "the overlay has a ValidatingAdmissionPolicy named $p: the suffix -typecheck is reserved for the shadow copies this script creates and deletes; nothing was changed. Rename it." >&2; fail_with 1 "RESULT=overlay-refused WHY=reserved-name" ;;
  esac
  shadows="$shadows $p-typecheck"
done
# Every binding must name a policy that is type-checked here: a binding of a
# policy this script did not recognise would bind it unchecked.
for ref in $refs; do
  case "$policy_list" in
    *" $ref "*) ;;
    *) echo "a ValidatingAdmissionPolicyBinding of the overlay binds $ref, which is not among the ValidatingAdmissionPolicies type-checked here; nothing was changed. Check the overlay." >&2; fail_with 1 "RESULT=overlay-refused WHY=unchecked-binding" ;;
  esac
done
# The identities and the parameters, on the rendered overlay, whatever
# --no-preflight says (decision 79, review R2 and R3). Every binding of
# gpureservation-policy must read the overlay's ConfigMap
# opengpuaas-policy-params: the updates binding reads it with
# parameterNotFoundAction Allow, so one left on another namespace would turn
# the update rules off for good, unnoticed. The policies' identity literals
# (controllerServiceAccount, portalServiceAccount, those of
# gpureservation-static-policy among them) and the same keys of that
# ConfigMap must name the ServiceAccounts in the namespace of the rendered
# controller Deployment: an identity left on another namespace could be
# taken by whoever may create that namespace and a ServiceAccount in it.
# Kustomize writes no comments and sorts the keys, which the program relies
# on; a document it cannot read shows up as a mismatch.
identity_errors="$(printf '%s\n' "$rendered" | tr -d '\r' | awk '
  function strip(v) { sub(/^'"'"'/, "", v); sub(/'"'"'$/, "", v); return v }
  function flushvar() {
    if (vname == "controllerServiceAccount" || vname == "portalServiceAccount") lit[++nlit] = name "|" vname "|" strip(vexpr)
    vname = ""; vexpr = ""
  }
  function flush() {
    flushvar()
    if (kind == "Deployment" && name == "opengpuaas-controller") dns = ns
    if (kind == "ConfigMap" && name == "opengpuaas-policy-params") { cmns = ns; cmctrl = dctrl; cmportal = dportal }
    if (kind == "ValidatingAdmissionPolicyBinding" && policy == "gpureservation-policy") { bref[++nb] = name "|" prns "/" prname; bnames = bnames " " name " " }
    kind = ""; name = ""; ns = ""; policy = ""; prns = ""; prname = ""; dctrl = ""; dportal = ""; top = ""; sect = ""
  }
  /^---$/ { flush(); next }
  /^[^ ]/ { top = $0; sub(/:.*/, "", top); sect = "" }
  /^kind: / { kind = substr($0, 7) }
  top == "metadata" && /^  name: / { name = substr($0, 9) }
  top == "metadata" && /^  namespace: / { ns = substr($0, 14) }
  top == "data" && /^  controllerServiceAccount: / { dctrl = substr($0, 29) }
  top == "data" && /^  portalServiceAccount: / { dportal = substr($0, 25) }
  top == "spec" && /^  [^ -]/ { flushvar(); sect = $0; sub(/^  /, "", sect); sub(/:.*/, "", sect) }
  top == "spec" && /^  policyName: / { policy = substr($0, 15) }
  top == "spec" && sect == "paramRef" && /^    name: / { prname = substr($0, 11) }
  top == "spec" && sect == "paramRef" && /^    namespace: / { prns = substr($0, 16) }
  top == "spec" && sect == "variables" && /^  - / { flushvar() }
  top == "spec" && sect == "variables" && /^(  - |    )expression: / { vexpr = $0; sub(/^ *(- )?expression: /, "", vexpr) }
  top == "spec" && sect == "variables" && /^(  - |    )name: / { vname = $0; sub(/^ *(- )?name: /, "", vname) }
  END {
    flush()
    if (dns == "") { print "no Deployment opengpuaas-controller with a namespace in the rendered overlay"; exit }
    want["controllerServiceAccount"] = "system:serviceaccount:" dns ":opengpuaas-controller"
    want["portalServiceAccount"] = "system:serviceaccount:" dns ":opengpuaas-portal"
    if (cmns == "") print "no ConfigMap opengpuaas-policy-params with a namespace in the rendered overlay"
    else {
      if (cmctrl != want["controllerServiceAccount"]) print "ConfigMap opengpuaas-policy-params: controllerServiceAccount is \"" cmctrl "\", want \"" want["controllerServiceAccount"] "\""
      if (cmportal != want["portalServiceAccount"]) print "ConfigMap opengpuaas-policy-params: portalServiceAccount is \"" cmportal "\", want \"" want["portalServiceAccount"] "\""
    }
    static = 0
    for (i = 1; i <= nlit; i++) {
      split(lit[i], f, "|")
      if (f[1] == "gpureservation-static-policy") static++
      if (f[3] != "\"" want[f[2]] "\"") print "ValidatingAdmissionPolicy " f[1] ": variable " f[2] " is " f[3] ", want \"" want[f[2]] "\""
    }
    if (static != 2) print "ValidatingAdmissionPolicy gpureservation-static-policy: want its literals controllerServiceAccount and portalServiceAccount, found " static
    for (i = 1; i <= nb; i++) {
      split(bref[i], f, "|")
      if (f[2] != cmns "/opengpuaas-policy-params") print "ValidatingAdmissionPolicyBinding " f[1] " reads the parameters " f[2] ", want " cmns "/opengpuaas-policy-params"
    }
    if (index(bnames, " gpureservation-policy ") == 0) print "no ValidatingAdmissionPolicyBinding gpureservation-policy (creates) in the rendered overlay"
    if (index(bnames, " gpureservation-policy-updates ") == 0) print "no ValidatingAdmissionPolicyBinding gpureservation-policy-updates (updates) in the rendered overlay"
  }')"
if [ -n "$identity_errors" ]; then
  {
    echo "the overlay names other identities or parameters than its own namespace:"
    printf '%s\n' "$identity_errors" | sed 's/^/    /'
    echo "Nothing was changed. When the namespace is renamed, patch every policy identity literal, the ConfigMap keys controllerServiceAccount and portalServiceAccount, and /spec/paramRef/namespace of both bindings of gpureservation-policy (deploy/overlays/example/kustomization.yaml)."
  } >&2
  fail_with 1 "RESULT=overlay-refused WHY=identities"
fi
# A second, independent count, without the cluster (a client dry-run would
# need discovery of every kind in the stream): the rendered text must hold as
# many documents whose top-level kind is ValidatingAdmissionPolicy, and
# ValidatingAdmissionPolicyBinding, as the awk program read, and the shadow
# stream as many <name>-typecheck documents. A kind the awk program does not
# recognise (quoted, for one) shows up as a mismatch and stops the install;
# a trailing comment or space after the kind is tolerated by both.
show "oc kustomize $overlay | grep -c -E '^kind:[[:space:]]*ValidatingAdmissionPolicy([[:space:]]|#|\$)'  (and ...Binding; quoted kinds and trailing comments counted too)   (must equal the policies and bindings read; the shadow stream as many <name>-typecheck documents)"
count() { printf '%s\n' "$1" | tr -d '\r' | grep -c -E "$2"; }
q="[\"']?"
end='([[:space:]]|#|$)'
n_policies="$(count "$policies" .)"
n_refs="$(count "$refs" .)"
n_vap="$(count "$rendered" "^kind:[[:space:]]*${q}ValidatingAdmissionPolicy${q}${end}")"
n_vapb="$(count "$rendered" "^kind:[[:space:]]*${q}ValidatingAdmissionPolicyBinding${q}${end}")"
n_shadow_docs="$(count "$shadow_stream" "^kind:[[:space:]]*${q}ValidatingAdmissionPolicy${q}${end}")"
n_shadow="$(count "$shadow_stream" '^  name: .*-typecheck$')"
if [ "$n_vap" != "$n_policies" ] || [ "$n_vapb" != "$n_refs" ] || [ "$n_shadow" != "$n_policies" ] || [ "$n_shadow_docs" != "$n_policies" ]; then
  echo "the overlay was not read consistently: the rendered text holds $n_vap policies and $n_vapb bindings, this script read $n_policies policies and $n_refs bindings, and the shadow stream holds $n_shadow_docs policies of which $n_shadow are named <name>-typecheck. Nothing was changed. Write the overlay's policies and bindings in block style with plain kind values, as in deploy/base." >&2
  fail_with 1 "RESULT=overlay-refused WHY=count-mismatch"
fi
# The OpenShift AI option, off: what its removal below (oa_remove) would stop
# on is said now, before the first write, not halfway.
if [ "$openshift_ai" -eq 0 ] && [ "$typecheck_only" -eq 0 ] && [ "$print_only" -eq 0 ]; then
  oa_find "$ns" >/dev/null || { echo "Nothing was changed. The overlay has no OpenShift AI option, and install.sh removes what an earlier install of it left: fix the error above, then run it again." >&2; exit 1; }
fi
# The partial state an abort after the CRD apply leaves.
after_crd="The CustomResourceDefinition was applied (on an upgrade its new version is live now); no policy or binding was touched."
# Delete the shadow copies: those carrying the label, and by name those an
# earlier version of this script left without it. $shadows is split into
# one argument per name on purpose.
delete_shadows() {
  # shellcheck disable=SC2086 # $shadows is a list of names, split on purpose
  oc delete validatingadmissionpolicy -l "$shadow_label=true" --ignore-not-found >/dev/null &&
    oc delete validatingadmissionpolicy $shadows --ignore-not-found >/dev/null
}
remove_shadows() {
  shadows_applied=0
  delete_shadows ||
    echo "warning: could not delete the shadow policies$shadows (bound by nothing, they deny nothing; the next run deletes them)" >&2
}
# --typecheck-only gives a verdict (exit 1) only from an API server that
# answers: after a failed call it asks again (api_up), and without an answer
# the result is "no result" (exit 3), never a verdict on the overlay.
api_up() { oc get validatingadmissionpolicy -l "$shadow_label=true" -o name >/dev/null; }
# verdict CODE RESULT: fail_with CODE RESULT, unless --typecheck-only finds
# the API server gone.
verdict() {
  if [ "$typecheck_only" -eq 1 ] && ! api_up 2>/dev/null; then
    echo "the API server does not answer any more: no verdict." >&2
    fail_with 3 "RESULT=noresult WHY=api-unreachable"
  fi
  fail_with "$1" "$2"
}
# crd_doc NAME: the rendered CustomResourceDefinition NAME into $one_crd.
crd_doc() {
  docs_only="CustomResourceDefinition/$1"
  collect one_crd docs CustomResourceDefinition
  docs_only=""
}
# crd_schema reads one rendered CustomResourceDefinition and prints
# "<plural> <group> <version>" of its stored version, then the path of every
# property under spec and status of that version's schema, one per line, as
# oc explain --recursive nests them (spec, spec.node, spec.parts.size: the
# fields of an array's items come under the array). It reads Kustomize's
# output: block style, two spaces per level, sequences not indented under
# their key; a key with a value on its line (a description, a rule) owns
# every line indented deeper. It fails without a stored version.
crd_schema() {
  tr -d '\r' | awk '
    function push(ind, name) { top++; sind[top] = ind; sname[top] = name; spath[top] = spath[top - 1] SUBSEP name }
    # The property path of the key on top of the stack, read from sname[from]
    # (just under openAPIV3Schema): a property name follows "properties",
    # "items" adds nothing, any other keyword means the key is no property.
    function prop(from,   j, p, named) {
      p = ""
      for (j = from; j <= top; j++) {
        named = 0
        if (sname[j] == "items") continue
        if (sname[j] != "properties" || j == top) return ""
        j++
        p = p (p == "" ? "" : ".") sname[j]
        named = 1
      }
      return named ? p : ""
    }
    BEGIN { scalar = -1 }
    /^---$/ || /^[[:space:]]*(#.*)?$/ { next }
    {
      match($0, /^ */)
      ind = RLENGTH
      if (scalar >= 0 && ind > scalar) next
      scalar = -1
      body = substr($0, ind + 1)
      item = 0
      if (body ~ /^- /) {
        while (top > 0 && sind[top] > ind) top--
        push(ind + 1, "[" (++items[spath[top]]) "]")
        body = substr(body, 3)
        ind += 2
        item = 1
      }
      k = index(body, ": ")
      if (k == 0 && body ~ /:$/) k = length(body)
      key = substr(body, 1, k - 1)
      q = substr(key, 1, 1)
      if (k > 0 && (q == "\"" || q == "\047")) {
        if (length(key) < 2 || substr(key, length(key)) != q) k = 0
        else key = substr(key, 2, length(key) - 2)
      }
      if (k == 0) {
        # A scalar (a list item, or a line of a quoted scalar): what is
        # deeper belongs to it.
        scalar = ind - (item ? 2 : 1)
        next
      }
      val = substr(body, k + 2)
      while (top > 0 && sind[top] >= ind) top--
      push(ind, key)
      if (val != "") scalar = ind
      if (sname[1] != "spec") next
      if (top == 2 && key == "group") group = val
      if (top == 3 && sname[2] == "names" && key == "plural") plural = val
      if (sname[2] != "versions") next
      if (top == 4 && key == "name") vname[sname[3]] = val
      if (top == 4 && key == "storage") vstore[sname[3]] = val
      if (top >= 6 && sname[4] == "schema" && sname[5] == "openAPIV3Schema") {
        p = prop(6)
        if (p ~ /^(spec|status)(\.|$)/) paths[sname[3]] = paths[sname[3]] p "\n"
      }
    }
    END {
      for (v in vname) if (vstore[v] == "true") stored = v
      if (stored == "" || plural == "" || group == "") exit 1
      printf "%s %s %s\n%s", plural, group, vname[stored], paths[stored]
    }'
}
# explain_paths reads oc explain --recursive and prints the path of every
# field under spec and status. The indent of the first field is one level:
# 2 spaces from the OpenAPI v3 renderer, 3 from the v2 one.
explain_paths() {
  tr -d '\r' | awk '
    /^FIELDS:/ { f = 1; next }
    f && /^ +[^ \t]+[ \t]+</ {
      match($0, /^ */)
      if (unit == 0) unit = RLENGTH
      d = int(RLENGTH / unit)
      name = substr($0, RLENGTH + 1)
      sub(/[ \t].*/, "", name)
      p[d] = name
      path = p[1]
      for (i = 2; i <= d; i++) path = path "." p[i]
      if (p[1] == "spec" || p[1] == "status") print path
    }'
}
# 1a. The CRD, and wait until it is Established.
# --typecheck-only first checks that the API server answers, then writes a
# CRD only when it is missing (with oc apply, so that a later install finds
# its last-applied configuration) or, with --apply-crd, when oc diff (a
# server-side dry run) finds that it would change; it never updates one
# unasked. After such a write the type checker can still lag behind the new
# schema, which the API server publishes after Established: it waits until
# oc explain serves every field path of the stored version's spec and status,
# for each CRD of the overlay: one found unchanged may have been written just
# before, by a run that stopped because its schema was not served yet.
# shortcut: oc explain reads the OpenAPI the API server answering it
# publishes, which on a cluster with several API servers may be ahead of the
# one that type-checks; it compares paths, not types, so a field whose type
# changes is taken as served at once; and it names the resource by its bare
# plural with the group in --api-version (oc reads <plural>.<group> there as
# a field path), so a plural two API groups serve may resolve to the other
# group's. Each fails closed (a warning or no result) or leaves the
# post-install TestPoliciesTypeChecked as the backstop; upgrade to a direct
# read of the type checker's schema if a gate shows one of them.
crd_written=""
crd_read="" # the CRDs whose served schema is waited for
if [ "$typecheck_only" -eq 1 ]; then
  show "oc get validatingadmissionpolicy -l $shadow_label=true -o name   (--typecheck-only: does the API server answer?)"
  if [ "$print_only" -eq 0 ] && ! api_up; then
    echo "the API server does not answer (above); nothing was changed." >&2
    fail_with 3 "RESULT=noresult WHY=api-unreachable"
  fi
fi
if [ -n "$crds" ]; then
  if [ "$typecheck_only" -eq 1 ]; then
    show "oc get customresourcedefinition <name> -o name; oc kustomize $overlay | <that CustomResourceDefinition> | oc diff -f -   (each CRD of the overlay: missing, unchanged or changed)"
    show "oc kustomize $overlay | <a missing CustomResourceDefinition, or with --apply-crd a changed one> | oc apply -f -   (one at a time; a changed one without --apply-crd stops the run before anything is written)"
    if [ "$print_only" -eq 0 ]; then
      crd_changed=""
      for c in $crds; do
        crd_doc "$c"
        if ! get_err="$(oc get customresourcedefinition "$c" -o name 2>&1 >/dev/null)"; then
          case "$get_err" in
            *NotFound* | *"not found"*) crd_written="$crd_written $c"; continue ;;
          esac
          printf '%s\n' "$get_err" >&2
          echo "cannot read the CustomResourceDefinition $c; nothing was changed." >&2
          fail_with 3 "RESULT=noresult WHY=crd-read-failed"
        fi
        printf '%s\n' "$one_crd" | oc diff -f - >/dev/null
        case $? in
          0) ;;
          1) crd_changed="$crd_changed $c" ;;
          *)
            echo "oc diff could not compare the CustomResourceDefinition $c with the cluster (it needs a diff program on PATH); nothing was changed." >&2
            fail_with 3 "RESULT=noresult WHY=oc-diff-error"
            ;;
        esac
      done
      if [ -n "$crd_changed" ] && [ "$apply_crd" -eq 0 ]; then
        echo "these CustomResourceDefinitions would change:$crd_changed. Nothing was changed. --apply-crd updates them (the first step of an upgrade); oc diff -f <the CRD> shows the change." >&2
        # shellcheck disable=SC2086 # a list of names, split on purpose
        fail_with 1 "RESULT=crd-changed CRDS=$(csv $crd_changed)"
      fi
      crd_written="$crd_written$crd_changed"
      crd_read="$crds"
      [ -n "$crd_written" ] || after_crd="No CustomResourceDefinition was written; no policy or binding was touched."
      # Keep the validated documents and schemas in that order. Re-reading
      # either after an apply could fail after the cluster has changed.
      # Numeric indices work on Bash 3.
      crd_docs=()
      crd_schemas=()
      crd_index=0
      # The stored version, plural, group and field paths of each, before
      # anything is written; a schema with no field path to wait for is
      # refused (a form crd_schema does not read gives none).
      for c in $crd_read; do
        crd_doc "$c"
        want="$(printf '%s\n' "$one_crd" | crd_schema)" || want=""
        if [ "$(printf '%s\n' "$want" | sed 1d | grep -c .)" -eq 0 ]; then
          echo "cannot read the stored version, the plural, the group or any field of spec and status of the CustomResourceDefinition $c in the rendered overlay (block style, as Kustomize writes it); nothing was changed." >&2
          fail_with 3 "RESULT=noresult WHY=crd-schema-unreadable"
        fi
        crd_docs[crd_index]="$one_crd"
        crd_schemas[crd_index]="$want"
        crd_index=$((crd_index + 1))
      done
      crd_index=0
      for c in $crd_read; do
        one_crd="${crd_docs[crd_index]}"
        crd_index=$((crd_index + 1))
        case " $crd_written " in *" $c "*) ;; *) continue ;; esac
        { apply_err="$(printf '%s\n' "$one_crd" | oc apply -f - 2>&1 >&3)"; apply_status=$?; } 3>&1
        [ -z "$apply_err" ] || printf '%s\n' "$apply_err" >&2
        [ "$apply_status" -eq 0 ] && continue
        # Only "is invalid" is the API server's verdict on the CRD; any other
        # failure (a conflict, a timeout, a refused right) gives no result.
        case "$apply_err" in
          *"is invalid"*)
            echo "the API server refused the CustomResourceDefinition $c (above); no policy or binding was touched." >&2
            verdict 1 "RESULT=failed CRDS=$c"
            ;;
        esac
        echo "could not apply the CustomResourceDefinition $c (above), for a reason that is not about its content; no policy or binding was touched." >&2
        fail_with 3 "RESULT=noresult WHY=apply-error"
      done
    fi
  else
    show "oc kustomize $overlay | <only the CustomResourceDefinition documents> | oc apply -f -   (pass 1: the CRD first, so that the type check resolves its schema)"
    if [ "$print_only" -eq 0 ]; then
      printf '%s\n' "$crd_stream" | oc apply -f - ||
        { echo "could not apply the CustomResourceDefinition; no policy or binding was touched. Fix it and run again." >&2; exit 1; }
    fi
  fi
  for c in $crds; do
    run oc wait --for=condition=Established --timeout=60s "customresourcedefinition/$c" ||
      { echo "the CustomResourceDefinition $c is not Established after 60 s. $after_crd Run again." >&2; fail_with 3 "RESULT=noresult WHY=crd-not-established"; }
  done
  [ "$typecheck_only" -eq 0 ] ||
    show "oc explain <plural> --api-version=<group>/<version> --recursive   (each CRD, written here or unchanged: until it lists every field path of the stored version's spec and status, up to 60 s)"
  crd_index=0
  for c in $crd_read; do
    want="${crd_schemas[crd_index]}"
    crd_index=$((crd_index + 1))
    read -r plural group version <<<"$want"
    want_paths="${want#*$'\n'}"
    i=0
    while :; do
      unserved="(oc explain failed)"
      if served="$(oc explain "$plural" --api-version="$group/$version" --recursive 2>/dev/null)"; then
        unserved="$(set -o pipefail
          { printf '%s\n' "$served" | explain_paths && echo "==" && printf '%s\n' "$want_paths"; } |
          awk '/^==$/ {e = 1; next} !e {s[$0] = 1; next} $0 != "" && !($0 in s)')" ||
          unserved="(schema comparison failed)"
        [ -z "$unserved" ] && break
      fi
      i=$((i + 1))
      if [ "$i" -ge 30 ]; then
        echo "the API server does not serve the whole schema of the CustomResourceDefinition $c after 60 s: oc explain $plural --api-version=$group/$version --recursive lacks $(printf '%s\n' "$unserved" | head -n 5 | tr '\n' ' ')(the type check would not see it). $after_crd Run again." >&2
        fail_with 3 "RESULT=noresult WHY=schema-not-served"
      fi
      sleep 2
    done
  done
fi
# 1b. The shadows, after deleting any left by an aborted earlier run.
show "oc delete validatingadmissionpolicy -l $shadow_label=true --ignore-not-found; oc delete validatingadmissionpolicy$shadows --ignore-not-found   (leftovers, with the label or left without it by an earlier version of this script)"
if [ "$print_only" -eq 0 ]; then
  delete_shadows || { echo "could not delete leftover shadow policies. $after_crd Run again." >&2; fail_with 3 "RESULT=noresult WHY=shadow-delete-failed"; }
fi
show "oc kustomize $overlay | <only the ValidatingAdmissionPolicy documents, each renamed <name>-typecheck and labelled $shadow_label=true> | oc apply -f -   (pass 1: shadow copies, bound by nothing)"
if [ "$print_only" -eq 0 ]; then
  # Set before the apply: a run interrupted during it deletes what it wrote.
  shadows_applied=1
  # oc's errors are kept to name the shadows the API server refused: only an
  # "is invalid" line is its verdict on a policy.
  { apply_err="$(printf '%s\n' "$shadow_stream" | oc apply -f - 2>&1 >&3)"; apply_status=$?; } 3>&1
  [ -z "$apply_err" ] || printf '%s\n' "$apply_err" >&2
  if [ "$apply_status" -ne 0 ]; then
    remove_shadows
    refused="$(printf '%s\n' "$apply_err" | grep 'is invalid' | grep -o '"[^"]*-typecheck"' | tr -d '"' | sed 's/-typecheck$//' | sort -u)"
    if [ "$typecheck_only" -eq 1 ] && [ -z "$refused" ]; then
      echo "could not apply the shadow policies (above), for a reason that is not about their content; the shadow copies were deleted. $after_crd Run again." >&2
      fail_with 3 "RESULT=noresult WHY=apply-error"
    fi
    echo "the API server refused a policy (above, under its <name>-typecheck shadow name: an expression that does not parse, or a literal of the wrong type). $after_crd Fix the overlay and run again." >&2
    # shellcheck disable=SC2086 # a list of names, split on purpose
    verdict 1 "RESULT=failed POLICIES=$(csv ${refused:-unknown})"
  fi
fi
# One line per shadow: generation|observedGeneration|typeChecking. The type
# check is done for the current generation when the two numbers agree and
# typeChecking is present (an earlier generation's result does not count).
tc_query='{.metadata.generation}{"|"}{.status.observedGeneration}{"|"}{.status.typeChecking}'
warn_query='{range .status.typeChecking.expressionWarnings[*]}{.fieldRef}{": "}{.warning}{"\n"}{end}'
show "oc get validatingadmissionpolicy <name>-typecheck -o 'jsonpath=$tc_query'   (each shadow; wait up to 60 s for observedGeneration = generation and typeChecking present; stop at the first warning)"
show "oc get validatingadmissionpolicy <name>-typecheck -o 'jsonpath=$warn_query'   (on a warning: print it and stop, touching no real policy)"
show "oc delete validatingadmissionpolicy -l $shadow_label=true --ignore-not-found; oc delete validatingadmissionpolicy$shadows --ignore-not-found   (in every case once the check is over, and on exit if the run is interrupted)"
if [ "$print_only" -eq 0 ]; then
  pending="$shadows"
  broken=""
  last_err=""
  i=0
  while [ -n "$pending" ] && [ "$i" -lt 30 ]; do
    still=""
    for s in $pending; do
      line=""
      if out="$(oc get validatingadmissionpolicy "$s" -o "jsonpath=$tc_query" 2>&1)"; then
        line="$(printf '%s\n' "$out" | tr -d '\r' | grep '|' | head -n 1)"
      else
        last_err="$(printf '%s\n' "$out" | tr -d '\r' | tail -n 1)"
      fi
      gen="${line%%|*}"
      rest="${line#*|}"
      obs="${rest%%|*}"
      tc="${rest#*|}"
      if [ -n "$gen" ] && [ "$gen" = "$obs" ] && [ -n "$tc" ] && [ "$line" != "$rest" ]; then
        case "$tc" in *expressionWarnings*) broken="$broken $s" ;; esac
      else
        still="$still $s"
      fi
    done
    pending="$still"
    # A warning ends the check: the other shadows are not waited for.
    if [ -z "$pending" ] || [ -n "$broken" ]; then
      break
    fi
    i=$((i + 1))
    [ "$i" -lt 30 ] || break
    sleep 2
  done
  if [ -n "$broken" ]; then
    for s in $broken; do
      echo "ValidatingAdmissionPolicy ${s%-typecheck}: an expression failed the API server's type check (as its shadow copy $s):" >&2
      oc get validatingadmissionpolicy "$s" -o "jsonpath=$warn_query" 2>&1 | tr -d '\r' | sed 's/^/    /' >&2
    done
    remove_shadows
    echo "Most likely a literal patched in the overlay has the wrong type for the field it is compared with (a list where a string is expected, or the reverse: pools and other lists are [\"a\", \"b\"], an identity, an image or a label key is \"...\"), or a patch replaced the wrong variable (they are addressed by index). The shadow copies were deleted. $after_crd Fix the policy's variables in $overlay (docs/install.md, \"The private overlay\") and run again." >&2
    broken_names=""
    for s in $broken; do broken_names="$broken_names ${s%-typecheck}"; done
    # shellcheck disable=SC2086 # a list of names, split on purpose
    fail_with 1 "RESULT=failed POLICIES=$(csv $broken_names)"
  fi
  if [ -n "$pending" ]; then
    remove_shadows
    echo "the API server did not type-check these shadow policies within 60 s:$pending (oc get validatingadmissionpolicy <name> -o yaml shows status.observedGeneration and status.typeChecking)." >&2
    [ -z "$last_err" ] || echo "    last oc get error: $last_err" >&2
    echo "The shadow copies were deleted. $after_crd Run again." >&2
    verdict 3 "RESULT=noresult WHY=typecheck-timeout"
  fi
  remove_shadows
  echo "the API server type-checked the $(printf '%s\n' "$policies" | wc -l | tr -d ' ') policies (as shadow copies) without warnings"
fi
# --typecheck-only ends here, before pass 2.
if [ "$typecheck_only" -eq 1 ]; then
  [ "$print_only" -eq 1 ] || echo "TYPECHECK RESULT=ok N=$n_policies"
  exit 0
fi
# Pass 2: the real policies and their bindings first, then the whole
# rendered overlay (which applies them again, unchanged). Kustomize renders
# the Deployments before the policies: applied in that order, a failure
# midway would leave the controller running unfenced. oc applies the
# Namespace before the objects in it. The order that matters on removal is
# in uninstall.sh. gpureservation-policy and its creates binding come last,
# each on its own (decision 79): on an upgrade the old full policy, which
# still holds the rules gpureservation-static-policy takes over, stays in
# force through its old binding until gpureservation-static-policy and
# gpureservation-policy-updates are, and only then is it trimmed and its
# binding narrowed to creates. A failure in between leaves a rule judged
# twice, never by nobody.
show "oc kustomize $overlay | <the ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding documents but gpureservation-policy and its binding gpureservation-policy> | oc apply -f -   (pass 2: the policies, then their bindings)"
if [ "$print_only" -eq 0 ]; then
  printf '%s
' "$policy_stream" | oc apply -f - ||
    { echo "could not apply the policies and their bindings; gpureservation-policy and its binding gpureservation-policy were not touched" >&2; exit 1; }
fi
show "oc kustomize $overlay | <the ValidatingAdmissionPolicy gpureservation-policy> | oc apply -f -   (pass 2: once gpureservation-static-policy and gpureservation-policy-updates are bound)"
if [ "$print_only" -eq 0 ]; then
  printf '%s\n' "$params_policy_stream" | oc apply -f - ||
    { echo "could not apply the ValidatingAdmissionPolicy gpureservation-policy; its binding gpureservation-policy was not touched. Run again." >&2; exit 1; }
fi
show "oc kustomize $overlay | <the ValidatingAdmissionPolicyBinding gpureservation-policy> | oc apply -f -   (pass 2: creates only)"
if [ "$print_only" -eq 0 ]; then
  printf '%s\n' "$params_binding_stream" | oc apply -f - ||
    { echo "could not apply the ValidatingAdmissionPolicyBinding gpureservation-policy. Run again." >&2; exit 1; }
fi
if [ "$openshift_ai" -eq 1 ]; then
  show "oc kustomize $overlay | <all but the policy bindings and the webhook configuration of the OpenShift AI option> | oc apply -f -   (pass 2: the overlay, rendered once above)"
else
  show "oc kustomize $overlay | oc apply -f -   (pass 2: the whole overlay, rendered once above)"
fi
if [ "$print_only" -eq 0 ]; then
  oa_docs rest "$rendered" | oc apply -f - || { echo "apply failed" >&2; exit 1; }
fi
# 0.1 shipped the policies portal-namespace-protection and
# portal-quota-protection; the portal no longer writes namespaces or
# ResourceQuotas and oc apply does not prune, so this tidies a leftover 0.1
# install: each policy and its binding are deleted (binding first). 0.2 is a
# fresh install only; nothing happens on a clean cluster.
for obsolete in portal-namespace-protection portal-quota-protection; do
  run oc delete validatingadmissionpolicybinding "$obsolete" --ignore-not-found ||
    { echo "could not delete the obsolete binding $obsolete" >&2; exit 1; }
  run oc delete validatingadmissionpolicy "$obsolete" --ignore-not-found ||
    { echo "could not delete the obsolete policy $obsolete" >&2; exit 1; }
done
# The OpenShift AI option, off (decision 101): what an earlier install of it
# left. Running workloads keep their GPU until their reservation ends.
if [ "$openshift_ai" -eq 0 ]; then
  show "oc -n $ns get <the objects of deploy/components/openshift-ai>, then oc delete of those an earlier install of this namespace left   (the webhook configuration, then the policy bindings, then the rest; never somebody else's)"
  if [ "$print_only" -eq 0 ]; then
    oa_remove "$ns" || exit 1
  fi
fi
if [ "$monitoring" = user-workload ]; then
  # User workload monitoring (decision 84): the label is reserved for
  # platform namespaces, and user workload monitoring ignores a namespace
  # that carries it. oc apply does not remove a label set by another manager
  # (an earlier install, an administrator); removing an absent one is a no-op.
  run oc label namespace "$ns" openshift.io/cluster-monitoring- ||
    { echo "could not remove the platform monitoring label from namespace $ns" >&2; exit 1; }
  # The platform Prometheus' Role and binding of an earlier install (oc apply
  # does not prune).
  run oc -n "$ns" delete rolebinding,role prometheus-k8s --ignore-not-found ||
    { echo "could not delete the platform Prometheus' Role and RoleBinding in namespace $ns" >&2; exit 1; }
  # The ServiceMonitors send the scraper's token, which the token controller
  # writes into the Secret: wait for it, reading its length only.
  scraper_secret=opengpuaas-metrics-scraper-token
  show "oc -n $ns get secret $scraper_secret -o jsonpath='{.data.token}' | wc -c   (until not 0, up to 60 s; the token is never printed)"
  if [ "$print_only" -eq 0 ]; then
    i=0
    while :; do
      len="$(oc -n "$ns" get secret "$scraper_secret" -o jsonpath='{.data.token}' 2>/dev/null | wc -c | tr -d ' ')"
      [ "${len:-0}" -gt 0 ] && break
      i=$((i + 1))
      if [ "$i" -ge 30 ]; then
        echo "WARNING: the Secret $ns/$scraper_secret holds no token after 60 s: the user-workload Prometheus cannot scrape the controller and the portal until it does (oc -n $ns describe secret $scraper_secret)" >&2
        break
      fi
      sleep 2
    done
  fi
else
  # The platform Prometheus (openshift-monitoring) reads the ServiceMonitors of
  # deploy/base/monitoring only in namespaces with this label. The overlay's
  # Namespace carries it too; labelling again covers a namespace that was
  # created beforehand, and --overwrite makes it idempotent.
  run oc label namespace "$ns" openshift.io/cluster-monitoring=true --overwrite ||
    { echo "could not label namespace $ns for the platform monitoring" >&2; exit 1; }
  # The scraper's long-lived token and its ServiceAccount of an earlier user
  # workload monitoring install (decision 84; oc apply does not prune).
  run oc -n "$ns" delete secret/opengpuaas-metrics-scraper-token serviceaccount/opengpuaas-metrics-scraper --ignore-not-found ||
    { echo "could not delete the scraper's token Secret and ServiceAccount in namespace $ns" >&2; exit 1; }
fi

# ---------------------------------------------------------------- step 2
step "2. Portal administrators (ClusterRole opengpuaas-admin)"
# The overlay ships the role but binds it to nobody. grant-admin.sh adds the
# given users and groups to the ClusterRoleBinding opengpuaas-admins and
# keeps the subjects already there.
if [ "${#admin_args[@]}" -gt 0 ]; then
  if [ "$print_only" -eq 1 ]; then
    show "OC=oc bash $grant_admin ${admin_args[*]}"
    OC=oc bash "$grant_admin" --print "${admin_args[@]}" | sed 's/^/  /'
  else
    OC=oc bash "$grant_admin" "${admin_args[@]}" ||
      { echo "could not grant the portal administrator role" >&2; exit 1; }
  fi
else
  echo "No --admin-user or --admin-group given: no administrator is granted here."
fi

# ---------------------------------------------------------------- step 3
step "3. Create the two Secrets if they do not exist"
if [ "$print_only" -eq 0 ] && oc -n "$ns" get secret "$session_secret_name" >/dev/null 2>&1; then
  echo "Secret $session_secret_name exists, left as it is"
else
  show "secretfile=\"\$(umask 077; mktemp)\""
  show "head -c 24 /dev/urandom | base64 | tr -d '\\n' > \"\$secretfile\""
  show "oc -n $ns create secret generic $session_secret_name --from-file=session_secret=\"\$secretfile\"; rm -f \"\$secretfile\""
  if [ "$print_only" -eq 0 ]; then
    secretfile="$(umask 077; mktemp)" || exit 1
    (set -o pipefail; head -c 24 /dev/urandom | base64 | tr -d '\n' > "$secretfile") && [ -s "$secretfile" ] ||
      { echo "could not generate the value of $session_secret_name" >&2; exit 1; }
    oc -n "$ns" create secret generic "$session_secret_name" --from-file=session_secret="$secretfile" >/dev/null ||
      { echo "could not create $session_secret_name" >&2; exit 1; }
    rm -f "$secretfile"
    secretfile=""
  fi
fi
if [ "$print_only" -eq 0 ] && oc -n "$ns" get secret "$client_secret_name" >/dev/null 2>&1; then
  echo "Secret $client_secret_name exists, left as it is"
else
  show "secretfile=\"\$(umask 077; mktemp)\""
  show "head -c 32 /dev/urandom | base64 | tr -d '/+=\\n' > \"\$secretfile\""
  show "oc -n $ns create secret generic $client_secret_name --from-file=client_secret=\"\$secretfile\"; rm -f \"\$secretfile\""
  if [ "$print_only" -eq 0 ]; then
    secretfile="$(umask 077; mktemp)" || exit 1
    (set -o pipefail; head -c 32 /dev/urandom | base64 | tr -d '/+=\n' > "$secretfile") && [ -s "$secretfile" ] ||
      { echo "could not generate the value of $client_secret_name" >&2; exit 1; }
    oc -n "$ns" create secret generic "$client_secret_name" --from-file=client_secret="$secretfile" >/dev/null ||
      { echo "could not create $client_secret_name" >&2; exit 1; }
    rm -f "$secretfile"
    secretfile=""
  fi
fi

# ---------------------------------------------------------------- step 4
step "4. Point the OAuthClient at the Route, once a router admitted it"
host="$host_arg"
route_host=""
# Called whenever this step refuses: an OAuthClient left with an earlier
# redirect URI would keep sending authorization codes to a host this Route
# may no longer hold.
withdraw_redirect() {
  if ! oc_err="$(oc get oauthclient opengpuaas -o name 2>&1 >/dev/null)"; then
    # Not found: no redirect URI to clear. Any other failure (no right, the
    # API server unreachable) leaves whatever redirect URI it holds.
    case "$oc_err" in
      *NotFound* | *"not found"*) ;;
      *) echo "warning: cannot read the OAuthClient opengpuaas, so its redirect URIs were not cleared: check it and clear them by hand (oc patch oauthclient opengpuaas --type=merge -p '{\"redirectURIs\":[]}')" >&2 ;;
    esac
    return 0
  fi
  printf '+ %s\n' "oc patch oauthclient opengpuaas --type=merge -p '{\"redirectURIs\":[]}'"
  oc patch oauthclient opengpuaas --type=merge -p '{"redirectURIs":[]}' >/dev/null ||
    echo "could not clear the redirect URIs of the OAuthClient opengpuaas: clear them by hand" >&2
}
show "oc -n $ns get route opengpuaas -o jsonpath='{.spec.host}'   (wait up to 60 s)"
if [ "$print_only" -eq 0 ]; then
  i=0
  while [ "$i" -lt 30 ]; do
    route_host="$(oc -n "$ns" get route opengpuaas -o jsonpath='{.spec.host}' 2>/dev/null)"
    [ -n "$route_host" ] && break
    i=$((i + 1))
    sleep 2
  done
  if [ -z "$route_host" ]; then
    echo "the Route has no host after 60 s" >&2
    withdraw_redirect
    exit 1
  fi
  if [ -n "$host" ] && [ "$host" != "$route_host" ]; then
    echo "the Route's host is $route_host, not $host: set the host in the overlay (the Route's spec.host) and run again" >&2
    exit 1
  fi
  host="$route_host"
  case "$host" in
    *[!A-Za-z0-9.-]* | "") echo "invalid route host" >&2; exit 1 ;;
  esac
else
  [ -n "$host" ] || host="<route host>"
fi
# The redirect URI and the public URL are written only for a host a router
# admitted this Route for. On OpenShift the oldest claim of a host wins: if
# another Route claimed it first, the router refuses this one
# (HostAlreadyClaimed) and sends the host's traffic, OAuth redirects
# included, to that other Route. One line per router: name|host|status|reason.
admission_query='{range .status.ingress[*]}{.routerName}{"|"}{.host}{"|"}{range .conditions[?(@.type=="Admitted")]}{.status}{"|"}{.reason}{end}{"\n"}{end}'
show "oc -n $ns get route opengpuaas -o 'jsonpath=$admission_query'   (wait up to 60 s for Admitted=True on host $host; stop if a router refuses it)"
admission=pending
refusal=""
admitted_routers=""
check_admission() {
  admission=pending
  refusal=""
  admitted=0
  admitted_routers=""
  # A failed read (API server busy, a moment without a connection) is no
  # answer: the loop below keeps waiting.
  lines="$( (oc -n "$ns" get route opengpuaas -o "jsonpath=$admission_query" 2>/dev/null || true) | tr -d '\r')"
  while IFS='|' read -r router h st reason; do
    [ "$h" = "$host" ] || continue
    case "$st" in
      True) admitted=1; admitted_routers="$admitted_routers $router" ;;
      False) refusal="router ${router:-(unnamed)}: ${reason:-NotAdmitted}" ;;
    esac
  done <<EOA
$lines
EOA
  if [ -n "$refusal" ]; then
    admission=refused
  elif [ "$admitted" -eq 1 ]; then
    admission=admitted
  fi
}
# Every router that admitted the Route must keep a host to the namespace
# that claimed it first (spec.routeAdmission.namespaceOwnership unset or
# Strict on its IngressController): with InterNamespaceAllowed a Route of
# another namespace may claim a longer path under the same host, such as
# /oauth/callback, and receive the OAuth redirects.
show "oc -n openshift-ingress-operator get ingresscontroller <router> -o jsonpath='{.spec.routeAdmission.namespaceOwnership}'   (for each router that admitted the Route: empty or Strict)"
ownership_refusal=""
check_ownership() {
  ownership_refusal=""
  for router in $admitted_routers; do
    if ! own="$(oc -n openshift-ingress-operator get ingresscontroller "$router" -o jsonpath='{.spec.routeAdmission.namespaceOwnership}' 2>/dev/null)"; then
      ownership_refusal="cannot read the IngressController openshift-ingress-operator/$router of the router that admitted the Route"
      return
    fi
    own="$(printf '%s' "$own" | tr -d '\r')"
    case "$own" in
      "" | Strict) ;;
      *) ownership_refusal="the IngressController openshift-ingress-operator/$router sets spec.routeAdmission.namespaceOwnership=$own: a Route of another namespace may claim a path under $host such as /oauth/callback"; return ;;
    esac
  done
}
if [ "$print_only" -eq 0 ]; then
  i=0
  while [ "$i" -lt 30 ]; do
    check_admission
    [ "$admission" = pending ] || break
    i=$((i + 1))
    sleep 2
  done
  case "$admission" in
    admitted)
      check_ownership
      if [ -n "$ownership_refusal" ]; then
        echo "the Route is admitted for $host, but $ownership_refusal." >&2
        withdraw_redirect
        echo "No redirect URI was written to the OAuthClient. Set namespaceOwnership to Strict on that IngressController, or serve the portal through a router that has it (docs/install.md, \"The private overlay\"), and run again." >&2
        exit 1
      fi
      echo "the router admitted the Route for $host (route admission Strict:$admitted_routers)"
      ;;
    refused)
      echo "the Route is not admitted for $host ($refusal): another Route most likely claimed this host first." >&2
      withdraw_redirect
      echo "No redirect URI was written to the OAuthClient. Choose a host nobody has claimed (docs/install.md, \"The private overlay\"), set it in the overlay and run again." >&2
      oc -n "$ns" get route opengpuaas -o jsonpath='{range .status.ingress[*]}{range .conditions[*]}{.message}{"\n"}{end}{end}' >&2 2>/dev/null
      exit 1
      ;;
    *)
      echo "no router admitted the Route for $host within 60 s" >&2
      withdraw_redirect
      echo "No redirect URI was written to the OAuthClient (oc -n $ns describe route opengpuaas)" >&2
      exit 1
      ;;
  esac
fi
show "patch=\"\$(umask 077; mktemp)\""
show "printf '{\"secret\":\"%s\",\"redirectURIs\":[\"https://%s/oauth/callback\"]}' \"\$secret\" \"$host\" > \"\$patch\""
show "oc patch oauthclient opengpuaas --type=merge --patch-file=\"\$patch\"; rm -f \"\$patch\""
if [ "$print_only" -eq 0 ]; then
  # The secret is read back from the Secret, so a second run keeps the value
  # the proxy already uses.
  secret="$(oc -n "$ns" get secret "$client_secret_name" -o jsonpath='{.data.client_secret}' | base64 -d)"
  [ -n "$secret" ] || { echo "client secret is empty" >&2; exit 1; }
  patchfile="$(umask 077; mktemp)" || exit 1
  printf '{"secret":"%s","redirectURIs":["https://%s/oauth/callback"]}' "$secret" "$host" > "$patchfile"
  secret=""
  oc patch oauthclient opengpuaas --type=merge --patch-file="$patchfile" ||
    { echo "could not patch the OAuthClient" >&2; exit 1; }
  rm -f "$patchfile"
  patchfile=""
fi

# ---------------------------------------------------------------- step 5
step "5. Tell the portal its public URL"
# The portal accepts a write only from the origin of its Route; it never
# takes that origin from the request. The ConfigMap is not part of the
# overlay, so applying the overlay again keeps this value. The portal reads
# it at start, hence the restart (step 7 waits for it).
public_url="https://$host"
show "oc -n $ns create configmap $config_name --from-literal=publicURL=$public_url --dry-run=client -o yaml | oc -n $ns apply -f -"
if [ "$print_only" -eq 0 ]; then
  oc -n "$ns" create configmap "$config_name" --from-literal=publicURL="$public_url" --dry-run=client -o yaml |
    oc -n "$ns" apply -f - || { echo "could not write the ConfigMap $config_name" >&2; exit 1; }
fi
run oc -n "$ns" rollout restart deployment/opengpuaas-portal ||
  { echo "could not restart the portal" >&2; exit 1; }

# ---------------------------------------------------------------- step 6
step "6. Serving certificates"
# The service CA writes each Secret from the annotation on its Service. It is
# never deleted here. If a Secret with that name is owned by another Service,
# the service CA records an error annotation on the Service and gives up
# after a few attempts; clearing the annotations makes it try again.
certs="opengpuaas:opengpuaas-proxy-tls opengpuaas-portal:opengpuaas-portal-tls"
certs="$certs opengpuaas-controller-metrics:opengpuaas-controller-metrics-tls"
certs="$certs opengpuaas-portal-metrics:opengpuaas-portal-metrics-tls"
[ "$openshift_ai" -eq 0 ] || certs="$certs opengpuaas-openshift-ai:opengpuaas-openshift-ai-tls"
cert_secrets=""
for pair in $certs; do cert_secrets="$cert_secrets ${pair#*:}"; done
show "oc -n $ns get secret$cert_secrets   (wait up to 30 s)"
show "oc -n $ns get service <name> -o jsonpath='{.metadata.annotations}'   (look for serving-cert-generation-error)"
show "oc -n $ns annotate service <name> service.beta.openshift.io/serving-cert-generation-error- service.beta.openshift.io/serving-cert-generation-error-num-"
missing=""
check_certs() {
  missing=""
  for pair in $certs; do
    sec="${pair#*:}"
    oc -n "$ns" get secret "$sec" >/dev/null 2>&1 || missing="$missing $sec"
  done
}
wait_certs() {
  i=0
  while [ "$i" -lt 15 ]; do
    check_certs
    [ -z "$missing" ] && return 0
    i=$((i + 1))
    sleep 2
  done
  return 1
}
if [ "$print_only" -eq 0 ] && ! wait_certs; then
  echo "missing serving certificate Secrets:$missing"
  for pair in $certs; do
    svc="${pair%%:*}"
    sec="${pair#*:}"
    case "$missing" in *" $sec"*) ;; *) continue ;; esac
    err="$(oc -n "$ns" get service "$svc" -o go-template='{{index .metadata.annotations "service.beta.openshift.io/serving-cert-generation-error"}}' 2>/dev/null)"
    if [ -n "$err" ] && [ "$err" != "<no value>" ]; then
      echo "service $svc: $err"
      oc -n "$ns" annotate service "$svc" \
        service.beta.openshift.io/serving-cert-generation-error- \
        service.beta.openshift.io/serving-cert-generation-error-num- >/dev/null
      echo "cleared the error annotations on $svc so the service CA retries"
    fi
  done
  wait_certs || echo "still missing:$missing (the rollout below may time out)" >&2
fi

# ---------------------------------------------------------------- step 7
step "7. Wait for the Deployments"
failed=0
deployments="opengpuaas-controller opengpuaas-portal opengpuaas-proxy"
[ "$openshift_ai" -eq 0 ] || deployments="$deployments opengpuaas-openshift-ai"
for d in $deployments; do
  if ! run oc -n "$ns" rollout status "deployment/$d" --timeout=180s; then
    failed=1
    echo "Deployment $d did not become ready. Pods:"
    oc -n "$ns" get pods 2>&1
    echo "Last log lines (lines mentioning secret or token are hidden):"
    oc -n "$ns" logs "deployment/$d" --all-containers --tail=30 2>&1 |
      sed -E '/(secret|token)/I s/.*/[line hidden]/'
  fi
done
if [ "$failed" -ne 0 ]; then
  [ "$openshift_ai" -eq 0 ] || echo "the policy bindings and the webhook of the OpenShift AI option were not applied: run install.sh again once the Deployments are ready" >&2
  echo "install finished with failed Deployments" >&2
  exit 1
fi
if [ "$openshift_ai" -eq 1 ]; then
  # The helper runs: now what makes workloads depend on it, the webhook, then,
  # once the service CA has written the certificate the API server calls the
  # helper with, the policy bindings. A failure on a first install leaves no
  # workload refused; bindings of an earlier install stay as they are.
  show "oc kustomize $overlay | <the webhook configuration of the OpenShift AI option> | oc apply -f -"
  show "oc get mutatingwebhookconfiguration opengpuaas-openshift-ai -o jsonpath='{.webhooks[0].clientConfig.caBundle}' | wc -c   (until not 0, up to 60 s)"
  show "oc kustomize $overlay | <the policy bindings of the OpenShift AI option> | oc apply -f -"
  if [ "$print_only" -eq 0 ]; then
    oa_docs webhook "$rendered" | oc apply -f - ||
      { echo "could not apply the webhook configuration of the OpenShift AI option, so its policies are not bound (bindings of an earlier install stay). Run again." >&2; exit 1; }
    i=0
    while :; do
      ca_error=""
      ca="$(oc get mutatingwebhookconfiguration opengpuaas-openshift-ai -o jsonpath='{.webhooks[0].clientConfig.caBundle}')" || { ca_error=" (it cannot be read: the error above)"; ca=""; }
      [ -z "$ca" ] || break
      i=$((i + 1))
      if [ "$i" -ge 30 ]; then
        echo "the webhook configuration opengpuaas-openshift-ai has no caBundle after 60 s$ca_error, so the API server cannot call the helper, and the policies of the OpenShift AI option are not bound (bindings of an earlier install stay). OpenShift's service CA operator writes the caBundle: check it (oc get clusteroperator service-ca), then run install.sh again. The rest of the application is installed." >&2
        exit 1
      fi
      sleep 2
    done
    oa_docs bindings "$rendered" | oc apply -f - ||
      { echo "could not apply the policy bindings of the OpenShift AI option: a workload the helper could not complete is not refused. Run again." >&2; exit 1; }
  fi
  # Last of all what offers the reservations' hardware profiles to users: the
  # controller's right to write them (decision 102).
  show "oc kustomize $overlay | <the ClusterRoleBinding opengpuaas-controller-openshift-ai> | oc apply -f -"
  if [ "$print_only" -eq 0 ]; then
    oa_docs right "$rendered" | oc apply -f - ||
      { echo "could not give the controller its right on the hardware profiles, so OpenShift AI does not offer those of the reservations. Run again." >&2; exit 1; }
  fi
fi

# ---------------------------------------------------------------- step 8
step "8. The controller's right to read the GPU plugin's DaemonSet"
if [ "$print_only" -eq 1 ]; then
  show "$grant_rights ${plugin_ds:+--daemonset $plugin_ds }$ns"
elif [ -n "$plugin_ds" ]; then
  OC=oc bash "$grant_rights" --daemonset "$plugin_ds" "$ns" ||
    { echo "The right was not given. Everything else is installed: https://$host/. Fix the error above, then run: scripts/grant-rights.sh --daemonset $plugin_ds $ns" >&2; exit 1; }
else
  # 3: no plugin found or none named; what it printed says what to run.
  OC=oc bash "$grant_rights" "$ns" || [ $? -eq 3 ] ||
    echo "WARNING: could not look for the GPU plugin. The GPU stack switch takes no node out until its DaemonSet may be read: scripts/grant-rights.sh $ns" >&2
fi

# ---------------------------------------------------------------- step 9
step "9. Done"
echo "Portal URL: https://$host/"
scraper="the platform Prometheus"
[ "$monitoring" = user-workload ] && scraper="the user workload Prometheus"
cat <<EON

Next steps for the cluster administrator:
  1. Add or remove portal administrators at any time:
       scripts/grant-admin.sh --user <user> --group <group>
       scripts/grant-admin.sh --remove --user <user>
  2. Give each namespace whose users may request GPUs a team, with the team
     label key of your overlay (data.teamLabel of opengpuaas-policy-params,
     opengpuaas.io/team unless you changed it); a namespace without a team
     gets no GPU:
       oc label namespace <namespace> opengpuaas.io/team=<team>
  3. Metrics: $scraper scrapes the controller and the portal
     within a few minutes; check in the console (Observe, Targets) or with
       up{namespace="$ns"}
EON

# The WARNING when no ClusterRoleBinding to opengpuaas-admin (opengpuaas-admins
# or one made by hand) has a subject.
admin_query='{range .items[?(@.roleRef.name=="opengpuaas-admin")]}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}'
no_admin_warning() {
  cat <<EOW

WARNING ================================================================
WARNING  No portal administrator: nobody can use the Admin view.
WARNING  Run scripts/grant-admin.sh --user <name> (or --group <name>).
WARNING ================================================================
EOW
}
echo
show "oc get clusterrolebindings -o 'jsonpath=$admin_query'   (does a binding to opengpuaas-admin have a subject?)"
if [ "$print_only" -eq 0 ]; then
  if grants="$(oc get clusterrolebindings -o "jsonpath=$admin_query")"; then
    holders="$(printf '%s\n' "$grants" | tr -d '\r' | awk 'NF > 1')"
    if [ -n "$holders" ]; then
      echo "Portal administrators (ClusterRoleBindings to opengpuaas-admin):"
      printf '%s\n' "$holders" | sed 's/^/  /'
    else
      no_admin_warning
    fi
  else
    echo "WARNING: could not list the ClusterRoleBindings to check for a portal administrator." >&2
  fi
elif [ "${#admin_args[@]}" -eq 0 ]; then
  echo "(no administrator given: the install prints this WARNING unless that finds a subject)"
  no_admin_warning
fi
