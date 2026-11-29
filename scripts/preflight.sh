#!/usr/bin/env bash
# preflight.sh - checks before installing DRA GPU Portal.
#
# Usage: scripts/preflight.sh [--print] [--skip-pull-check] [--pull-timeout SECONDS] <overlay dir>
#
# Prints one line per check (PASS, WARN or FAIL, then a short reason) and
# exits non-zero when any check fails. Apart from the image pull check it
# is read-only: it only runs "oc get", "oc api-resources", "oc auth can-i",
# "oc whoami" and "oc kustomize" (which renders locally).
#
# Image pull check (7): proves the CLUSTER can pull every image of the
# overlay, which a pull from this machine would not (mirrors, pull secrets,
# proxies). It creates one short-lived Pod per image (imagePullPolicy Always,
# restricted security context, a command that does not exist, so nothing runs)
# in the overlay's namespace if it exists, else in a temporary namespace, and
# deletes them on exit. A disconnected cluster pulling through an
# ImageContentSourcePolicy or ImageDigestMirrorSet is exercised as it will be
# at run time. Needs: create and delete on pods in that namespace, or create
# and delete on namespaces (and pods) when it does not exist yet.
#   --print              show what the check would do; create nothing
#   --skip-pull-check    skip it (a WARN line); use when those rights are missing
#   --pull-timeout N     seconds to wait per image (default 120)
# Needs only oc, logged in to the target cluster.

set -u

print_only=0
skip_pull=0
pull_timeout=120
while [ $# -gt 0 ]; do
  case "$1" in
    --print) print_only=1; shift ;;
    --skip-pull-check) skip_pull=1; shift ;;
    --pull-timeout)
      case "${2:-}" in ''|*[!0-9]*) echo "usage: --pull-timeout needs a number of seconds" >&2; exit 2 ;; esac
      pull_timeout="$2"; shift 2 ;;
    --*) echo "unknown option: $1" >&2; exit 2 ;;
    *) break ;;
  esac
done
if [ $# -ne 1 ] || [ ! -d "$1" ]; then
  echo "usage: $0 [--print] [--skip-pull-check] [--pull-timeout SECONDS] <overlay dir>" >&2
  exit 2
fi
overlay="$1"
trap 'exit 130' INT TERM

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

# 7. Every image can be pulled by the cluster. "oc image info" run here would
# only show that this machine reaches the registry; the cluster may differ
# (a mirror, ImageContentSourcePolicy or ImageDigestMirrorSet, a pull secret,
# a proxy). So one short-lived Pod per image is created, with
# imagePullPolicy Always and a command that does not exist: the kubelet pulls
# the image (through the cluster's mirrors) and only then fails to start it.
# A container that is running, terminated, or waiting for any reason other
# than a pull problem proves the pull worked. The Pods carry the label
# dra-gpu-portal/preflight=true, run in the target namespace when it exists
# (else in a temporary namespace) and are always deleted on exit.
pf_label='dra-gpu-portal/preflight=true'
pf_created_ns=""
pf_ns=""
pf_cleanup() {
  [ -z "$pf_ns" ] && return 0
  if [ -n "$pf_created_ns" ]; then
    oc delete namespace "$pf_created_ns" --wait=false >/dev/null 2>&1
  else
    oc -n "$pf_ns" delete pods -l "$pf_label" --wait=false >/dev/null 2>&1
  fi
}
trap pf_cleanup EXIT

pf_manifest() { # name image pull-secret-names...
  pm_name="$1"; pm_img="$2"; shift 2
  cat <<EOP
apiVersion: v1
kind: Pod
metadata:
  name: $pm_name
  labels:
    app.kubernetes.io/part-of: dra-gpu-portal
    dra-gpu-portal/preflight: "true"
spec:
  restartPolicy: Never
  activeDeadlineSeconds: $((pull_timeout + 60))
  automountServiceAccountToken: false
EOP
  if [ $# -gt 0 ]; then
    echo "  imagePullSecrets:"
    for pm_s in "$@"; do echo "  - name: $pm_s"; done
  fi
  cat <<EOP
  securityContext:
    runAsNonRoot: true
    seccompProfile:
      type: RuntimeDefault
  containers:
  - name: pull
    image: $pm_img
    imagePullPolicy: Always
    command: ["/preflight-no-such-command"]
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities:
        drop: ["ALL"]
    resources:
      requests: {cpu: 1m, memory: 4Mi}
      limits: {cpu: 10m, memory: 16Mi}
EOP
}

# Prints "pass", "fail <message>" or "wait" for a Pod.
pf_state() {
  ps_out="$(oc -n "$pf_ns" get pod "$1" -o 'jsonpath={.status.containerStatuses[0].state.waiting.reason}|{.status.containerStatuses[0].state.running.startedAt}|{.status.containerStatuses[0].state.terminated.reason}|{.status.containerStatuses[0].state.waiting.message}' 2>/dev/null)" || { echo wait; return; }
  ps_wait="${ps_out%%|*}"; ps_rest="${ps_out#*|}"
  ps_run="${ps_rest%%|*}"; ps_rest="${ps_rest#*|}"
  ps_term="${ps_rest%%|*}"; ps_msg="${ps_rest#*|}"
  if [ -n "$ps_run" ] || [ -n "$ps_term" ]; then echo pass; return; fi
  case "$ps_wait" in
    ErrImagePull|ImagePullBackOff|InvalidImageName|ErrImageNeverPull|RegistryUnavailable) echo "fail $ps_wait: $ps_msg" ;;
    ""|ContainerCreating|PodInitializing) echo wait ;;
    *) echo pass ;;
  esac
}

