#!/usr/bin/env bash
# preflight.sh - checks before installing OpenGPUaaS.
#
# Usage: scripts/preflight.sh [--print] [--skip-pull-check] [--pull-timeout SECONDS] [--check namespace-writers] <overlay dir>
#        scripts/preflight.sh --check sharing|mig-mode --dump FILE
#
# Prints one line per check (PASS, WARN or FAIL, then a short reason) and
# exits non-zero when any check fails. Apart from the image pull check it
# is read-only: it only runs "oc get", "oc api-resources", "oc auth can-i",
# "oc whoami", "oc kustomize" (which renders locally), "oc adm policy
# who-can" and "oc create" of a ResourceAccessReview (reviews store
# nothing), and, when the
# overlay sets --activity-source=prometheus, one query of the Thanos querier
# with curl (check 19), only when every router keeps a host to one namespace.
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
#   --check namespace-writers  run only check 16 (who can change namespaces, and
#                        that nobody is bound to the roles of the portal's
#                        tokens); the overlay dir is then optional (it names
#                        the team keys)
#   --check sharing --dump FILE  run only check 17 (the sharing policy) on a dump
#                        instead of the cluster: the lines the check reads
#                        (see check_sharing), for a test; nothing is read from
#                        the cluster or an overlay
#   --check mig-mode --dump FILE  run only check 18 (the MIG mode) on a dump
#                        in the same way (see check_mig_mode)
#   --check empty-slices  run only check 22 (a ResourceSlice with no device)
#   --check device-plugin [overlay dir]  run only check 23 (device-plugin GPUs
#                        on the nodes that publish a ResourceSlice of any
#                        driver; the full run looks at the pool drivers' nodes
#                        only), with the overlay's devicePluginResourceNames,
#                        or the NVIDIA defaults without an overlay
#   --check policy-params  run only check 24 (the parameter ConfigMap of
#                        gpureservation-policy, once that policy is bound);
#                        no overlay, so it also serves the operator's install
#   --check openshift-ai <overlay dir>  run only check 25 (the OpenShift AI
#                        option: OpenShift AI on the cluster, and the names the
#                        option's objects carry)
# Environment:
#   PREFLIGHT_ACKNOWLEDGED_CLASSES  comma-separated DeviceClass names that
#     check 14 does not report: classes outside the pools an administrator
#     knows cannot select a pool driver's devices (another vendor's class,
#     for instance). The operator's equivalent is
#     spec.acknowledgedDeviceClasses.
#   PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS  comma-separated user:x, group:x,
#     serviceaccount:ns/name that check 16 does not report: trusted
#     provisioning identities. Check 16 only asks (oc adm policy who-can makes
#     ResourceAccessReviews, which store nothing).
#   PREFLIGHT_ALLOW_SIMULATED=1  lets check 19 pass an overlay that sets
#     --activity-source=simulated (deploy/components/sim-activity), for a
#     development cluster only: anyone who may edit the application namespace
#     can fake its GPU activity.
#   PREFLIGHT_INSTALLING=1  set by install.sh: check 24 warns instead of
#     failing on a missing parameter ConfigMap, which that install re-creates.
# Needs only oc (and bash and awk), logged in to the target cluster; check
# 19 also uses curl when it is installed.

set -u

print_only=0
skip_pull=0
pull_timeout=120
only=""
sh_dump=""
while [ $# -gt 0 ]; do
  case "$1" in
    --print) print_only=1; shift ;;
    --skip-pull-check) skip_pull=1; shift ;;
    --check)
      case "${2:-}" in namespace-writers|sharing|mig-mode|empty-slices|device-plugin|policy-params|openshift-ai) ;; *) echo "usage: --check namespace-writers|sharing|mig-mode|empty-slices|device-plugin|policy-params|openshift-ai" >&2; exit 2 ;; esac
      only="$2"; shift 2 ;;
    --dump)
      [ -n "${2:-}" ] && [ -f "$2" ] || { echo "usage: --dump needs a file" >&2; exit 2; }
      sh_dump="$2"; shift 2 ;;
    --pull-timeout)
      case "${2:-}" in ''|*[!0-9]*) echo "usage: --pull-timeout needs a number of seconds" >&2; exit 2 ;; esac
      pull_timeout="$2"; shift 2 ;;
    --*) echo "unknown option: $1" >&2; exit 2 ;;
    *) break ;;
  esac
done
if { [ -z "$only" ] || [ "$only" = openshift-ai ]; } && [ $# -ne 1 ] || [ $# -gt 1 ] || { [ $# -eq 1 ] && [ ! -d "$1" ]; }; then
  echo "usage: $0 [--print] [--skip-pull-check] [--pull-timeout SECONDS] [--check namespace-writers|sharing|mig-mode|empty-slices|device-plugin|policy-params|openshift-ai] <overlay dir>" >&2
  exit 2
fi
mm_dumped=0
case "$only" in sharing|mig-mode) mm_dumped=1 ;; esac
if { [ "$mm_dumped" -eq 1 ] && [ -z "$sh_dump" ]; } || { [ -n "$sh_dump" ] && [ "$mm_dumped" -ne 1 ]; }; then
  echo "usage: --check sharing|mig-mode needs --dump FILE, and --dump only goes with one of them (checks 17 and 18 run in every full run)" >&2
  exit 2
fi
overlay="${1:-}"
trap 'exit 130' INT TERM

fails=0
warns=0
pass() { printf 'PASS  %s\n' "$1"; }
warn() { printf 'WARN  %s\n' "$1"; warns=$((warns + 1)); }
fail() { printf 'FAIL  %s\n' "$1"; fails=$((fails + 1)); }
# normalise_list "a, b,a": the acknowledgement lists of checks 14 and 16 as sorted unique comma-separated items.
normalise_list() { printf '%s\n' "$1" | tr ',' '\n' | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' | awk 'NF' | sort -u | tr '\n' ',' | sed 's/,$//'; }

# 1. oc present and logged in (not for a dump of check 17, which reads nothing from the cluster).
if [ -z "$sh_dump" ]; then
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
fi

# Note (decision 48): update on the claim and template admission policies is
# the break-glass that lets an identity update and delete a stuck GPU claim or
# template; check 16, like the others, assumes it stays with cluster
# administrators (who could disable the policies anyway) and does not ask.
# 16. Who can change namespaces (defined here, run last, or alone with
# --check namespace-writers). The team label decides GPU access, so whoever
# can create, update or patch namespaces can move a namespace into another
# team. "oc adm policy who-can" creates a ResourceAccessReview, which stores
# nothing: the check stays read-only. It reads who can create, update and
# patch namespaces cluster-wide, and update and patch in every namespace that
# is not a platform namespace (a RoleBinding in N can grant patch on the
# Namespace N), update and patch through namespaces/status and update through
# namespaces/finalize as well, and drops, by rule: the cluster administrators (who can
# escalate clusterroles, and system:masters); system:* identities other than
# ServiceAccounts; ServiceAccounts of a system namespace by the rule of
# internal/sysns that every policy of the project uses (default, openshift,
# openshift-*, kube-*), except openshift-operators, where third parties
# install. (The release annotation include.release.openshift.io is not used:
# it is missing from openshift-infra and present on openshift-operators.)
# system:authenticated, system:unauthenticated,
# system:anonymous and system:serviceaccounts are never dropped or
# acknowledged. PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS (comma-separated
# user:x, group:x, serviceaccount:ns/name) lists trusted provisioning
# identities. Then the self-provisioned project template: a team or
# organisation label set from a ${...} parameter FAILs, a constant WARNs; the
# level label (levelLabel) set from a parameter FAILs, set to the first level
# (levels) PASSes, to another constant WARNs.
# The keys come from the params ConfigMap of the rendered overlay (teamLabel,
# organisationLabel) when it has them, else opengpuaas.io/team.
# nw_json_awk reads the JSON of who-can; nw_filter_awk is the filter, tested
# against fixtures by internal/pools/preflight_writers_test.go; nw_label_awk
# lists the labels of the template's Project as key and value.
IFS= read -r -d '' nw_json_awk <<'AWK' || true
# shortcut: names with escaped quotes are read raw; a user or group name has none.
{ s = s $0 }
END {
  while (match(s, /"([^"\\]|\\.)*"|\[|\]/)) {
    tok = substr(s, RSTART, RLENGTH); s = substr(s, RSTART + RLENGTH)
    if (tok == "[") mode = (prev == "\"users\"") ? "user" : (prev == "\"groups\"") ? "group" : ""
    else if (tok == "]") mode = ""
    else if (mode != "") print "@@who", verb, scope, mode, substr(tok, 2, length(tok) - 2)
    else prev = tok
  }
}
AWK
IFS= read -r -d '' nw_filter_awk <<'AWK' || true
# Input: "@@ns name", "@@admin kind name", "@@who verb scope kind name"
# (scope - is cluster-wide). Output for @@ns: "@@other name" for a namespace
# that is not a platform namespace; else "@@report ..." lines, "@@ignored
# <platform ServiceAccounts> <component identities> <product>", "@@acknowledged ...",
# "@@ackline key,key" with the reported subjects that may be acknowledged,
# in the form of PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS (names of the safe
# charset [A-Za-z0-9:._/@-] only), and "@@ackskip ..." the others.
# expect (comma-separated "key verb scope", key as in ack) drops that one
# right of that one subject in that one scope, uncounted: the expected rights
# of check 12b (decision 52).
# The project's system-namespace rule (internal/sysns), with one named
# exception: third parties install into openshift-operators.
function isplat(ns) {
  if (ns == "openshift-operators") return 0
  return ns == "default" || ns == "openshift" || ns ~ /^openshift-/ || ns ~ /^kube-/
}
function classify(kind, name,   p, ns) {
  cres = "report"
  if (kind == "user" && name ~ /^system:serviceaccount:[^:]+:[^:]+$/) {
    split(name, p, ":"); ns = p[3]
    ckey = "serviceaccount:" ns "/" p[4]; cdisp = "serviceaccount " ns "/" p[4]
    # The product's own operator is cluster-admin-equivalent by design. Only this
    # exact namespace and name, those the OLM guide installs it as
    # (docs/install.md, "Install through OLM"): a tenant cannot bind cluster
    # rights to a lookalike.
    if (ns == "opengpuaas-operator" && p[4] == "opengpuaas-operator") cres = "product"
    else if (isplat(ns)) cres = "platform"
    return
  }
  ckey = kind ":" name; cdisp = kind " " name
  if (name == "system:authenticated" || name == "system:unauthenticated" || name == "system:anonymous" || name == "system:serviceaccounts") { cres = "never"; return }
  if (kind == "group" && name ~ /^system:serviceaccounts:[^:]+$/) { if (isplat(substr(name, 24))) cres = "platform"; return }
  if (name ~ /^system:serviceaccount/) return
  if (name ~ /^system:/) cres = "component"
}
BEGIN {
  n = split(ack, al, ","); for (i = 1; i <= n; i++) isack[al[i]] = 1
  n = split(expect, el, ","); for (i = 1; i <= n; i++) isexp[el[i]] = 1
}
$1 == "@@ns" { if (!isplat($2)) print "@@other " $2; next }
# A user or group name is free text (spaces included): the name is the rest of the line.
$1 == "@@admin" { nm = $0; sub(/^@@admin [^ ]+ /, "", nm); adm[$2 SUBSEP nm] = 1; next }
$1 == "@@who" { nr++; verb[nr] = $2; scope[nr] = $3; kind[nr] = $4; nm = $0; sub(/^@@who [^ ]+ [^ ]+ [^ ]+ /, "", nm); name[nr] = nm }
END {
  for (i = 1; i <= nr; i++) {
    classify(kind[i], name[i])
    # The never-rule comes before the administrators: an administrator entry for
    # these identities must not hide them.
    if (cres != "never" && (kind[i] SUBSEP name[i]) in adm) continue
    if ((ckey " " verb[i] " " scope[i]) in isexp) continue
    if (cres == "platform") { if (!(ckey in seen)) { seen[ckey] = 1; np++ }; continue }
    if (cres == "product") { if (!(ckey in seen)) { seen[ckey] = 1; npr++ }; continue }
    if (cres == "component") { if (!(ckey in seen)) { seen[ckey] = 1; nc++ }; continue }
    if (cres == "report" && (ckey in isack)) { if (!(ckey in acked)) { acked[ckey] = 1; al2 = al2 (al2 == "" ? "" : ", ") cdisp }; continue }
    # Offered for pasting only in a safe charset: a name is free text, and a
    # comma would split one key into two acknowledgments.
    if (cres == "report" && !(ckey in inline)) {
      inline[ckey] = 1
      if (ckey ~ /^[A-Za-z0-9:._\/@-]+$/) ackl = ackl (ackl == "" ? "" : ",") ckey
      else acks = acks (acks == "" ? "" : ", ") cdisp
    }
    sv = ckey SUBSEP verb[i]
    if (!(sv in disp)) { disp[sv] = cdisp; order[++no] = sv; vb[sv] = verb[i] }
    if (scope[i] == "-") cw[sv] = 1
    else { nn[sv]++; if (nn[sv] <= 3) nl[sv] = nl[sv] (nn[sv] > 1 ? ", " : "") scope[i] }
  }
  for (i = 1; i <= no; i++) {
    sv = order[i]
    if (sv in cw) where = "cluster-wide"
    else if (nn[sv] == 1) where = "namespace " nl[sv]
    else where = "namespaces " nl[sv] (nn[sv] > 3 ? " and " nn[sv] - 3 " more" : "")
    print "@@report " disp[sv] " (" vb[sv] ", " where ")"
  }
  print "@@ignored " np + 0, nc + 0, npr + 0
  if (al2 != "") print "@@acknowledged " al2
  if (ackl != "") print "@@ackline " ackl
  if (acks != "") print "@@ackskip " acks
}
AWK
IFS= read -r -d '' nw_label_awk <<'AWK' || true
{ s = s $0 }
END {
  while (match(s, /"([^"\\]|\\.)*"/)) {
    tok = substr(s, RSTART + 1, RLENGTH - 2); s = substr(s, RSTART + RLENGTH)
    if (key == "") key = tok; else { print key "\t" tok; key = "" }
  }
}
AWK

nw_whocan() { # verb scope resource[/subresource] tag [admin]: runs in the background; writes the answer as @@who (or @@admin) lines, or one @@error line, to $nw_dir/o<tag>
  # A subresource goes in --subresource: "pods/exec" as the resource would name a resource "pods/exec".
  # The answer's verb names the subresource: "update:namespaces/finalize".
  nw_sub=""
  nw_verb="$1"
  nw_cmd="oc adm policy who-can $1 $3 (scope $2)"
  case "$3" in */*) nw_sub="--subresource=${3#*/}"; nw_verb="$1:$3" ;; esac
  case "$2 $3" in
    "- users" | "- groups" | "- systemusers" | "- systemgroups" | "- "*.user.openshift.io)
      # Impersonation (decision 64): who-can resolves a bare name through
      # discovery to one group (user.openshift.io), while the API server
      # checks the core group and OpenShift's own roles name both. A
      # ResourceAccessReview names the group ("<name>.user.openshift.io" for
      # the second); oc create prints the answer, a review stores nothing.
      # Every field of the review's Action is sent, for a client-side schema
      # check that would want them.
      nw_g=""
      case "$3" in *.*) nw_g="${3#*.}" ;; esac
      nw_cmd="oc create -f - (ResourceAccessReview, $1 $3)"
      nw_o="$(printf '{"kind":"ResourceAccessReview","apiVersion":"authorization.openshift.io/v1","namespace":"","verb":"%s","resourceAPIGroup":"%s","resourceAPIVersion":"","resource":"%s","resourceName":"","path":"","isNonResourceURL":false}\n' "$1" "$nw_g" "${3%%.*}" |
        oc create -f - -o json 2>"$nw_dir/e$4")" ;;
    "- "*) nw_o="$(oc adm policy who-can "$1" "${3%%/*}" ${nw_sub:+"$nw_sub"} --all-namespaces -o json 2>"$nw_dir/e$4")" ;;
    *) nw_o="$(oc adm policy who-can "$1" "${3%%/*}" ${nw_sub:+"$nw_sub"} -n "$2" -o json 2>"$nw_dir/e$4")" ;;
  esac
  nw_rc=$?
  # stdout only is the answer: a warning on stderr must not reach the parser.
  if [ "$nw_rc" -ne 0 ] || { [ -z "$nw_o" ] && [ -s "$nw_dir/e$4" ]; }; then
    nw_m="$(head -n 1 "$nw_dir/e$4")"
    printf '@@error %s: %s\n' "$nw_cmd" "${nw_m:-exit status $nw_rc}" >"$nw_dir/o$4"
    return 0
  fi
  printf '%s\n' "$nw_o" | awk -v verb="$nw_verb" -v scope="$2" "$nw_json_awk" >"$nw_dir/o$4"
  if [ "${5:-}" = admin ]; then
    sed 's/^@@who [^ ]* [^ ]* /@@admin /' "$nw_dir/o$4" >"$nw_dir/a$4" && mv "$nw_dir/a$4" "$nw_dir/o$4"
  fi
  return 0
}
nw_n=0
nw_add() { # verb scope resource [admin]: starts the question, at most 8 at a time
  nw_n=$((nw_n + 1))
  nw_whocan "$1" "$2" "$3" "$(printf '%05d' "$nw_n")" "${4:-}" &
  [ $((nw_n % 8)) -eq 0 ] && wait
  return 0
}

# The two roles that limit a portal token are bound to nobody (decisions 24,
# 123): a binding would give the namespaces, or the pools, to whoever it names.
# Asked of all bindings, also when the role is not there: a binding outlives its
# role and works again after the next install, and the operator's
# pool-editor-binding-guard does not touch one that is older than itself.
check_token_roles() {
  if ! tr_out="$(oc get clusterrolebindings -o 'jsonpath={range .items[*]}{.roleRef.kind}{"\t"}{.roleRef.name}{"\t"}{.metadata.name}{"\t"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}' 2>&1)"; then
    fail "portal token roles: cannot list the ClusterRoleBindings: $(printf '%s' "$tr_out" | head -n 1)"
    return
  fi
  tr_hits="$(printf '%s\n' "$tr_out" | tr -d '\r' | awk -F '\t' '$1 == "ClusterRole" && ($2 == "opengpuaas-pool-editor" || $2 == "opengpuaas-namespace-labeler") {print $3 " binds " $2 " to" ($4 == "" ? " nobody yet" : $4)}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
  if [ -n "$tr_hits" ]; then
    fail "portal token roles: $tr_hits. These roles only limit the portal's tokens and must be bound to nobody: delete each of these bindings (oc delete clusterrolebinding <name>), then run this check again, also after the install"
  else
    pass "portal token roles: no ClusterRoleBinding of opengpuaas-pool-editor or opengpuaas-namespace-labeler"
  fi
}

check_namespace_writers() {
  nw_team="opengpuaas.io/team"
  nw_org=""
  if [ -n "$rendered" ]; then
    # The params ConfigMap is "data:" with "  teamLabel: <key>" and "  organisationLabel: <key>" (two or four spaces).
    nw_v="$(printf '%s\n' "$rendered" | tr -d '\r' | sed -n 's/^[[:space:]][[:space:]]*teamLabel:[[:space:]]*//p' | head -n 1 | tr -d "\"'")"
    [ -n "$nw_v" ] && nw_team="$nw_v"
    nw_org="$(printf '%s\n' "$rendered" | tr -d '\r' | sed -n 's/^[[:space:]][[:space:]]*organisationLabel:[[:space:]]*//p' | head -n 1 | tr -d "\"'")"
  fi
  # The level key and the first level (levelLabel and levels of the params
  # ConfigMap: a line with a value, so the CRD's schema is not read).
  nw_level="opengpuaas.io/level"
  nw_first="default"
  if [ -n "$rendered" ]; then
    nw_v="$(printf '%s\n' "$rendered" | tr -d '\r' | sed -n 's/^[[:space:]][[:space:]]*levelLabel:[[:space:]]*\(..*\)$/\1/p' | head -n 1 | tr -d "\"'")"
    [ -n "$nw_v" ] && nw_level="$nw_v"
    nw_v="$(printf '%s\n' "$rendered" | tr -d '\r' | sed -n 's/^[[:space:]][[:space:]]*levels:[[:space:]]*\(..*\)$/\1/p' | head -n 1 | tr -d "\"' ")"
    [ -n "$nw_v" ] && nw_first="${nw_v%%,*}"
  fi

  # The writers.
  nw_ack="$(normalise_list "${PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS:-}")"
  nw_badack="$(printf '%s\n' "$nw_ack" | tr ',' '\n' | awk 'NF && $0 !~ /^(user:.+|group:.+|serviceaccount:[^\/:]+\/[^\/:]+)$/')"
  if [ -n "$nw_badack" ]; then
    fail "PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS: $(printf '%s' "$nw_badack" | head -n 1) is not user:<name>, group:<name> or serviceaccount:<namespace>/<name>"
  elif ! nw_nsl="$(oc get namespaces -o 'jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}' 2>&1)"; then
    fail "namespace labels: cannot list the namespaces: $(printf '%s' "$nw_nsl" | head -n 1)"
  else
    # The namespaces that are not platform namespaces, by the filter's rule.
    nw_nsl="$(printf '%s\n' "$nw_nsl" | tr -d '\r' | awk 'NF {print "@@ns " $1}' | awk "$nw_filter_awk" | grep '^@@other ')"
    nw_dir="$(mktemp -d)"
    nw_n=0
    nw_add escalate - clusterroles.rbac.authorization.k8s.io admin
    nw_add create - namespaces
    # The status and finalize subresources too (decision 64): their update
    # strategies reset the spec or the status, not the labels. Finalize serves
    # update only.
    for nw_q in "update namespaces" "patch namespaces" "update namespaces/status" "patch namespaces/status" "update namespaces/finalize"; do
      nw_add "${nw_q% *}" - "${nw_q#* }"
      for nw_ns in $(printf '%s\n' "$nw_nsl" | sed -n 's/^@@other //p'); do
        nw_add "${nw_q% *}" "$nw_ns" "${nw_q#* }"
      done
    done
    wait
    # Answers in the order the questions were asked, whatever finished first.
    nw_in="@@admin group system:masters
