#!/usr/bin/env bash
# grant-rights.sh - let the controller read NVIDIA's one DaemonSet.
#
# Usage: scripts/grant-rights.sh [--print] [--daemonset NAMESPACE/NAME[@UID]] <application namespace>
#        scripts/grant-rights.sh --remove <application namespace>
#
# The GPU stack switch (docs/install.md) takes a node out only while it can
# read, on the DaemonSet of NVIDIA's DRA GPU plugin, the node rule that keeps
# the plugin off that node. This gives the controller get on that DaemonSet,
# by its name, in its namespace, and nothing else: one Role and one
# RoleBinding, opengpuaas-plugin-reader, in the plugin's namespace.
#
# Without --daemonset it looks for the plugin, shows what it found with the
# exact command, and creates nothing: anybody who may create DaemonSets can
# make one that looks like NVIDIA's, so a person has to name it. With @UID,
# as in that command, a DaemonSet made again since then is refused.
#
#   --print   show what would be created and what is still missing for it
#   --remove  take the right away: the RoleBinding, then, once the API says
#             the controller may no longer read the DaemonSet, the Role
#
# It creates only once the product is installed and protected (protected,
# below). What it finds of an earlier right is never changed or moved: it is
# named, with the command that takes it away.
#
# Exit status: 0 done, or already so; 1 failed or refused; 2 usage; 3 nothing
# created: no plugin found, or not named yet.
#
# Takes oc from $OC, else from PATH. Needs a cluster administrator's login.

set -u

name=opengpuaas-plugin-reader
label=opengpuaas.io/plugin-reader
controller=opengpuaas-controller
OC="${OC:-oc}"

usage() {
  sed -n '4,5s/^# //p' "$0" >&2
  exit 2
}
fail() { echo "grant-rights.sh: $*" >&2; exit 1; }

print_only=0 remove=0 target="" target_uid=""
while [ $# -gt 0 ]; do
  case "$1" in
    --print) print_only=1; shift ;;
    --remove) remove=1; shift ;;
    --daemonset) [ $# -ge 2 ] || usage; target="$2"; shift 2 ;;
    -*) usage ;;
    *) break ;;
  esac