if [ "$skip_pull" -eq 1 ]; then
  warn "image pull check skipped (--skip-pull-check): not verified that the cluster can pull the images"
elif [ -z "${images:-}" ]; then
  warn "image pull check skipped: no images to test"
else
  pf_ns="$(printf '%s\n' "${rendered:-}" | awk '
    /^kind: Namespace$/ {k=1; next}
    k && /^  name:/ {print $2; exit}')"
  pf_secrets="$(printf '%s\n' "$rendered" | awk '
    /^[[:space:]]*imagePullSecrets:/ {s=1; next}
    s && /^[[:space:]]*-[[:space:]]*name:/ {print $NF; next}
    {s=0}' | tr -d '"' | sort -u | tr '\n' ' ')"
  pf_ns_exists=0
  if [ -n "$pf_ns" ] && oc get namespace "$pf_ns" >/dev/null 2>&1; then pf_ns_exists=1; fi
  if [ "$pf_ns_exists" -eq 0 ]; then
    pf_created_ns="dra-gpu-portal-preflight-$$"
    pf_target="$pf_created_ns"
  else
    pf_target="$pf_ns"
  fi
  if [ "$pf_ns_exists" -eq 0 ] && [ -n "$pf_secrets" ]; then
    warn "the overlay names pull secrets ($pf_secrets) that cannot exist before the install: images needing them may fail the pull check"
    pf_secrets=""
  fi
  if [ "$print_only" -eq 1 ]; then
    echo "      --print: nothing is created. Per image, preflight would run (timeout ${pull_timeout}s each):"
    [ "$pf_ns_exists" -eq 0 ] && echo "      oc create namespace $pf_created_ns   # label app.kubernetes.io/part-of=dra-gpu-portal, $pf_label"
    n=0
    while IFS= read -r img; do
      n=$((n + 1))
      echo "      oc -n $pf_target create -f - <<< Pod pf-$n (imagePullPolicy Always, restricted, no-op command) image=$img${pf_secrets:+ pullSecrets=$pf_secrets}"
      echo "      oc -n $pf_target get pod pf-$n -o jsonpath=<container state>   # until pulled or ErrImagePull/ImagePullBackOff"
    done <<EOT
$images
EOT
    if [ "$pf_ns_exists" -eq 0 ]; then
      echo "      oc delete namespace $pf_created_ns   # on exit"
    else
      echo "      oc -n $pf_target delete pods -l $pf_label   # on exit"
    fi
    pf_ns=""; pf_created_ns=""
    pass "image pull check: commands shown, nothing created"
  else
    pf_ok=1
    if [ "$pf_ns_exists" -eq 1 ]; then
      [ "$(oc auth can-i create pods -n "$pf_target" 2>/dev/null)" = "yes" ] || pf_ok=0
    else
      [ "$(oc auth can-i create namespaces 2>/dev/null)" = "yes" ] || pf_ok=0
    fi
    if [ "$pf_ok" -eq 0 ]; then
      fail "image pull check: not allowed to create pods in $pf_target (or namespaces); grant it or pass --skip-pull-check"
      pf_ns=""
    else
      if [ "$pf_ns_exists" -eq 0 ]; then
        pf_ns="$pf_created_ns"
        if ! { oc create namespace "$pf_ns" >/dev/null 2>&1 &&
          oc label namespace "$pf_ns" app.kubernetes.io/part-of=dra-gpu-portal dra-gpu-portal/preflight=true --overwrite >/dev/null 2>&1; }; then
          fail "image pull check: cannot create the temporary namespace $pf_ns"
          pf_ok=0
        fi
      else
        pf_ns="$pf_target"
      fi
    fi
    if [ "$pf_ok" -eq 1 ]; then
      n=0
      while IFS= read -r img; do
        n=$((n + 1))
        # shellcheck disable=SC2086
        if ! pf_manifest "pf-$n" "$img" $pf_secrets | oc -n "$pf_ns" create -f - >/dev/null 2>&1; then
          fail "image pull check: cannot create the test Pod for $img"
        fi
      done <<EOT