$(cat "$nw_dir"/o*)"
    nw_err="$(printf '%s\n' "$nw_in" | sed -n 's/^@@error //p' | head -n 1)"
    rm -rf "$nw_dir"
    if [ -n "$nw_err" ]; then
      fail "namespace labels: cannot ask who can change namespaces (needs a cluster administrator): $nw_err"
    else
      nw_out="$(printf '%s\n' "$nw_in" | tr -d '\r' | LC_ALL=C awk -v ack="$nw_ack" "$nw_filter_awk")"
      nw_rep="$(printf '%s\n' "$nw_out" | sed -n 's/^@@report //p' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
      nw_ign="$(printf '%s\n' "$nw_out" | sed -n 's/^@@ignored //p')"
      nw_acked="$(printf '%s\n' "$nw_out" | sed -n 's/^@@acknowledged //p')"
      nw_ackl="$(printf '%s\n' "$nw_out" | sed -n 's/^@@ackline //p')"
      if [ -n "$nw_rep" ]; then
        # The exact setting that acknowledges every subject reported that may be acknowledged, the earlier ones kept.
        # Single-quoted for pasting (security review M3): the names come from RBAC subjects, free text.
        nw_hint=""
        nw_v="$(printf '%s' "${nw_ack:+$nw_ack,}$nw_ackl" | sed "s/'/'\\\\''/g")"
        [ -n "$nw_ackl" ] && nw_hint=". If they are trusted provisioning identities (a platform operator such as the NVIDIA GPU Operator's serviceaccount nvidia-gpu-operator/gpu-operator), run the preflight again with PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS='$nw_v' (docs/install.md, \"Preflight\")"
        nw_skip="$(printf '%s\n' "$nw_out" | sed -n 's/^@@ackskip //p')"
        [ -n "$nw_skip" ] && nw_hint="$nw_hint. Not offered for acknowledgment, their names have unusual characters: $nw_skip"
        fail "namespace labels: subjects other than cluster administrators can change namespaces, so they could move a namespace into another team, or label it resource.kubernetes.io/admin-access and so give its users admin access to every device of a protected class: $nw_rep. Remove the right, or list a trusted provisioning identity in PREFLIGHT_ACKNOWLEDGED_NAMESPACE_WRITERS (an acknowledged identity is trusted with both)$nw_hint"
      else
        nw_ign_p="${nw_ign%% *}"; nw_ign_r="${nw_ign#* }"
        pass "namespace labels: only cluster administrators and platform components can create, update or patch namespaces, their status and finalize subresources included (ignored: $nw_ign_p platform ServiceAccounts, ${nw_ign_r% *} component identities, product: ${nw_ign_r#* }; acknowledged: ${nw_acked:-none})"
      fi
    fi
  fi

  # The fence of the portal's tokens (decision 24), live: once the labeler
  # role is installed, every portal token carries its scope, and only
  # namespace-label-fence (policy, and a binding to it that denies) limits
  # such a token to three labels. Before the install there is nothing to check.
  if ! nw_role="$(oc get clusterrole opengpuaas-namespace-labeler --ignore-not-found -o name 2>&1)"; then
    fail "namespace labels: cannot read the ClusterRole opengpuaas-namespace-labeler: $(printf '%s' "$nw_role" | head -n 1)"
  elif [ -z "$nw_role" ]; then
    pass "namespace labels: the portal's labeler role is not installed yet, so no portal token carries its scope (namespace-label-fence is checked once it is)"
  elif ! nw_fp="$(oc get validatingadmissionpolicy namespace-label-fence --ignore-not-found -o 'jsonpath={.metadata.name}' 2>&1)" ||
    ! nw_fb="$(oc get validatingadmissionpolicybinding namespace-label-fence --ignore-not-found -o 'jsonpath={.spec.policyName} {.spec.validationActions}' 2>&1)"; then
    fail "namespace labels: cannot read namespace-label-fence: $(printf '%s\n%s' "${nw_fp:-}" "${nw_fb:-}" | head -n 1)"
  elif [ "$nw_fp" != namespace-label-fence ] || [ "${nw_fb%% *}" != namespace-label-fence ] || ! printf '%s' "$nw_fb" | grep -q '"Deny"'; then
    fail "namespace labels: the labeler role is installed but namespace-label-fence is missing, or its binding does not deny with it: a portal token could change any field of a namespace its user may patch. Apply deploy/base/policies/namespace-label-fence.yaml (the operator applies it)"
  else
    pass "namespace labels: namespace-label-fence and its denying binding are in place for the portal's labeler tokens"
  fi

  # The self-provisioned project template.
  if ! nw_tpl="$(oc get projects.config.openshift.io cluster -o 'jsonpath={.spec.projectRequestTemplate.name}' 2>&1)"; then
    fail "namespace labels: cannot read the project configuration (projects.config.openshift.io cluster): $(printf '%s' "$nw_tpl" | head -n 1)"
  elif [ -z "$nw_tpl" ]; then
    pass "namespace labels: no project request template, so self-provisioned projects carry no team label"
  elif ! nw_lab="$(oc -n openshift-config get templates.template.openshift.io "$nw_tpl" -o 'jsonpath={.objects[?(@.kind=="Project")].metadata.labels}{"\n"}{.objects[?(@.kind=="Namespace")].metadata.labels}' 2>&1)"; then
    fail "namespace labels: cannot read the project request template $nw_tpl in openshift-config: $(printf '%s' "$nw_lab" | head -n 1)"
  else
    nw_pairs="$(printf '%s\n' "$nw_lab" | tr -d '\r' | awk "$nw_label_awk")"
    nw_bad=0
    # A key taken from request data is as bad as a value.
    nw_ik="$(printf '%s\n' "$nw_pairs" | awk -F '\t' 'index($1, "${") {print $1; exit}')"
    if [ -n "$nw_ik" ]; then
      fail "namespace labels: the project request template $nw_tpl sets a label key from a parameter ($nw_ik): a requester could choose the team"
      nw_bad=1
    fi
    for nw_k in "$nw_team" $nw_org; do
      nw_val="$(printf '%s\n' "$nw_pairs" | awk -F '\t' -v k="$nw_k" '$1 == k {print $2; found = 1; exit} END {if (!found) exit 1}')" || continue
      nw_bad=1
      case "$nw_val" in
        *\$\{*) fail "namespace labels: the project request template $nw_tpl sets $nw_k from $nw_val: a requester could choose the team" ;;
        *) warn "namespace labels: the project request template $nw_tpl sets $nw_k to $nw_val on every self-provisioned project: they all join that value" ;;
      esac
    done
    # Admin access (decision 48): Kubernetes allows a claim with admin
    # access only in a namespace labelled resource.kubernetes.io/admin-access,
    # and such a claim on a protected class passes the write protection. A
    # template that sets the label opens every self-provisioned project.
    if nw_val="$(printf '%s\n' "$nw_pairs" | awk -F '\t' '$1 == "resource.kubernetes.io/admin-access" {print $2; found = 1; exit} END {if (!found) exit 1}')"; then
      fail "namespace labels: the project request template $nw_tpl sets resource.kubernetes.io/admin-access to $nw_val: in every self-provisioned project, users could claim admin access to every device of a protected class (use, fill and observe GPUs other teams hold). Remove the label from the template"
    fi
    if [ "$nw_bad" -eq 0 ]; then pass "namespace labels: the project request template $nw_tpl sets neither $nw_team${nw_org:+ nor $nw_org}$([ -z "$rendered" ] && echo " (no rendered overlay: the default team key)")"; fi
    # The GPU service level: from a parameter a requester would choose it;
    # the first level is where every namespace starts; any other constant
    # puts every self-provisioned project above it.
    if nw_val="$(printf '%s\n' "$nw_pairs" | awk -F '\t' -v k="$nw_level" '$1 == k {print $2; found = 1; exit} END {if (!found) exit 1}')"; then
      case "$nw_val" in
        *\$\{*) fail "namespace labels: the project request template $nw_tpl sets $nw_level from $nw_val: a requester could choose the GPU service level" ;;
        "$nw_first") pass "namespace labels: the project request template $nw_tpl sets $nw_level to $nw_first: every self-provisioned project starts at level $nw_first" ;;
        *) warn "namespace labels: the project request template $nw_tpl sets $nw_level to $nw_val on every self-provisioned project, not the first level $nw_first: they all start above it" ;;
      esac
    fi
  fi
}

# 17. The sharing policy (decision 15: slices shared between teams are MIG
# slices only; time-slicing and MPS are never offered across teams). Two ways
# let two claims, possibly of two teams, get one device: a pool DeviceClass
# that carries a device configuration (config), and a device of a pool driver
# that the driver lets several requests allocate (allowMultipleAllocations,
# behind the DRAConsumableCapacity feature gate: a cluster without it has no
# such field, which passes). The controller's claims carry none (the claim
# policy), so the check reads only what the driver and the classes publish
# (Rule 2). It proves the state now; nothing is refused at run time, and a
# pool driver that starts publishing such a device later shows in the GPUPool
# condition SharingSafe, which uses the same rule (internal/inventory). The
# devices count over the driver, whatever class selects them, as the inventory
# counts them: the newest generation of each resource pool, a device named
# twice in it once (its first entry). A resource pool still being published
# (fewer slices than it states) is not told apart here; the inventory then
# reads nothing and the condition is not written.
# check_sharing reads one dump, written from the cluster or by hand:
#   @@pools a,b           the pool classes (the controller's --pools)
#   @@drivers d1,d2       the drivers they pin (check 14)
#   @@class NAME          each DeviceClass, then one @@config per configuration
#   @@slices              then, per ResourceSlice, @@slice DRIVER POOL GENERATION
#   @@dev NAME VALUE      and one per device, VALUE the allowMultipleAllocations or empty
# A Go test (internal/pools TestPreflightSharingParity) runs this program on
# the inventory's cases.
IFS= read -r -d '' sh_awk <<'AWK' || true
/^@@pools/ { np = split(substr($0, 9), pl, ","); next }
/^@@drivers/ { nd = split(substr($0, 11), dl, ","); for (i = 1; i <= nd; i++) isdrv[dl[i]] = 1; next }
/^@@class / { cls = substr($0, 9); next }
/^@@config$/ { cfg[cls] = 1; next }
/^@@slice / { drv = $2; rp = $3; gen = $4 + 0; k = drv SUBSEP rp; if (!(k in newest) || gen > newest[k]) newest[k] = gen; next }
/^@@dev / { nv++; vdrv[nv] = drv; vpool[nv] = rp; vgen[nv] = gen; vname[nv] = $2; vallow[nv] = $3; next }
END {
  for (i = 1; i <= nv; i++) {
    if (!(vdrv[i] in isdrv) || vgen[i] != newest[vdrv[i] SUBSEP vpool[i]]) continue
    k = vdrv[i] SUBSEP vpool[i] SUBSEP vname[i]
    if (k in seen) continue
    seen[k] = 1
    if (vallow[i] == "true") shared[vdrv[i]]++
  }
  for (i = 1; i <= np; i++) if (pl[i] in cfg) print "@@config " pl[i]
  for (i = 1; i <= nd; i++) if (shared[dl[i]] > 0) print "@@shared " dl[i] " " shared[dl[i]]
}
AWK

check_sharing() { # pools drivers: the live check; with $sh_dump the dump replaces the cluster and the arguments
  if [ -n "$sh_dump" ]; then
    sh_in="$(tr -d '\r' <"$sh_dump")"
  elif ! sh_cls="$(oc get deviceclasses.resource.k8s.io -o 'jsonpath={range .items[*]}{"@@class "}{.metadata.name}{"\n"}{range .spec.config[*]}{"@@config\n"}{end}{end}' 2>/dev/null)"; then
    fail "pool sharing: cannot list the DeviceClasses (oc get deviceclasses.resource.k8s.io failed)"
    return 0
  elif ! sh_sl="$(oc get resourceslices.resource.k8s.io -o 'jsonpath={range .items[*]}{"@@slice "}{.spec.driver}{" "}{.spec.pool.name}{" "}{.spec.pool.generation}{"\n"}{range .spec.devices[*]}{"@@dev "}{.name}{" "}{.allowMultipleAllocations}{"\n"}{end}{end}' 2>/dev/null)"; then
    fail "pool sharing: cannot list the ResourceSlices (oc get resourceslices.resource.k8s.io failed)"
    return 0
  else
    sh_in="$(printf '@@pools %s\n@@drivers %s\n%s\n@@slices\n%s\n' "$1" "$2" "$sh_cls" "$sh_sl" | tr -d '\r')"
  fi
  sh_out="$(printf '%s\n' "$sh_in" | LC_ALL=C awk "$sh_awk")"
  sh_pools="$(printf '%s\n' "$sh_in" | sed -n 's/^@@pools //p' | head -n 1)"
  sh_drivers="$(printf '%s\n' "$sh_in" | sed -n 's/^@@drivers //p' | head -n 1)"
  sh_cfg="$(printf '%s\n' "$sh_out" | sed -n 's/^@@config //p' | tr '\n' ' ' | sed 's/ $//; s/ /, /g')"
  sh_dev="$(printf '%s\n' "$sh_out" | sed -n 's/^@@shared //p' | awk 'NF == 2 {print "the driver " $1 " publishes " $2 ($2 == 1 ? " device that allows" : " devices that allow") " multiple allocations"}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
  sh_why=""
  [ -n "$sh_cfg" ] && sh_why="DeviceClasses with a device configuration: $sh_cfg"
  [ -n "$sh_dev" ] && sh_why="$sh_why${sh_why:+; }$sh_dev"
  if [ -n "$sh_why" ]; then
    fail "pool sharing: $sh_why. Slices shared between teams must be MIG slices only, and time-slicing or MPS is never offered across teams: remove the configuration from the pool classes, and fix the driver's configuration or stop listing every pool of that driver. Nothing is refused at run time; the GPUPool condition SharingSafe shows the same"
  elif [ -z "$sh_drivers" ]; then
    warn "pool sharing: no pool DeviceClass carries a device configuration, but the pool drivers are unknown (check 14), so the devices were not checked"
  else
    pass "pool sharing: no pool DeviceClass (${sh_pools:-none}) carries a device configuration and no device of the pool drivers (${sh_drivers:-none}) allows multiple allocations"
  fi
}

# 18. The MIG mode (decision 26): static MIG is the supported default, dynamic
# MIG a Technology Preview. What a pool driver publishes is detected by the
# rule of the controller (internal/inventory Detect), from the newest
# generation of each of its resource pools, every device of the driver:
# counters (a counter set, or a device that consumes one) are Dynamic; a
# device whose type attribute is "mig" is Static; both, or a whole GPU (type
# "gpu") beside MIG devices whose parent attribute names it (by any of its
# string attributes in the same resource pool, or by its card attribute), are
# Mixed; neither is None (whole GPUs, which fit either mode); a resource pool
# still being published is Unknown (not checked). FAIL: the overlay's migMode
# and a pool driver disagree (the controller would hold that pool's new
# reservations, MIGModeMismatch), any pool driver is Mixed, Dynamic without
# migTechnologyPreviewAcknowledged "true", Dynamic on OpenShift older than 5.0
# or Kubernetes older than 1.36. For Dynamic it lists the needs: the version,
# the DRAPartitionableDevices feature (read from the cluster's FeatureGate
# where readable) and the driver's alpha DynamicMIG gate, which it cannot read
# (a WARN). Check 2 stays "4.21 or later" for Static. A resource pool is
# still being published for some seconds after the driver's kubelet plugin
# restarts (a new MIG layout): the live check reads the slices again every 10
# seconds, up to PREFLIGHT_MIG_SETTLE_SECONDS (default 60, 0 for no wait),
# before it reports Unknown; a dump is read once.
# check_mig_mode reads check 17's dump, extended (written from the cluster or
# by hand):
#   @@drivers d1,d2           the pool drivers (check 14)
#   @@mig MODE ACK            the overlay's migMode and migTechnologyPreviewAcknowledged
#   @@attributes TYPE PARENT CARD  the controller's --type-attribute,
#                             --parent-attribute and --card-attribute ("-": unset)
#   @@version OPENSHIFT KUBERNETES  the versions ("-": unknown)
#   @@featuregates NAMES      the cluster FeatureGate's enabled gates, comma-separated ("-": unreadable)
#   @@slices                  then, per ResourceSlice:
#   @@slice DRIVER POOL GENERATION COUNT  and @@counters when it has a counter set,
#   @@dev NAME                per device, then @@consumes when it consumes counters
#   @@attr s|i KEY VALUE      and its string (s) and integer (i) attributes
# A Go test (internal/pools TestPreflightMIGModeParity) runs this program on
# the fixtures of Detect.
IFS= read -r -d '' mm_awk <<'AWK' || true
# attr(v, name): device v's string or integer attribute name, also qualified by the driver.
function attr(v, name,   k) {
  k = v SUBSEP name
  if (k in aval) return aval[k]
  if (index(name, "/") == 0) { k = v SUBSEP sdrv[dsl[v]] "/" name; if (k in aval) return aval[k] }
  return ""
}
/^@@drivers/ { nd = split(substr($0, 11), dl, ","); next }
/^@@attributes / { ta = ($2 == "-" ? "" : $2); pa = ($3 == "-" ? "" : $3); ca = ($4 == "-" ? "" : $4); next }
/^@@slice / { ns++; sdrv[ns] = $2; spool[ns] = $3; sgen[ns] = $4 + 0; scount[ns] = $5 + 0; next }
/^@@counters$/ { scnt[ns] = 1; next }
/^@@dev / { nv++; dsl[nv] = ns; next }
/^@@consumes$/ { dcons[nv] = 1; next }
/^@@attr [si] / {
  val = $0; sub(/^@@attr [si] [^ ]+ ?/, "", val)
  aval[nv SUBSEP $3] = val
  if ($2 == "s") strs[nv, ++nstr[nv]] = val
  next
}
END {
  if (ta == "") ta = "type"
  if (pa == "") pa = "parentUUID"
  for (i = 1; i <= ns; i++) { k = sdrv[i] SUBSEP spool[i]; if (!(k in newest) || sgen[i] > newest[k]) newest[k] = sgen[i] }
  for (i = 1; i <= ns; i++) { k = sdrv[i] SUBSEP spool[i]; if (sgen[i] == newest[k]) have[k]++ }
  for (i = 1; i <= ns; i++) {
    k = sdrv[i] SUBSEP spool[i]
    if (sgen[i] != newest[k]) continue
    if (scount[i] != have[k]) bad[sdrv[i]] = 1
    if (scnt[i]) cnt[sdrv[i]] = 1
  }
  for (v = 1; v <= nv; v++) {
    i = dsl[v]; d = sdrv[i]
    if (sgen[i] != newest[d SUBSEP spool[i]]) continue
    if (dcons[v]) { cnt[d] = 1; continue }
    t = attr(v, ta)
    if (t == "mig") {
      mig[d] = 1; p = attr(v, pa)
      if (p != "") { par[d, spool[i], p] = 1; bare[d, p] = 1 }
    } else if (t == "gpu") wdev[++nw] = v
  }
  for (w = 1; w <= nw; w++) {
    v = wdev[w]; i = dsl[v]; d = sdrv[i]
    if (ca != "" && ((d SUBSEP attr(v, ca)) in bare)) mixw[d] = 1
    for (j = 1; j <= nstr[v]; j++) if ((d SUBSEP spool[i] SUBSEP strs[v, j]) in par) mixw[d] = 1
  }
  for (j = 1; j <= nd; j++) {
    d = dl[j]
    if (d in bad) m = "Unknown"
    else if ((d in cnt) && (d in mig)) m = "Mixed"
    else if (d in cnt) m = "Dynamic"
    else if (!(d in mig)) m = "None"
    else if (d in mixw) m = "Mixed"
    else m = "Static"
    print "@@mode " d " " m
  }
}
AWK