done
[ $# -eq 1 ] || usage
[ "$remove" -eq 0 ] || [ "$target$print_only" = 0 ] || usage
app="$1"
# Names go into YAML, a URL and awk: only what Kubernetes allows in them.
dns='[a-z0-9]([-a-z0-9.]*[a-z0-9])?'
[[ "$app" =~ ^$dns$ ]] || usage
if [ -n "$target" ]; then
  [[ "$target" =~ ^($dns)/($dns)(@([-a-zA-Z0-9]+))?$ ]] || usage
  t_ns="${BASH_REMATCH[1]}" t_name="${BASH_REMATCH[3]}" target_uid="${BASH_REMATCH[6]}" target="${BASH_REMATCH[1]}/${BASH_REMATCH[3]}"
fi
account="system:serviceaccount:$app:$controller"
remove_cmd="scripts/grant-rights.sh --remove $app"
command -v "$OC" >/dev/null 2>&1 || fail "oc not found (set OC or add oc to PATH)"

# Every read prints one line per object, strings quoted by Go's %q: maps have
# sorted keys and no name can break a line, so lines can be compared whole.
q() { printf '{{printf "%%q" %s}}' "$1"; }
deleting='{{if .metadata.deletionTimestamp}} deleting{{end}}'
rbac_group='"apiGroup":"rbac.authorization.k8s.io"'
sa() { printf '[map["kind":"ServiceAccount" "name":"%s" "namespace":"%s"]]' "$1" "$2"; }
ref() { printf 'map[%s "kind":"%s" "name":"%s"]' "$rbac_group" "$1" "$2"; }

# look: every Role and RoleBinding of the cluster into $rbac, and what of
# them concerns the right into $found: "role NS DAEMONSET UID VERSION" and
# "binding NS - UID VERSION" are ours, exactly as this script creates them;
# "other ..." serves our account, or may, and is not; "unrelated ..." is
# somebody else's.
IFS= read -r -d '' look_awk <<'AWK' || true
function serves(s) { # the controller is among these subjects, by itself or by a group
  return index(s, "\"kind\":\"ServiceAccount\" \"name\":\"" controller "\" \"namespace\":\"" app "\"") ||
    index(s, "\"kind\":\"User\" \"name\":\"system:serviceaccount:" app ":" controller "\"") ||
    index(s, "\"kind\":\"Group\" \"name\":\"system:serviceaccounts:" app "\"") ||
    index(s, "\"kind\":\"Group\" \"name\":\"system:serviceaccounts\"") || index(s, "\"kind\":\"Group\" \"name\":\"system:authenticated\"")
}
{ named = $3 == "\"" name "\""; ourlabel = index($6, "\"" label "\":\"" app "\"")
  if (!named && !index($6, "\"" label "\":") && !($1 == "RoleBinding" && $7 == ref)) next
  line[++n] = $0
  if (ourlabel || ($1 == "RoleBinding" && serves($8))) concerns[$2] = 1 }
END {
  if (target != "") concerns[target] = 1
  head = "[map[\"apiGroups\":[\"apps\"] \"resourceNames\":[\""; tail = "\"] \"resources\":[\"daemonsets\"] \"verbs\":[\"get\"]]]"
  for (i = 1; i <= n; i++) {
    split(line[i], f, "\t")
    what = f[1] " " f[3] " in " f[2]
    if (!(f[2] in concerns)) { print "unrelated " what; continue }
    mine = f[3] == "\"" name "\"" && index(f[6], "\"" label "\":\"" app "\"") && index(f[6], "\"app.kubernetes.io/part-of\":\"opengpuaas\"")
    ds = substr(f[7], length(head) + 1, length(f[7]) - length(head) - length(tail))
    if (mine && f[1] == "Role" && f[7] == head ds tail && ds ~ /^[-a-z0-9.]+$/) print "role", f[2], ds, f[4], f[5]
    else if (mine && f[1] == "RoleBinding" && f[7] == ref && f[8] == subjects) print "binding", f[2], "-", f[4], f[5]
    else print "other " what
  }
}
AWK
look() {
  rbac="$("$OC" get roles.rbac.authorization.k8s.io,rolebindings.rbac.authorization.k8s.io -A -o "go-template={{range .items}}{{.kind}}{{\"\\t\"}}{{.metadata.namespace}}{{\"\\t\"}}$(q .metadata.name){{\"\\t\"}}{{.metadata.uid}}{{\"\\t\"}}{{.metadata.resourceVersion}}{{\"\\t\"}}$(q .metadata.labels){{\"\\t\"}}{{if eq .kind \"Role\"}}$(q .rules){{else}}$(q .roleRef){{end}}{{\"\\t\"}}$(q .subjects){{\"\\n\"}}{{end}}")" ||
    { echo "the Roles and RoleBindings of the cluster cannot be read" >&2; return 1; }
  found="$(printf '%s\n' "$rbac" | awk -F '\t' -v app="$app" -v target="${t_ns:-}" -v name="$name" -v label="$label" -v controller="$controller" \
    -v ref="$(ref Role "$name")" -v subjects="$(sa "$controller" "$app")" "$look_awk")" || return 1
  read -r _ r_ns r_ds r_uid r_rv <<<"$(grep '^role ' <<<"$found")"
  read -r _ b_ns _ b_uid b_rv <<<"$(grep '^binding ' <<<"$found")"
}
# one: at most one Role and one RoleBinding of ours, in one namespace, and
# nothing that only looks like them.
one() {
  if grep -q '^other ' <<<"$found" || [ "$(grep -c '^role ' <<<"$found")" -gt 1 ] || [ "$(grep -c '^binding ' <<<"$found")" -gt 1 ] ||
    { [ -n "$b_ns" ] && [ "$b_ns" != "$r_ns" ]; }; then
    echo "these concern the controller's right to read the GPU plugin's DaemonSet, but are not the one Role and RoleBinding $name that this script creates:" >&2
    grep -v '^unrelated ' <<<"$found" | sed 's/^other //; s/^role \([^ ]*\) \([^ ]*\) .*/Role '"$name"' in \1, for the DaemonSet \2/; s/^binding \([^ ]*\) .*/RoleBinding '"$name"' in \1/; s/^/  /' >&2
    echo "Nothing was changed. Look at each, delete what is not needed (oc delete role|rolebinding <name> -n <namespace>), then run this again." >&2
    return 1
  fi
}

# denied: the API says three times in a row, within 30 tries a second apart,
# that the controller may not read the DaemonSet $2 of $1. A sample: it does
# not show that every API server has followed.
may() { "$OC" auth can-i get "daemonsets.apps/$2" -n "$1" "--as=$account" 2>/dev/null; }
denied() {
  local no=0 i answer
  for i in $(seq 30); do
    [ "$i" = 1 ] || sleep 1
    answer="$(may "$1" "$2")"
    case "${answer%$'\r'}" in no | "no - "*) no=$((no + 1)) ;; *) no=0 ;; esac
    [ "$no" -lt 3 ] || return 0
  done
  echo "the API does not confirm that the controller may no longer read the DaemonSet $1/$2 (last answer: ${answer:-none}): something else may give it that right" >&2
  return 1
}
# delete_as_read <roles|rolebindings> UID VERSION: in $r_ns, only as it was
# read. oc delete has no option for that. Git Bash must not turn the path of
# the URL into a file's.
delete_as_read() {
  echo "+ oc delete ${1%s} $name -n $r_ns"
  printf '{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":"%s","resourceVersion":"%s"}}' "$2" "$3" |
    MSYS_NO_PATHCONV=1 "$OC" delete --raw "/apis/rbac.authorization.k8s.io/v1/namespaces/$r_ns/$1/$name" -f - >/dev/null
}
# take_away: the right that look found. The Role is the record of what was
# given: it goes last, once the right is proven gone.
take_away() {
  local ns="$r_ns" ds="$r_ds" uid="$r_uid"
  if [ -n "$b_uid" ]; then
    delete_as_read rolebindings "$b_uid" "$b_rv" || return 1
    { look && one; } || return 1
    [ -z "$b_uid" ] && [ "$r_uid" = "$uid" ] || { echo "the RoleBinding is still there, or the Role was made again" >&2; return 1; }
  fi
  denied "$ns" "$ds" || return 1
  delete_as_read roles "$r_uid" "$r_rv" || return 1
  look || return 1
  [ -z "$r_uid$b_uid" ] || { echo "the right is there again" >&2; return 1; }
  echo "The controller's right to read the DaemonSet $ns/$ds is removed."
}

