#!/usr/bin/env bash
# uninstall.sh - remove what install.sh created, from the same overlay.
#
# Usage: scripts/uninstall.sh [--yes] [--force] <overlay dir>
#
#   --yes    do not ask for confirmation
#   --force  continue although GPUAssignment objects still exist
#
# Removes only objects named in the rendered overlay, and the
# ClusterRoleBinding dra-gpu-portal-admins that install.sh and
# grant-admin.sh manage (it is not in the overlay). The two Secrets and the
# ConfigMap dra-gpu-portal-portal-config (the public URL) created by
# install.sh live in the namespace and go with it. Other ClusterRoleBindings
# to gaas-admin, made by hand, are listed and left alone.
#
# GPUAssignments belong to users. Deleting the CRD would delete them, and
# the controller must release their claims first, so the script stops while
# any exist. List them with:
#   oc get gpuassignments.gaas.dra-gpu-portal.io -A
#
# Order (docs/architecture.md, section 9): the policy bindings and the
# ClusterRoleBindings go first, then the namespace, then the remaining
# cluster-scoped objects. Nobody can then recreate the namespace and
# ServiceAccount and inherit the controller's rights and exemptions.
#   1. ValidatingAdmissionPolicyBinding, ClusterRoleBinding (those of the
#      overlay and dra-gpu-portal-admins)
#   2. Namespace (deletes every namespaced object, Deployments included)
#   3. ValidatingAdmissionPolicy (and the <name>-typecheck shadow copies an
#      interrupted install.sh may leave), OAuthClient, ClusterRole, CRD
# Needs only oc, logged in as a cluster administrator.

set -u

yes=0
force=0
while [ $# -gt 0 ]; do
  case "$1" in
    --yes) yes=1; shift ;;
    --force) force=1; shift ;;
    *) break ;;
  esac
done
if [ $# -ne 1 ] || [ ! -d "$1" ]; then
  echo "usage: $0 [--yes] [--force] <overlay dir>" >&2
  exit 2
fi
overlay="$1"

command -v oc >/dev/null 2>&1 || { echo "oc not found in PATH" >&2; exit 1; }

rendered="$(oc kustomize "$overlay")" || { echo "overlay does not build" >&2; exit 1; }
# "Kind name" for every object in the rendered output.
objects="$(printf '%s\n' "$rendered" | awk '
  /^kind:/ {k=$2; m=0; next}
  /^metadata:/ {m=1; next}
  m && /^  name:/ {print k, $2; m=0}')"
ns="$(printf '%s\n' "$objects" | awk '$1=="Namespace" {print $2; exit}')"
[ -n "$ns" ] || { echo "no Namespace in the rendered output" >&2; exit 1; }

names_of() { printf '%s\n' "$objects" | awk -v k="$1" '$1==k {print $2}'; }
# shellcheck disable=SC2018,SC2019 # ASCII-only on purpose: object names are ASCII
lower() { printf '%s' "$1" | tr 'A-Z' 'a-z'; }

# GPUAssignments still present?
if oc get customresourcedefinition gpuassignments.gaas.dra-gpu-portal.io >/dev/null 2>&1; then
  left="$(oc get gpuassignments.gaas.dra-gpu-portal.io -A -o name 2>/dev/null | wc -l | tr -d ' ')"
  if [ "${left:-0}" -gt 0 ]; then
    echo "WARNING: $left GPUAssignment object(s) still exist. Deleting the CRD would delete them"
    echo "before the controller releases their claims. List them with:"
    echo "  oc get gpuassignments.gaas.dra-gpu-portal.io -A"
    if [ "$force" -ne 1 ]; then
      echo "Delete them first (the controller releases the claims), or use --force." >&2
      exit 1
    fi
    echo "--force given: continuing."
  fi
fi

echo "This removes DRA GPU Portal: namespace $ns and the cluster-scoped objects of $overlay."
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

echo; echo "== 1. Policy bindings and ClusterRoleBindings"
del ValidatingAdmissionPolicyBinding
del ClusterRoleBinding
# The portal administrators' binding (grant-admin.sh), with the other
# bindings before the roles. Left behind, it would grant gaas-admin to its
# subjects again on a reinstall.
# Delete it only when it is ours: it binds gaas-admin.
admins_ref="$(oc get clusterrolebinding dra-gpu-portal-admins --ignore-not-found -o 'jsonpath={.roleRef.kind}/{.roleRef.name}')" || { echo "ERROR: could not read ClusterRoleBinding dra-gpu-portal-admins" >&2; rc=1; }
admins_ref="${admins_ref%$'\r'}"
if [ "$admins_ref" = "ClusterRole/gaas-admin" ]; then
  printf '+ oc delete clusterrolebinding dra-gpu-portal-admins --ignore-not-found\n'
  oc delete clusterrolebinding dra-gpu-portal-admins --ignore-not-found || rc=1
elif [ -n "$admins_ref" ]; then
  echo "ERROR: ClusterRoleBinding dra-gpu-portal-admins refers to $admins_ref, not ClusterRole/gaas-admin: left in place" >&2
  rc=1
fi
if all_admins="$(oc get clusterrolebindings -o 'jsonpath={range .items[?(@.roleRef.name=="gaas-admin")]}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}' 2>/dev/null)"; then
  others="$(printf '%s\n' "$all_admins" | tr -d '\r' | grep -v '^dra-gpu-portal-admins:' || true)"
else
  others=""
  echo "WARNING: could not list ClusterRoleBindings: other holders of gaas-admin, if any, are not shown" >&2
fi
if [ -n "$others" ]; then
  echo "NOTE: these ClusterRoleBindings to gaas-admin were not made by the install and are left"
  echo "as they are. A reinstall would grant the role to their subjects again; delete them with"
  echo "oc delete clusterrolebinding <name> if that is not wanted:"
  printf '%s\n' "$others" | sed 's/^/  /'
fi

echo; echo "== 2. Namespace $ns (and everything in it)"
printf '+ oc delete namespace %s --ignore-not-found --wait=true\n' "$ns"
oc delete namespace "$ns" --ignore-not-found --wait=true --timeout=300s || rc=1

echo; echo "== 3. Remaining cluster-scoped objects"
del ValidatingAdmissionPolicy
# The shadow copies install.sh type-checks (<name>-typecheck, labelled
# gaas.dra-gpu-portal.io/typecheck-shadow=true, bound by nothing), in case an
# interrupted install left one; by name too for those an earlier
# install.sh left without the label.
printf '+ oc delete validatingadmissionpolicy -l gaas.dra-gpu-portal.io/typecheck-shadow=true --ignore-not-found
'
oc delete validatingadmissionpolicy -l gaas.dra-gpu-portal.io/typecheck-shadow=true --ignore-not-found || rc=1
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