# version_at_least V MAJOR MINOR: V (1.36.2, v1.36, 5.0.1) is MAJOR.MINOR or later.
version_at_least() {
  vl_v="${1#v}"; vl_maj="${vl_v%%.*}"; vl_rest="${vl_v#*.}"; vl_min="${vl_rest%%.*}"
  case "$vl_maj$vl_min" in *[!0-9]* | "") return 2 ;; esac
  [ "$vl_maj" -gt "$2" ] || { [ "$vl_maj" -eq "$2" ] && [ "$vl_min" -ge "$3" ]; }
}

check_mig_mode() { # drivers migMode ack typeattr parentattr cardattr: the live check; with $sh_dump the dump replaces the cluster and the arguments
  mm_waited=""
  if [ -n "$sh_dump" ]; then
    mm_in="$(tr -d '\r' <"$sh_dump")"
  else
    mm_settle="${PREFLIGHT_MIG_SETTLE_SECONDS:-60}"
    case "$mm_settle" in
      ''|*[!0-9]*) fail "PREFLIGHT_MIG_SETTLE_SECONDS ($mm_settle) is not a number of seconds"; return 0 ;;
    esac
    mm_ocp="${ver:--}"
    mm_k8s="$(oc get --raw /version 2>/dev/null | sed -n 's/.*"gitVersion": *"v\{0,1\}\([0-9][0-9.]*\).*/\1/p' | head -n 1)"
    mm_fg="$(oc get featuregates.config.openshift.io cluster -o 'jsonpath={.status.featureGates[*].enabled[*].name}' 2>/dev/null)" || mm_fg=""
    mm_fg="$(printf '%s' "$mm_fg" | tr ' ' ',')"
    # A go-template, not jsonpath: it can list each device's attribute keys.
    # It ranges over each attribute's one value key, so an empty string and
    # an integer 0 are kept; oc decodes numbers as float64, so an integer
    # attribute above 2^53 is rounded (the NVIDIA identities are strings).
    # The Go test TestPreflightMIGModeParity renders it as oc does.
    # shellcheck disable=SC2016 # $k, $v, $t and $x are the template's variables
    mm_tpl='{{range .items}}@@slice {{.spec.driver}} {{.spec.pool.name}} {{printf "%.0f" .spec.pool.generation}} {{printf "%.0f" .spec.pool.resourceSliceCount}}
{{if .spec.sharedCounters}}@@counters
{{end}}{{range .spec.devices}}@@dev {{.name}}
{{if .consumesCounters}}@@consumes
{{end}}{{range $k, $v := .attributes}}{{range $t, $x := $v}}{{if eq $t "string"}}@@attr s {{$k}} {{$x}}
{{else if eq $t "int"}}@@attr i {{$k}} {{printf "%.0f" $x}}
{{end}}{{end}}{{end}}{{end}}{{end}}'
    mm_waited=0
    while :; do
      if ! mm_sl="$(oc get resourceslices.resource.k8s.io -o "go-template=$mm_tpl" 2>/dev/null)"; then
        fail "MIG mode: cannot list the ResourceSlices (oc get resourceslices.resource.k8s.io failed)"
        return 0
      fi
      mm_in="$(printf '@@drivers %s\n@@mig %s %s\n@@attributes %s %s %s\n@@version %s %s\n@@featuregates %s\n@@slices\n%s\n' \
        "$1" "${2:--}" "${3:--}" "${4:--}" "${5:--}" "${6:--}" "$mm_ocp" "${mm_k8s:--}" "${mm_fg:--}" "$mm_sl" | tr -d '\r')"
      # A resource pool still being published (Unknown): read again in 10 seconds, within the bound.
      if [ "$mm_waited" -ge "$mm_settle" ] || ! printf '%s\n' "$mm_in" | LC_ALL=C awk "$mm_awk" | grep -q '^@@mode .* Unknown$'; then
        break
      fi
      sleep 10
      mm_waited=$((mm_waited + 10))
    done
  fi
  mm_out="$(printf '%s\n' "$mm_in" | LC_ALL=C awk "$mm_awk")"
  read -r mm_mode mm_ack <<EOF
$(printf '%s\n' "$mm_in" | sed -n 's/^@@mig //p' | head -n 1)
EOF
  read -r mm_ocp mm_k8s <<EOF
$(printf '%s\n' "$mm_in" | sed -n 's/^@@version //p' | head -n 1)
EOF
  mm_fg="$(printf '%s\n' "$mm_in" | sed -n 's/^@@featuregates //p' | head -n 1)"
  mm_modes="$(printf '%s\n' "$mm_out" | sed -n 's/^@@mode //p')"
  mm_list() { printf '%s\n' "$mm_modes" | awk -v m="$1" '$2 == m {print $1}' | tr '\n' ' ' | sed 's/ $//; s/ /, /g'; }
  mm_all="$(printf '%s\n' "$mm_modes" | awk 'NF == 2 {print $1 " " $2}' | tr '\n' ',' | sed 's/,$//; s/,/, /g')"
  if [ -z "$mm_modes" ]; then
    warn "MIG mode not checked: the pool drivers are unknown (check 14)"
    return 0
  fi
  mm_before="$fails"
  mm_unknown="$(mm_list Unknown)"
  if [ -n "$mm_unknown" ]; then
    mm_after=""
    [ "${mm_waited:-0}" -gt 0 ] && mm_after=" after $mm_waited seconds"
    warn "MIG mode: the resource pools of the drivers $mm_unknown are still being published$mm_after, so their mode is not known. This happens for up to a minute after a driver's kubelet plugin restarts (a new MIG layout): wait a minute, then run the preflight again"
  fi
  mm_mixed="$(mm_list Mixed)"
  if [ -n "$mm_mixed" ]; then
    fail "MIG mode: the pool drivers $mm_mixed publish static and dynamic MIG devices at once (Mixed): their pools would take no new reservation. A dynamic driver whose counters the API server drops (DRAPartitionableDevices off) looks like this: fix the driver or the feature"
  fi
  case "${mm_mode:--}" in
    -|Static) mm_mode=Static; mm_other=Dynamic; mm_word=dynamic ;;
    Dynamic) mm_other=Static; mm_word=static ;;
    *) fail "MIG mode: migMode is \"$mm_mode\", want Static or Dynamic (the controller applies Static)"; mm_mode=Static; mm_other=Dynamic; mm_word=dynamic ;;
  esac
  mm_off="$(mm_list "$mm_other")"
  if [ -n "$mm_off" ]; then
    fail "MIG mode: the overlay sets migMode $mm_mode but the pool drivers $mm_off publish $mm_word MIG devices: their pools would take no new reservation (MIGModeMismatch). Set migMode to what the driver publishes, or reconfigure the driver"
  fi
  if [ "$mm_mode" = Dynamic ]; then
    if [ "$mm_ack" != true ]; then
      fail "MIG mode: migMode Dynamic without migTechnologyPreviewAcknowledged \"true\": Dynamic MIG is a Technology Preview, not for production, and the controller applies Static without the acknowledgment"
    fi
    mm_found="OpenShift ${mm_ocp:--}, Kubernetes ${mm_k8s:--}"
    mm_vok=unknown
    if [ "${mm_ocp:--}" != - ]; then
      mm_want="5 0"
      mm_have="$mm_ocp"
    else
      mm_want="1 36"
      mm_have="${mm_k8s:--}"
    fi
    if [ "$mm_have" != - ]; then
      # shellcheck disable=SC2086 # mm_want is two numbers
      if version_at_least "$mm_have" $mm_want; then mm_vok=ok; else mm_vok="too old"; fi
    fi
    if [ "$mm_vok" = "too old" ]; then
      fail "MIG mode: Dynamic MIG needs OpenShift 5.0 or Kubernetes 1.36 or later; this cluster runs $mm_found (on OpenShift 4.22 partitionable devices are a Technology Preview behind an unsupported feature set). Use Static"
    elif [ "$mm_vok" = unknown ]; then
      fail "MIG mode: Dynamic MIG needs OpenShift 5.0 or Kubernetes 1.36 or later, and neither version can be read here, so this cannot be confirmed. Use Static, or run the preflight where the cluster version can be read"
    fi
    case ",${mm_fg:--}," in
      ",-,") mm_fgs="the DRAPartitionableDevices feature (the FeatureGate cannot be read: check it)" ;;
      *,DRAPartitionableDevices,*) mm_fgs="the DRAPartitionableDevices feature (on)" ;;
      *) mm_fgs="the DRAPartitionableDevices feature (not listed as enabled in the FeatureGate: check it)" ;;
    esac
    warn "MIG mode: Dynamic MIG is a Technology Preview, not for production. It needs OpenShift 5.0 or Kubernetes 1.36 or later ($mm_found: $mm_vok), $mm_fgs, and the driver's alpha DynamicMIG gate, which this check cannot read: confirm it in the driver's installation"
  fi
  if [ "$fails" -eq "$mm_before" ]; then
    pass "MIG mode: $mm_mode, and the pool drivers agree ($mm_all)"
  fi
}

# 22. A ResourceSlice with no device, a warning. A new node, or one whose
# driver has just started, can publish an empty slice until the driver's
# kubelet plugin pod is restarted (upstream issue 1575): the pool then offers
# nothing there and a request waits. The fix is in docs/known-issues.md.
# A slice carries devices or shared counters, never both: counters-only is not empty.
check_empty_slices() {
  if ! es_out="$(oc get resourceslices.resource.k8s.io -o 'jsonpath={range .items[*]}{.metadata.name}{"\t"}{.spec.driver}{"\t"}{.spec.nodeName}{"\t"}{.spec.devices[*].name}{"\t"}{.spec.sharedCounters[*].name}{"\n"}{end}' 2>/dev/null)"; then
    warn "empty ResourceSlices: cannot list the ResourceSlices (oc get resourceslices.resource.k8s.io failed)"
  elif es_list="$(printf '%s\n' "$es_out" | tr -d '\r' | awk -F'\t' 'NF >= 5 && $4 == "" && $5 == "" {printf "%s%s (driver %s, node %s)", sep, $1, $2, ($3 == "" ? "none" : $3); sep = ", "}')"; [ -n "$es_list" ]; then
    warn "empty ResourceSlices: $es_list publish no device. A node that is new or whose driver has just restarted can do so until the driver's kubelet plugin pod on that node is restarted (docs/known-issues.md, \"Empty ResourceSlice on a new node\")"
  else
    pass "empty ResourceSlices: every ResourceSlice publishes a device"
  fi
}

# The settings of the rendered overlay, for checks 14, 15 and 23: one record
# per value, "deploy <component> pools|tolerations <sorted list>",
# "policy <name> pools|tolerations <sorted list or BAD>", "configmap <name>
# pools <sorted list>"; "-" is an empty list, ABSENT a missing argument.
# The team label key: "configmap <name> teamlabel|orglabel <value>" and
# "policy <name> teamlabel <the string literal, or BAD>"; the level key and
# levels, "configmap <name> levellabel|levels <value>"; the other keys of
# namespace-label-fence, "policy <name> orglabel|levellabel <the string
# literal, empty for "", or BAD>". For check 18: "configmap <name>
# migmode|migack <value>" and "deploy <component> typeattr|parentattr|cardattr
# <value, - when empty>". For check 19, the activity arguments:
# "deploy <component> activitysource|activityurl|activityns <value>". The
# protected classes (decision 48): "configmap <name> protected <sorted
# list>" and "policy <name> protected <sorted list or BAD>". For check 23
# (decision 55): "policy <name> deviceplugin <sorted list or BAD>", and
# "configmap <name> gpustack <off, on or unclear>".
IFS= read -r -d '' ag_awk <<'AWK' || true
function trim(s) { sub(/^[ \t]+/, "", s); sub(/[ \t]+$/, "", s); return s }
function sorted(n, a,   i, j, t, out) {
  for (i = 2; i <= n; i++) { t = a[i]; for (j = i - 1; j >= 1 && a[j] > t; j--) a[j + 1] = a[j]; a[j + 1] = t }
  out = ""
  for (i = 1; i <= n; i++) out = out (i > 1 ? "," : "") a[i]
  return n ? out : "-"
}
# csv(s): the comma-separated list s, sorted.
function csv(s,   n, a, b, i, m) {
  n = split(s, a, ","); m = 0
  for (i = 1; i <= n; i++) { a[i] = trim(a[i]); if (a[i] != "") b[++m] = a[i] }
  return sorted(m, b)
}
# cel(v): the CEL list of string literals v, sorted, or BAD.
function cel(v,   n, a, b, i, m, e, q) {
  v = trim(v)
  if (v !~ /^\[.*\]$/) return "BAD"
  v = trim(substr(v, 2, length(v) - 2))
  if (v == "") return "-"
  n = split(v, a, ","); m = 0
  for (i = 1; i <= n; i++) {
    e = trim(a[i]); q = substr(e, 1, 1)
    if (length(e) < 3 || (q != dq && q != sq) || substr(e, length(e), 1) != q) return "BAD"
    e = substr(e, 2, length(e) - 2)
    if (index(e, q) || index(e, "\\") || e ~ /[ \t]/) return "BAD"
    b[++m] = e
  }
  return sorted(m, b)
}
# str(v): the CEL string literal v, or BAD.
function str(v,   q, e) {
  v = trim(v); q = substr(v, 1, 1)
  if (length(v) < 3 || (q != dq && q != sq) || substr(v, length(v), 1) != q) return "BAD"
  e = substr(v, 2, length(v) - 2)
  if (index(e, q) || index(e, "\\") || e ~ /[ \t]/) return "BAD"
  return e
}
# yaml(v): the scalar of the YAML value v.
function yaml(v) {
  v = trim(v)
  if (v ~ /^'.*'$/) { v = substr(v, 2, length(v) - 2); gsub(/''/, sq, v); return v }
  if (v ~ /^".*"$/) { v = substr(v, 2, length(v) - 2); gsub(/\\"/, dq, v); return v }
  if (v ~ /^[|>]/) { sub(/^[|>][-+0-9]*/, "", v); return trim(v) }
  return v
}
# gpustack(v): off only for a quoted false or empty text, as the controller reads
# it: any other text, a space more included, leaves it at its last value.
function gpustack(v) {
  v = trim(v)
  if (v ~ /^["'][^"']*["'][ \t]+#/) sub(/[ \t]+#.*/, "", v)
  if (v == dq "false" dq || v == sq "false" sq || v == dq dq || v == sq sq) return "off"
  return v == dq "true" dq || v == sq "true" sq ? "on" : "unclear"
}
function flushitem(   v) {
  if (iname == "pools") {
    v = yaml(iexpr)
    if (v ~ /^\[/) rec[++nr] = "policy @N pools " cel(v)
  } else if (iname == "protectedDeviceClasses") {
    rec[++nr] = "policy @N protected " cel(yaml(iexpr))
  } else if (iname == "devicePluginResourceNames") {
    rec[++nr] = "policy @N deviceplugin " cel(yaml(iexpr))
  } else if (iname == "allocationPodTolerationKeys") {
    rec[++nr] = "policy @N tolerations " cel(yaml(iexpr))
  } else if (iname == "teamLabel") {
    rec[++nr] = "policy @N teamlabel " str(yaml(iexpr))
  } else if (iname == "organisationLabel" || iname == "levelLabel") {
    # namespace-label-fence; an empty literal is an empty key (organisations off).
    v = trim(yaml(iexpr))
    rec[++nr] = "policy @N " (iname == "levelLabel" ? "levellabel " : "orglabel ") (v == dq dq || v == sq sq ? "" : str(v))
  }
  iname = ""; iexpr = ""; initem = 0; lastkey = ""
}
function flushdoc(   i, r, who) {
  flushitem()
  if (kind == "Deployment" && comp == "controller" && !sawtol) rec[++nr] = "deploy @N tolerations ABSENT"
  who = (kind == "Deployment" && comp != "") ? comp : name
  for (i = 1; i <= nr; i++) {
    r = rec[i]
    if ((kind == "Deployment" && r ~ /^deploy /) || (kind == "ValidatingAdmissionPolicy" && r ~ /^policy /) || (kind == "ConfigMap" && r ~ /^configmap /)) {
      sub(/@N/, who, r); print r
    }
  }
  nr = 0; kind = ""; name = ""; comp = ""; top = ""; sect = ""; sawtol = 0
}
BEGIN { sq = sprintf("%c", 39); dq = "\"" }
/^---/ { flushdoc(); next }
/^[A-Za-z]/ { flushitem(); top = $1; sect = ""; if ($1 == "kind:") kind = $2; next }
top == "metadata:" && /^  name: / { name = $2 }
top == "metadata:" && /^    app\.kubernetes\.io\/component: / { comp = $2 }
top == "data:" && /^  pools:/ { rec[++nr] = "configmap @N pools " csv(yaml(substr($0, 9))) }
top == "data:" && /^  protectedDeviceClasses:/ { rec[++nr] = "configmap @N protected " csv(yaml(substr($0, 26))) }
top == "data:" && /^  teamLabel:/ { rec[++nr] = "configmap @N teamlabel " yaml(substr($0, 13)) }
top == "data:" && /^  organisationLabel:/ { rec[++nr] = "configmap @N orglabel " yaml(substr($0, 21)) }
top == "data:" && /^  levelLabel:/ { rec[++nr] = "configmap @N levellabel " yaml(substr($0, 14)) }
top == "data:" && /^  levels:/ { rec[++nr] = "configmap @N levels " yaml(substr($0, 10)) }
top == "data:" && /^  migMode:/ { rec[++nr] = "configmap @N migmode " yaml(substr($0, 11)) }
top == "data:" && /^  migTechnologyPreviewAcknowledged:/ { rec[++nr] = "configmap @N migack " yaml(substr($0, 36)) }
top == "data:" && /^  switchGPUStack:/ { rec[++nr] = "configmap @N gpustack " gpustack(substr($0, 18)) }
top == "spec:" && /^[ ]*- "?--(type|parent|card)-attribute=/ {
  v = $0; sub(/^[ ]*- "?--/, "", v); a = v; sub(/-attribute=.*/, "", a); sub(/^[a-z]+-attribute=/, "", v); sub(/"?[ \t]*$/, "", v)
  rec[++nr] = "deploy @N " a "attr " (v == "" ? "-" : v)
}
top == "spec:" && /^  [A-Za-z]+:/ { flushitem(); sect = $1; next }
top == "spec:" && sect == "variables:" {
  if ($0 ~ /^  - /) { flushitem(); initem = 1; line = substr($0, 5) }
  else if ($0 ~ /^    [A-Za-z]+:/) line = substr($0, 5)
  else { if (initem && lastkey == "expression") iexpr = iexpr " " trim($0); next }
  if (line ~ /^expression:/) { lastkey = "expression"; iexpr = substr(line, 12) }
  else if (line ~ /^name:/) { lastkey = "name"; iname = trim(substr(line, 6)) }
  else lastkey = ""
  next
}
top == "spec:" && /^[ ]*- "?--pools=/ {
  v = $0; sub(/^[ ]*- "?--pools=/, "", v); sub(/"?[ \t]*$/, "", v); rec[++nr] = "deploy @N pools " csv(v)
}
top == "spec:" && /^[ ]*- "?--allocation-pod-tolerations=/ {
  v = $0; sub(/^[ ]*- "?--allocation-pod-tolerations=/, "", v); sub(/"?[ \t]*$/, "", v); rec[++nr] = "deploy @N tolerations " csv(v); sawtol = 1
}
top == "spec:" && /^[ ]*- "?--activity-(source|url|namespace)=/ {
  v = $0; sub(/^[ ]*- "?--activity-/, "", v); sub(/"?[ \t]*$/, "", v)
  k = v; sub(/=.*/, "", k); sub(/^[^=]*=/, "", v)
  rec[++nr] = "deploy @N activity" (k == "namespace" ? "ns" : k) " " trim(v)
}
END { flushdoc() }
AWK