{ look && one; } || fail "nothing was done. To take the right away: $remove_cmd"
grep '^unrelated ' <<<"$found" | sed 's/^unrelated /Somebody else'"'"'s, left alone: /'

if [ "$remove" -eq 1 ]; then
  if [ -z "$r_uid$b_uid" ]; then
    echo "The controller has no right to read a GPU plugin's DaemonSet: nothing to remove."
    exit 0
  fi
  [ -n "$r_uid" ] || fail "the RoleBinding $name in $b_ns has no Role: delete it (oc delete rolebinding $name -n $b_ns), then run this again"
  take_away || fail "the right is not proven removed; the Role stays until it is. Fix the error above, then run again: $remove_cmd"
  exit 0
fi

# ------------------------------------------------------------- the plugin
# inventory.DRAPlugins for gpu.nvidia.com and inventory.StaysOff, held to them
# by TestGrantRightsParity: a DaemonSet controls the pod, and one container
# mounts a hostPath and names the driver. $spec prints a pod's spec, of other
# programs' environment nothing but DRIVER_NAME.
spec="{{range .volumes}}{{if .hostPath}}V $(q .name){{\"\\n\"}}{{end}}{{end}}{{range .containers}}C{{\"\\n\"}}{{range .volumeMounts}}M $(q .name){{\"\\n\"}}{{end}}{{range .env}}{{if eq .name \"DRIVER_NAME\"}}E $(q .value){{\"\\n\"}}{{end}}{{end}}{{range .command}}A $(q .){{\"\\n\"}}{{end}}{{range .args}}A $(q .){{\"\\n\"}}{{end}}{{end}}"
# shellcheck disable=SC2016 # a template of oc, not the shell's
rule='{{with .spec.template.spec.affinity}}{{with .nodeAffinity}}{{with .requiredDuringSchedulingIgnoredDuringExecution}}{{range .nodeSelectorTerms}}T{{"\n"}}{{range .matchExpressions}}{{if eq .key "opengpuaas.io/gpu-stack"}}{{if eq .operator "DoesNotExist"}}X{{"\n"}}{{else if eq .operator "NotIn"}}{{range .values}}{{if eq . "whole"}}X{{"\n"}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}'
IFS= read -r -d '' plugin_awk <<'AWK' || true
function word(q) { return substr(q, 2, length(q) - 2) }
function container() { if (mounts && names && owner != "" && !seen[owner]++) print owner; mounts = names = 0 }
{ rest = substr($0, 3) }
$1 == "P" { container(); owner = rest; split("", host)
  if (!rule) owner = rest ~ /^[-a-z0-9]+ "DaemonSet" "apps\/[^" ]*" "[-a-z0-9.]+" "[-a-zA-Z0-9]+"$/ ? $2 "/" word($5) "@" word($6) : "" }
