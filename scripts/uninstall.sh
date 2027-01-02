#!/usr/bin/env bash
# uninstall.sh - remove what install.sh created, from the same overlay.
#
# Usage: scripts/uninstall.sh [--yes] [--force] [--discard-billing-records] <overlay dir>
#
#   --yes    do not ask for confirmation
#   --force  continue although GPUReservation objects still exist, or
#            cannot be counted, or a user made a RoleBinding for the
#            controller's account in a namespace of their own (below)
#   --discard-billing-records
#            continue although billing records (GPUUsageRecord) exist: the
#            namespace takes them with it, for good. Export them first.
#
# Removes only objects named in the rendered overlay, and the
# ClusterRoleBinding opengpuaas-admins that install.sh and
# grant-admin.sh manage (it is not in the overlay). The two Secrets and the
# ConfigMap opengpuaas-portal-config (the public URL) created by
# install.sh live in the namespace and go with it. Other ClusterRoleBindings
# to opengpuaas-admin, made by hand, are listed and left alone.
#
# GPUReservations belong to users. Deleting the CRD would delete them, and
# the controller must release their claims first, so the script stops while
# any exist. List them with:
#   oc get gpureservations.opengpuaas.io -A
#
# The objects of the OpenShift AI option (deploy/components/openshift-ai,
# decision 101) are removed also when the overlay no longer includes it, and
# only those that carry its labels and serve this namespace: a cluster that
# never had the option loses nothing (scripts/openshift-ai.sh).
#
# The controller's right to read NVIDIA's DaemonSet (scripts/grant-rights.sh)
# is taken away first, before anything else is deleted: its RoleBinding names
# the ServiceAccount, and whoever made that again would have it. The script
# stops there while the right is not proven gone, or another grant of that name
# may serve the account. --force passes over the latter, and names it, only
# once the right is proven gone and only in a namespace that is neither the
# product's nor the driver's.
#
# Order (docs/architecture.md, section 9): the webhook configuration of the
# OpenShift AI option, the policy bindings and the
# ClusterRoleBindings go first, then the namespace, then the remaining
# cluster-scoped objects. Nobody can then recreate the namespace and
# ServiceAccount and inherit the controller's rights and exemptions.
#   1. MutatingWebhookConfiguration, then ValidatingAdmissionPolicyBinding,
#      ClusterRoleBinding (those of the overlay and opengpuaas-admins)
#   2. Namespace (deletes every namespaced object, Deployments included)
#   3. ValidatingAdmissionPolicy (and the <name>-typecheck shadow copies an
#      interrupted install.sh may leave), OAuthClient, ClusterRole, CRD
# Needs only oc, logged in as a cluster administrator.

set -u

yes=0
force=0
discard=0
while [ $# -gt 0 ]; do
  case "$1" in
    --yes) yes=1; shift ;;
    --force) force=1; shift ;;
    --discard-billing-records) discard=1; shift ;;
    *) break ;;
  esac
done
if [ $# -ne 1 ] || [ ! -d "$1" ]; then
  echo "usage: $0 [--yes] [--force] [--discard-billing-records] <overlay dir>" >&2
  exit 2
fi
overlay="$1"

command -v oc >/dev/null 2>&1 || { echo "oc not found in PATH" >&2; exit 1; }

rendered="$(oc kustomize "$overlay")" || { echo "overlay does not build" >&2; exit 1; }
# shellcheck source=scripts/openshift-ai.sh
. "$(dirname "$0")/openshift-ai.sh"
oa_load || { echo "deploy/components/openshift-ai does not build: run this script from its repository" >&2; exit 1; }
# "Kind name" for every object in the rendered output, but for those of the
# OpenShift AI option, which oa_remove deletes.
objects="$(oa_names "$rendered" | grep -vxF "$oa_objects" | tr '/' ' ')"
ns="$(printf '%s\n' "$objects" | awk '$1=="Namespace" {print $2; exit}')"
[ -n "$ns" ] || { echo "no Namespace in the rendered output" >&2; exit 1; }

names_of() { printf '%s\n' "$objects" | awk -v k="$1" '$1==k {print $2}'; }
# shellcheck disable=SC2018,SC2019 # ASCII-only on purpose: object names are ASCII
lower() { printf '%s' "$1" | tr 'A-Z' 'a-z'; }

# GPUReservations still present? Only a CRD that is not found means none; a
# failed lookup or list is not "none left" (decision 64): it stops, as
# reservations do, unless --force.
left=0
if ! gr_crd="$(oc get customresourcedefinition gpureservations.opengpuaas.io -o name 2>&1)"; then
  case "$gr_crd" in
    *NotFound*|*"not found"*) ;;
    *) left="?"; echo "ERROR: could not look up the GPUReservation CRD: $gr_crd" >&2 ;;
  esac