# 23. GPUs advertised by a GPU device plugin on a pool node (decision 55).
# The GPU Operator's device plugin, on by default on the classic route,
# hands a card to any pod that asks for nvidia.com/gpu (or
# nvidia.com/gpu.shared, or nvidia.com/mig-<profile>), with no reservation,
# quota or expiry, and DRA may hand the same card out again;
# gpu-extended-resource-protection refuses those names only in namespaces
# with a team. The names are the policy's devicePluginResourceNames literal
# (a name ending in * is a prefix), checked with the operator's rule
# (internal/operator Settings.Validate: the name, its * replaced by a
# letter, is a domain-qualified resource name), else the NVIDIA defaults. A
# pool node publishes a ResourceSlice of a pool driver (of any driver when
# no driver is given: --check device-plugin). A resource at 0, which a
# device plugin turned off leaves behind, does not count; capacity and
# allocatable are both read.
check_device_plugin() { # drivers: the pool drivers, comma-separated, empty for any; names: comma-separated, - for none, BAD
  dp_names="$2"
  if [ "$dp_names" = BAD ]; then
    fail "device-plugin GPUs: devicePluginResourceNames of gpu-extended-resource-protection is not a list of quoted names"
    return
  fi
  if [ "$dp_names" = - ]; then
    warn "device-plugin GPUs not checked: devicePluginResourceNames is [] in gpu-extended-resource-protection (the rule is off)"
    return
  fi
  dp_bad="$(printf '%s\n' "$dp_names" | tr ',' '\n' | LC_ALL=C awk '{
    n = $0; if (substr(n, length(n)) == "*") n = substr(n, 1, length(n) - 1) "x"
    s = index(n, "/")
    if (n !~ /^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*\/[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$/ || s > 254 || length(n) - s > 63)
      printf "%s\"%s\"", (bad++ ? ", " : ""), $0
  }')"
  if [ -n "$dp_bad" ]; then
    fail "device-plugin GPUs: devicePluginResourceNames of gpu-extended-resource-protection lists $dp_bad, not a domain-qualified resource name or such a prefix followed by *; a broader prefix refuses every pod with resources in the namespaces with a team (the operator refuses it too)"
    return
  fi
  if ! dp_slices="$(oc get resourceslices.resource.k8s.io -o 'jsonpath={range .items[*]}{.spec.driver}{"\t"}{.spec.nodeName}{"\n"}{end}' 2>/dev/null)"; then
    warn "device-plugin GPUs: cannot list the ResourceSlices (oc get resourceslices.resource.k8s.io failed)"
    return
  fi
  if ! dp_nodes="$(oc get nodes -o 'go-template={{range .items}}{{.metadata.name}}{{range $k, $v := .status.capacity}}{{"\t"}}{{$k}}={{$v}}{{end}}{{range $k, $v := .status.allocatable}}{{"\t"}}{{$k}}={{$v}}{{end}}{{"\n"}}{{end}}' 2>/dev/null)"; then
    warn "device-plugin GPUs: cannot list the nodes (oc get nodes failed)"
    return
  fi
  dp_out="$({ printf '%s\n' "$dp_slices" | awk '{print "@@slice\t" $0}'; printf '%s\n' "$dp_nodes"; } | tr -d '\r' | LC_ALL=C awk -F'\t' -v drivers=",$1," -v names="$dp_names" '
    BEGIN { nn = split(names, nl, ","); for (i = 1; i <= nn; i++) if (substr(nl[i], length(nl[i])) == "*") pre[substr(nl[i], 1, length(nl[i]) - 1)] = 1; else exact[nl[i]] = 1 }
    function wanted(k,   p) { if (k in exact) return 1; for (p in pre) if (substr(k, 1, length(p)) == p) return 1; return 0 }
    $1 == "@@slice" { if (NF >= 3 && $3 != "" && (drivers == ",," || index(drivers, "," $2 ","))) pool[$3] = 1; next }
    $1 in pool {
      nodes++; found = ""; split("", seen)
      for (i = 2; i <= NF; i++) {
        eq = index($i, "="); k = substr($i, 1, eq - 1); v = substr($i, eq + 1)
        if (wanted(k) && v != "0" && !(k in seen)) {
          seen[k] = 1; found = found (found == "" ? "" : " ") k "=" v
        }
      }
      if (found != "") { list = list sep $1 " (" found ")"; sep = ", " }
    }
    END { printf "%d %s\n", nodes, list }')"
  dp_count="${dp_out%% *}"
  dp_list="${dp_out#* }"
  if [ -n "$dp_list" ]; then
    fail "device-plugin GPUs: $dp_list advertise GPUs through a device plugin, which hands them to any pod that asks for them outside OpenGPUaaS (no reservation, quota or expiry; DRA may hand the same card out again). Turn the device plugin off on the pool nodes where it cannot drift back: devicePlugin.enabled: false in the GPU Operator's ClusterPolicy when no GPU outside the pools needs it, else the label nvidia.com/gpu.deploy.device-plugin=false in the node template of the pool nodes' MachineSet as well as on the nodes (a label set on a node alone is missing on a node added or replaced later). Run preflight again once these resources read 0"
  elif [ "${dp_count:-0}" -eq 0 ]; then
    warn "device-plugin GPUs: no node publishes a ResourceSlice of the pool drivers (${1:-any driver}), so no node was checked"
  else
    pass "device-plugin GPUs: no pool node advertises $(printf '%s' "$dp_names" | sed 's/,/, /g') ($dp_count pool nodes)"
  fi
}

# Check 23 too: the GPU stack switch (decision 90) brings a node back once no
# pod uses a device-plugin GPU, and counts the pods by NVIDIA's names only
# (internal/inventory DevicePluginGPUNames). With another name in the list, a
# GPU in use could go to a team, so the two settings do not go together; the
# operator refuses them too (Settings.Validate). A list it does not find or
# cannot read fails. With the switch off in the overlay and such a name in the
# list, the live key must be off already: install.sh writes the policies before
# the parameters.
check_stack_switch() { # the records of ag_awk
  ss_names="$(printf '%s\n' "$1" | sed -n 's/^policy gpu-extended-resource-protection deviceplugin //p')"
  ss_bad="$(printf '%s\n' "$ss_names" | tr ',' '\n' |
    awk '$0 != "" && $0 != "-" && $0 != "nvidia.com/gpu" && $0 != "nvidia.com/gpu.shared" && index($0, "nvidia.com/mig-") != 1 {
      printf "%s%s", (bad++ ? ", " : ""), ($0 == "BAD" ? "what this check cannot read" : "\"" $0 "\"")}')"
  # Anything but off counts, in any object of that name.
  case " $(printf '%s\n' "$1" | awk '$1 == "configmap" && $2 == "opengpuaas-policy-params" && $3 == "gpustack" {printf "%s ", $4}')" in
    *" on "*) ss_is="is true" ;;
    *" unclear "*) ss_is="may be on (its value is not exactly true or false)" ;;
    *) [ -z "$ss_bad" ] || check_live_switch; return 0 ;;
  esac
  if [ -z "$ss_names" ]; then
    fail "GPU stack switch: switchGPUStack $ss_is and the overlay has no devicePluginResourceNames in the policy gpu-extended-resource-protection, so the names cannot be checked. Put the policy back as deploy/base has it, or set switchGPUStack to false"
    return 0
  fi
  if [ -n "$ss_bad" ]; then
    fail "GPU stack switch: switchGPUStack $ss_is while devicePluginResourceNames lists $ss_bad: the switch counts only the pods that use nvidia.com/gpu, nvidia.com/gpu.shared or nvidia.com/mig-*, so it could give a GPU in use to a team. Set switchGPUStack to false; a node in the middle of a switch then stays as it is. To use the switch, first make the device plugin publish only names the switch counts, end every pod that still holds a GPU under another name, and only then correct devicePluginResourceNames: taking a name out of the list alone is not safe (the operator refuses it too)"
  else
    pass "GPU stack switch: switchGPUStack $ss_is, and the switch counts the pods of every name in devicePluginResourceNames"
  fi
}

