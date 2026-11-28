#!/usr/bin/env bash
# preflight.sh - read-only checks before installing DRA GPU Portal.
#
# Usage: scripts/preflight.sh <overlay dir>
#
# Prints one line per check (PASS, WARN or FAIL, then a short reason) and
# exits non-zero when any check fails. It never creates, changes or deletes
# anything: it only runs "oc get", "oc api-resources", "oc auth can-i",
# "oc whoami" and "oc kustomize" (which renders locally).
# Needs only oc, logged in to the target cluster.

set -u

if [ $# -ne 1 ] || [ ! -d "$1" ]; then
  echo "usage: $0 <overlay dir>" >&2
  exit 2
fi
overlay="$1"

fails=0
warns=0
pass() { printf 'PASS  %s\n' "$1"; }
warn() { printf 'WARN  %s\n' "$1"; warns=$((warns + 1)); }
fail() { printf 'FAIL  %s\n' "$1"; fails=$((fails + 1)); }

# 1. oc present and logged in.
if ! command -v oc >/dev/null 2>&1; then
  fail "oc not found in PATH"
  echo "Result: 1 failed (nothing else can be checked without oc)"
  exit 1
fi
if oc whoami >/dev/null 2>&1; then
  pass "oc is logged in"
else
  fail "oc is not logged in to a cluster (oc whoami failed)"
  echo "Result: 1 failed (nothing else can be checked without a login)"
  exit 1
fi

# 2. OpenShift version: 4.21 or later, or 5.x.
ver="$(oc get clusterversion version -o jsonpath='{.status.desired.version}' 2>/dev/null)"
if [ -z "$ver" ]; then
  fail "cannot read the OpenShift version (oc get clusterversion)"
else
  major="${ver%%.*}"
  rest="${ver#*.}"
  minor="${rest%%.*}"
  case "$major$minor" in
    *[!0-9]* | "") fail "unrecognised OpenShift version '$ver'" ;;
    *)
      if [ "$major" -ge 5 ] || { [ "$major" -eq 4 ] && [ "$minor" -ge 21 ]; }; then
        pass "OpenShift $ver (4.21 or later required)"
      else
        fail "OpenShift $ver is older than 4.21"
      fi
      ;;
  esac
fi

# 3. DRA API served.
res="$(oc api-resources --api-group=resource.k8s.io -o name 2>/dev/null)"
dra_ok=1
for r in resourceslices deviceclasses; do
  if ! printf '%s\n' "$res" | grep -q "^$r\."; then
    dra_ok=0
    fail "DRA API: $r.resource.k8s.io is not served"
  fi
done
[ "$dra_ok" -eq 1 ] && pass "DRA API served (resourceslices, deviceclasses)"

# 4. A GPU driver: at least one DeviceClass and one ResourceSlice.
if [ "$dra_ok" -eq 1 ]; then
  dc="$(oc get deviceclasses.resource.k8s.io -o name 2>/dev/null | wc -l | tr -d ' ')"
  rs="$(oc get resourceslices.resource.k8s.io -o name 2>/dev/null | wc -l | tr -d ' ')"
  if [ "$dc" -gt 0 ] && [ "$rs" -gt 0 ]; then
    pass "GPU driver present ($dc DeviceClass, $rs ResourceSlice)"
  else
    warn "no GPU driver detected ($dc DeviceClass, $rs ResourceSlice)"
  fi
else
  warn "no GPU driver detected (DRA API not served)"
fi

# 5. The overlay builds.
rendered="$(oc kustomize "$overlay" 2>&1)"
if [ $? -ne 0 ] || [ -z "$rendered" ]; then
  fail "overlay does not build: $(printf '%s' "$rendered" | head -n 1)"
  rendered=""
else
  pass "overlay builds ($overlay)"
fi