$1 == "V" { host[rest] = 1 }
$1 == "C" { container() }
$1 == "M" && rest in host { mounts = 1 }
$1 == "E" && rest == "\"gpu.nvidia.com\"" { names = 1 }
$1 == "A" { # the words of a quoted string, by strings.Fields
  a = substr(rest, 2, length(rest) - 2)
  gsub(/\\\\/, "\001", a)
  gsub(/\\[tnvfr]|\\u(0085|00a0|1680|200[0-9a]|2028|2029|202f|205f|3000)/, " ", a)
  if (a ~ /(^|[ \/])gpu-kubelet-plugin\/*( |$)/) names = 1 }
$1 == "T" { terms++; if (terms > 1 && !off) open = 1; off = 0 }
$1 == "X" { off = 1 }
END { container(); if (rule) print (terms && off && !open) ? "present" : "MISSING (docs/install.md)" }
AWK
# read_target: the DaemonSet $target into ds_uid and node_rule; it must be the
# one named, and run NVIDIA's plugin.
read_target() {
  local text
  text="$("$OC" get daemonsets.apps "$t_name" -n "$t_ns" --ignore-not-found -o "go-template=P {{.metadata.uid}}$deleting{{\"\\n\"}}{{with .spec.template.spec}}$spec{{end}}$rule")" ||
    { echo "the DaemonSet $target cannot be read" >&2; return 1; }
  [ -n "$text" ] || { echo "the DaemonSet $target does not exist" >&2; return 1; }
  { read -r ds_uid; read -r node_rule; } <<<"$(printf '%s\n' "$text" | awk -v rule=1 "$plugin_awk")"
  [ -n "$node_rule" ] || { echo "the DaemonSet $target does not run NVIDIA's GPU plugin" >&2; return 1; }
  [ "${ds_uid% deleting}" = "$ds_uid" ] || { echo "the DaemonSet $target is being deleted" >&2; return 1; }
  [ "$ds_uid" = "${target_uid:-$ds_uid}" ] || { echo "the DaemonSet $target is not the one with the UID $target_uid: it was made again" >&2; return 1; }
}

if [ -z "$target" ]; then
  if [ -n "$b_uid" ]; then
    echo "The controller already has the right to read the DaemonSet $r_ns/$r_ds. Nothing was created."
    exit 0
  fi
  pods="$("$OC" get pods -A -o "go-template={{range .items}}P {{.metadata.namespace}}{{range .metadata.ownerReferences}}{{if .controller}} $(q .kind) $(q .apiVersion) $(q .name) $(q .uid){{end}}{{end}}{{\"\\n\"}}{{with .spec}}$spec{{end}}{{end}}")" ||
    fail "the pods of the cluster cannot be read"
  plugins="$(printf '%s\n' "$pods" | awk "$plugin_awk")"
  if [ -z "$plugins" ]; then
    echo "No pod of NVIDIA's GPU plugin was found. Nothing was created. Install NVIDIA's DRA driver, then run this again: scripts/grant-rights.sh $app"
    exit 3
  fi
  commands=""
  for p in $plugins; do
    target="${p%@*}" target_uid="${p#*@}" t_ns="${p%%/*}"
    t_name="${target#*/}"
    if read_target; then
      echo "GPU plugin found: $target. Node rule for the GPU stack switch: $node_rule"
      commands="$commands  scripts/grant-rights.sh --daemonset $target@$target_uid $app"$'\n'
    fi
  done
  echo "Nothing was created. The right is given to the DaemonSet you name. Check that it is NVIDIA's, in a namespace only cluster administrators can write to, then run:"
  printf '%s' "$commands"
  exit 3
fi

[ "$t_ns" != "$app" ] || fail "$target is in the application namespace: NVIDIA's plugin has its own"
if [ -n "$r_uid" ] && { [ -z "$b_uid" ] || [ "$r_ns/$r_ds" != "$target" ]; }; then
  [ -n "$b_uid" ] && state="the controller has the right to read another DaemonSet, $r_ns/$r_ds" ||
    state="the Role $name in $r_ns, for the DaemonSet $r_ns/$r_ds, is there without its RoleBinding: a run was broken off"
  fail "$state. Nothing was changed. Take it away first: $remove_cmd"
fi
[ -n "$r_uid" ] || [ -z "$b_uid" ] || fail "the RoleBinding $name in $b_ns has no Role: delete it (oc delete rolebinding $name -n $b_ns), then run this again"

# ---------------------------------------------- the product is protected
# protected: what must hold of the installed product before its controller
# gets a right outside its namespace. Prints each thing that does not, and
# sets ids, the namespace and account it looked at. It does not show that
# nobody edited a rule inside a policy; the installation applies them.
protected() {
  local text line p ns_line sa_line operator="" uid conditions
  bad=""
  no() { bad="$bad  $1"$'\n'; }
  # P1: the namespace and the account exist: nobody else can create them.
  ns_line="$("$OC" get namespace "$app" --ignore-not-found -o "go-template={{.metadata.uid}}$deleting|{{with .metadata.labels}}{{index . \"app.kubernetes.io/managed-by\"}} {{index . \"opengpuaas.io/application-namespace\"}}{{end}}|{{with .metadata.annotations}}{{with index . \"opengpuaas.io/installed-by\"}}{{.}}{{end}}{{end}}")" ||
    { no "the namespace $app cannot be read"; return; }
  [ -n "$ns_line" ] || { no "OpenGPUaaS is not installed yet: the namespace $app does not exist"; return; }
  sa_line="$("$OC" get serviceaccount "$controller" -n "$app" --ignore-not-found -o "go-template={{.metadata.uid}}$deleting")" || sa_line=""
  ids="${ns_line%%|*} $sa_line"
  case "${ns_line%%|*}" in *deleting) no "the namespace $app is being deleted" ;; esac
  case "$sa_line" in "" | *deleting) no "the ServiceAccount $controller of $app does not exist, or is being deleted" ;; esac
  # P2: the policies that fence this account are in force.
  text="$("$OC" get validatingadmissionpolicies,validatingadmissionpolicybindings -o "go-template={{range .items}}{{\$g := .metadata.generation}}{{.kind}} {{.metadata.name}}$deleting{{if eq .kind \"ValidatingAdmissionPolicy\"}} {{.spec.failurePolicy}}{{with .status}}{{if .observedGeneration}}{{if eq .observedGeneration \$g}} $(q .typeChecking){{end}}{{end}}{{end}}{{range .spec.variables}}{{if eq .name \"controllerServiceAccount\"}} $(q .expression){{end}}{{end}}{{else}} {{.spec.policyName}}{{range .spec.validationActions}} {{.}}{{end}}{{if .spec.matchResources}} narrowed{{end}}{{end}}{{\"\\n\"}}{{end}}")" ||
    no "the admission policies cannot be read"
  for p in pods claims assignments quotas; do
    p="controller-restrictions-$p"
    grep -qxF "ValidatingAdmissionPolicy $p Fail map[] \"\\\"$account\\\"\"" <<<"$text" ||
      no "the ValidatingAdmissionPolicy $p is not in force for this account: failurePolicy Fail, a type check of its present version without a warning, and controllerServiceAccount \"$account\""
    grep -qxF "ValidatingAdmissionPolicyBinding $p $p Deny" <<<"$text" || no "the ValidatingAdmissionPolicyBinding $p does not bind that policy everywhere with Deny"
  done
  # P3: the product runs as this account.
  text="$("$OC" get clusterrolebinding "$controller" --ignore-not-found -o "go-template=$(q .roleRef) $(q .subjects)")" || text=""
  [ "$text" = "$(ref ClusterRole "$controller") $(sa "$controller" "$app")" ] || no "the ClusterRoleBinding $controller does not bind that ClusterRole to this account alone"
  # P4: nobody else has a right in the namespace, and only the product's
  # Deployment runs pods with this account.
  while IFS= read -r line; do
    [ -z "$line" ] || no "a RoleBinding of $app that is not the product's: $line"
  done <<<"$(awk -F '\t' -v ns="$app" '$2 == ns && $1 == "RoleBinding" {print $3 "\t" $7 "\t" $8}' <<<"$rbac" | grep -vxF "$(known_bindings)" | cut -f 1)"
  text="$("$OC" get deployments.apps,replicasets.apps,pods -n "$app" -o "go-template={{range .items}}{{.kind}} {{.metadata.name}} {{.metadata.uid}} {{with .spec.serviceAccountName}}{{.}}{{else}}-{{end}}{{range .metadata.ownerReferences}}{{if .controller}} {{.kind}} {{.uid}}{{end}}{{end}}{{\"\\n\"}}{{end}}")" ||
    no "the pods and Deployments of $app cannot be read"
  while IFS= read -r line; do
    [ -z "$line" ] || no "a pod that runs as $controller and is not of the Deployment $controller: $line"
  done <<<"$(awk -v c="$controller" '
    $1 == "Deployment" && $2 == c {ours["Deployment " $3] = 1}
    $1 == "ReplicaSet" {owner[$3] = $5 " " $6}
    $1 == "Pod" && $4 == c {pod[$2] = $5 == "ReplicaSet" ? $6 : ""}
    END {for (p in pod) if (!(owner[pod[p]] in ours)) print p}' <<<"$text")"
  # P5: with the operator, it has accepted the namespace and finished.
  case "$ns_line" in *"|opengpuaas-operator "* | *" true|"* | *"|"*"|"?*) operator=1 ;; esac
  [ -n "$operator" ] || return
  text="$("$OC" get opengpuaas.opengpuaas.io cluster --ignore-not-found -o "go-template={{\$g := .metadata.generation}}{{.metadata.uid}}$deleting|{{with .status}}{{.namespace}}|{{range .conditions}}{{if eq .status \"True\"}}{{if .observedGeneration}}{{if eq .observedGeneration \$g}} {{.type}} {{end}}{{end}}{{end}}{{end}}{{end}}")" || text=""
  [ -n "$text" ] || { no "the namespace is the operator's, but the OpenGPUaaS cluster does not exist or cannot be read"; return; }
  IFS='|' read -r uid line conditions <<<"$text"
  [ "$uid" = "${ns_line##*|}" ] && [ "$line" = "$app" ] || no "the OpenGPUaaS cluster is being deleted, or is not the one that installed into $app"
  for p in NamespaceReady PoliciesReady RBACReady WriteProtectionReady Ready; do
    case "$conditions" in *" $p "*) ;; *) no "the OpenGPUaaS cluster is not $p for its present version" ;; esac
  done
}
# known_bindings: the RoleBindings the application namespace may hold, each as
# a line "name, roleRef, subjects": the product's; the three OpenShift makes
# in every namespace; and the operator's to list workloads there, while its
# Role allows only list.
known_bindings() {
  local s ops
  known() { printf '"%s"\t%s\t%s\n' "$1" "$2" "$3"; }
  for s in billing policy-params leader-election sim-activity; do known "$controller-$s" "$(ref Role "$controller-$s")" "$(sa "$controller" "$app")"; done
  for s in billing params; do known "opengpuaas-portal-$s" "$(ref Role "opengpuaas-portal-$s")" "$(sa opengpuaas-portal "$app")"; done
  known prometheus-k8s "$(ref Role prometheus-k8s)" "$(sa prometheus-k8s openshift-monitoring)"
  known system:deployers "$(ref ClusterRole system:deployer)" "$(sa deployer "$app")"
  known system:image-builders "$(ref ClusterRole system:image-builder)" "$(sa builder "$app")"
  known system:image-pullers "$(ref ClusterRole system:image-puller)" "[map[$rbac_group \"kind\":\"Group\" \"name\":\"system:serviceaccounts:$app\"]]"
  s=opengpuaas-operator-adoption
  ops="$(awk -F '\t' -v ns="$app" -v s="\"$s\"" '$2 == ns && $3 == s {if ($1 == "Role") {r = $7; gsub(/"verbs":\["list"\]/, "", r); listed = r != $7 && !index(r, "\"verbs\"")}
    else if ($8 ~ /^\[map\["kind":"ServiceAccount" "name":"opengpuaas-operator" "namespace":"[-a-z0-9]+"\]\]$/) subjects = $8} END {if (listed) print subjects}' <<<"$rbac")"
  [ -z "$ops" ] || known "$s" "$(ref Role "$s")" "$ops"
}