# The live key of the namespace the overlay installs into: that of its
# controller, as install.sh takes it, whatever other ConfigMap of that name it
# has; every policy binding must read it there. Only absent, "false"
# and empty are off, as the controller reads it. The dot behind the value keeps
# a line break at its end. Without the ConfigMap a controller keeps the value it
# read last, so that is fine only when there is no controller: a first install.
check_live_switch() { # ss_bad: the names that the switch does not count
  ls_ns="$(printf '%s\n' "$rendered" | tr -d '\r' | awk '
    function plain(v) { gsub(/["\047]/, "", v); return v == "" ? "(none)" : v }
    function add(list, v) { return index(list " ", " " v " ") ? list : list " " v }
    function done() {
      if (kind == "Deployment" && name == "opengpuaas-controller") ctrl = add(ctrl, plain(ns))
      if (kind == "ConfigMap" && name == "opengpuaas-policy-params") cm = add(cm, plain(ns))
      if (kind == "ValidatingAdmissionPolicyBinding" && pname == "opengpuaas-policy-params") bound = add(bound, plain(pns))
      kind = name = ns = pname = pns = top = sect = ""
    }
    /^---/ { done(); next }
    /^[A-Za-z]/ { top = $1; sect = ""; if (top == "kind:") kind = plain($2) }
    top == "metadata:" && /^  name: / { name = plain($2) }
    top == "metadata:" && /^  namespace: / { ns = $2 }
    top == "spec:" && /^  [A-Za-z]/ { sect = $1 }
    top == "spec:" && sect == "paramRef:" && /^    name: / { pname = plain($2) }
    top == "spec:" && sect == "paramRef:" && /^    namespace: / { pns = $2 }
    END {
      done()
      want = ctrl == "" ? cm : ctrl
      if (split(want, w, " ") > 1 || (ctrl != "" && !index(cm " ", want " ")) || (bound != "" && bound != want))
        print "!controller in" (ctrl == "" ? " (none)" : ctrl) ", ConfigMap in" (cm == "" ? " (none)" : cm) ", policy bindings read" (bound == "" ? " (none)" : bound)
      else if (want != " (none)") print substr(want, 2)
    }')"
  case "$ls_ns" in
    "!"*)
      fail "GPU stack switch: the controller, the ConfigMap opengpuaas-policy-params and the policy bindings of the overlay do not name one namespace (${ls_ns#!}), so this check cannot tell which key switchGPUStack is in force, while devicePluginResourceNames lists $ss_bad, which the switch does not count. Keep one installation in the overlay and give all three its namespace"
      return 0 ;;
  esac
  ls_ns="${ls_ns:-opengpuaas}"
  ls_cm="ConfigMap $ls_ns/opengpuaas-policy-params"
  if ! ls_key="$(oc -n "$ls_ns" get configmap opengpuaas-policy-params --ignore-not-found -o 'jsonpath={.metadata.name}={.data.switchGPUStack}.' 2>/dev/null)"; then
    ls_why="cannot read the key switchGPUStack of the $ls_cm"
  elif [ "$ls_key" = "opengpuaas-policy-params=." ] || [ "$ls_key" = "opengpuaas-policy-params=false." ]; then
    return 0
  elif [ -n "$ls_key" ]; then
    ls_why="the key switchGPUStack of the $ls_cm is not off"
  elif ! ls_ctrl="$(oc -n "$ls_ns" get deployment opengpuaas-controller --ignore-not-found -o name 2>/dev/null)"; then
    ls_why="the $ls_cm is missing, and this check cannot read whether a controller runs with the value it read last"
  elif [ -n "$ls_ctrl" ]; then
    ls_why="the $ls_cm is missing, so the controller keeps the value it read last"
  else
    return 0
  fi
  fail "GPU stack switch: $ls_why, while devicePluginResourceNames of the overlay lists $ss_bad, which the switch does not count. An install writes the policies before the key, so both would be in force together: set the switch off and install, wait a minute, then add the name. If the policy in the cluster has the name already, set the key alone first: oc -n $ls_ns patch configmap opengpuaas-policy-params --type merge -p '{\"data\":{\"switchGPUStack\":\"false\"}}', then wait a minute and bring no node back meanwhile"
}

# 25. The OpenShift AI option (decision 101), when the overlay has it
# (deploy/components/openshift-ai):
#  a. the cluster has OpenShift AI 3.5 or later with workbenches or model
#     servers: its kinds Notebook or InferenceService, and the version its
#     DataScienceCluster reports. Without it the policies have nothing to
#     judge, and the option's own type check no schema;
#  b. the webhook configuration, the policies' bindings and the
#     ServiceMonitor name the overlay's own namespace and team label, which
#     Kustomize does not carry into them: with another namespace the API
#     server calls a service that is not there, with another key the option
#     looks at no namespace at all. The same for the controller's right on
#     the hardware profiles and the policy that narrows it (decision 102):
#     the policy would judge nobody, or refuse every profile.
#  c. the option is there whole: bindings without the webhook refuse every
#     workload of a reservation, a webhook without its policies hides that a
#     GPU was not attached;
#  d. no object has one of the option's names but this install's own: an
#     install would take it over (install.sh refuses it too).
check_openshift_ai() {
  [ -n "$rendered" ] || return 0 # reported by check 5
  # shellcheck source=scripts/openshift-ai.sh
  . "$(dirname "$0")/openshift-ai.sh"
  oa_load || { fail "OpenShift AI option: deploy/components/openshift-ai does not build: run this script from its repository"; return 0; }
  oa_overlay="$(oa_state "$rendered")"
  case "$oa_overlay" in
    off) return 0 ;;
    partial*)
      fail "OpenShift AI option: the overlay has only a part of it; missing:${oa_overlay#partial}. Include deploy/components/openshift-ai whole, or not at all"
      return 0 ;;
  esac
  oa_read="$(printf '%s\n' "$rendered" | tr -d '\r' | awk '
    /^---$/ { kind = ""; name = ""; right = 0; next }
    /^kind: / { kind = $2 }
    /^  name: / { name = $2 }
    /^  teamLabel: / && team == "" { team = $2 }
    kind == "ClusterRoleBinding" && /^  name: opengpuaas-controller-openshift-ai$/ { right = 1 }
    right && /^  namespace: / { rn = $2 }
    kind == "ValidatingAdmissionPolicy" && /^  - expression: / { said = $0; sub(/^  - expression: /, "", said); gsub(/["\047]/, "", said) }
    kind == "ValidatingAdmissionPolicy" && /^    name: / { literal[name "/" $2] = said; said = "" }
    /^kind: Namespace$/ { isns = 1; next }
    isns && /^  name: / { ns = $2; isns = 0 }
    kind == "MutatingWebhookConfiguration" && /^      namespace: / { sn = $2 }
    (kind == "MutatingWebhookConfiguration" || (kind == "ValidatingAdmissionPolicyBinding" && name ~ /^openshift-ai-/)) && /^ *- key: / { key[$3] = 1; keyed[kind "/" name] = 1 }
    kind == "ServiceMonitor" && /serverName: opengpuaas-openshift-ai\./ { split($2, p, "."); mn = p[2] }
    END {
      gsub(/["\047]/, "", team)
      if (sn != ns) print "calls its webhook in the namespace " (sn == "" ? "(none: no service)" : sn) ", not " ns
      if (mn != "" && mn != ns) print "scrapes the helper in the namespace " mn ", not " ns
      for (k in key) { q = k; gsub(/["\047]/, "", q); if (q != team) print "selects the namespaces by the label " q ", not " team }
      for (k in keyed) keyn++
      if (keyn != 4) print "selects no namespaces by the label " team " in the webhook configuration or in a policy binding"
      fence = "controller-restrictions-profiles/"; pods = "controller-restrictions-pods/"
      if (rn != ns) print "gives the right on the hardware profiles to a controller in the namespace " rn ", not " ns
      if (literal[fence "controllerServiceAccount"] != "system:serviceaccount:" ns ":opengpuaas-controller") print "judges the hardware profiles of " literal[fence "controllerServiceAccount"] ", not those of the controller in " ns
      if (literal[fence "teamLabel"] != team) print "lets the controller make hardware profiles by the label " literal[fence "teamLabel"] ", not " team
      if (literal[fence "allocationPodTolerationKeys"] != literal[pods "allocationPodTolerationKeys"]) print "has other allocationPodTolerationKeys in controller-restrictions-profiles than in controller-restrictions-pods"
    }')"
  oa_bad="$(printf '%s\n' "$oa_read" | tr '\n' ';' | sed 's/;*$//; s/;/; /g')"
  if [ -n "$oa_bad" ]; then
    fail "OpenShift AI option: the overlay $oa_bad. Add the option's replacements of deploy/overlays/example to your overlay"
  else
    pass "OpenShift AI option: its objects name the overlay's namespace and team label"
  fi
  oa_ns="$(printf '%s\n' "$rendered" | awk '/^kind: Namespace$/ {k=1; next} k && /^  name:/ {print $2; exit}' | tr -d '\r')"
  if ! oa_look "$oa_ns" 2>/dev/null; then
    fail "OpenShift AI option: cannot read whether its names are free (are you logged in as a cluster administrator?)"
  else
    oa_names_taken="$(oa_taken "$oa_ns")"
    [ -z "$oa_names_taken" ] || fail "OpenShift AI option: its names are taken: $oa_names_taken. An install would take these objects over: delete what is not needed, or remove deploy/components/openshift-ai from the overlay"
  fi
  # A question that fails is not "absent"; nor is it "unreadable" when the
  # kind is in the answer: oc fails as soon as any API of the cluster, another
  # product's too, does not answer, and still prints what it found.
  oa_unread=0
  oa_kinds="$(oc api-resources --api-group=kubeflow.org -o name 2>/dev/null)" || oa_unread=1
  oa_kinds="$oa_kinds
$(oc api-resources --api-group=serving.kserve.io -o name 2>/dev/null)" || oa_unread=1
  if ! printf '%s\n' "$oa_kinds" | tr -d '\r' | grep -Eq '^(notebooks\.kubeflow\.org|inferenceservices\.serving\.kserve\.io)$'; then
    if [ "$oa_unread" -eq 1 ]; then
      fail "OpenShift AI option: the kinds the cluster serves cannot be read (oc api-resources): see which API does not answer (oc get apiservices), then try again"
      return 0
    fi
    fail "OpenShift AI option: the cluster has no OpenShift AI with workbenches or model servers: install it first, or remove deploy/components/openshift-ai from the overlay"
    return 0
  fi
  oa_version="$(oc get datascienceclusters.datasciencecluster.opendatahub.io -o 'jsonpath={.items[0].status.release.version}' 2>/dev/null | tr -d '\r')"
  case "$oa_version" in
    [0-9]*.[0-9]*)
      if printf '%s\n' "$oa_version" | awk -F. '{ exit !($1 > 3 || ($1 == 3 && $2 + 0 >= 5)) }'; then
        pass "OpenShift AI option: OpenShift AI $oa_version"
      else
        fail "OpenShift AI option: OpenShift AI $oa_version is older than 3.5: upgrade it first, or remove deploy/components/openshift-ai from the overlay"
      fi ;;
    *) fail "OpenShift AI option: the version of OpenShift AI cannot be read (status.release.version of the DataScienceCluster): is its installation finished?" ;;
  esac
}

# 24. The parameter ConfigMap of gpureservation-policy (decision 67, audit
# R-2). The binding gpureservation-policy reads it for creates with
# parameterNotFoundAction: Deny, so once the policy is bound a missing
# ConfigMap refuses every GPUReservation create in the cluster; the binding
# gpureservation-policy-updates reads the same ConfigMap for updates with
# Allow, and gpureservation-static-policy, with no parameters, judges them
# without it (decision 79). Read from the binding's paramRef, so it holds
# for any overlay and for the operator's install alike. Before the install
# (no binding) there is nothing to check. Once installed, the two bindings
# must read the same ConfigMap, creates with Deny and updates with Allow
# (an updates binding that reads another one turns the update rules off for
# good), the binding of gpureservation-static-policy and that of
# policy-params-protection must be there too (without the latter the
# parameters are unguarded), and the break-glass label
# opengpuaas.io/allow-delete=true left on the ConfigMap warns. When
# install.sh runs the preflight (PREFLIGHT_INSTALLING=1) a missing or stale
# binding, or a missing ConfigMap, only warns, since that install re-applies
# them.
check_policy_params() {
  if ! pp_read="$(oc get validatingadmissionpolicybinding gpureservation-policy --ignore-not-found -o 'jsonpath={.spec.paramRef.namespace}/{.spec.paramRef.name} {.spec.paramRef.parameterNotFoundAction} {.spec.matchResources.resourceRules[*].operations[*]}' 2>/dev/null)"; then
    warn "policy parameters: cannot read the binding gpureservation-policy"
    return
  fi
  pp_read="$(printf '%s' "$pp_read" | tr -d '\r')"
  pp_ref="${pp_read%% *}"
  pp_create="${pp_read#"$pp_ref"}"
  pp_create="${pp_create# }"
  if [ -z "$pp_ref" ]; then
    pass "policy parameters: gpureservation-policy is not bound yet (not installed); the install creates its ConfigMap"
    return
  fi
  pp_ns="${pp_ref%%/*}"
  pp_name="${pp_ref#*/}"
  if [ -z "$pp_ns" ] || [ -z "$pp_name" ]; then
    warn "policy parameters: the binding gpureservation-policy names no ConfigMap (paramRef $pp_ref)"
    return
  fi
  pp_guarded=0
  if ! pp_guard="$(oc get validatingadmissionpolicybinding policy-params-protection --ignore-not-found -o name 2>/dev/null)"; then
    warn "policy parameters: cannot read the binding policy-params-protection"
  elif [ -n "$(printf '%s' "$pp_guard" | tr -d '\r')" ]; then
    pp_guarded=1
  elif [ "${PREFLIGHT_INSTALLING:-}" = 1 ]; then
    warn "policy parameters: the binding policy-params-protection is missing: this install re-creates it"
  else
    fail "policy parameters: the binding policy-params-protection is missing: the parameters of gpureservation-policy are unguarded (any writer of ConfigMaps in $pp_ns may change or delete them). Run scripts/install.sh with your overlay again; the operator re-creates it by itself"
  fi
  # The bindings of decision 79: a fault fails, or warns while install.sh
  # runs, which re-applies them.
  pp_bad=0
  pp_stale() {
    pp_bad=1
    if [ "${PREFLIGHT_INSTALLING:-}" = 1 ]; then
      warn "policy parameters: $1: this install re-applies it"
    else
      fail "policy parameters: $1. Run scripts/install.sh with your overlay again; the operator re-applies it by itself"
    fi
  }
  if [ "$pp_create" != "Deny CREATE" ]; then
    pp_stale "the binding gpureservation-policy has parameterNotFoundAction and operations '$pp_create', want 'Deny CREATE' (decision 79)"
  fi
  if ! pp_upd="$(oc get validatingadmissionpolicybinding gpureservation-policy-updates --ignore-not-found -o 'jsonpath={.spec.paramRef.namespace}/{.spec.paramRef.name} {.spec.paramRef.parameterNotFoundAction} {.spec.matchResources.resourceRules[*].operations[*]}' 2>/dev/null)"; then
    warn "policy parameters: cannot read the binding gpureservation-policy-updates"
    pp_bad=1
  else
    pp_upd="$(printf '%s' "$pp_upd" | tr -d '\r')"
    if [ -z "$pp_upd" ]; then
      pp_stale "the binding gpureservation-policy-updates is missing: gpureservation-policy no longer judges GPUReservation updates (renewals within the level maximum, team and level)"
    elif [ "$pp_upd" != "$pp_ref Allow UPDATE" ]; then
      pp_stale "the binding gpureservation-policy-updates is '$pp_upd', want '$pp_ref Allow UPDATE': reading another ConfigMap than gpureservation-policy, its parameterNotFoundAction Allow turns the update rules off for good"
    fi
  fi
  if ! pp_static="$(oc get validatingadmissionpolicybinding gpureservation-static-policy --ignore-not-found -o name 2>/dev/null)"; then
    warn "policy parameters: cannot read the binding gpureservation-static-policy"
    pp_bad=1
  elif [ -z "$(printf '%s' "$pp_static" | tr -d '\r')" ]; then
    pp_stale "the binding gpureservation-static-policy is missing: nothing judges who removes or adds the finalizers of a GPUReservation, decides a Lifetime request, sets Reclaim now or changes the requester"
  fi
  if [ "$pp_bad" -eq 0 ]; then
    pass "policy parameters: gpureservation-policy judges creates (Deny) and updates (Allow) with $pp_ref, beside gpureservation-static-policy"
  fi
  if ! pp_found="$(oc -n "$pp_ns" get configmap "$pp_name" --ignore-not-found -o 'jsonpath={.metadata.name}{" "}{.metadata.labels.opengpuaas\.io/allow-delete}' 2>/dev/null)"; then
    warn "policy parameters: cannot read the ConfigMap $pp_ns/$pp_name"
  elif [ -n "$(printf '%s' "$pp_found" | tr -d '\r')" ]; then
    pp_label="$(printf '%s' "${pp_found#* }" | tr -d '\r')"
    if [ "$pp_label" = true ]; then
      warn "policy parameters: ConfigMap $pp_ns/$pp_name carries opengpuaas.io/allow-delete=true, the break-glass that lets whoever may change it delete it; remove the label (oc -n $pp_ns label configmap $pp_name opengpuaas.io/allow-delete-)"
    elif [ "$pp_guarded" -eq 1 ]; then
      pass "policy parameters: ConfigMap $pp_ns/$pp_name is there, guarded by policy-params-protection"
    fi
  elif [ "${PREFLIGHT_INSTALLING:-}" = 1 ]; then
    warn "policy parameters: ConfigMap $pp_ns/$pp_name is missing: every GPUReservation create is refused until this install re-creates it"
  else
    fail "policy parameters: ConfigMap $pp_ns/$pp_name is missing: gpureservation-policy refuses every GPUReservation create (parameterNotFoundAction: Deny) and judges no update. Run scripts/install.sh with your overlay again; the operator re-creates it by itself"
  fi
}

if [ -n "$only" ]; then
  if [ "$only" = policy-params ]; then
    check_policy_params
    echo "Result: $fails failed, $warns warnings"
    [ "$fails" -eq 0 ]
    exit
  fi
  if [ "$only" = empty-slices ]; then
    check_empty_slices
    echo "Result: $fails failed, $warns warnings"
    exit
  fi
  if [ "$only" = sharing ] || [ "$only" = mig-mode ]; then
    if [ "$only" = sharing ]; then check_sharing "" ""; else check_mig_mode ""; fi
    echo "Result: $fails failed, $warns warnings"
    [ "$fails" -eq 0 ]
    exit
  fi
  rendered=""
  kfail=0
  if [ -n "$overlay" ]; then
    rendered="$(oc kustomize "$overlay" 2>&1)"
    if [ $? -ne 0 ] || [ -z "$rendered" ]; then
      fail "overlay does not build: $(printf '%s' "$rendered" | head -n 1)"
      rendered=""
      kfail=1
    fi
  fi
  if [ "$only" = openshift-ai ]; then
    check_openshift_ai
    echo "Result: $fails failed, $warns warnings"
    [ "$fails" -eq 0 ]
    exit
  fi
  if [ "$only" = device-plugin ]; then
    # The overlay's names when an overlay is given, else the NVIDIA defaults.
    dp_lit="nvidia.com/gpu,nvidia.com/gpu.shared,nvidia.com/mig-*"
    if [ -n "$rendered" ]; then
      ag_out="$(printf '%s\n' "$rendered" | tr -d '\r' | awk "$ag_awk")"
      check_stack_switch "$ag_out"
      dp_lit="$(printf '%s\n' "$ag_out" | sed -n 's/^policy gpu-extended-resource-protection deviceplugin //p' | head -n 1)"
    fi
    if [ "$kfail" -ne 0 ]; then
      :
    elif [ -z "$dp_lit" ]; then
      warn "device-plugin GPUs not checked: no devicePluginResourceNames literal in gpu-extended-resource-protection of the rendered overlay"
    else
      check_device_plugin "" "$dp_lit"
    fi
  else
    [ "$kfail" -eq 0 ] && { check_token_roles; check_namespace_writers; }
  fi
  echo "Result: $fails failed, $warns warnings"
  [ "$fails" -eq 0 ]
  exit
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

# 6. Every image is a digest reference, none under example.invalid. The
# containers' images are all the images there are: the application image and
# the oauth-proxy; the allocation pod runs the application image
# (--allocation-pod-image), so the pull check covers it too.
if [ -n "$rendered" ]; then
  images="$(printf '%s\n' "$rendered" | sed -n 's/^[[:space:]]*-\{0,1\}[[:space:]]*image:[[:space:]]*//p' | tr -d '"' | sort -u)"
  if [ -z "$images" ]; then
    fail "no image found in the rendered output"
  else
    bad=0
    while IFS= read -r img; do
      case "$img" in
        example.invalid/*) fail "image still a placeholder: $img: set newName and digest in the images: entry of the overlay (docs/install.md, \"The private overlay\")"; bad=1 ;;
        *@sha256:????????????????????????????????????????????????????????????????) ;;
        *) fail "image is not a digest reference: $img: set its digest in the overlay's images: entry; for a multi-arch image the manifest list's digest (field listDigest of oc image info --filter-by-os=linux/amd64 -o json <image>:<tag>), which every node architecture can pull"; bad=1 ;;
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
    fail "an image uses the placeholder digest (all zeros): replace it in the overlay's images: entry; for a multi-arch image use the manifest list's digest (docs/install.md, \"The private overlay\")"
  fi
  # The controller's image, its --allocation-pod-image and the policy literal
  # allocationPodImage must be one string, or the policy refuses every
  # allocation pod.
  ai="$(printf '%s\n' "$rendered" | awk '
    /^      - / { img = ""; arg = "" }
    /^[ -]*image: /       { img = $0; sub(/^[ -]*image: */, "", img); gsub(/"/, "", img) }
    /^[ -]*- --allocation-pod-image=/ { arg = $0; sub(/^[^=]*=/, "", arg); gsub(/"/, "", arg) }
    /^        name: controller$/ { print "image " img; print "arg " arg }
    /^  - expression: /  { lit = $0; sub(/^  - expression: */, "", lit); gsub(/[\047"]/, "", lit) }
    /^    name: allocationPodImage$/ { print "policy " lit }')"
  ai_img="$(printf '%s\n' "$ai" | sed -n 's/^image //p')"
  ai_arg="$(printf '%s\n' "$ai" | sed -n 's/^arg //p')"
  ai_pol="$(printf '%s\n' "$ai" | sed -n 's/^policy //p')"
  if [ -n "$ai_img" ] && [ "$ai_img" = "$ai_arg" ] && [ "$ai_img" = "$ai_pol" ]; then
    pass "the controller image, --allocation-pod-image and the policy's allocationPodImage agree"
  else
    fail "the controller image ($ai_img), --allocation-pod-image ($ai_arg) and the policy literal allocationPodImage ($ai_pol) must be the same string, or the allocation pods are refused"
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
# opengpuaas/preflight=true, run in the target namespace when it exists
# (else in a temporary namespace) and are always deleted on exit.
pf_label='opengpuaas/preflight=true'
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
    app.kubernetes.io/part-of: opengpuaas
    opengpuaas/preflight: "true"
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
    pf_created_ns="opengpuaas-preflight-$$"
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
    [ "$pf_ns_exists" -eq 0 ] && echo "      oc create namespace $pf_created_ns   # label app.kubernetes.io/part-of=opengpuaas, $pf_label"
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
          oc label namespace "$pf_ns" app.kubernetes.io/part-of=opengpuaas opengpuaas/preflight=true --overwrite >/dev/null 2>&1; }; then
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
# The monitoring mode (decision 84): user-workload when the overlay has
# deploy/components/user-workload-monitoring (checks 11 and 12).
monitoring="$(printf '%s\n' "$rendered" | awk '/^---$/ {k=0} /^kind: Namespace$/ {k=1} k && /^    opengpuaas\.io\/monitoring: / {print $2; exit}')"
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
  if oc get customresourcedefinition gpureservations.opengpuaas.io >/dev/null 2>&1; then
    warn "CRD gpureservations.opengpuaas.io already exists"
  fi
else
  warn "could not read the namespace from the rendered output"
fi

# 10. A portal administrator: a ClusterRoleBinding to opengpuaas-admin with a
# subject. On a first install the role does not exist yet, so this warns
# unless install.sh is given --admin-user or --admin-group.
grants="$(oc get clusterrolebindings -o 'jsonpath={range .items[?(@.roleRef.name=="opengpuaas-admin")]}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}' 2>/dev/null)"
if [ $? -ne 0 ]; then
  warn "cannot list ClusterRoleBindings to look for a portal administrator"
else
  holders="$(printf '%s\n' "$grants" | tr -d '\r' | awk 'NF > 1' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
  if [ -n "$holders" ]; then
    pass "portal administrators (opengpuaas-admin): $holders"
  else
    warn "no ClusterRoleBinding grants opengpuaas-admin: nobody can use the Admin view; pass --admin-user or --admin-group to install.sh, or run scripts/grant-admin.sh"
  fi
fi

# 11. The platform monitoring stack, which scrapes the controller and the
# portal (deploy/base/monitoring): the ServiceMonitor API served and the
# platform Prometheus prometheus-k8s in openshift-monitoring. A warning only:
# without it the install works, nothing is scraped, and the overlay's
# ServiceMonitors fail to apply if their API is missing.
# With deploy/components/user-workload-monitoring (decision 84), the
# user-workload Prometheus scrapes instead, and these FAIL:
#  a. user workload monitoring is not enabled (enableUserWorkload: true in
#     openshift-monitoring/cluster-monitoring-config) or its Prometheus
#     openshift-user-workload-monitoring/user-workload does not exist yet;
#  b. the namespace, when it exists, carries openshift.io/cluster-monitoring=true
#     (a WARN under install.sh, which removes it) or
#     openshift.io/user-monitoring=false: user workload monitoring ignores it;
#  c. the scraper's token Secret, when it exists, holds no token (its length
#     is read, never the token); a WARN while it does not exist yet.
mon_api="$(oc api-resources --api-group=monitoring.coreos.com -o name 2>/dev/null)"
if [ "$monitoring" = user-workload ]; then
  uwm_why=""
  uwm_cfg="$(oc -n openshift-monitoring get configmap cluster-monitoring-config -o 'jsonpath={.data.config\.yaml}' 2>/dev/null | tr -d '\r')"
  if ! printf '%s\n' "$uwm_cfg" | grep -Eq '^enableUserWorkload:[[:space:]]*true[[:space:]]*$'; then
    uwm_why="enableUserWorkload is not true in the ConfigMap openshift-monitoring/cluster-monitoring-config, or it cannot be read"
  elif ! oc -n openshift-user-workload-monitoring get prometheus user-workload -o name >/dev/null 2>&1; then
    uwm_why="no Prometheus openshift-user-workload-monitoring/user-workload yet (or not readable): it starts a few minutes after enableUserWorkload is set"
  fi
  if [ -n "$uwm_why" ]; then
    fail "user workload monitoring is not enabled ($uwm_why): the overlay has deploy/components/user-workload-monitoring, so nothing would scrape the controller and the portal. A cluster administrator enables it once: oc -n openshift-monitoring edit configmap cluster-monitoring-config, with enableUserWorkload: true in data.config.yaml (create the ConfigMap if it does not exist; docs/install.md, \"Monitoring\")"
  else
    pass "user workload monitoring enabled (Prometheus openshift-user-workload-monitoring/user-workload); it scrapes the controller and the portal"
  fi
  if [ -n "$ns" ] && oc get namespace "$ns" >/dev/null 2>&1; then
    uwm_ns="$(oc get namespace "$ns" -o 'jsonpath=platform={.metadata.labels.openshift\.io/cluster-monitoring} user={.metadata.labels.openshift\.io/user-monitoring}' 2>/dev/null | tr -d '\r')"
    uwm_bad=0
    case "$uwm_ns" in
      *"platform=true "*)
        uwm_bad=1
        if [ "${PREFLIGHT_INSTALLING:-0}" = 1 ]; then
          warn "namespace $ns carries openshift.io/cluster-monitoring=true, which user workload monitoring ignores: install.sh removes it"
        else
          fail "namespace $ns carries openshift.io/cluster-monitoring=true, reserved for platform namespaces: user workload monitoring ignores it. Remove it (oc label namespace $ns openshift.io/cluster-monitoring-), or run scripts/install.sh, which does"
        fi ;;
    esac
    case "$uwm_ns" in
      *"user=false") uwm_bad=1; fail "namespace $ns carries openshift.io/user-monitoring=false: user workload monitoring ignores it. Remove the label (oc label namespace $ns openshift.io/user-monitoring-)" ;;
    esac
    [ "$uwm_bad" -eq 0 ] && pass "namespace $ns is scraped by user workload monitoring (no platform label, not opted out)"
    # The token, by its length only: it never reaches the output.
    uwm_sec=opengpuaas-metrics-scraper-token
    if ! oc -n "$ns" get secret "$uwm_sec" -o name >/dev/null 2>&1; then
      warn "the scraper's token Secret $ns/$uwm_sec does not exist yet (the install creates it): run the preflight again after the install"
    elif [ "$(oc -n "$ns" get secret "$uwm_sec" -o 'jsonpath={.data.token}' 2>/dev/null | wc -c | tr -d ' ')" -gt 0 ]; then
      pass "the scraper's token Secret $ns/$uwm_sec holds a token"
    else
      fail "the scraper's token Secret $ns/$uwm_sec holds no token: the token controller has not filled it, so the user-workload Prometheus cannot scrape (oc -n $ns describe secret $uwm_sec)"
    fi
  fi
elif ! printf '%s\n' "$mon_api" | grep -q '^servicemonitors\.'; then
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
# their choosing. Only cluster administrators may hold them in it. With user
# workload monitoring (decision 84) the platform token is out of reach, and
# the warning names what admin and edit give there instead: a read of the
# scraper's token Secret.
if [ -n "$ns" ] && oc get namespace "$ns" >/dev/null 2>&1; then
  rb="$(oc -n "$ns" get rolebindings -o 'jsonpath={range .items[?(@.roleRef.kind=="ClusterRole")]}{.roleRef.name}{" "}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}' 2>/dev/null)"
  if [ $? -ne 0 ]; then
    warn "cannot list the RoleBindings of namespace $ns to check who holds admin or edit in it"
  else
    writers="$(printf '%s\n' "$rb" | tr -d '\r' | awk '($1 == "admin" || $1 == "edit") && NF > 2 {$1 = $1 " via"; print}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
    if [ -n "$writers" ] && [ "$monitoring" = user-workload ]; then
      warn "namespace $ns grants admin or edit ($writers): they can read the scraper's token Secret opengpuaas-metrics-scraper-token (whose only right is get on /metrics) and create monitoring objects the user-workload Prometheus loads; keep the namespace dedicated and these roles with cluster administrators"
    elif [ -n "$writers" ]; then
      warn "namespace $ns grants admin or edit ($writers): the cluster-monitoring label lets them make the platform Prometheus send its token to a target they choose; keep the namespace dedicated and these roles with cluster administrators"
    else
      pass "no RoleBinding grants admin or edit in namespace $ns"
    fi
  fi
fi

# 12b. The controller's token (decision 47). A stolen controller token can
# drop a live pod's reservedFor entry and then free the device under it, on
# the product's claims only (the residual risk M1, docs/architecture.md
# section 9), so the token is guarded where it lives. Warnings only:
#  - only cluster administrators and platform components may exec into,
#    attach to or port-forward to the pods of the application namespace, or
#    create workloads that make pods there (decision 56), or bind or
#    escalate roles there, or reach the kubelet's proxy of the nodes
#    (decision 64) (who-can, filtered by check 16's rule, nothing acknowledged; creating
#    pods by the controller's and by OpenShift's deployer ServiceAccount of
#    the namespace is expected and not counted, decision 52; the question is
#    asked in the namespace, so a cluster-wide grant answers as the same right
#    and is not counted either, it gives nothing more there);
#  - no long-lived token Secret (type kubernetes.io/service-account-token) of
#    the controller's or the portal's ServiceAccount: their pods use
#    projected tokens, which expire and rotate.
# The ServiceAccount names are the base's (a renamed ServiceAccount is not
# looked for).
tk_nso=""
if [ -n "$ns" ] && ! tk_nso="$(oc get namespace "$ns" --ignore-not-found -o name 2>&1)"; then
  warn "controller token: cannot read namespace $ns to check who can obtain the controller's token: $(printf '%s' "$tk_nso" | head -n 1)"
  tk_nso=""
elif [ -n "$ns" ] && [ -z "$tk_nso" ]; then
  warn "controller token: namespace $ns does not exist yet; run the preflight again after the install to check who can obtain the controller's token"
fi
if [ -n "$tk_nso" ]; then
  # The rights that give the token (security review M2), in the namespace,
  # then impersonation cluster-wide. Each answer's verb becomes
  # "verb:resource", so the report says which right a subject holds.
  tk_q=("create pods/exec" "create pods/attach" "create pods/portforward" "update pods/ephemeralcontainers"
    "patch pods/ephemeralcontainers" "create serviceaccounts/token" "impersonate serviceaccounts" "create pods" "patch pods" "update pods"
    "create secrets" "get secrets" "list secrets" "watch secrets" "update deployments.apps" "patch deployments.apps"
    "update replicasets.apps" "patch replicasets.apps")
  # Creating a workload that makes pods (decision 56): its pod may name the
  # controller's ServiceAccount, like a pod created directly.
  tk_wl="jobs.batch cronjobs.batch deployments.apps daemonsets.apps statefulsets.apps replicasets.apps replicationcontrollers deploymentconfigs.apps.openshift.io"
  for tk_x in $tk_wl; do tk_q+=("create $tk_x"); done
  # Decision 64: get on exec, attach and port-forward (a WebSocket upgrade is
  # authorised as get); bind on roles and cluster roles, and escalate on
  # roles, with which a subject that may create RoleBindings or Roles there
  # grants itself any right above (create rolebindings alone binds only
  # rights its holder has, so it is not asked).
  tk_q+=("get pods/exec" "get pods/attach" "get pods/portforward" "bind roles.rbac.authorization.k8s.io"
    "bind clusterroles.rbac.authorization.k8s.io" "escalate roles.rbac.authorization.k8s.io")
  nw_dir="$(mktemp -d)"
  nw_n=0
  nw_add escalate - clusterroles.rbac.authorization.k8s.io admin
  for tk_x in "${tk_q[@]}"; do
    nw_add "${tk_x% *}" "$ns" "${tk_x#* }"
  done
  # Cluster-wide: impersonation of users and groups, and of OpenShift's
  # systemusers and systemgroups (system:admin, system:masters), in the core
  # group and in user.openshift.io (nw_whocan: a superset cannot pass a
  # holder by the wrong group); and the kubelet's exec on every node through
  # nodes/proxy (get for a WebSocket, create for a POST).
  for tk_x in "impersonate users" "impersonate groups" "impersonate systemusers" "impersonate systemgroups" \
    "impersonate users.user.openshift.io" "impersonate groups.user.openshift.io" \
    "impersonate systemusers.user.openshift.io" "impersonate systemgroups.user.openshift.io" \
    "get nodes/proxy" "create nodes/proxy"; do
    tk_q+=("$tk_x")
    nw_add "${tk_x% *}" - "${tk_x#* }"
  done
  wait
  tk_i=2
  for tk_x in "${tk_q[@]}"; do
    tk_f="$nw_dir/o$(printf '%05d' "$tk_i")"
    sed "s|^@@who [^ ]* |@@who ${tk_x% *}:${tk_x#* } |" "$tk_f" >"$tk_f.l" && mv "$tk_f.l" "$tk_f"
    tk_i=$((tk_i + 1))
  done
  tk_in="@@admin group system:masters
$(cat "$nw_dir"/o*)"
  rm -rf "$nw_dir"
  tk_err="$(printf '%s\n' "$tk_in" | sed -n 's/^@@error //p' | head -n 1)"
  if [ -n "$tk_err" ]; then
    warn "controller token: cannot ask who can obtain the controller's token in namespace $ns (needs a cluster administrator): $tk_err"
  else
    # Decision 52: the expected rights, and only these, are not counted. The
    # controller creates the allocation pods (its ClusterRole) and holds its
    # own token. OpenShift binds system:deployer, which creates pods, to the
    # deployer ServiceAccount of every namespace: the deployer's token is as
    # good as the controller's (a pod it creates may run as the controller),
    # and any way to the deployer's token also gives the controller's
    # directly, so the exclusion hides no path the check covered. who-can does
    # not see a grant limited by name (resourceNames) to either ServiceAccount.
    # The deployer's creation of workloads is not counted either (decision
    # 56): it already creates pods. The controller's is: its pods are fenced
    # by controller-restrictions-pods, a workload's pods would not be.
    tk_exp="serviceaccount:$ns/opengpuaas-controller create:pods $ns,serviceaccount:$ns/deployer create:pods $ns"
    for tk_x in $tk_wl; do tk_exp="$tk_exp,serviceaccount:$ns/deployer create:$tk_x $ns"; done
    tk_rep="$(printf '%s\n' "$tk_in" | tr -d '\r' | LC_ALL=C awk -v ack= -v expect="$tk_exp" "$nw_filter_awk" | sed -n 's/^@@report //p' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
    tk_not="not counted: creating pods by the controller's own ServiceAccount $ns/opengpuaas-controller and by OpenShift's deployer ServiceAccount $ns/deployer, which they are expected to hold, and creating workloads by the deployer. The deployer's token gives the controller's (a pod it creates may run as the controller): protect it like the controller's; a right limited by name to either ServiceAccount is not seen by this check"
    if [ -n "$tk_rep" ]; then
      warn "controller token: subjects other than cluster administrators hold rights that give the controller's token in namespace $ns (exec, attach, port-forward or ephemeral containers into its pods, a token request, impersonation, creating or changing pods, creating workloads that make pods, reading or creating Secrets, changing its Deployments or ReplicaSets, binding or escalating roles, the nodes' kubelet proxy): $tk_rep. Keep these rights with cluster administrators (docs/admin-guide.md, \"Protecting the controller's token\"; $tk_not)"
    else
      pass "controller token: of the rights checked (exec, attach, port-forward and ephemeral containers into the pods of namespace $ns, token requests, impersonation, creating or changing pods, creating workloads that make pods, Secrets, Deployments, ReplicaSets, binding or escalating roles, the nodes' kubelet proxy), only cluster administrators and platform components hold any ($tk_not)"
    fi
  fi
  if ! tk_sec="$(oc -n "$ns" get secrets --field-selector type=kubernetes.io/service-account-token \
    -o 'jsonpath={range .items[*]}{.metadata.annotations.kubernetes\.io/service-account\.name}{" "}{.metadata.name}{"\n"}{end}' 2>/dev/null)"; then
    warn "controller token: cannot list the token Secrets of namespace $ns"
  else
    tk_long="$(printf '%s\n' "$tk_sec" | tr -d '\r' | awk '$1 == "opengpuaas-controller" || $1 == "opengpuaas-portal" {print $2 " (" $1 ")"}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
    if [ -n "$tk_long" ]; then
      warn "controller token: long-lived token Secrets exist for the product's ServiceAccounts in namespace $ns: $tk_long. They never expire; the pods use projected tokens and need none: delete them"
    else
      pass "controller token: no long-lived token Secret for the controller or the portal in namespace $ns"
    fi
  fi
fi

# 12c. The audit log that detects a stolen controller token (decision 56).
# The rule on a removed reservedFor pod entry needs the request bodies of
# the controller's writes; OpenShift's Default profile logs metadata only.
# The first customRules entry whose group holds the controller's
# ServiceAccount decides, else the profile (empty is Default). A warning only.
# stdout only is the answer: a warning on stderr must not be read as the profile.
au_err="$(mktemp)"
if ! au="$(oc get apiservers.config.openshift.io cluster -o 'jsonpath={.spec.audit.profile}{"\n"}{range .spec.audit.customRules[*]}{.group}{"="}{.profile}{"\n"}{end}' 2>"$au_err")"; then
  warn "audit log: cannot read the API server's audit settings (apiservers.config.openshift.io cluster): $(head -n 1 "$au_err")"
else
  au_eff="$(printf '%s\n' "$au" | tr -d '\r' | awk -v g="system:serviceaccounts:${ns:-opengpuaas}" '
    NR == 1 { top = $0; next }
    !done && index($0, "=") { i = index($0, "="); grp = substr($0, 1, i - 1)
      if (grp == g || grp == "system:serviceaccounts" || grp == "system:authenticated") { print substr($0, i + 1) ", customRules group " grp; done = 1 } }
    END { if (!done) print (top == "" ? "Default" : top) ", the profile" }')"
  case "${au_eff%%,*}" in
    WriteRequestBodies|AllRequestBodies)
      pass "audit log: the API server logs request bodies for the application's ServiceAccounts ($au_eff), so the rule on the controller's reservedFor removals can be written (docs/admin-guide.md, \"Protecting the controller's token\")" ;;
    *)
      warn "audit log: the API server logs no request bodies for the application's ServiceAccounts ($au_eff): the audit-log rule that detects a stolen controller token removing a running pod's reservedFor entry cannot be written. Set spec.audit.profile WriteRequestBodies on apiservers.config.openshift.io cluster, or a customRules entry for group system:serviceaccounts:${ns:-opengpuaas} with profile WriteRequestBodies (docs/admin-guide.md, \"Protecting the controller's token\")" ;;
  esac
fi
rm -f "$au_err"

# 13. Route admission of the routers. An IngressController with
# spec.routeAdmission.namespaceOwnership InterNamespaceAllowed lets a Route
# of another namespace claim a longer path under the portal's host, such as
# /oauth/callback, and receive the OAuth redirects; install.sh and the
# operator then refuse to write the redirect URI. Check 19 sends this login's
# token through a Route only when at least one IngressController is listed
# and every one is Strict (ic_strict=1).
ic_strict=0
if ! ics="$(oc -n openshift-ingress-operator get ingresscontrollers -o 'jsonpath={range .items[*]}{.metadata.name}{"="}{.spec.routeAdmission.namespaceOwnership}{"\n"}{end}' 2>/dev/null)"; then
  warn "cannot list the IngressControllers of openshift-ingress-operator to check their route admission"
else
  shared="$(printf '%s\n' "$ics" | tr -d '\r' | awk -F= 'NF == 2 && $2 != "" && $2 != "Strict" {print $1 "=" $2}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
  if [ -n "$shared" ]; then
    warn "IngressControllers that let Routes of other namespaces claim a host (namespaceOwnership: $shared): the portal's Route must be admitted only by routers with Strict, or install.sh and the operator refuse to write the OAuth redirect URI"
  elif [ -z "$(printf '%s' "$ics" | tr -d '\r\n')" ]; then
    warn "no IngressController found in openshift-ingress-operator: the route admission of the routers that serve Routes is not known"
  else
    ic_strict=1
    pass "every IngressController keeps a host to one namespace (routeAdmission.namespaceOwnership Strict)"
  fi
fi

# The settings of the rendered overlay (ag_awk, defined above).
ag_out=""
[ -n "$rendered" ] && ag_out="$(printf '%s\n' "$rendered" | tr -d '\r' | awk "$ag_awk")"

# 14. Every DeviceClass outside the pools is proved not to select a pool
# driver's devices. The write protection covers the pools and the protected
# classes only (--pools, the policies' pools literals, and the parameter
# ConfigMap's protectedDeviceClasses with the protectedDeviceClasses
# literal of the three user-side policies, decision 48), so a DeviceClass
# outside them that can select the same driver's devices (the NVIDIA DRA
# driver ships gpu.nvidia.com and mig.nvidia.com) lets anyone with edit in a
# namespace claim a GPU with no quota, expiry or portal. A protected class
# is not a pool and adds no pool driver; it is skipped like a pool. The
# protected classes are read from the parameter ConfigMap (check 15
# compares them with the policies' literals). The rule is that of
# internal/pools (PoolDrivers, AnchoredPins, Bypassing), which the operator
# applies and the controller warns with; keep them equal (a Go test,
# internal/pools TestPreflightParity, runs this program on the Go tests'
# cases). A class is pinned to a driver when one of its selectors is: the
# whole expression, or a top-level && conjunct of it, is exactly
# device.driver == "<driver>" (either quote style, operands in either
# order), and the expression has no || or ? at the top level and no // or
# backslash (device.driver == "x" && (a || b) is pinned to x). The pool
# drivers are the pins of the pool classes; a pool class without one FAILs,
# since the drivers it reaches cannot be told. A class outside the pools is
# safe only when it is pinned to a driver that is not a pool driver. Every
# other class FAILs (no selector, true, !=, startsWith, attributes only),
# unless it is pinned to no driver and listed in
# PREFLIGHT_ACKNOWLEDGED_CLASSES; the PASS line names the acknowledged
# classes that would otherwise fail. While a pool has no DeviceClass its
# drivers are unknown: the check FAILs if any class outside the pools is
# not acknowledged, and only WARNs when there is none.
IFS= read -r -d '' pc_awk <<'AWK' || true
function trim(s) { sub(/^[ \t\r\n]+/, "", s); sub(/[ \t\r\n]+$/, "", s); return s }
# poolpins(c): adds the drivers pool class c is pinned to (anchored, over
# all its selectors) to drv and dl, and returns how many pins it has.
function poolpins(c,   j, k, n) {
  n = 0
  for (j = 1; j <= nsel[c]; j++) {
    if (expr[c, j] == "") continue
    anchored(expr[c, j])
    for (k = 1; k <= napin; k++) {
      if (!(apin[k] in drv)) { drv[apin[k]] = 1; dl[++ndrv] = apin[k] }
      n++
    }
  }
  return n
}
# pinned(c): how many pins the selectors of class c have.
function pinned(c,   j, n) {
  n = 0
  for (j = 1; j <= nsel[c]; j++) if (expr[c, j] != "") { anchored(expr[c, j]); n += napin }
  return n
}
# anchored(e): sets apin[1..napin] to the drivers e is pinned to.
function anchored(e,   i, n, ch, nx, qc, depth, start, p, part) {
  napin = 0
  if (index(e, "\\") || index(e, dq dq dq) || index(e, sq sq sq)) return
  qc = ""; depth = 0; start = 1; n = 0
  for (i = 1; i <= length(e); i++) {
    ch = substr(e, i, 1)
    if (qc != "") { if (ch == qc) qc = ""; continue }
    nx = substr(e, i + 1, 1)
    if (ch == dq || ch == sq) qc = ch
    else if ((depth == 0 && (ch == "?" || (ch == "|" && nx == "|"))) || (ch == "/" && nx == "/")) return
    else if (ch == "(" || ch == "[" || ch == "{") depth++
    else if (ch == ")" || ch == "]" || ch == "}") { depth--; if (depth < 0) return }
    else if (ch == "&" && nx == "&" && depth == 0) { part[++n] = substr(e, start, i - start); i++; start = i + 1 }
  }
  if (qc != "" || depth != 0) return
  part[++n] = substr(e, start)
  for (i = 1; i <= n; i++) {
    p = trim(part[i])
    if (p ~ fwd) { sub(/^device\.driver[ \t\r\n]*==[ \t\r\n]*/, "", p); apin[++napin] = substr(p, 2, length(p) - 2) }
    else if (p ~ rev) { sub(/[ \t\r\n]*==[ \t\r\n]*device\.driver$/, "", p); apin[++napin] = substr(p, 2, length(p) - 2) }
  }
}
BEGIN {
  sq = sprintf("%c", 39); dq = "\""
  fwd = "^device\\.driver[ \t\r\n]*==[ \t\r\n]*(" dq "[^" dq "]+" dq "|" sq "[^" sq "]+" sq ")$"
  rev = "^(" dq "[^" dq "]+" dq "|" sq "[^" sq "]+" sq ")[ \t\r\n]*==[ \t\r\n]*device\\.driver$"
  np = split(pools, pl, ",")
  for (i = 1; i <= np; i++) ispool[pl[i]] = 1
  nq = split(protected, ql, ",")
  for (i = 1; i <= nq; i++) isprot[ql[i]] = 1
  na = split(ack, al, ",")
  for (i = 1; i <= na; i++) isack[al[i]] = 1
  nc = 0; ndrv = 0
}
/^@@class / { nc++; name[nc] = substr($0, 9); nsel[nc] = 0; next }
/^@@sel$/ && nc > 0 { nsel[nc]++; k = nc SUBSEP nsel[nc]; expr[k] = ""; started[k] = 0; next }
nc > 0 && nsel[nc] > 0 {
  k = nc SUBSEP nsel[nc]
  expr[k] = started[k] ? expr[k] "\n" $0 : $0
  started[k] = 1
}
END {
  for (c = 1; c <= nc; c++) if (name[c] in ispool) { found[name[c]] = 1; if (poolpins(c) == 0) print "@@unknown " name[c] }
  for (i = 1; i <= np; i++) if (!(pl[i] in found)) print "@@missing " pl[i]
  # The drivers, sorted (bytewise: the script runs awk with LC_ALL=C).
  for (i = 2; i <= ndrv; i++) { t = dl[i]; for (j = i - 1; j >= 1 && dl[j] > t; j--) dl[j + 1] = dl[j]; dl[j + 1] = t }
  out = ""
  for (i = 1; i <= ndrv; i++) out = out (i > 1 ? "," : "") dl[i]
  print "@@drivers " out
  # The classes neither pools nor acknowledged pin-less classes: none is
  # proved safe while a pool has no DeviceClass, since its drivers are
  # unknown (a pinned class may be pinned to them).
  no = 0
  for (c = 1; c <= nc; c++) if (!(name[c] in ispool) && !(name[c] in isprot) && !((name[c] in isack) && pinned(c) == 0)) no++
  print "@@outside " no
  for (c = 1; c <= nc; c++) {
    if ((name[c] in ispool) || (name[c] in isprot)) continue
    safe = 0; first = ""
    for (j = 1; j <= nsel[c]; j++) {
      if (expr[c, j] == "") continue
      anchored(expr[c, j])
      for (k = 1; k <= napin; k++) { if (first == "") first = apin[k]; if (!(apin[k] in drv)) safe = 1 }
    }
    # An acknowledgement covers only a class pinned to no driver.
    if (!safe) print ((name[c] in isack) && first == "" ? "@@acknowledged " name[c] : "@@bypass " name[c] " " (first == "" ? "-" : first))
  }
}
AWK
# The managed pools, of now or ever (decision 121): their names are in the live
# policy, not in the overlay, and it protects them. Kustomize has none.
if mn_names="$(oc get validatingadmissionpolicy gpu-claim-write-protection --ignore-not-found -o 'jsonpath={.spec.variables[?(@.name=="managedNames")].expression}' 2>/dev/null)" &&
  mn_names="$(printf '%s' "$mn_names" | tr -d ' \t\r\n')" && [ -z "$(printf '%s' "$mn_names" | sed 's/^\[\("[a-z0-9.,"-]*"\)\{0,1\}\]$//')" ]; then
  mn_names="$(printf '%s' "$mn_names" | tr -d '[]"')"
else
  mn_names=""
  warn "cannot read the names of the managed pools (managedNames of the live policy gpu-claim-write-protection): their DeviceClasses count as classes outside the pools, and claims for them are not listed"
fi
pc_pools=""
pc_protected=""
pc_drivers=""
pc_unknown=""
if [ "$dra_ok" -ne 1 ]; then
  warn "DeviceClasses outside the pools not checked (DRA API not served)"
elif [ -z "$rendered" ]; then
  warn "DeviceClasses outside the pools not checked (the overlay does not build)"
else
  # The controller's --pools (check 15 compares it with the others).
  pc_pools="$(printf '%s\n' "$ag_out" | awk '$1 == "deploy" && $2 == "controller" && $3 == "pools" && $4 != "-" {print $4; exit}')"
  # The protected classes of the parameter ConfigMap (check 15 compares
  # them with the policies' literals); none when the key is absent.
  pc_protected="$(printf '%s\n' "$ag_out" | awk '$1 == "configmap" && $3 == "protected" && $4 != "-" {print $4; exit}')"
  pc_ack="$(normalise_list "${PREFLIGHT_ACKNOWLEDGED_CLASSES:-}")"
  case "$pc_ack" in
    *[!a-z0-9.,-]*) pc_ack_ok=0 ;;
    *) pc_ack_ok=1 ;;
  esac
  if [ -z "$pc_pools" ]; then
    # An overlay with an empty list ends here too: only the operator makes
    # managed pools, and it checks its own list.
    fail "cannot read the controller's --pools (Deployment labelled app.kubernetes.io/component: controller) from the rendered overlay to check the DeviceClasses outside the pools, or the list is empty: an overlay needs at least one pool, and an installation with managed pools only (GPUPoolClass) needs the operator"
  elif [ "$pc_ack_ok" -ne 1 ]; then
    fail "PREFLIGHT_ACKNOWLEDGED_CLASSES ($pc_ack) is not a comma-separated list of DeviceClass names"
  elif [ -n "$(printf '%s' "$pc_protected" | tr -d 'a-z0-9.,-')" ]; then
    fail "the parameter ConfigMap's protectedDeviceClasses ($pc_protected) is not a comma-separated list of DeviceClass names"
  elif ! pc_list="$(oc get deviceclasses.resource.k8s.io -o 'jsonpath={range .items[*]}{"@@class "}{.metadata.name}{"\n"}{range .spec.selectors[*]}{"@@sel\n"}{.cel.expression}{"\n"}{end}{end}' 2>/dev/null)"; then
    fail "cannot list the DeviceClasses to check the classes outside the pools"
  else
    pc_out="$(printf '%s\n' "$pc_list" | tr -d '\r' | LC_ALL=C awk -v pools="$pc_pools" -v protected="$pc_protected,$mn_names" -v ack="$pc_ack" "$pc_awk")"
    pc_missing="$(printf '%s\n' "$pc_out" | sed -n 's/^@@missing //p' | tr '\n' ' ' | sed 's/ $//')"
    pc_unknown="$(printf '%s\n' "$pc_out" | sed -n 's/^@@unknown //p' | tr '\n' ' ' | sed 's/ $//; s/ /, /g')"
    pc_drivers="$(printf '%s\n' "$pc_out" | sed -n 's/^@@drivers //p')"
    pc_acked="$(printf '%s\n' "$pc_out" | sed -n 's/^@@acknowledged //p' | tr '\n' ' ' | sed 's/ $//; s/ /, /g')"
    pc_outside="$(printf '%s\n' "$pc_out" | sed -n 's/^@@outside //p')"
    pc_bad="$(printf '%s\n' "$pc_out" | sed -n 's/^@@bypass //p' | awk -v ack=",$pc_ack," 'NF == 2 {
      n = $1 " (" ($2 == "-" ? "pinned to no driver" : "pool driver " $2)
      if ($2 != "-" && index(ack, "," $1 ",")) n = n ", acknowledgement ignored"
      print n ")"}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
    pc_ok=1
    if [ -n "$pc_missing" ] && [ "${pc_outside:-0}" -gt 0 ]; then
      fail "pools without a DeviceClass ($pc_missing): their drivers are unknown, so the check of the other $pc_outside DeviceClasses (not acknowledged) is incomplete; create the pools' DeviceClasses (install the driver's classes) before installing"
      pc_ok=0
    elif [ -n "$pc_missing" ]; then
      warn "pools without a DeviceClass ($pc_missing): no other DeviceClass that is not acknowledged exists; run preflight again once the driver creates them"
    fi
    if [ -n "$pc_unknown" ]; then
      fail "pool DeviceClasses without a driver pin ($pc_unknown): the driver of their devices cannot be determined, so the classes that bypass them cannot be found; give each a selector device.driver == \"<driver>\""
      pc_ok=0
    fi
    if [ -n "$pc_bad" ]; then
      fail "DeviceClasses outside the pools not pinned to another driver: $pc_bad. Claims through them may bypass the GPU portal's write protection, quotas and expiry: list them as protected classes when they are a driver's or operator's own broad classes (the parameter ConfigMap's protectedDeviceClasses and the protectedDeviceClasses literal of gpu-claim-write-protection, gpu-claim-template-write-protection and gpu-extended-resource-protection; the operator: spec.protectedDeviceClasses; users and the controller can then claim nothing through them), list them as pools (--pools of the controller and the portal, the policies' pools literals and the parameter ConfigMap), disable them in the driver's installation, pin them with a selector device.driver == \"<driver>\" to a driver that is not a pool driver, or, if they are pinned to no driver and harmless, acknowledge them in PREFLIGHT_ACKNOWLEDGED_CLASSES (the operator: spec.acknowledgedDeviceClasses; a class pinned to a pool driver cannot be acknowledged)"
    elif [ "$pc_ok" -eq 1 ]; then
      pass "every DeviceClass outside the pools is protected or pinned to a driver that is not a pool driver (pools: $pc_pools; protected: ${pc_protected:-none}; pool drivers: ${pc_drivers:-none}; acknowledged: ${pc_acked:-none})"
    fi
  fi
fi

# 20. Existing ResourceClaimTemplates and ResourceClaims for the pools or the
# protected classes (decision 48), or for a managed pool of now or ever
# (mn_names), a warning. The write protection refuses
# new ones, but a claim written before the install, or before its class was
# listed, keeps or gets a GPU outside the portal. A template of that age gives
# none (decision 118): the claim made from it is refused, and its pod stays
# pending. Admin access to a protected class still passes: the GPU Operator's
# DCGM exporter and validator, in its own namespace. Listed: every
# template and claim in any namespace whose requests (exact or an
# alternative) name a pool or a protected class, except the controller's
# claims: labelled app.kubernetes.io/part-of=opengpuaas, with a controller
# owner reference whose kind, name and UID are those of a GPUReservation
# that exists in the claim's namespace. Whoever could create a claim could
# also write the label and an owner reference, so neither alone is trusted;
# a listed claim that carries the label is marked. An object whose every
# request for a pool or a protected class asks admin access to a protected
# class is expected, not listed (decision 64): Kubernetes allows admin
# access only in the namespaces check 21 warns about, whose risk it is (the
# GPU Operator's two templates and their claims are of that shape); admin
# access to a pool is listed. A claim counts so only while its namespace is
# labelled now (adminns, the namespaces of check 21, read first): the label
# is checked when a claim is created, so a claim outlives its removal, while
# a template there then makes no claim. ec_awk reads first one
# line "@@gr <ns> <name> <uid>" per GPUReservation, then one line per object,
# "<template or claim>|<ns>/<name>|<part-of label>|<controller owner
# kind/name/uid>|<classes>", a class "<name>+true" for an exact request with
# admin access ("<name>+" without, a bare name in an alternative), and prints
# "<kind> <ns>/<name> (<classes>)", or "@@expected <kind> <ns>/<name>
# (<classes>)"; internal/pools TestPreflightExistingClaims and
# TestPreflightExistingClaimsAdminAccess run it.
IFS= read -r -d '' ec_awk <<'AWK' || true
BEGIN {
  n = split(classes, cl, ",")
  for (i = 1; i <= n; i++) if (cl[i] != "") guarded[cl[i]] = 1
  n = split(protected, cl, ",")
  for (i = 1; i <= n; i++) if (cl[i] != "") isprot[cl[i]] = 1
  n = split(adminns, cl, " ")
  for (i = 1; i <= n; i++) labelled[cl[i]] = 1
}
/^@@gr / { gr[$2 SUBSEP $3 SUBSEP $4] = 1; next }
{
  if (split($0, f, "|") < 5) next
  split(f[2], nn, "/"); m = split(f[4], o, "/")
  if (f[1] == "claim" && f[3] == "opengpuaas" && m == 3 && o[1] == "GPUReservation" && ((nn[1] SUBSEP o[2] SUBSEP o[3]) in gr)) next
  m = split(f[5], c, " "); hit = ""; adm = ""; split("", seen); split("", seena)
  live = (f[1] == "template" || (nn[1] in labelled))
  for (i = 1; i <= m; i++) {
    k = c[i]; admin = live && (k ~ /\+true$/); sub(/\+.*$/, "", k)
    if (!(k in guarded)) continue
    if (admin && (k in isprot)) { if (!(k in seena)) { seena[k] = 1; adm = adm (adm == "" ? "" : ", ") k }; continue }
    if (!(k in seen)) { seen[k] = 1; hit = hit (hit == "" ? "" : ", ") k }
  }
  if (hit != "") print f[1] " " f[2] " (" hit ")" (f[3] == "opengpuaas" ? " labelled OpenGPUaaS" : "")
  else if (adm != "") print "@@expected " f[1] " " f[2] " (" adm ")"
}
AWK
# Check 21's list, read here for check 20; on a failed read no claim is
# exempt (ad_fail).
ad_fail=0
ad_ns="$(oc get namespaces -l resource.kubernetes.io/admin-access=true -o 'jsonpath={.items[*].metadata.name}' 2>/dev/null)" || { ad_fail=1; ad_ns=""; }
ad_ns="$(printf '%s' "$ad_ns" | tr -d '\r' | tr -s ' \n' ' ' | sed 's/^ //; s/ $//')"
if [ -z "$pc_pools" ]; then
  warn "existing ResourceClaimTemplates and ResourceClaims not checked (the pools were not read, or the overlay has none: see check 14)"
else
  ec_tmpl='{range .items[*]}{"template|"}{.metadata.namespace}{"/"}{.metadata.name}{"|"}{.metadata.labels.app\.kubernetes\.io/part-of}{"|"}{.metadata.ownerReferences[*].kind}{"|"}{range .spec.spec.devices.requests[*]}{.exactly.deviceClassName}{"+"}{.exactly.adminAccess}{" "}{.firstAvailable[*].deviceClassName}{" "}{end}{"\n"}{end}'
  ec_claim='{range .items[*]}{"claim|"}{.metadata.namespace}{"/"}{.metadata.name}{"|"}{.metadata.labels.app\.kubernetes\.io/part-of}{"|"}{.metadata.ownerReferences[?(@.controller==true)].kind}{"/"}{.metadata.ownerReferences[?(@.controller==true)].name}{"/"}{.metadata.ownerReferences[?(@.controller==true)].uid}{"|"}{range .spec.devices.requests[*]}{.exactly.deviceClassName}{"+"}{.exactly.adminAccess}{" "}{.firstAvailable[*].deviceClassName}{" "}{end}{"\n"}{end}'
  # The reservations; none before the install (no CRD yet), so no claim is
  # skipped then.
  ec_gr="$(oc get gpureservations.opengpuaas.io -A -o 'jsonpath={range .items[*]}{"@@gr "}{.metadata.namespace}{" "}{.metadata.name}{" "}{.metadata.uid}{"\n"}{end}' 2>/dev/null || true)"
  if ! ec_t="$(oc get resourceclaimtemplates.resource.k8s.io -A -o "jsonpath=$ec_tmpl" 2>/dev/null)" ||
     ! ec_c="$(oc get resourceclaims.resource.k8s.io -A -o "jsonpath=$ec_claim" 2>/dev/null)"; then
    warn "cannot list the ResourceClaimTemplates and ResourceClaims of every namespace to find those for the pools or the protected classes"
  else
    ec_all="$(printf '%s\n%s\n%s\n' "$ec_gr" "$ec_t" "$ec_c" | tr -d '\r' | awk -v classes="$pc_pools,$pc_protected,$mn_names" -v protected="$pc_protected" -v adminns="$ad_ns" "$ec_awk")"
    ec_out="$(printf '%s\n' "$ec_all" | grep -v '^@@expected ' | tr '\n' ';' | sed 's/;*$//; s/;/; /g')"
    ec_exp="$(printf '%s\n' "$ec_all" | sed -n 's/^@@expected //p' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
    ec_exp="${ec_exp:+. Not counted, admin access to a protected class only, templates, and claims in the namespaces check 21 lists as labelled now (the DCGM exporter and validator of the GPU Operator): $ec_exp}"
    if [ -n "$ec_out" ]; then
      warn "ResourceClaimTemplates and ResourceClaims for the pools or the protected classes that are not OpenGPUaaS's own: $ec_out. The write protection refuses new ones. An existing claim keeps or gets a GPU without a reservation, and a pod that uses an existing template stays pending: delete those that no platform component needs, and keep pod creation in the GPU Operator's nvidia-gpu-operator to cluster administrators (docs/install.md, \"Prerequisites\")$ec_exp"
    else
      pass "no ResourceClaimTemplate or ResourceClaim requests a pool or a protected class, apart from the controller's claims$ec_exp"
    fi
  fi
fi

# 21. Namespaces labelled for admin access (decision 48), a warning.
# Kubernetes allows a claim or template with adminAccess: true only in a
# namespace labelled resource.kubernetes.io/admin-access=true, and such a
# claim whose every request asks admin access passes the write protection
# for a protected class. Whoever may create claims, claim templates or pods
# in such a namespace can then use, fill the memory of and observe every
# device of a protected class, the pools' GPUs other teams hold included,
# with no reservation. Listed: the namespaces that carry the label.
# (ad_ns and ad_fail are read before check 20.)
if [ "$ad_fail" -eq 1 ]; then
  warn "admin access: cannot list the namespaces labelled resource.kubernetes.io/admin-access"
elif [ -n "$ad_ns" ]; then
  warn "admin access: the namespaces $(printf '%s' "$ad_ns" | sed 's/ /, /g') are labelled resource.kubernetes.io/admin-access. Whoever may create ResourceClaims, ResourceClaimTemplates or pods there can claim admin access to every device of a protected class${pc_protected:+ ($pc_protected)}: use it, fill its memory and see the work of the team that holds it. Keep the label to the GPU operator's own namespace (nvidia-gpu-operator), and pod and claim creation there to cluster administrators"
else
  pass "admin access: no namespace is labelled resource.kubernetes.io/admin-access"
fi

# 22. A ResourceSlice with no device (check_empty_slices).
if [ "$dra_ok" -eq 1 ]; then
  check_empty_slices
else
  warn "empty ResourceSlices not checked (DRA API not served)"
fi

# The rules of internal/teams ParseKeys, on three lines: the team key, the
# organisation key (empty: off), the level key (empty: none). Prints ok, or
# "bad " and the reason.
IFS= read -r -d '' tk_awk <<'AWK' || true
# qualified(k): "" when k is a label key (IsQualifiedName), else why not.
function qualified(k,   n, part, name) {
  n = split(k, part, "/")
  if (n > 2) return "has more than one /"
  name = k
  if (n == 2) {
    name = part[2]
    if (length(part[1]) > 253 || part[1] !~ /^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$/) return "has a prefix that is not a DNS subdomain"
  }
  if (length(name) > 63) return "has a name longer than 63 characters"
  if (name !~ /^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$/) return "has a name that is not alphanumeric with - _ . inside"
  return ""
}
# check(what, k): "" when k is a valid key outside the reserved prefixes.
function check(what, k,   why, n, part, i, r) {
  if (k == "") return what " is required"
  why = qualified(k)
  if (why != "") return what " \"" k "\" is not a label key: it " why
  if (split(k, part, "/") == 2) {
    n = split("kubernetes.io k8s.io openshift.io", r, " ")
    for (i = 1; i <= n; i++) {
      if (part[1] == r[i] || substr(part[1], length(part[1]) - length(r[i])) == "." r[i]) return what " \"" k "\" uses the prefix " r[i] ", which the platform reserves"
    }
  }
  return ""
}
NR == 1 { team = $0 }
NR == 2 { org = $0 }
NR == 3 { level = $0 }
END {
  why = check("teamLabel", team)
  if (why == "" && org != "") why = check("organisationLabel", org)
  if (why == "" && org != "" && org == team) why = "organisationLabel and teamLabel are both \"" team "\": they must differ"
  if (why == "" && level != "") why = check("levelLabel", level)
  if (why == "" && level != "" && level == team) why = "levelLabel and teamLabel are both \"" team "\": they must differ"
  if (why == "" && level != "" && level == org) why = "levelLabel and organisationLabel are both \"" org "\": they must differ"
  print (why == "" ? "ok" : "bad " why)
}
AWK

# 15. The pools and the allocation pod's toleration keys agree. The
# controller's and the portal's --pools, the pools literal of every policy
# that has one, and the parameter ConfigMap's pools key must name the same
# DeviceClasses, or a pool is offered but not protected (or protected but
# not offered); and the policy literal allocationPodTolerationKeys must be
# a list of quoted strings equal to the controller's
# --allocation-pod-tolerations ([] for none), or the allocation pods are
# refused. Lists are compared sorted. The protected DeviceClasses (decision
# 48) likewise agree in the parameter ConfigMap and the three user-side
# policies, and none is a pool. Then the team label key, and the label keys
# of namespace-label-fence (see below).
if [ -z "$rendered" ]; then
  warn "pools and toleration keys not compared (the overlay does not build)"
else
  ag_pools="$(printf '%s\n' "$ag_out" | awk 'NF == 4 && $3 == "pools"')"
  ag_missing=""
  for ag_want in "deploy controller" "deploy portal" "policy" "configmap"; do
    printf '%s\n' "$ag_pools" | grep -q "^$ag_want " || ag_missing="$ag_missing${ag_missing:+, }$ag_want"
  done
  ag_values="$(printf '%s\n' "$ag_pools" | awk '{print $4}' | sort -u)"
  if [ -n "$ag_missing" ]; then
    fail "cannot find the pools of: $ag_missing in the rendered overlay"
  elif [ "$(printf '%s\n' "$ag_values" | wc -l | tr -d ' ')" -ne 1 ] || [ "$ag_values" = BAD ] || [ "$ag_values" = - ]; then
    fail "the pools disagree: $(printf '%s\n' "$ag_pools" | awk '{print $1 " " $2 "=" ($4 == "BAD" ? "(not a list of quoted strings)" : $4)}' | tr '\n' ';' | sed 's/;$//; s/;/; /g'). The controller's and the portal's --pools, the policies' pools literals and the parameter ConfigMap's pools key must list the same DeviceClasses"
  else
    pass "the pools agree in the controller, the portal, $(printf '%s\n' "$ag_pools" | grep -c '^policy ') policies and the parameter ConfigMap ($ag_values)"
  fi
  # The protected classes (decision 48): the parameter ConfigMap's
  # protectedDeviceClasses and the literal of the three user-side policies
  # name the same classes (none is written "" and []), and none is a pool.
  ag_prot="$(printf '%s\n' "$ag_out" | awk 'NF == 4 && $3 == "protected"')"
  ag_prot_missing=""
  for ag_want in "configmap" "policy gpu-claim-write-protection" "policy gpu-claim-template-write-protection" "policy gpu-extended-resource-protection"; do
    printf '%s\n' "$ag_prot" | grep -q "^$ag_want " || ag_prot_missing="$ag_prot_missing${ag_prot_missing:+, }$ag_want"
  done
  ag_prot_values="$(printf '%s\n' "$ag_prot" | awk '{print $4}' | sort -u)"
  ag_prot_overlap="$(printf '%s\n' "$ag_prot_values" | awk -v pools=",$(printf '%s\n' "$ag_pools" | awk '$4 != "BAD" && $4 != "-" {print $4}' | tr '\n' ','),"  '{
    n = split($0, a, ","); for (i = 1; i <= n; i++) if (a[i] != "" && a[i] != "-" && index(pools, "," a[i] ",")) print a[i] }' | sort -u | tr '\n' ' ' | sed 's/ $//; s/ /, /g')"
  if [ -n "$ag_prot_missing" ]; then
    fail "cannot find the protected DeviceClasses (protectedDeviceClasses) of: $ag_prot_missing in the rendered overlay"
  elif [ "$(printf '%s\n' "$ag_prot_values" | wc -l | tr -d ' ')" -ne 1 ] || [ "$ag_prot_values" = BAD ]; then
    fail "the protected DeviceClasses disagree: $(printf '%s\n' "$ag_prot" | awk '{print $1 " " $2 "=" ($4 == "BAD" ? "(not a list of quoted strings)" : ($4 == "-" ? "none" : $4))}' | tr '\n' ';' | sed 's/;$//; s/;/; /g'). The parameter ConfigMap's protectedDeviceClasses and the protectedDeviceClasses literals of the three user-side policies must list the same DeviceClasses, or a class is reported protected but users can claim through it"
  elif [ -n "$ag_prot_overlap" ]; then
    fail "DeviceClasses both pools and protected: $ag_prot_overlap. A protected class is never offered: list each class in one of the two"
  else
    pass "the protected DeviceClasses agree in the parameter ConfigMap and 3 policies ($([ "$ag_prot_values" = - ] && echo none || echo "$ag_prot_values"))"
  fi
  ag_tol="$(printf '%s\n' "$ag_out" | awk 'NF == 4 && $3 == "tolerations"')"
  ag_ctl="$(printf '%s\n' "$ag_tol" | awk '$1 == "deploy" && $2 == "controller" {print $4}')"
  ag_lit="$(printf '%s\n' "$ag_tol" | awk '$1 == "policy" {print $4}' | sort -u)"
  # No argument and a literal: the controller tolerates nothing.
  if [ "$ag_ctl" = ABSENT ] && [ -n "$ag_lit" ]; then ag_ctl=-; fi
  if [ -z "$ag_ctl" ]; then
    fail "cannot find the controller Deployment (label app.kubernetes.io/component: controller) in the rendered overlay"
  elif [ "$ag_ctl" = ABSENT ]; then
    warn "the overlay's base has no allocation pod toleration keys (no --allocation-pod-tolerations, no literal allocationPodTolerationKeys): a release older than this script; tainted GPU nodes cannot be used"
  elif [ -z "$ag_lit" ]; then
    fail "no policy carries the literal allocationPodTolerationKeys (controller-restrictions-pods), but the controller has --allocation-pod-tolerations: the policy refuses its allocation pods"
  elif [ "$ag_lit" != "$ag_ctl" ]; then
    fail "the policy literal allocationPodTolerationKeys ($(printf '%s\n' "$ag_tol" | awk '$1 == "policy" {print $2 "=" ($4 == "BAD" ? "(not a list of quoted strings)" : ($4 == "-" ? "[]" : $4))}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')) must be a list of quoted strings equal to the controller's --allocation-pod-tolerations ($([ "$ag_ctl" = - ] && echo empty || echo "$ag_ctl"); empty is written []), or the allocation pods are refused"
  else
    pass "the allocation pod's toleration keys agree in the controller and the policy ($([ "$ag_ctl" = - ] && echo none || echo "$ag_ctl"))"
  fi
  # The team label key: the parameter ConfigMap's teamLabel and
  # organisationLabel pass the rules of internal/teams ParseKeys (tk_awk; a
  # Go test, internal/pools TestPreflightTeamKeysParity, runs it on their
  # cases), and the teamLabel literal of each policy that reads namespaces
  # without the ConfigMap equals the ConfigMap's. A key the platform sets on
  # every namespace would give every namespace a team; a literal that
  # differs refuses the controller's pods and claims, or opens its fence.
  ag_team="$(printf '%s\n' "$ag_out" | sed -n 's/^configmap [^ ]* teamlabel //p' | head -n 1)"
  ag_org="$(printf '%s\n' "$ag_out" | sed -n 's/^configmap [^ ]* orglabel //p' | head -n 1)"
  ag_level="$(printf '%s\n' "$ag_out" | sed -n 's/^configmap [^ ]* levellabel //p' | head -n 1)"
  ag_keys="$(printf '%s\n%s\n%s\n' "$ag_team" "$ag_org" "$ag_level" | awk "$tk_awk")"
  ag_lits="$(printf '%s\n' "$ag_out" | awk '$1 == "policy" && $3 == "teamlabel"')"
  ag_lit_missing=""
  for ag_p in controller-restrictions-pods controller-restrictions-claims gpureservation-team-policy namespace-label-fence gpu-extended-resource-protection; do
    printf '%s\n' "$ag_lits" | grep -q "^policy $ag_p teamlabel " || ag_lit_missing="$ag_lit_missing${ag_lit_missing:+, }$ag_p"
  done
  ag_lit_bad="$(printf '%s\n' "$ag_lits" | awk -v want="$ag_team" 'NF >= 3 {
    v = $0; sub(/^policy [^ ]* teamlabel /, "", v)
    if (v != want) print $2 "=" (v == "BAD" ? "(not a quoted string)" : v)}' | tr '\n' ';' | sed 's/;$//; s/;/; /g')"
  if [ "$ag_keys" != ok ]; then
    fail "the parameter ConfigMap's ${ag_keys#bad }: set teamLabel (and organisationLabel and levelLabel, or leave them empty; the three differ) to a label key that only cluster administrators set, outside kubernetes.io, k8s.io and openshift.io"
  elif [ -n "$ag_lit_missing" ]; then
    fail "no teamLabel literal in: $ag_lit_missing in the rendered overlay; each must equal the parameter ConfigMap's teamLabel ($ag_team)"
  elif [ -n "$ag_lit_bad" ]; then
    fail "the teamLabel literals disagree with the parameter ConfigMap's teamLabel ($ag_team): $ag_lit_bad. Set each to \"$ag_team\" (the example overlay's replacements copy it)"
  else
    pass "the team label key $ag_team is valid and agrees in the parameter ConfigMap and 5 policies${ag_org:+ (organisation key $ag_org)}"
  fi
  # The fence of the portal's labeler token (decision 24): the organisation
  # and level literals of namespace-label-fence equal the parameter
  # ConfigMap's organisationLabel and levelLabel (its team literal is
  # checked above). A literal that differs lets a portal token change
  # another label, or refuses the portal's writes.
  ag_f_org="$(printf '%s\n' "$ag_out" | awk '$1 == "policy" && $2 == "namespace-label-fence" && $3 == "orglabel" {print "x" $4; exit}')"
  ag_f_level="$(printf '%s\n' "$ag_out" | awk '$1 == "policy" && $2 == "namespace-label-fence" && $3 == "levellabel" {print "x" $4; exit}')"
  if [ -z "$ag_f_org" ] || [ -z "$ag_f_level" ]; then
    fail "no organisationLabel and levelLabel literals in namespace-label-fence in the rendered overlay; they must equal the parameter ConfigMap's organisationLabel (${ag_org:-empty}) and levelLabel (${ag_level:-empty})"
  elif [ "$ag_f_org" != "x$ag_org" ] || [ "$ag_f_level" != "x$ag_level" ]; then
    fail "namespace-label-fence's literals (organisationLabel ${ag_f_org#x}, levelLabel ${ag_f_level#x}) disagree with the parameter ConfigMap's (${ag_org:-empty}, ${ag_level:-empty}): a portal token would change other labels than the team, organisation and level. Set them equal (the example overlay's replacements copy them)"
  else
    pass "namespace-label-fence's label keys agree with the parameter ConfigMap (team $ag_team, organisation ${ag_org:-off}, level ${ag_level:-none})"
  fi
fi

# 19. The Prometheus activity source (decision 14), only when the overlay sets
# --activity-source=prometheus (deploy/components/activity-prometheus): its
# arguments pass the controller's rules (ac_awk, run by internal/pools
# TestPreflightActivityParity on the cases of usage.ValidatePrometheus); the
# namespace of the DCGM exporter exists; the controller's ServiceAccount may
# get pods.metrics.k8s.io there, the right the Thanos querier's tenancy port
# 9092 checks (to confirm on real GPUs); and the querier holds framebuffer
# series of that namespace (a warning only: the exporter may come later).
# The simulated source (development only) fails, unless
# PREFLIGHT_ALLOW_SIMULATED=1.
# Input: the records of ag_awk, and allowsim (PREFLIGHT_ALLOW_SIMULATED).
# Output: none, simulated (allowed), "prometheus <url> <namespace>" with the
# controller's defaults, or "bad <reason>".
IFS= read -r -d '' ac_awk <<'AWK' || true
$1 == "deploy" && $2 == "controller" && $3 == "activitysource" { src = $4 }
$1 == "deploy" && $2 == "controller" && $3 == "activityurl" { url = $4 }
$1 == "deploy" && $2 == "controller" && $3 == "activityns" { ns = $4 }
END {
  if (src == "" || src == "none") { print "none"; exit }
  if (src == "simulated" && allowsim == "1") { print "simulated"; exit }
  if (src == "simulated") {
    print "bad --activity-source=simulated is for development clusters only (anyone who may edit the application namespace can fake GPU activity with it): remove deploy/components/sim-activity from the overlay, or set PREFLIGHT_ALLOW_SIMULATED=1 on a development cluster"; exit
  }
  if (src != "prometheus") { print "bad --activity-source=" src " is not none, prometheus or simulated"; exit }
  if (url == "") url = "https://thanos-querier.openshift-monitoring.svc:9092"
  if (ns == "") ns = "nvidia-gpu-operator"
  if (length(ns) > 63 || ns !~ /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/) { print "bad --activity-namespace=" ns " is not a DNS label"; exit }
  # A host (a name, or an IPv6 address in brackets), then an optional
  # numeric port, as Go's url.Parse and Hostname require.
  if (url !~ /^https:\/\/(\[[0-9a-fA-F:.]+\]|[^][\/?#@:]+)(:[0-9]*)?(\/[^?#@]*)?$/ && url !~ /^http:\/\/(localhost|127\.[0-9]+\.[0-9]+\.[0-9]+|\[::1\])(:[0-9]*)?(\/[^?#@]*)?$/) {
    print "bad --activity-url=" url " must be https (http only on loopback), with a host and no credentials, query or fragment"; exit
  }
  print "prometheus " url " " ns
}
AWK
# ar_awk: "yes" when the rendered overlay holds the Role
# opengpuaas-activity-reader in the namespace ns (a namespace transformer may
# have moved it; a RoleBinding of that name does not count). Run by
# internal/pools TestPreflightActivityRole.
IFS= read -r -d '' ar_awk <<'AWK' || true
function flush() { if (kind == "Role" && name == "opengpuaas-activity-reader" && nsp == ns) found = 1; kind = name = nsp = ""; top = "" }
/^---/ { flush(); next }
/^[A-Za-z]/ { top = $1; if ($1 == "kind:") kind = $2; next }
top == "metadata:" && /^  name: / { name = $2 }
top == "metadata:" && /^  namespace: / { nsp = $2 }
END { flush(); if (found) print "yes" }
AWK
# ac_series NAMESPACE: the number of framebuffer series of the namespace
# (DCGM_FI_DEV_FB_USED_BYTES of dcgm-exporter 4.9, else the older
# DCGM_FI_DEV_FB_USED: the controller reads both), read through the
# querier's Route with this login's token (sent to curl on its standard
# input, never on its command line) and the ingress CA; or "?" and why it is
# not known. Not sent unless every router is Strict (check 13): with
# InterNamespaceAllowed, a Route of another namespace could claim
# /api/v1/query on the querier's host and receive the token (decision 56).
ac_series() {
  [ "$ic_strict" -eq 1 ] || { echo "?the token was not sent: not every IngressController is known to keep a host to one namespace (check 13), so a Route of another namespace could take this path of the querier's host and receive this login's token; check the series once every router has namespaceOwnership Strict"; return; }
  command -v curl >/dev/null 2>&1 || { echo "?curl is not installed"; return; }
  ac_host="$(oc -n openshift-monitoring get route thanos-querier -o jsonpath='{.spec.host}' 2>/dev/null)"
  [ -n "$ac_host" ] || { echo "?the Route openshift-monitoring/thanos-querier cannot be read"; return; }
  ac_tok="$(oc whoami -t 2>/dev/null)"
  [ -n "$ac_tok" ] || { echo "?this login has no token (oc whoami -t)"; return; }
  ac_ca="$(mktemp)"
  oc -n openshift-config-managed get configmap default-ingress-cert -o jsonpath='{.data.ca-bundle\.crt}' >"$ac_ca" 2>/dev/null
  ac_q="query=count(DCGM_FI_DEV_FB_USED_BYTES{namespace=\"$1\"}) or count(DCGM_FI_DEV_FB_USED{namespace=\"$1\"})"
  if [ -s "$ac_ca" ]; then set -- --cacert "$ac_ca"; else set --; fi
  ac_ans="$(printf 'header = "Authorization: Bearer %s"\n' "$ac_tok" |
    curl -sS --max-time 20 --config - "$@" --get --data-urlencode "$ac_q" "https://$ac_host/api/v1/query" 2>&1)"
  rm -f "$ac_ca"
  case "$ac_ans" in
    *'"status":"success"'*'"result":[]'*) echo 0 ;;
    *'"status":"success"'*) printf '%s\n' "$ac_ans" | sed -n 's/.*"value":\[[^,]*,"\([0-9]*\)"\].*/\1/p' | grep . || echo "?unexpected answer" ;;
    *) echo "?the querier answered: $(printf '%s' "$ac_ans" | head -c 200)" ;;
  esac
}
ac="$(printf '%s\n' "$ag_out" | awk -v allowsim="${PREFLIGHT_ALLOW_SIMULATED:-}" "$ac_awk")"
case "$ac" in
  bad\ *) fail "activity source: ${ac#bad }" ;;
  simulated) warn "activity source simulated (development only), allowed by PREFLIGHT_ALLOW_SIMULATED=1: anyone who may edit the application namespace can fake GPU activity" ;;
  prometheus\ *)
    ac_ns="${ac##* }"
    ac_sa="system:serviceaccount:${ns:-opengpuaas}:opengpuaas-controller"
    if ! oc get namespace "$ac_ns" >/dev/null 2>&1; then
      fail "activity source prometheus: the DCGM exporter's namespace $ac_ns does not exist (or cannot be read): install the NVIDIA GPU Operator there, or set --activity-namespace and the namespace of the Role of deploy/components/activity-prometheus to the exporter's"
    else
      pass "activity source prometheus: the DCGM exporter's namespace $ac_ns exists"
      if [ "$(oc auth can-i get pods.metrics.k8s.io -n "$ac_ns" --as="$ac_sa" 2>/dev/null)" = yes ]; then
        pass "activity source prometheus: $ac_sa may get pods.metrics.k8s.io in $ac_ns (the right the querier's tenancy port checks; to confirm on real GPUs)"
      elif [ "$(printf '%s\n' "$rendered" | tr -d '\r' | awk -v ns="$ac_ns" "$ar_awk")" = yes ]; then
        warn "activity source prometheus: $ac_sa may not get pods.metrics.k8s.io in $ac_ns yet (or you may not impersonate it): the overlay's Role opengpuaas-activity-reader in $ac_ns grants it at install; run this again after"
      else
        fail "activity source prometheus: $ac_sa may not get pods.metrics.k8s.io in $ac_ns and the overlay has no Role opengpuaas-activity-reader in $ac_ns: include deploy/components/activity-prometheus (with no namespace transformer moving its Role), or every read is refused and every reservation's usage stays unknown"
      fi
    fi
    ac_n="$(ac_series "$ac_ns")"
    case "$ac_n" in
      \?*) warn "activity source prometheus: the DCGM series were not checked: ${ac_n#\?}" ;;
      0) warn "activity source prometheus: the Thanos querier holds no DCGM framebuffer series (DCGM_FI_DEV_FB_USED_BYTES or DCGM_FI_DEV_FB_USED) with namespace=$ac_ns: is the DCGM exporter running there and scraped? Until it is, every reservation's usage is unknown" ;;
      *) pass "activity source prometheus: the Thanos querier holds $ac_n DCGM framebuffer series with namespace=$ac_ns" ;;
    esac
    ;;
