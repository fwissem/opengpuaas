#!/usr/bin/env bash
# grant-rights.sh - let the controller read NVIDIA's one DaemonSet.
#
# Usage: scripts/grant-rights.sh [--print] [--daemonset NAMESPACE/NAME[@UID]] <application namespace>
#        scripts/grant-rights.sh --remove [--leave-others] <application namespace>
#
# One Role and one RoleBinding, opengpuaas-plugin-reader, give the controller
# get on that DaemonSet, for the GPU stack switch (docs/install.md, "Nodes
# outside OpenGPUaaS"). It creates them once the product is installed and
# protected, and never changes or moves what it finds of an earlier right.
#
#   --print         show what would be created and what is still missing for
#                   it, and create nothing
#   --daemonset     this DaemonSet, for which you answer, and not the one that
#                   is proven to be NVIDIA's; with @UID, only while it is that
#                   one
#   --remove        take the right away: the RoleBinding, then, once the API
#                   says that the controller may not read the DaemonSet, the
#                   Role
#   --leave-others  once that is proven, do not fail because of what somebody
#                   else made for the controller's account in a namespace of
#                   their own: name it and leave it (uninstall.sh --force)
#
# Exit status: 0 done, or already so; 1 failed or refused; 2 usage; 3 nothing
# created: no plugin found, or not exactly one proven.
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

print_only=0 remove=0 leave=0 target="" target_uid=""
while [ $# -gt 0 ]; do
  case "$1" in
    --print) print_only=1; shift ;;
    --remove) remove=1; shift ;;
    --leave-others) leave=1; shift ;;
    --daemonset) [ $# -ge 2 ] || usage; target="$2"; shift 2 ;;
    -*) usage ;;
    *) break ;;
  esac