read_target || fail "nothing was created"
manifest() { # Role | RoleBinding
  cat <<EOM
apiVersion: rbac.authorization.k8s.io/v1
kind: $1
metadata:
  name: $name
  namespace: $t_ns
  labels:
    app.kubernetes.io/part-of: opengpuaas
    $label: "$app"
EOM
  if [ "$1" = Role ]; then
    printf 'rules:\n  - apiGroups: ["apps"]\n    resources: ["daemonsets"]\n    resourceNames: ["%s"]\n    verbs: ["get"]\n' "$t_name"
  else
    printf 'roleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: Role\n  name: %s\nsubjects:\n  - kind: ServiceAccount\n    name: %s\n    namespace: "%s"\n' "$name" "$controller" "$app"
  fi
}
echo "GPU plugin: $target, UID $ds_uid. Node rule for the GPU stack switch: $node_rule"
echo "The controller ($app/$controller) gets one right: read this one DaemonSet. Nothing else in the namespace, nothing in the cluster."
manifest Role
echo ---
manifest RoleBinding
if [ -n "$b_uid" ]; then
  echo "The controller already has it. Nothing was created."
  exit 0
fi
protected
if [ -n "$bad" ]; then
  echo "Not to be given yet:"
  printf '%s' "$bad"
fi
if [ "$print_only" -eq 1 ]; then
  echo "Nothing was created (--print)."
  exit 0