elif ! gr_list="$(oc get gpureservations.opengpuaas.io -A -o name)"; then
  left="?"; echo "ERROR: could not list the GPUReservations (the error above)" >&2
else
  left="$(printf '%s' "$gr_list" | grep -c . || true)"
fi
if [ "$left" = "?" ]; then
  if [ "$force" -ne 1 ]; then
    echo "Cannot tell whether GPUReservations remain: fix the error and run again, or use --force." >&2
    exit 1
  fi
  echo "--force given: continuing."
elif [ "$left" -gt 0 ]; then
  echo "WARNING: $left GPUReservation object(s) still exist. Deleting the CRD would delete them"
  echo "before the controller releases their claims. List them with:"
  echo "  oc get gpureservations.opengpuaas.io -A"
  if [ "$force" -ne 1 ]; then
    echo "Delete them first (the controller releases the claims), or use --force." >&2
    exit 1
  fi
  echo "--force given: continuing."
fi

# Billing records still present? They live in the namespace and go with it,
# for good (design N5): refused as by the operator's uninstall, with the same
# export command. Only a CRD that is not found means no records; any other
# error of the lookup refuses.
if crd_out="$(oc get customresourcedefinition gpuusagerecords.opengpuaas.io -o name 2>&1)"; then
  crd_present=1
else
  case "$crd_out" in
    *NotFound*|*"not found"*) crd_present=0 ;;
    *)
      echo "ERROR: could not look up the GPUUsageRecord CRD: $crd_out" >&2
      exit 1
      ;;
  esac
fi
if [ "$crd_present" -eq 1 ]; then
  if ! records="$(oc get gpuusagerecords.opengpuaas.io -n "$ns" -o name 2>/dev/null)"; then
    echo "ERROR: could not count the billing records in $ns" >&2
    exit 1
  fi
  records="$(printf '%s' "$records" | grep -c . || true)"
  if [ "${records:-0}" -gt 0 ]; then
    echo "WARNING: $records GPUUsageRecord(s), the billing history, exist in $ns and would be deleted with it:"
    echo "export them (oc get gpuusagerecords.opengpuaas.io -n $ns -o yaml > billing-records.yaml)."
    if [ "$discard" -ne 1 ]; then
      echo "Then run again with --discard-billing-records to proceed." >&2
      exit 1
    fi
    echo "--discard-billing-records given: the $records record(s) are deleted with the namespace."
  fi
fi

echo "This removes OpenGPUaaS: namespace $ns, the cluster-scoped objects of $overlay and the controller's right to read the GPU plugin's DaemonSet."
if [ "$yes" -ne 1 ]; then
  printf 'Type the namespace name (%s) to continue: ' "$ns"
  read -r answer
  [ "$answer" = "$ns" ] || { echo "cancelled"; exit 1; }
fi

rc=0
# del <Kind>: delete every object of that kind named in the rendered output.
del() {
  kind="$1"
  for n in $(names_of "$kind"); do
    printf '+ oc delete %s %s --ignore-not-found\n' "$(lower "$kind")" "$n"
    oc delete "$(lower "$kind")" "$n" --ignore-not-found || rc=1
  done
}

echo; echo "== 0. The controller's right to read the GPU plugin's DaemonSet"
leave=""
[ "$force" -ne 1 ] || leave=--leave-others
OC=oc bash "$(dirname "$0")/grant-rights.sh" --remove ${leave:+"$leave"} "$ns" ||
  { echo "Uninstall stopped. Nothing of OpenGPUaaS was removed. Fix the error above and run it again." >&2; exit 1; }