$images
EOT
      n=0
      while IFS= read -r img; do
        n=$((n + 1))
        deadline=$(( $(date +%s) + pull_timeout ))
        res="wait"
        while :; do
          res="$(pf_state "pf-$n")"
          [ "$res" != "wait" ] && break
          [ "$(date +%s)" -ge "$deadline" ] && break
          sleep 3
        done
        case "$res" in
          pass) pass "cluster pulled $img" ;;
          fail*) fail "cluster cannot pull $img: ${res#fail }" ;;
          *) fail "cluster did not pull $img within ${pull_timeout}s" ;;
        esac
      done <<EOT
$images
EOT
    fi
  fi
fi

# 8. The installer's permissions.
for what in "create clusterrole" "create validatingadmissionpolicy" \
  "create oauthclient" "create customresourcedefinition"; do
  # shellcheck disable=SC2086
  if [ "$(oc auth can-i $what 2>/dev/null)" = "yes" ]; then
    pass "permission: $what"
  else
    fail "missing permission: $what"
  fi
done

# 9. The namespace does not already hold a conflicting install.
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

# 10. A portal administrator: a ClusterRoleBinding to gaas-admin with a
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

# 11. The platform monitoring stack, which scrapes the controller and the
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

# 12. Who may write monitoring objects in the namespace. The label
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

# 13. Route admission of the routers. An IngressController with
# spec.routeAdmission.namespaceOwnership InterNamespaceAllowed lets a Route
# of another namespace claim a longer path under the portal's host, such as
# /oauth/callback, and receive the OAuth redirects; install.sh and the
# operator then refuse to write the redirect URI.
if ! ics="$(oc -n openshift-ingress-operator get ingresscontrollers -o 'jsonpath={range .items[*]}{.metadata.name}{"="}{.spec.routeAdmission.namespaceOwnership}{"\n"}{end}' 2>/dev/null)"; then
  warn "cannot list the IngressControllers of openshift-ingress-operator to check their route admission"
else
  shared="$(printf '%s\n' "$ics" | tr -d '\r' | awk -F= 'NF == 2 && $2 != "" && $2 != "Strict" {print $1 "=" $2}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
  if [ -n "$shared" ]; then
    warn "IngressControllers that let Routes of other namespaces claim a host (namespaceOwnership: $shared): the portal's Route must be admitted only by routers with Strict, or install.sh and the operator refuse to write the OAuth redirect URI"
  else
    pass "every IngressController keeps a host to one namespace (routeAdmission.namespaceOwnership Strict)"
  fi
fi