done
[ $# -eq 1 ] || usage
[ "$remove" -eq 0 ] || [ "$target$print_only" = 0 ] || usage
[ "$leave" -eq 0 ] || [ "$remove" -eq 1 ] || usage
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
# "binding NS - UID VERSION" are exactly as this script creates them, whoever
# did; "other ..." is in the target's namespace, or in one with a RoleBinding
# that serves our account, and is not; "unrelated ..." serves somebody else or
# nobody: a user's own namespace can hold any name and label.
IFS= read -r -d '' look_awk <<'AWK' || true
function serves(s) { # the controller is among these subjects, by itself or by a group
  return index(s, "\"kind\":\"ServiceAccount\" \"name\":\"" controller "\" \"namespace\":\"" app "\"") ||
    index(s, "\"kind\":\"User\" \"name\":\"system:serviceaccount:" app ":" controller "\"") ||
    index(s, "\"kind\":\"Group\" \"name\":\"system:serviceaccounts:" app "\"") ||
    index(s, "\"kind\":\"Group\" \"name\":\"system:serviceaccounts\"") || index(s, "\"kind\":\"Group\" \"name\":\"system:authenticated\"")
}
{ named = $3 == "\"" name "\""
  if (!named && !index($6, "\"" label "\":") && !($1 == "RoleBinding" && $7 == ref)) next
  line[++n] = $0
  if ($1 == "RoleBinding" && serves($8)) concerns[$2] = 1 }
END {
  if (target != "") concerns[target] = 1
  head = "[map[\"apiGroups\":[\"apps\"] \"resourceNames\":[\""; tail = "\"] \"resources\":[\"daemonsets\"] \"verbs\":[\"get\"]]]"
  for (i = 1; i <= n; i++) {
    split(line[i], f, "\t")
    what = f[1] " " f[3] " in " f[2]
    mine = f[3] == "\"" name "\"" && index(f[6], "\"" label "\":\"" app "\"") && index(f[6], "\"app.kubernetes.io/part-of\":\"opengpuaas\"")
    ds = substr(f[7], length(head) + 1, length(f[7]) - length(head) - length(tail))
    if (mine && f[1] == "Role" && f[7] == head ds tail && ds ~ /^[-a-z0-9.]+$/) print "role", f[2], ds, f[4], f[5]
    else if (mine && f[1] == "RoleBinding" && f[7] == ref && f[8] == subjects) print "binding", f[2], "-", f[4], f[5]
    else print (f[2] in concerns ? "other " : "unrelated ") what
  }
}
AWK
look() {
  rbac="$("$OC" get roles.rbac.authorization.k8s.io,rolebindings.rbac.authorization.k8s.io -A -o "go-template={{range .items}}{{.kind}}{{\"\\t\"}}{{.metadata.namespace}}{{\"\\t\"}}$(q .metadata.name){{\"\\t\"}}{{.metadata.uid}}{{\"\\t\"}}{{.metadata.resourceVersion}}{{\"\\t\"}}$(q .metadata.labels){{\"\\t\"}}{{if eq .kind \"Role\"}}$(q .rules){{else}}$(q .roleRef){{end}}{{\"\\t\"}}$(q .subjects){{\"\\n\"}}{{end}}")" ||
    { echo "the Roles and RoleBindings of the cluster cannot be read" >&2; return 1; }
  found="$(printf '%s\n' "$rbac" | awk -F '\t' -v app="$app" -v target="${t_ns:-}" -v name="$name" -v label="$label" -v controller="$controller" \
    -v ref="$(ref Role "$name")" -v subjects="$(sa "$controller" "$app")" "$look_awk")" || return 1
}
# pick NS: the Role and the RoleBinding of ours in NS.
pick() {
  read -r r_ds r_uid r_rv <<<"$(awk -v ns="$1" '$1 == "role" && $2 == ns {print $3, $4, $5}' <<<"$found")"
  read -r b_uid b_rv <<<"$(awk -v ns="$1" '$1 == "binding" && $2 == ns {print $4, $5}' <<<"$found")"
}
# rights: the DaemonSets the controller may read by a pair of ours.
rights() { awk '$1 == "role" {ds[$2] = $3} $1 == "binding" {ns[$2]} END {for (n in ns) print n "/" (n in ds ? ds[n] : "?")}' <<<"$found" | sort; }
# alone: no pair of ours elsewhere, and in the target's namespace nothing that
# concerns the right but our Role and RoleBinding or neither. A RoleBinding
# gives rights in its own namespace only, so somebody else's elsewhere does
# not matter here. changed: this run wrote already.
changed=0
alone() {
  local rest
  pick "$t_ns"
  rest="$(awk -v ns="$t_ns" '$1 == "other" && $NF == ns' <<<"$found" | sed 's/^other /  /'; rights | grep -v "^$t_ns/[^?]" | sed "s/^/  RoleBinding $name for the DaemonSet /")"
  [ -n "$rest" ] || return 0
  echo "these concern the controller's right to read the GPU plugin's DaemonSet, but are not the one Role and RoleBinding $name for $t_ns:" >&2
  echo "$rest" >&2
  [ "$changed" -eq 1 ] || echo "Nothing was changed." >&2
  echo "Take what this script created away with $remove_cmd, look at the rest and delete what is not needed (oc delete role|rolebinding <name> -n <namespace>), then run this again." >&2
  return 1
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
# delete_as_read NS <roles|rolebindings> UID VERSION: only as it was read. oc
# delete has no option for that. Git Bash must not turn the path of the URL
# into a file's.
delete_as_read() {
  echo "+ oc delete ${2%s} $name -n $1"
  printf '{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":"%s","resourceVersion":"%s"}}' "$3" "$4" |
    MSYS_NO_PATHCONV=1 "$OC" delete --raw "/apis/rbac.authorization.k8s.io/v1/namespaces/$1/$2/$name" -f - >/dev/null && changed=1
}
# take_away NS: the right that look found there. The Role is the record of
# what was given: it goes last, once the right is proven gone.
take_away() {
  local ns="$1" uid odd
  pick "$ns"
  uid="$r_uid" odd="$(grep -xF "other Role \"$name\" in $ns" <<<"$found")"
  if [ -n "$b_uid" ]; then
    delete_as_read "$ns" rolebindings "$b_uid" "$b_rv" || return 1
    look || return 1
    pick "$ns"
    [ -z "$b_uid" ] && [ "$r_uid" = "$uid" ] || { echo "the RoleBinding in $ns is still there, or the Role was made again" >&2; return 1; }
  fi
  [ -z "$odd" ] || { echo "the Role $name in $ns is not as this script creates it: look at it and delete it (oc delete role $name -n $ns)" >&2; return 1; }
  if [ -n "$r_uid" ]; then
    denied "$ns" "$r_ds" || return 1
    delete_as_read "$ns" roles "$r_uid" "$r_rv" || return 1
    look || return 1
    pick "$ns"
    [ -z "$r_uid$b_uid" ] || { echo "the right in $ns is there again" >&2; return 1; }
  fi
  echo "The controller's right to read the GPU plugin's DaemonSet in $ns is removed."
}

look || fail "nothing was done. To take the right away: $remove_cmd"
grep '^unrelated ' <<<"$found" | sed 's/^unrelated /Somebody else'"'"'s, left alone: /'

# ------------------------------------------------------------- the plugin
# inventory.DRAPlugins for gpu.nvidia.com and inventory.StaysOff, held to them
# by TestGrantRightsParity: a DaemonSet controls the pod, and one container
# mounts a hostPath and names the driver. $spec prints a pod's spec, of other
# programs' environment nothing but DRIVER_NAME. Of pods, plugin_awk prints
# each such DaemonSet with the account of a running pod of it whose plugin
# container is privileged, or - for none.
spec="{{range .volumes}}{{if .hostPath}}V $(q .name){{\"\\n\"}}{{end}}{{end}}{{range .containers}}C{{\"\\n\"}}{{with .securityContext}}{{if .privileged}}S{{\"\\n\"}}{{end}}{{end}}{{range .volumeMounts}}M $(q .name){{\"\\n\"}}{{end}}{{range .env}}{{if eq .name \"DRIVER_NAME\"}}E $(q .value){{\"\\n\"}}{{end}}{{end}}{{range .command}}A $(q .){{\"\\n\"}}{{end}}{{range .args}}A $(q .){{\"\\n\"}}{{end}}{{end}}"
# shellcheck disable=SC2016 # a template of oc, not the shell's
rule='{{with .spec.template.spec.affinity}}{{with .nodeAffinity}}{{with .requiredDuringSchedulingIgnoredDuringExecution}}{{range .nodeSelectorTerms}}T{{"\n"}}{{range .matchExpressions}}{{if eq .key "opengpuaas.io/gpu-stack"}}{{if eq .operator "DoesNotExist"}}X{{"\n"}}{{else if eq .operator "NotIn"}}{{range .values}}{{if eq . "whole"}}X{{"\n"}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}'
IFS= read -r -d '' plugin_awk <<'AWK' || true
function word(q) { return substr(q, 2, length(q) - 2) }
function container() {
  if (mounts && names && owner != "") {
    if (!(owner in account)) { found[++n] = owner; account[owner] = "-" }
    if (privileged && live != "" && account[owner] == "-") account[owner] = live
  }
  mounts = names = privileged = 0 }
{ rest = substr($0, 3) }
$1 == "P" { container(); owner = rest; live = ""; split("", host)
  if (!rule) owner = rest ~ /^[-a-z0-9]+ "DaemonSet" "apps\/[^" ]*" "[-a-z0-9.]+" "[-a-zA-Z0-9]+"$/ ? $2 "/" word($5) "@" word($6) : "" }
$1 == "R" { live = $2 }
$1 == "S" { privileged = 1 }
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
END { container()
  if (!rule) for (i = 1; i <= n; i++) print found[i], account[found[i]]
  else { if (n) print found[1]; print (terms && off && !open) ? "present" : "MISSING (docs/install.md)" } }
AWK
# read_target: the DaemonSet $target into ds_uid and node_rule; it must be the
# one named, and run NVIDIA's plugin. readable: the API answered.
read_target() {
  local text
  readable=""
  text="$("$OC" get daemonsets.apps "$t_name" -n "$t_ns" --ignore-not-found -o "go-template=P {{.metadata.uid}}$deleting{{\"\\n\"}}{{with .spec.template.spec}}$spec{{end}}$rule")" ||
    { echo "the DaemonSet $target cannot be read" >&2; return 1; }
  readable=1
  [ -n "$text" ] || { echo "the DaemonSet $target does not exist" >&2; return 1; }
  { read -r ds_uid; read -r node_rule; } <<<"$(printf '%s\n' "$text" | awk -v rule=1 "$plugin_awk")"
  [ -n "$node_rule" ] || { echo "the DaemonSet $target does not run NVIDIA's GPU plugin" >&2; return 1; }
  [ "${ds_uid% deleting}" = "$ds_uid" ] || { echo "the DaemonSet $target is being deleted" >&2; return 1; }
  [ "$ds_uid" = "${target_uid:-$ds_uid}" ] || { echo "the DaemonSet $target is not the one with the UID $target_uid: it was made again" >&2; return 1; }
}

# unproven NS ACCOUNT: what is missing for the DaemonSet of NS whose running,
# privileged pod has this account to be NVIDIA's; nothing when it is proven.
# 2: the cluster does not say. NVIDIA's chart and its operator both write, for
# the plugin's account, an admission policy on ResourceSlices: only who may
# write in the whole cluster can make one, and it names the namespace and the
# account. The rest shows that the account does the plugin's work and that not
# every account may start such a pod there. It cannot see a right given there
# to one user, one other account or a group of the cluster's own; who has it,
# or can act as this account, controls the driver already.
# shellcheck disable=SC2016 # a template of oc, not the shell's
slice_policies='{{range .items}}{{if not .metadata.deletionTimestamp}}{{if eq .kind "ValidatingAdmissionPolicy"}}P {{.metadata.name}} {{.spec.failurePolicy}}{{with .spec.matchConstraints}}{{range .resourceRules}} {{printf "%q" .resources}}{{end}}{{end}}{{range .spec.matchConditions}} {{printf "%q" .expression}}{{end}}{{else}}B {{.spec.policyName}}{{range .spec.validationActions}} {{.}}{{end}}{{if .spec.matchResources}} narrowed{{end}}{{end}}{{"\n"}}{{end}}{{end}}'
unproven() {
  local ns="$1" user="system:serviceaccount:$1:$2" text kind policy rest verb resource who named=0
  [ "$2" != - ] || { echo "it has no running pod whose plugin container is privileged"; return; }
  text="$("$OC" get validatingadmissionpolicies,validatingadmissionpolicybindings -o "go-template=$slice_policies")" ||
    { echo "the admission policies cannot be read" >&2; return 2; }
  while read -r kind policy rest; do
    [ "$kind" = P ] && [ "$rest" = "Fail [\"resourceslices\"] \"request.userInfo.username == \\\"$user\\\"\"" ] && grep -qxF "B $policy Deny" <<<"$text" && named=1
  done <<<"$text"
  [ "$named" -eq 1 ] || { echo "no admission policy on ResourceSlices, as NVIDIA's chart and operator write it, is for its account $user"; return; }
  can create resourceslices.resource.k8s.io "--as=$user" || { [ $? -eq 1 ] || return 2; echo "its account $user may not create ResourceSlices"; return; }
  # Somebody nobody made has the rights of the groups and no other: those of
  # an account of the namespace, and those of a login through OpenShift.
  for resource in pods daemonsets.apps; do
    for verb in create update patch; do
      for who in "--as=system:serviceaccount:$ns:opengpuaas-nobody" "--as=opengpuaas-nobody --as-group=system:authenticated:oauth --as-group=system:authenticated"; do
        # shellcheck disable=SC2086 # its words are options
        if can "$verb" "$resource" -n "$ns" $who; then
          echo "every login, or every account of its namespace, may $verb $resource in $ns"
          return
        elif [ $? -ne 1 ]; then return 2; fi
      done
    done
  done
}
# can VERB RESOURCE OPTIONS...: 0 yes, 1 no, 2 no clear answer. The API counts
# the groups of a ServiceAccount.
can() {
  local answer
  answer="$("$OC" auth can-i "$@" 2>/dev/null)"
  case "${answer%$'\r'}" in yes) return 0 ;; no | "no - "*) return 1 ;; esac
  echo "the API does not say whether: $* (last answer: ${answer:-none})" >&2
  return 2
}
# find_plugins: the DaemonSets with a pod of NVIDIA's plugin into $plugins, a
# line "NAMESPACE/NAME@UID ACCOUNT" each, as plugin_awk says.
find_plugins() {
  local pods
  pods="$("$OC" get pods -A -o "go-template={{range .items}}P {{.metadata.namespace}}{{range .metadata.ownerReferences}}{{if .controller}} $(q .kind) $(q .apiVersion) $(q .name) $(q .uid){{end}}{{end}}{{\"\\n\"}}{{if not .metadata.deletionTimestamp}}{{\$sa := .spec.serviceAccountName}}{{with .status}}{{with .phase}}{{if eq . \"Running\"}}R {{\$sa}}{{\"\\n\"}}{{end}}{{end}}{{end}}{{end}}{{with .spec}}$spec{{end}}{{end}}")" ||
    { echo "the pods of the cluster cannot be read" >&2; return 1; }
  plugins="$(printf '%s\n' "$pods" | awk "$plugin_awk")"
}

# ------------------------------------------------------------ the removal
if [ "$remove" -eq 1 ]; then
  # Ours first, what gives a right before a Role alone: nobody else's object
  # keeps it in force.
  failed=0 ours="$({ grep '^binding ' <<<"$found"; grep '^role ' <<<"$found"; } | awk '!seen[$2]++ {print $2}')"
  while read -r ns; do
    [ -z "$ns" ] || take_away "$ns" || failed=1
  done <<<"$ours"
  look || failed=1
  # --leave-others: what lies in no namespace that matters: the application's,
  # one where this run found a right of ours, one with a pod of the plugin.
  if [ "$leave" -eq 1 ] && [ "$failed" -eq 0 ] && grep -q '^other ' <<<"$found"; then
    if find_plugins; then
      matter=" $app $(awk '{sub("/.*", ""); printf "%s ", $0}' <<<"$ours"$'\n'"$plugins")"
      others="$(awk -v matter="$matter" '$1 == "other" && !index(matter, " " $NF " ")' <<<"$found")"
      if [ -n "$others" ]; then
        echo "WARNING: left as it is, made by somebody else. It gives the account $app/$controller rights in that namespace only, and gives them again to whoever makes the account again:" >&2
        printf '%s\n' "$others" | sed 's/^other /  /' >&2
        found="$(grep -vxF "$others" <<<"$found")"
      fi
    else
      failed=1
    fi
  fi
  rest="$(sed -n "s/^other /  /p; s/^binding \([^ ]*\) .*/  RoleBinding $name in \1/p" <<<"$found")"
  if [ -n "$rest" ]; then
    failed=1
    echo "these may still give the controller a right:" >&2
    echo "$rest" >&2
    echo "Look at each, delete what is not needed (oc delete role|rolebinding <name> -n <namespace>)." >&2
  fi
  [ "$failed" -eq 0 ] || fail "the controller's right is not proven removed; a Role stays until it is. Fix what is named above, then run again: $remove_cmd"
  [ -n "$ours" ] || echo "The controller has no right to read a GPU plugin's DaemonSet: nothing to remove."
  exit 0
fi

# ------------------------------------------------------------- the search
if [ -z "$target" ]; then
  rights | sed 's/^/The controller already has the right to read the DaemonSet /'
  find_plugins || fail "nothing was created"
  if [ -z "$plugins" ]; then
    echo "No pod of NVIDIA's GPU plugin was found. Nothing was created. Install NVIDIA's DRA driver, then run this again: scripts/grant-rights.sh $app"
    exit 3
  fi
  proofs=0
  while read -r p sa; do
    target="${p%@*}" target_uid="${p#*@}" t_ns="${p%%/*}"
    t_name="${target#*/}"
    if ! read_target; then
      [ -n "$readable" ] || fail "nothing was created"
      echo "Passed over: $target"
      continue
    fi
    echo "GPU plugin found: $target. Node rule for the GPU stack switch: $node_rule"
    why="$(unproven "$t_ns" "$sa")" || fail "nothing was created"
    [ -n "$why" ] || proofs=$((proofs + 1)) match="$p"
    echo "  ${why:+Not }proven to be NVIDIA's${why:+: $why}. To name it: scripts/grant-rights.sh --daemonset $p $app"
  done <<<"$plugins"
  if [ "$proofs" -ne 1 ]; then
    echo "Nothing was created: $proofs DaemonSets are proven to be NVIDIA's, not one. Name one only when you know that it is NVIDIA's, in a namespace only cluster administrators can write to."
    exit 3
  fi
  target="${match%@*}" target_uid="${match#*@}" t_ns="${match%%/*}"
  t_name="${target#*/}"
  # Again, for what waits in this namespace for a Role of our name.
  look || fail "nothing was created"
fi
alone || fail "nothing was created"
awk -v ns="$t_ns" '$1 == "other" && $NF != ns' <<<"$found" | sed 's/^other /Somebody else'"'"'s, a right in its own namespace only, left alone: /'

[ "$t_ns" != "$app" ] || fail "$target is in the application namespace: NVIDIA's plugin has its own"
if [ -n "$r_uid" ] && { [ -z "$b_uid" ] || [ "$r_ds" != "$t_name" ]; }; then
  [ -n "$b_uid" ] && state="the controller has the right to read another DaemonSet, $t_ns/$r_ds" ||
    state="the Role $name in $t_ns, for the DaemonSet $t_ns/$r_ds, is there without its RoleBinding: a run was broken off"
  fail "$state. Nothing was changed. Take it away first: $remove_cmd"
fi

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
  text="$("$OC" get deployments.apps,replicasets.apps,pods -n "$app" -o "go-template={{range .items}}{{.kind}} {{.metadata.name}} {{.metadata.uid}} {{with .spec.serviceAccountName}}{{.}}{{else}}-{{end}}{{range .metadata.ownerReferences}}{{if .controller}} $(q .kind) $(q .uid){{end}}{{end}}{{\"\\n\"}}{{end}}")" ||
    no "the pods and Deployments of $app cannot be read"
  while IFS= read -r line; do
    [ -z "$line" ] || no "a pod that runs as $controller and is not of the Deployment $controller: $line"
  done <<<"$(awk -v c="$controller" '
    $1 == "Deployment" && $2 == c {ours["\"Deployment\" \"" $3 "\""] = 1}
    $1 == "ReplicaSet" {owner["\"" $3 "\""] = $5 " " $6}
    $1 == "Pod" && $4 == c {pod[$2] = $5 == "\"ReplicaSet\"" ? $6 : ""}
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
  # The rules of docs/install.md, in any order: list on these kinds alone.
  s=opengpuaas-operator-adoption
  ops="$(awk -F '\t' -v ns="$app" -v s="\"$s\"" '
    function same(got, want,   g, w, n, i, seen) {
      gsub(/"/, "", got); n = split(got, g, " ")
      if (n != split(want, w, " ")) return 0
      for (i = 1; i <= n; i++) seen[g[i]] = 1
      for (i = 1; i <= n; i++) if (!(w[i] in seen)) return 0
      return 1 }
    function kinds(rule, group) { # the resources of a rule that only lists them
      if (rule !~ ("^\"apiGroups\":\\[\"" group "\"\\] \"resources\":\\[[^]]*\\] \"verbs\":\\[\"list\"\\]\\][] ]*$")) return ""
      sub(/^.*"resources":\[/, "", rule); sub(/\] "verbs".*$/, "", rule)
      return rule }
    $2 == ns && $3 == s && $1 == "Role" {
      n = split($7, r, /map\[/)
      for (i = 2; i <= n; i++) { apps = apps kinds(r[i], "apps"); batch = batch kinds(r[i], "batch") }
      listed = n == 3 && same(apps, "deployments replicasets statefulsets daemonsets") && same(batch, "jobs cronjobs") }
    $2 == ns && $3 == s && $1 == "RoleBinding" && $8 ~ /^\[map\["kind":"ServiceAccount" "name":"opengpuaas-operator" "namespace":"[-a-z0-9]+"\]\]$/ {subjects = $8}
    END {if (listed) print subjects}' <<<"$rbac")"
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
  if look && pick "$t_ns" && [ "$r_uid" = "$role_uid" ] && take_away "$t_ns"; then
    fail "the right was taken back: nothing of it stays"
  fi
  fail "the right could not be given, and what this run made of it could not be taken back. Fix the error above, then run: $remove_cmd"
}
role_uid="$(manifest Role | "$OC" create -f - -o 'go-template={{.metadata.uid}}')" ||
  fail "the Role was not created, or its creation was not confirmed. If the next run finds it: $remove_cmd"
changed=1
echo "+ oc create role $name -n $t_ns"
# Again, now that the Role is there: a RoleBinding that waited for it, the
# product, the account and the DaemonSet as shown.
{ look && alone; } || undo "the RoleBinding was not created"
protected
[ -z "$bad" ] || undo "changed meanwhile:"$'\n'"$bad"
[ "$ids" = "$first_ids" ] || undo "the namespace $app or the account $controller was made again meanwhile"
read_target || undo "the RoleBinding was not created"
manifest RoleBinding | "$OC" create -f - -o 'go-template={{.metadata.uid}}' >/dev/null || undo "the RoleBinding was not created, or its creation was not confirmed"
echo "+ oc create rolebinding $name -n $t_ns"
{ look && alone; } || undo "the new right is not alone"
for i in $(seq 30); do
  answer="$(may "$t_ns" "$t_name")"
  if [ "${answer%$'\r'}" = yes ]; then
    echo "The controller may read the DaemonSet $target."
    exit 0
  fi
  sleep 1
done
undo "the API does not say that the controller may read the DaemonSet (last answer: ${answer:-none})"