echo; echo "== 1. Webhook configuration, policy bindings and ClusterRoleBindings"
# Nothing else goes while something of the option stays: it would call a
# service, or grant a right to a ServiceAccount, of the namespace removed
# below.
oa_remove "$ns" || { echo "Uninstall stopped: nothing after the OpenShift AI option was removed. Fix the error above and run it again." >&2; exit 1; }
del ValidatingAdmissionPolicyBinding
del ClusterRoleBinding
# The portal administrators' binding (grant-admin.sh), with the other
# bindings before the roles. Left behind, it would grant opengpuaas-admin to its
# subjects again on a reinstall.
# Delete it only when it is ours: it binds opengpuaas-admin.
admins_ref="$(oc get clusterrolebinding opengpuaas-admins --ignore-not-found -o 'jsonpath={.roleRef.kind}/{.roleRef.name}')" || { echo "ERROR: could not read ClusterRoleBinding opengpuaas-admins" >&2; rc=1; }
admins_ref="${admins_ref%$'\r'}"
if [ "$admins_ref" = "ClusterRole/opengpuaas-admin" ]; then
  printf '+ oc delete clusterrolebinding opengpuaas-admins --ignore-not-found\n'
  oc delete clusterrolebinding opengpuaas-admins --ignore-not-found || rc=1
elif [ -n "$admins_ref" ]; then
  echo "ERROR: ClusterRoleBinding opengpuaas-admins refers to $admins_ref, not ClusterRole/opengpuaas-admin: left in place" >&2
  rc=1
fi
if all_admins="$(oc get clusterrolebindings -o 'jsonpath={range .items[?(@.roleRef.name=="opengpuaas-admin")]}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}' 2>/dev/null)"; then
  others="$(printf '%s\n' "$all_admins" | tr -d '\r' | grep -v '^opengpuaas-admins:' || true)"
else
  others=""
  echo "WARNING: could not list ClusterRoleBindings: other holders of opengpuaas-admin, if any, are not shown" >&2
fi
if [ -n "$others" ]; then
  echo "NOTE: these ClusterRoleBindings to opengpuaas-admin were not made by the install and are left"
  echo "as they are. A reinstall would grant the role to their subjects again; delete them with"
  echo "oc delete clusterrolebinding <name> if that is not wanted:"
  printf '%s\n' "$others" | sed 's/^/  /'
fi

echo; echo "== 2. Namespace $ns (and everything in it)"
printf '+ oc delete namespace %s --ignore-not-found --wait=true\n' "$ns"
oc delete namespace "$ns" --ignore-not-found --wait=true --timeout=300s || rc=1

echo; echo "== 3. Remaining cluster-scoped objects"
# The reservation quota the controller kept in every namespace with a team
# (decision 70), now that the controller is gone.
printf '+ oc delete resourcequota -A -l app.kubernetes.io/part-of=opengpuaas --field-selector metadata.name=opengpuaas-reservations --ignore-not-found\n'
oc delete resourcequota -A -l app.kubernetes.io/part-of=opengpuaas --field-selector metadata.name=opengpuaas-reservations --ignore-not-found || rc=1
del ValidatingAdmissionPolicy
# The shadow copies install.sh type-checks (<name>-typecheck, labelled
# opengpuaas.io/typecheck-shadow=true, bound by nothing), in case an
# interrupted install left one; by name too for those an earlier
# install.sh left without the label.
printf '+ oc delete validatingadmissionpolicy -l opengpuaas.io/typecheck-shadow=true --ignore-not-found
'
oc delete validatingadmissionpolicy -l opengpuaas.io/typecheck-shadow=true --ignore-not-found || rc=1
shadows="$(names_of ValidatingAdmissionPolicy | sed 's/$/-typecheck/' | tr '
' ' ')"
if [ -n "$shadows" ]; then
  printf '+ oc delete validatingadmissionpolicy %s--ignore-not-found
' "$shadows"
  # shellcheck disable=SC2086 # $shadows is a list of names, split on purpose
  oc delete validatingadmissionpolicy $shadows --ignore-not-found || rc=1
fi
del OAuthClient
del ClusterRole
for n in $(names_of CustomResourceDefinition); do
  printf '+ oc delete customresourcedefinition %s --ignore-not-found\n' "$n"
  oc delete customresourcedefinition "$n" --ignore-not-found || rc=1
done

if [ "$rc" -eq 0 ]; then
  echo; echo "Uninstall finished."
else
  echo; echo "Uninstall finished with errors: review the messages above." >&2
fi
exit "$rc"