fi
[ -z "$bad" ] || fail "nothing was created. Finish the installation, or fix what is named above, then run this again."

# ------------------------------------------------------------- the grant
target_uid="$ds_uid" first_ids="$ids"
# undo WHY: take back what this run made, the same way as --remove.
undo() {
  echo "$1" >&2
  if look && [ -n "$r_uid" ] && [ "$r_uid" = "$role_uid" ] && take_away; then
    fail "the right was taken back: nothing of it stays"
  fi
  fail "the right could not be given, and what this run made of it could not be taken back. Fix the error above, then run: $remove_cmd"
}
role_uid="$(manifest Role | "$OC" create -f - -o 'go-template={{.metadata.uid}}')" ||
  fail "the Role was not created, or its creation was not confirmed. If the next run finds it: $remove_cmd"
echo "+ oc create role $name -n $t_ns"
# Again, now that the Role is there: a RoleBinding that waited for it, the
# product, the account and the DaemonSet as shown.
{ look && one; } || undo "the RoleBinding was not created"
[ "$r_uid" = "$role_uid" ] && [ -z "$b_uid" ] || undo "the Role is not the one this run made, or has a RoleBinding already"
protected
[ -z "$bad" ] || undo "changed meanwhile:"$'\n'"$bad"
[ "$ids" = "$first_ids" ] || undo "the namespace $app or the account $controller was made again meanwhile"
read_target || undo "the RoleBinding was not created"
manifest RoleBinding | "$OC" create -f - -o 'go-template={{.metadata.uid}}' >/dev/null || undo "the RoleBinding was not created, or its creation was not confirmed"
echo "+ oc create rolebinding $name -n $t_ns"
{ look && one; } || undo "the new right is not alone"
[ "$r_uid" = "$role_uid" ] && [ -n "$b_uid" ] || undo "the Role or the RoleBinding is not there as created"
for i in $(seq 30); do
  answer="$(may "$t_ns" "$t_name")"
  if [ "${answer%$'\r'}" = yes ]; then
    echo "The controller may read the DaemonSet $target."
    exit 0
  fi
  sleep 1
done
undo "the API does not say that the controller may read the DaemonSet (last answer: ${answer:-none})"