# 6. Every image is a digest reference, none under example.invalid.
if [ -n "$rendered" ]; then
  images="$(printf '%s\n' "$rendered" | sed -n 's/^[[:space:]]*-\{0,1\}[[:space:]]*image:[[:space:]]*//p' | tr -d '"' | sort -u)"
  if [ -z "$images" ]; then
    fail "no image found in the rendered output"
  else
    bad=0
    while IFS= read -r img; do
      case "$img" in
        example.invalid/*) fail "image still a placeholder: $img"; bad=1 ;;
        *@sha256:????????????????????????????????????????????????????????????????) ;;
        *) fail "image is not a digest reference: $img"; bad=1 ;;
      esac
    done <<EOT
$images
EOT
    [ "$bad" -eq 0 ] && pass "all images are digest references"
  fi
  if printf '%s\n' "$rendered" | grep -q 'example\.invalid'; then
    fail "the rendered output still mentions example.invalid"
  fi
  # Digests of only zeros are the example's placeholder.
  if printf '%s\n' "$rendered" | grep -q '@sha256:0\{64\}'; then
    fail "an image uses the placeholder digest (all zeros)"
  fi
fi

# 7. The installer's permissions.
for what in "create clusterrole" "create validatingadmissionpolicy" \
  "create oauthclient" "create customresourcedefinition"; do
  # shellcheck disable=SC2086
  if [ "$(oc auth can-i $what 2>/dev/null)" = "yes" ]; then
    pass "permission: $what"
  else
    fail "missing permission: $what"
  fi
done

# 8. The namespace does not already hold a conflicting install.
ns=""
if [ -n "$rendered" ]; then
  ns="$(printf '%s\n' "$rendered" | awk '
    /^kind: Namespace$/ {k=1; next}
    k && /^  name:/ {print $2; exit}')"
fi
if [ -n "$ns" ]; then
  if oc get namespace "$ns" >/dev/null 2>&1; then
    found="$(oc -n "$ns" get deployments -o name 2>/dev/null | tr '\n' ' ')"
    if [ -n "$found" ]; then
      warn "namespace $ns already has workloads ($found); install will update them"
    else
      pass "namespace $ns exists and holds no deployments"
    fi
  else
    pass "namespace $ns does not exist yet"
  fi
  if oc get customresourcedefinition gpuassignments.gaas.dra-gpu-portal.io >/dev/null 2>&1; then
    warn "CRD gpuassignments.gaas.dra-gpu-portal.io already exists"
  fi
else
  warn "could not read the namespace from the rendered output"
fi

# 9. A portal administrator: a ClusterRoleBinding to gaas-admin with a
# subject. On a first install the role does not exist yet, so this warns
# unless install.sh is given --admin-user or --admin-group.
grants="$(oc get clusterrolebindings -o 'jsonpath={range .items[?(@.roleRef.name=="gaas-admin")]}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}' 2>/dev/null)"
if [ $? -ne 0 ]; then
  warn "cannot list ClusterRoleBindings to look for a portal administrator"
else
  holders="$(printf '%s\n' "$grants" | tr -d '\r' | awk 'NF > 1' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
  if [ -n "$holders" ]; then
    pass "portal administrators (gaas-admin): $holders"
  else
    warn "no ClusterRoleBinding grants gaas-admin: nobody can use the Admin view; pass --admin-user or --admin-group to install.sh, or run scripts/grant-admin.sh"
  fi
fi

# 10. The platform monitoring stack, which scrapes the controller and the
# portal (deploy/base/monitoring): the ServiceMonitor API served and the
# platform Prometheus prometheus-k8s in openshift-monitoring. A warning only:
# without it the install works, nothing is scraped, and the overlay's
# ServiceMonitors fail to apply if their API is missing.
mon_api="$(oc api-resources --api-group=monitoring.coreos.com -o name 2>/dev/null)"
if ! printf '%s\n' "$mon_api" | grep -q '^servicemonitors\.'; then
  warn "the ServiceMonitor API (monitoring.coreos.com) is not served: no monitoring stack; the overlay's ServiceMonitors will not apply, remove deploy/base/monitoring from it"
elif oc -n openshift-monitoring get prometheus k8s -o name >/dev/null 2>&1; then
  pass "platform monitoring present (Prometheus openshift-monitoring/k8s); it scrapes the controller and the portal"
else
  warn "no platform Prometheus openshift-monitoring/k8s found (or not readable): the metrics will not be scraped"
fi

# 11. Who may write monitoring objects in the namespace. The label
# openshift.io/cluster-monitoring=true makes the platform Prometheus load
# ServiceMonitors, PodMonitors and PrometheusRules from it, and the
# ClusterRoles admin and edit may create those: whoever holds them there can
# make the platform Prometheus send its ServiceAccount token to a target of
# their choosing. Only cluster administrators may hold them in it.
if [ -n "$ns" ] && oc get namespace "$ns" >/dev/null 2>&1; then
  rb="$(oc -n "$ns" get rolebindings -o 'jsonpath={range .items[?(@.roleRef.kind=="ClusterRole")]}{.roleRef.name}{" "}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}' 2>/dev/null)"
  if [ $? -ne 0 ]; then
    warn "cannot list the RoleBindings of namespace $ns to check who holds admin or edit in it"
  else
    writers="$(printf '%s\n' "$rb" | tr -d '\r' | awk '($1 == "admin" || $1 == "edit") && NF > 2 {$1 = $1 " via"; print}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
    if [ -n "$writers" ]; then
      warn "namespace $ns grants admin or edit ($writers): the cluster-monitoring label lets them make the platform Prometheus send its token to a target they choose; keep the namespace dedicated and these roles with cluster administrators"
    else
      pass "no RoleBinding grants admin or edit in namespace $ns"
    fi
  fi
fi

echo "Result: $fails failed, $warns warnings"
[ "$fails" -eq 0 ]