esac

check_token_roles
check_namespace_writers

# 17. The sharing policy, on the pools and drivers of check 14.
if [ "$dra_ok" -ne 1 ]; then
  warn "pool sharing not checked (DRA API not served)"
elif [ -z "$pc_pools" ]; then
  warn "pool sharing not checked (the pools were not read: see check 14)"
else
  check_sharing "$pc_pools" "$pc_drivers"
fi

# 18. The MIG mode, on the drivers of check 14 and the overlay's settings.
if [ "$dra_ok" -ne 1 ]; then
  warn "MIG mode not checked (DRA API not served)"
elif [ -z "$pc_drivers" ]; then
  warn "MIG mode not checked (the pool drivers are unknown: see check 14)"
else
  mm_get() { printf '%s\n' "$ag_out" | awk -v w="$1" -v k="$2" '$1 == w && $3 == k {print $4; exit}'; }
  check_mig_mode "$pc_drivers" "$(mm_get configmap migmode)" "$(mm_get configmap migack)" \
    "$(mm_get deploy typeattr)" "$(mm_get deploy parentattr)" "$(mm_get deploy cardattr)"
fi

# 23. The GPU stack switch, then the device-plugin GPUs on the nodes of the
# pool drivers of check 14.
check_stack_switch "$ag_out"
if [ "$dra_ok" -ne 1 ]; then
  warn "device-plugin GPUs not checked (DRA API not served)"