# 14. Every DeviceClass of a pool's driver is a pool. The write protection
# covers the pools only (--pools, and the policies' pools literals), so a
# DeviceClass outside them that selects the same driver's devices (the
# NVIDIA DRA driver ships gpu.nvidia.com and mig.nvidia.com) lets anyone
# with edit in a namespace claim a GPU with no quota, expiry or portal. The
# rule is that of internal/pools (Bypassing), which the operator applies
# and the controller warns with: the drivers are those the pools' classes
# select (the first selector that compares device.driver with a string
# literal, else the class name); a class that is not a pool bypasses when
# one of its selectors names such a driver as a string literal or as the
# domain of a qualified name ("<driver>/..."), or when it has no selector
# at all (it selects every device). A string match, like the Go code.
pc_awk="$(cat <<'AWK'
function driver(c,   j, e, off, s, pre, lit) {
  for (j = 1; j <= nsel[c]; j++) {
    e = expr[c, j]; off = 0
    while (match(substr(e, off + 1), re)) {
      s = off + RSTART
      pre = (s > 1) ? substr(e, s - 1, 1) : ""
      if (pre == "" || pre !~ /[A-Za-z0-9_.]/) {
        lit = substr(e, s, RLENGTH)
        sub(/^device\.driver[ \t\n\f\r]*==[ \t\n\f\r]*/, "", lit)
        return substr(lit, 2, length(lit) - 2)
      }
      off = s
    }
  }
  return name[c]
}
function mentions(e, d) {
  return index(e, dq d dq) || index(e, dq d "/") || index(e, q d q) || index(e, q d "/")
}
BEGIN {
  q = sprintf("%c", 39); dq = "\""
  re = "device\\.driver[ \t\n\f\r]*==[ \t\n\f\r]*(" dq "[^" dq "\\\\]+" dq "|" q "[^" q "\\\\]+" q ")"
  np = split(pools, pl, ",")
  for (i = 1; i <= np; i++) ispool[pl[i]] = 1
  nc = 0
}
/^@@class / { nc++; name[nc] = substr($0, 9); nsel[nc] = 0; next }
/^@@sel$/ && nc > 0 { nsel[nc]++; k = nc SUBSEP nsel[nc]; expr[k] = ""; started[k] = 0; next }
nc > 0 && nsel[nc] > 0 {
  k = nc SUBSEP nsel[nc]
  expr[k] = started[k] ? expr[k] "\n" $0 : $0
  started[k] = 1
}
END {
  for (c = 1; c <= nc; c++) if (name[c] in ispool) { drv[driver(c)] = 1; found[name[c]] = 1 }
  for (i = 1; i <= np; i++) if (!(pl[i] in found)) print "@@missing " pl[i]
  for (c = 1; c <= nc; c++) {
    if (name[c] in ispool) continue
    ne = 0
    for (j = 1; j <= nsel[c]; j++) if (expr[c, j] != "") ne++
    hit = ""
    for (d in drv) {
      m = (ne == 0)
      for (j = 1; !m && j <= nsel[c]; j++) if (expr[c, j] != "" && mentions(expr[c, j], d)) m = 1
      if (m) hit = hit (hit == "" ? "" : ", ") d
    }
    if (hit != "") print name[c] " (driver " hit ")"
  }
}
AWK
)"
if [ "$dra_ok" -ne 1 ]; then
  warn "DeviceClasses of the pools' drivers not checked (DRA API not served)"
elif [ -z "$rendered" ]; then
  warn "DeviceClasses of the pools' drivers not checked (the overlay does not build)"
else
  pc_pools="$(printf '%s\n' "$rendered" | sed -n 's/^[[:space:]]*-[[:space:]]*"\{0,1\}--pools=\([^"]*\)"\{0,1\}[[:space:]]*$/\1/p' |
    tr ',' '\n' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' | awk 'NF' | sort -u | tr '\n' ',' | sed 's/,$//')"
  if [ -z "$pc_pools" ]; then
    fail "cannot read --pools from the rendered overlay to check the DeviceClasses of the pools' drivers"
  elif ! pc_list="$(oc get deviceclasses.resource.k8s.io -o 'jsonpath={range .items[*]}{"@@class "}{.metadata.name}{"\n"}{range .spec.selectors[*]}{"@@sel\n"}{.cel.expression}{"\n"}{end}{end}' 2>/dev/null)"; then
    fail "cannot list the DeviceClasses to check that every class of a pool's driver is a pool"
  else
    pc_out="$(printf '%s\n' "$pc_list" | tr -d '\r' | awk -v pools="$pc_pools" "$pc_awk")"
    pc_missing="$(printf '%s\n' "$pc_out" | sed -n 's/^@@missing //p' | tr '\n' ' ' | sed 's/ $//')"
    pc_bad="$(printf '%s\n' "$pc_out" | grep -v '^@@missing ' | awk 'NF' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
    [ -n "$pc_missing" ] && warn "pools without a DeviceClass ($pc_missing): the classes of their drivers cannot be checked until the driver creates them; run preflight again then"
    if [ -n "$pc_bad" ]; then
      fail "DeviceClasses that select a pool driver's devices but are not pools: $pc_bad. Claims through them bypass the GPU portal's write protection, quotas and expiry: list them as pools (--pools of the controller and the portal, the policies' pools literals and the parameter ConfigMap) or disable them in the driver's installation"
    else
      pass "every DeviceClass that selects a pool driver's devices is a pool (pools: $pc_pools)"
    fi
  fi
fi

echo "Result: $fails failed, $warns warnings"
[ "$fails" -eq 0 ]