elif [ -z "$pc_drivers" ]; then
  warn "device-plugin GPUs not checked (the pool drivers are unknown: see check 14); scripts/preflight.sh --check device-plugin looks at every node that publishes a ResourceSlice"
else
  dp_lit="$(printf '%s\n' "$ag_out" | sed -n 's/^policy gpu-extended-resource-protection deviceplugin //p' | head -n 1)"
  if [ -z "$dp_lit" ]; then
    warn "device-plugin GPUs not checked: no devicePluginResourceNames literal in gpu-extended-resource-protection of the rendered overlay"
  else
    check_device_plugin "$pc_drivers" "$dp_lit"
  fi
fi

# 24. The parameter ConfigMap, once gpureservation-policy is bound.
check_policy_params

# 25. The OpenShift AI option.
check_openshift_ai

# 26. The GPU plugin whose DaemonSet install.sh lets the controller read: what
# scripts/grant-rights.sh finds, without creating anything.
gr_rc=0
gr_out="$(OC=oc bash "$(dirname "$0")/grant-rights.sh" --print "$ns" 2>&1)" || gr_rc=$?
gr_ds="$(printf '%s\n' "$gr_out" | sed -n 's/^GPU plugin: \([^,]*\), .*/\1/p')"
gr_bad="$(printf '%s\n' "$gr_out" | sed -n '/^Not to be given yet:$/,/^Nothing was created/{/^  /p;}')"
case "$gr_rc$(printf '%s\n' "$gr_out" | grep '^No pod')" in
  0)
    case "$gr_bad" in
      "" | "  OpenGPUaaS is not installed yet:"*) pass "the GPU plugin's DaemonSet: install.sh lets the controller read $gr_ds, nothing else there" ;;
      *) warn "the GPU plugin's DaemonSet: install.sh lets the controller read $gr_ds only once this is put right:"$'\n'"$gr_bad" ;;
    esac ;;
  3?*) pass "the GPU plugin's DaemonSet: $gr_out" ;;
  3) warn "the GPU plugin's DaemonSet: install.sh gives the controller no right to read it (scripts/grant-rights.sh). To name one during the installation: install.sh --plugin-daemonset with the value printed here. $gr_out" ;;
  *) warn "the GPU plugin's DaemonSet: install.sh gives the controller no right to read it (scripts/grant-rights.sh): $gr_out" ;;
esac

echo "Result: $fails failed, $warns warnings"
[ "$fails" -eq 0 ]
